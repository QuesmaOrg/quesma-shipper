package sources

// Folders seen carrying a .notrajectories marker are remembered, so a marked folder that is later
// deleted stays not tracked while it is absent. This package keeps no file for it: the
// records are handed in and read back, and the engine keeps them in fingerprints.json.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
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
	// Nonce is random per record and the only name the uploaded record has for the folder.
	Nonce string `json:"nonce"`
	// Reason is the marker file's text as read by this run and is never stored; ReasonSum tells a later run it changed.
	Reason          string `json:"-"`
	ReasonTruncated bool   `json:"-"`
	ReasonSum       string `json:"reason_sum,omitempty"`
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
		case r.ReasonSum != "" && !reasonSum.MatchString(r.ReasonSum):
			problem = "reason_sum is not 32 hexadecimal characters"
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
	if r == nil {
		var nonce [16]byte
		_, _ = rand.Read(nonce[:])
		r = &UntrackedFolder{Dir: dir, FirstSeen: f.stamp(), Nonce: hex.EncodeToString(nonce[:])}
		f.folders[dir] = r
	}
	if r.Status != FolderMarked {
		f.mark(r)
	}
	r.ProjectDirs = insertSorted(r.ProjectDirs, encodeProjectDir(dir))
	return r
}

// mark records a marker on disk; since moves when the status or the reason changed, which re-sends the record.
func (f *RepoFilter) mark(r *UntrackedFolder) {
	reason, cut := readReason(r.Dir)
	sum := ""
	if reason != "" || cut {
		// Keyed by the nonce, so equal reasons in two folders do not store equal sums.
		h := sha256.Sum256(fmt.Appendf(nil, "%s\x00%t\x00%s", r.Nonce, cut, reason))
		sum = hex.EncodeToString(h[:16])
	}
	if r.Status != FolderMarked || sum != r.ReasonSum {
		r.Status, r.ReasonSum, r.Since = FolderMarked, sum, f.stamp()
	}
	r.Reason, r.ReasonTruncated = reason, cut
}

var reasonSum = regexp.MustCompile(`^[0-9a-f]{32}$`)

const reasonBytes = 1024

// readReason is the marker's text, never read through a link; a marker that cannot be read gives none.
func readReason(dir string) (reason string, cut bool) {
	// Lstat first: opening a fifo would wait for its writer.
	if info, err := os.Lstat(MarkerPath(dir)); err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	file, _, err := platform.Open(MarkerPath(dir))
	if err != nil {
		return "", false
	}
	defer file.Close()
	head := make([]byte, reasonBytes+1)
	n, _ := io.ReadFull(file, head)
	if cut = n > reasonBytes; cut {
		// The word the cut would split goes too: half a token is a secret no scrub rule matches.
		n = max(bytes.LastIndexAny(head, " \t\r\n"), 0)
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(head[:n]), "")), cut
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
		if f.gone(r.Dir) {
			best = r
		}
	}
	return best
}

// gone asks the disk once per filter about a folder found absent; one that is there is asked again, or deleting it mid-run would send what it left behind.
func (f *RepoFilter) gone(dir string) bool {
	if !f.missing[dir] {
		_, err := os.Lstat(dir)
		f.missing[dir] = absent(err)
	}
	return f.missing[dir]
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
			if _, err := os.Lstat(dir); err != nil {
				if absent(err) && r.Status != FolderGone {
					// The reason goes with the folder: it lived only in the marker.
					*r = UntrackedFolder{Dir: dir, Status: FolderGone, Since: f.stamp(), FirstSeen: r.FirstSeen, Nonce: r.Nonce, ProjectDirs: r.ProjectDirs}
				}
			} else if err := markerAt(dir); err == nil {
				f.mark(r)
			} else if absent(err) {
				delete(f.folders, dir)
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
	Record          string `json:"record"`
	Version         int    `json:"version"`
	ID              string `json:"id"`
	Reason          string `json:"reason,omitempty"`
	ReasonTruncated bool   `json:"reason_truncated,omitempty"`
	Status          string `json:"status"`
	Since           string `json:"since"`
	FirstSeen       string `json:"first_seen"`
}

func (untrackedRecords) Discover(req Request) (Discovery, error) {
	d := Discovery{Health: AgentAbsent, Sniff: SniffOK, Reason: "no folder is marked as not tracked"}
	for _, r := range req.Ignore.Untracked() {
		d.Candidates = append(d.Candidates, untrackedCandidate(r))
		d.Health, d.Reason = Collected, ""
	}
	return d, nil
}

// The record names the folder by its nonce alone, never by path or remote; the reason is a developer's text, so the source is scrubbed.
func untrackedCandidate(r UntrackedFolder) Candidate {
	since := r.Since.UTC().Truncate(time.Second)
	rec := untrackedRecord{
		Record: "untracked_folder", Version: 1, ID: r.Nonce, Reason: r.Reason, ReasonTruncated: r.ReasonTruncated,
		// The stored status values never travel; these are the wire names.
		Status: map[string]string{FolderMarked: "marked", FolderGone: "folder_gone"}[r.Status],
		Since:  since.Format(time.RFC3339), FirstSeen: r.FirstSeen.UTC().Truncate(time.Second).Format(time.RFC3339),
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(rec)
	payload := Payload{Bytes: body.Bytes(), MTime: since}
	path := "untracked/" + r.Nonce + ".jsonl"
	// Unchanged is told by size and mtime, and since moves with every change the record can show.
	return Candidate{Path: path, RelPath: path, Size: int64(len(payload.Bytes)), MTime: since,
		Load: func(context.Context) (Payload, error) { return payload, nil }}
}
