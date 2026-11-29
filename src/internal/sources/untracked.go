package sources

// Folders seen carrying a .notrajectories marker are remembered in <state_dir>/untracked.json, so
// a marked folder that is later deleted stays not tracked while it is absent. Only a real run
// writes the file, and a file that cannot be loaded is reported, never replaced.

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
	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
)

const (
	untrackedFile     = "untracked.json"
	untrackedSchema   = 1
	untrackedMaxBytes = 16 << 20
	unmarkedRetention = 30 * 24 * time.Hour
)

// A remembered folder's status at last sight; gone means absent after being marked.
const (
	FolderMarked   = "marked"
	FolderGone     = "gone"
	FolderUnmarked = "unmarked"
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
	// Checkouts are linked worktrees outside Dir that this marker governed.
	Checkouts []string `json:"checkouts,omitempty"`
	// ProjectDirs are the Claude Code project directory names seen attributing here, kept literally.
	ProjectDirs []string `json:"project_dirs,omitempty"`
}

type untrackedDoc struct {
	Schema  int               `json:"untracked_schema"`
	Folders []UntrackedFolder `json:"folders"`
}

// An empty path keeps nothing on disk.
type untracked struct {
	path    string
	err     error
	folders map[string]*UntrackedFolder
	// saved is the canonical encoding last loaded or written, so Save writes only a change.
	saved      []byte
	reconciled bool
	refreshed  map[string]bool
	now        func() time.Time
}

func loadUntracked(stateDir string) *untracked {
	u := &untracked{folders: map[string]*UntrackedFolder{}, refreshed: map[string]bool{}, now: time.Now}
	if stateDir == "" {
		return u
	}
	u.path = filepath.Join(stateDir, untrackedFile)
	raw, _, err := platform.ReadWhole(u.path, untrackedMaxBytes)
	if errors.Is(err, fs.ErrNotExist) {
		// An install that never marks anything never gets the file.
		u.saved, _ = u.encode()
		return u
	}
	if err == nil {
		u.folders, err = parseUntracked(raw)
	}
	if err == nil {
		u.saved, err = u.encode()
	}
	if err != nil {
		u.folders = map[string]*UntrackedFolder{}
		u.err = fmt.Errorf("%s cannot be used (%w); collection is stopped until the file is repaired, or removed (removing it forgets the folders deleted while marked, and what their sessions left behind is then collected)", u.path, err)
	}
	return u
}

// parseUntracked names a bad record by position and field, never by value: the error can travel.
func parseUntracked(raw []byte) (map[string]*UntrackedFolder, error) {
	var doc untrackedDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.Schema != untrackedSchema {
		return nil, fmt.Errorf("untracked_schema is %d, this build reads %d", doc.Schema, untrackedSchema)
	}
	folders := make(map[string]*UntrackedFolder, len(doc.Folders))
	for i := range doc.Folders {
		r := &doc.Folders[i]
		if err := r.validate(); err != nil {
			return nil, fmt.Errorf("folders[%d]: %w", i, err)
		}
		if folders[r.Dir] != nil {
			return nil, fmt.Errorf("folders[%d]: dir repeats an earlier record", i)
		}
		folders[r.Dir] = r
	}
	return folders, nil
}

