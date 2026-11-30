package sources

// Folders seen carrying a .notrajectories marker are remembered, so a marked folder that is later
// deleted stays not tracked while it is absent. This package reads and writes no file for it: the
// records are handed in and read back, and the engine keeps them in fingerprints.json.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
)

// A remembered folder's status at last sight; gone means absent after being marked.
const (
	FolderMarked = "marked"
	FolderGone   = "gone"
)

// UntrackedFolder is one remembered folder, keyed by the directory that held the marker.
type UntrackedFolder struct {
	Dir       string    `json:"dir"`
	Status    string    `json:"status"`
	Since     time.Time `json:"since"`
	FirstSeen time.Time `json:"first_seen"`
	// Nonce is random per record, so the uploaded record's hashes cannot be guessed from the path.
	Nonce   string           `json:"nonce"`
	Remotes []formats.Remote `json:"remotes,omitempty"`
	// ProjectDirs are the Claude Code project directory names seen attributing here, and Dir's own.
	ProjectDirs []string `json:"project_dirs,omitempty"`
}

// ValidateUntracked names a bad record by position and field, never by value: the error can travel.
func ValidateUntracked(records []UntrackedFolder) error {
	seen := make(map[string]bool, len(records))
	for i, r := range records {
		nonce, err := hex.DecodeString(r.Nonce)
		problem := ""
		switch {
		case !filepath.IsAbs(r.Dir) || filepath.Clean(r.Dir) != r.Dir:
			problem = "dir is not an absolute, cleaned path"
		case r.Status != FolderMarked && r.Status != FolderGone:
			problem = "status is not one of marked, gone"
		case r.Since.IsZero() || r.FirstSeen.IsZero():
			problem = "since or first_seen is missing"
		case err != nil || len(nonce) != 16:
			problem = "nonce is not 32 hexadecimal characters"
		case slices.ContainsFunc(r.ProjectDirs, func(p string) bool { return p == "" || strings.ContainsAny(p, `/\`) }):
			problem = "project_dirs holds a name that is empty or a path"
		case seen[r.Dir]:
			problem = "dir repeats an earlier record"
		}
		if problem != "" {
			return fmt.Errorf("[%d]: %s", i, problem)
		}
		seen[r.Dir] = true
	}
	return nil
}

// absent is the only Lstat failure that says a path is not there; anything else says nothing.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func (f *RepoFilter) stamp() time.Time { return f.now().UTC().Truncate(time.Second) }

func (f *RepoFilter) observe(dir string) *UntrackedFolder {
	r := f.folders[dir]
	switch {
	case r == nil:
		var nonce [16]byte
		_, _ = rand.Read(nonce[:])
		now := f.stamp()
		r = &UntrackedFolder{Dir: dir, Status: FolderMarked, Since: now, FirstSeen: now, Nonce: hex.EncodeToString(nonce[:])}
		f.folders[dir] = r
	case r.Status != FolderMarked:
		r.Status, r.Since = FolderMarked, f.stamp()
	}
	// Read while the repository is there: a deleted folder has no config left to ask.
	r.Remotes = nil
	if repo := f.repositoryAt(f.scopeOf(dir)); repo != nil {
		r.Remotes = repo.Remotes
	}
	r.ProjectDirs = insertSorted(r.ProjectDirs, encodeProjectDir(dir))
	return r
}

// insertSorted never writes into list: records handed out share their slices with the live ones.
func insertSorted(list []string, s string) []string {
	i, found := slices.BinarySearch(list, s)
	if found {
		return list
	}
	return slices.Insert(slices.Clone(list), i, s)
}

// The deepest record at or above dir wins, and only while its own folder is absent.
func (f *RepoFilter) remembered(dir string) *UntrackedFolder {
	var best *UntrackedFolder
	for _, r := range f.folders {
		above := dir == r.Dir || strings.HasPrefix(dir, strings.TrimSuffix(r.Dir, string(filepath.Separator))+string(filepath.Separator))
		if !above || best != nil && len(r.Dir) <= len(best.Dir) {
			continue
		}
		if _, err := os.Lstat(r.Dir); absent(err) {
			best = r
		}
	}
	return best
}

// Untracked is sorted by Dir, and a real run stores it back. The folder on disk decides, once per
// filter: one that is there without its marker is forgotten.
func (f *RepoFilter) Untracked() []UntrackedFolder {
	if f == nil {
		return nil
	}
	if !f.reconciled {
		f.reconciled = true
		for dir, r := range f.folders {
			status := r.Status
			if _, err := os.Lstat(dir); err != nil {
				if absent(err) {
					status = FolderGone
				}
			} else if err := markerAt(dir); err == nil {
				status = FolderMarked
			} else if absent(err) {
				delete(f.folders, dir)
				continue
			}
			if status != r.Status {
				r.Status, r.Since = status, f.stamp()
			}
		}
	}
	out := make([]UntrackedFolder, 0, len(f.folders))
	for _, r := range f.folders {
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b UntrackedFolder) int { return cmp.Compare(a.Dir, b.Dir) })
	return out
}

// Record is the remembered folder that keeps dir not tracked; deleted says it does so with no marker on disk.
func (f *RepoFilter) Record(dir string) (r UntrackedFolder, deleted, ok bool) {
	if _, p, how := f.govern(dir); p != nil {
		return *p, how == byMemory, true
	}
	return UntrackedFolder{}, false, false
}

const UntrackedSourceID = "shipper-untracked"

// The metadata_only primitive: candidates come from the remembered records, so a deleted folder is still reported.
type untrackedRecords struct{}

type untrackedRecord struct {
	Record     string                      `json:"record"`
	Version    int                         `json:"version"`
	Folder     string                      `json:"folder"`
	Repository map[string][]formats.Remote `json:"repository,omitempty"`
	Status     string                      `json:"status"`
	Since      string                      `json:"since"`
	FirstSeen  string                      `json:"first_seen"`
	Nonce      string                      `json:"nonce"`
}

func (untrackedRecords) Discover(req Request) (Discovery, error) {
	d := Discovery{Health: AgentAbsent, Sniff: SniffOK, Reason: "no folder is marked as not tracked"}
	for _, r := range req.Ignore.Untracked() {
		d.Candidates = append(d.Candidates, untrackedCandidate(r, req.Username))
		d.Health, d.Reason = Collected, ""
	}
	return d, nil
}

// Scrub is off for this source, so the placeholder is applied here, to the path only: remotes join the manifest's.
func untrackedCandidate(r UntrackedFolder, username string) Candidate {
	since := r.Since.UTC().Truncate(time.Second)
	rec := untrackedRecord{
		Record: "untracked_folder", Version: 1,
		Folder: formats.ApplyUserPlaceholder(r.Dir, username),
		// The stored status values never travel; these are the wire names.
		Status: map[string]string{FolderMarked: "marked", FolderGone: "folder_gone"}[r.Status],
		Since:  since.Format(time.RFC3339), FirstSeen: r.FirstSeen.UTC().Truncate(time.Second).Format(time.RFC3339),
		Nonce: r.Nonce,
	}
	if len(r.Remotes) > 0 {
		rec.Repository = map[string][]formats.Remote{"remotes": r.Remotes}
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(rec)
	payload := Payload{Bytes: body.Bytes(), MTime: since}
	name := sha256.Sum256([]byte(rec.Folder))
	digest := sha256.Sum256(payload.Bytes)
	path := "untracked/" + hex.EncodeToString(name[:16]) + ".jsonl"
	return Candidate{
		Path: path, RelPath: path, Size: int64(len(payload.Bytes)),
		// Unchanged files are told by size and mtime alone, so the bytes' digest rides in the
		// sub-second part of the mtime: a remote that changes re-sends the record.
		MTime: since.Add(time.Duration(binary.BigEndian.Uint32(digest[:4]) % uint32(time.Second))),
		Load:  func(context.Context) (Payload, error) { return payload, nil },
	}
}