func (r *UntrackedFolder) validate() error {
	nonce, err := hex.DecodeString(r.Nonce)
	switch {
	case !cleanAbs(r.Dir):
		return errors.New("dir is not an absolute, cleaned path")
	case r.Status != FolderMarked && r.Status != FolderGone && r.Status != FolderUnmarked:
		return errors.New("status is not one of marked, gone, unmarked")
	case r.Since.IsZero() || r.FirstSeen.IsZero():
		return errors.New("since or first_seen is missing")
	case err != nil || len(nonce) != 16:
		return errors.New("nonce is not 32 hexadecimal characters")
	case slices.ContainsFunc(r.Checkouts, func(c string) bool { return !cleanAbs(c) || within(c, r.Dir) }):
		return errors.New("checkouts holds a path that is not absolute and cleaned, or lies inside dir")
	case slices.ContainsFunc(r.ProjectDirs, func(p string) bool { return p == "" || strings.ContainsAny(p, `/\`) }):
		return errors.New("project_dirs holds a name that is empty or a path")
	}
	return nil
}

func cleanAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p }

func within(dir, base string) bool {
	if dir == base {
		return true
	}
	if !strings.HasSuffix(base, string(filepath.Separator)) {
		base += string(filepath.Separator)
	}
	return strings.HasPrefix(dir, base)
}

// absent is the only Lstat failure that says a path is not there; anything else says nothing.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func (u *untracked) sorted() []UntrackedFolder {
	out := make([]UntrackedFolder, 0, len(u.folders))
	for _, r := range u.folders {
		out = append(out, copyOf(r))
	}
	slices.SortFunc(out, func(a, b UntrackedFolder) int { return cmp.Compare(a.Dir, b.Dir) })
	return out
}

func (u *untracked) doc() untrackedDoc {
	return untrackedDoc{Schema: untrackedSchema, Folders: u.sorted()}
}

func (u *untracked) encode() ([]byte, error) { return json.Marshal(u.doc()) }

func (u *untracked) stamp() time.Time { return u.now().UTC().Truncate(time.Second) }

// The folder on disk decides, once per filter: only what is plainly not there changes a status.
func (u *untracked) reconcile() {
	if u.reconciled {
		return
	}
	u.reconciled = true
	now := u.stamp()
	for dir, r := range u.folders {
		status := r.Status
		if _, err := os.Lstat(dir); err != nil {
			if absent(err) && status == FolderMarked {
				status = FolderGone
			}
		} else if _, err := os.Lstat(MarkerPath(dir)); err == nil {
			status = FolderMarked
		} else if absent(err) {
			status = FolderUnmarked
		}
		if status != r.Status {
			r.Status, r.Since = status, now
		}
		if r.Status == FolderUnmarked && now.Sub(r.Since) >= unmarkedRetention {
			delete(u.folders, dir)
		}
	}
}

// checkout is the linked worktree the marker in dir was reached through, if any.
func (f *RepoFilter) observe(dir, checkout string) *UntrackedFolder {
	u := f.mem
	r := u.folders[dir]
	switch {
	case r == nil:
		var nonce [16]byte
		_, _ = rand.Read(nonce[:])
		now := u.stamp()
		r = &UntrackedFolder{Dir: dir, Status: FolderMarked, Since: now, FirstSeen: now, Nonce: hex.EncodeToString(nonce[:])}
		u.folders[dir] = r
	case r.Status != FolderMarked:
		r.Status, r.Since = FolderMarked, u.stamp()
	}
	if !u.refreshed[dir] {
		// Read while the repository is there: a deleted folder has no config left to ask.
		u.refreshed[dir] = true
		r.Remotes = nil
		if repo := f.repositoryAt(f.scopeOf(dir)); repo != nil {
			r.Remotes = slices.Clone(repo.Remotes)
		}
	}
	if checkout != "" && !within(checkout, dir) {
		r.Checkouts = insertSorted(r.Checkouts, checkout)
	}
	return r
}

func insertSorted(list []string, s string) []string {
	i, found := slices.BinarySearch(list, s)
	if found {
		return list
	}
	return slices.Insert(list, i, s)
}

// The deepest record governing dir wins.
func (f *RepoFilter) remembered(dir string) *UntrackedFolder {
	var best *UntrackedFolder
	for _, r := range f.mem.folders {
		if r.Status == FolderUnmarked || best != nil && len(r.Dir) <= len(best.Dir) {
			continue
		}
		if f.governs(r, dir) {
			best = r
		}
	}
	return best
}

func (f *RepoFilter) governs(r *UntrackedFolder, dir string) bool {
	below := within(dir, r.Dir)
	checkout := slices.IndexFunc(r.Checkouts, func(c string) bool { return within(dir, c) })
	if !below && checkout < 0 {
		return false
	}
	if _, err := os.Lstat(r.Dir); absent(err) {
		if below {
			return true
		}
		// A folder at a worktree's old path answers for itself unless it still points at the repository.
		c := r.Checkouts[checkout]
		if _, err := os.Lstat(c); absent(err) {
			return true
		}
		_, common, ok := findGitDir(c, f.home)
		return ok && within(common, r.Dir)
	}
	// Below a folder that is there, the walk up from dir has already asked its marker.
	if below {
		return false
	}
	// A removed worktree of a repository that is still there: the repository's marker answers.
	if _, err := os.Lstat(r.Checkouts[checkout]); !absent(err) {
		return false
	}
	_, _, how := f.markerOn(r.Dir)
	return how != byNothing
}

// Err is why untracked.json could not be loaded: a real run stops on it, a reading command reports it.
func (f *RepoFilter) Err() error {
	if f == nil {
		return nil
	}
	return f.mem.err
}

// Untracked is reconciled with the disk and sorted by Dir.
func (f *RepoFilter) Untracked() ([]UntrackedFolder, error) {
	if f == nil {
		return nil, nil
	}
	if f.mem.err != nil {
		return nil, f.mem.err
	}
	f.mem.reconcile()
	return f.mem.sorted(), nil
}

// Remembered is the record keeping dir not tracked with no marker on disk: marked at last sight, gone now.
func (f *RepoFilter) Remembered(dir string) (UntrackedFolder, bool) {
	if _, r, how := f.govern(dir); how == byMemory {
		// A removed worktree of a repository that is still there is answered by a marker on disk.
		if _, err := os.Lstat(r.Dir); absent(err) {
			return copyOf(r), true
		}
	}
	return UntrackedFolder{}, false
}

// Reported is the record uploaded for the folder whose marker governs dir, false when dir is tracked.
func (f *RepoFilter) Reported(dir string) (UntrackedFolder, bool) {
	if _, r, how := f.govern(dir); how != byNothing && r != nil {
		return copyOf(r), true
	}
	return UntrackedFolder{}, false
}

func copyOf(r *UntrackedFolder) UntrackedFolder {
	c := *r
	c.Remotes, c.Checkouts, c.ProjectDirs = slices.Clone(r.Remotes), slices.Clone(r.Checkouts), slices.Clone(r.ProjectDirs)
	return c
}

// Save is the engine's alone, under the state lock; a document that failed to load is never written over.
func (f *RepoFilter) Save() error {
	if f == nil || f.mem.path == "" {
		return nil
	}
	u := f.mem
	if u.err != nil {
		return u.err
	}
	u.reconcile()
	body, err := u.encode()
	if err != nil {
		return fmt.Errorf("%s: %w", u.path, err)
	}
	if bytes.Equal(body, u.saved) {
		return nil
	}
	if _, err := parseUntracked(body); err != nil {
		return fmt.Errorf("%s: not written, the next run could not load it: %w", u.path, err)
	}
	if err := platform.WriteJSON(u.path, u.doc(), 0o600); err != nil {
		return err
	}
	u.saved = body
	return nil
}

// ForgetUnmarked keeps the names of folders tracked again from travelling to another organisation.
func ForgetUnmarked(stateDir string) error {
	u := loadUntracked(stateDir)
	if u.err != nil {
		return u.err
	}
	u.reconcile()
	before := len(u.folders)
	for dir, r := range u.folders {
		if r.Status == FolderUnmarked {
			delete(u.folders, dir)
		}
	}
	if len(u.folders) == before {
		return nil
	}
	return platform.WriteJSON(u.path, u.doc(), 0o600)
}

const UntrackedSourceID = "shipper-untracked"

const noUntrackedReason = "no folder is marked as not tracked"

// The metadata_only primitive: candidates come from the state file, so a deleted folder is still reported.
type untrackedRecords struct{}

type untrackedRecord struct {
	Record     string            `json:"record"`
	Version    int               `json:"version"`
	Folder     string            `json:"folder"`
	Repository *untrackedRemotes `json:"repository,omitempty"`
	Status     string            `json:"status"`
	Since      string            `json:"since"`
	FirstSeen  string            `json:"first_seen"`
	Nonce      string            `json:"nonce"`
}

type untrackedRemotes struct {
	Remotes []formats.Remote `json:"remotes"`
}

// The state file's own status values never travel; these are the wire names.
var untrackedWireStatus = map[string]string{FolderMarked: "marked", FolderGone: "folder_gone", FolderUnmarked: "unmarked"}

func (untrackedRecords) Discover(req Request) (Discovery, error) {
	folders, err := req.Ignore.Untracked()
	if err != nil {
		return Discovery{}, err
	}
	d := Discovery{Health: AgentAbsent, Sniff: SniffOK, Reason: noUntrackedReason}
	for _, r := range folders {
		c, err := untrackedCandidate(r, req.Username)
		if err != nil {
			return Discovery{}, err
		}
		d.Candidates = append(d.Candidates, c)
	}
	if len(d.Candidates) > 0 {
		d.Health, d.Reason = Collected, ""
	}
	return d, nil
}

// Scrub is off for this source, so the placeholder is applied here, to the path only: remotes join the manifest's.
func untrackedCandidate(r UntrackedFolder, username string) (Candidate, error) {
	since := r.Since.UTC().Truncate(time.Second)
	rec := untrackedRecord{
		Record: "untracked_folder", Version: 1,
		Folder: formats.ApplyUserPlaceholder(r.Dir, username),
		Status: untrackedWireStatus[r.Status],
		Since:  since.Format(time.RFC3339), FirstSeen: r.FirstSeen.UTC().Truncate(time.Second).Format(time.RFC3339),
		Nonce: r.Nonce,
	}
	if len(r.Remotes) > 0 {
		rec.Repository = &untrackedRemotes{Remotes: r.Remotes}
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rec); err != nil {
		return Candidate{}, fmt.Errorf("%s: %w", UntrackedSourceID, err)
	}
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
	}, nil
}
