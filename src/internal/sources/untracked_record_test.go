package sources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
)

var untrackedRelPath = regexp.MustCompile(`^untracked/[0-9a-f]{32}\.jsonl$`)

// records asks the metadata_only primitive the way a run does, through the registry.
func (w *claudeWorld) records(f *RepoFilter, username string) Discovery {
	w.t.Helper()
	prim, err := NewRegistry().For("metadata_only")
	if err != nil {
		w.t.Fatal(err)
	}
	d, err := prim.Discover(Request{Source: Resolved{Source: Source{ID: UntrackedSourceID}, Enabled: true}, Ignore: f, Username: username})
	if err != nil {
		w.t.Fatal(err)
	}
	return d
}

func recordBytes(t *testing.T, c Candidate) string {
	t.Helper()
	p, err := c.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return string(p.Bytes)
}

// seen is one run that meets the markers of dirs and writes what it saw.
func (w *claudeWorld) seen(dirs ...string) *RepoFilter {
	w.t.Helper()
	f := w.filter()
	for _, dir := range dirs {
		f.Marker(dir)
	}
	w.save(f)
	return f
}

// Nothing marked is expected silence, with a filter or without one, and creates no state file.
func TestNoMarkedFolderIsExpectedSilence(t *testing.T) {
	w := newClaudeWorld(t)
	repoDir(t, w.home, "git/open", false)
	for _, f := range []*RepoFilter{w.filter(), nil} {
		d := w.records(f, "u")
		if d.Health != AgentAbsent || d.Reason != noUntrackedReason || len(d.Candidates) != 0 {
			t.Errorf("got %s %q with %d candidates, want agent_absent and the reason", d.Health, d.Reason, len(d.Candidates))
		}
	}
	if _, err := os.Lstat(filepath.Join(w.state, untrackedFile)); !os.IsNotExist(err) {
		t.Errorf("asking created the state file: %v", err)
	}
}

// T1, T2, T6: one record per marker, in exactly the bytes of the wire example. A repository names
// its remotes without credentials, a plain folder has no repository block, and nothing found
// inside a folder (file names, sessions, project directories, worktrees) is in the record.
func TestUntrackedRecordIsExactlyTheWireLine(t *testing.T) {
	w := newClaudeWorld(t)
	const user = "jdoe"
	fin := gitRepo(t, w.home, user+"/git/fin")
	writeFile(t, filepath.Join(fin, ".git", "config"), "[remote \"origin\"]\n\turl = https://jane:ghp_secret@github.com/acme/fin.git\n"+
		"[remote \"backup\"]\n\turl = backup.example:/home/"+user+"/mirror/fin.git\n[http]\n\textraHeader = Authorization: Basic c2VjcmV0\n")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	writeFile(t, filepath.Join(fin, "ledger-2026.py"), "balance = 1\n")
	wt := writeWorktree(t, fin, filepath.Join(w.home, "wt", "fin-hotfix"), "fin-hotfix")
	notes := repoDir(t, w.home, user+"/clients", true)
	for _, sub := range []string{"acme-audit", "globex"} {
		if err := os.MkdirAll(filepath.Join(notes, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w.session("p-fin", sidA, fin)
	w.session("p-fin-wt", sidB, wt)
	w.session("p-acme", "aaaaaaaa-0000-4000-8000-000000000001", filepath.Join(notes, "acme-audit"))
	w.session("p-globex", "aaaaaaaa-0000-4000-8000-000000000002", filepath.Join(notes, "globex"))

	f := w.filter()
	w.discover(f, w.transcripts())
	w.save(f)
	d := w.records(f, user)
	if d.Health != Collected || d.Reason != "" || d.Sniff != SniffOK || len(d.Candidates) != 2 {
		t.Fatalf("got %s %q with %v, want one record per marker", d.Health, d.Reason, relPaths(d))
	}
	clients, repo := d.Candidates[0], d.Candidates[1]

	finRec := mustRecord(t, w, fin)
	wantRepo := `{"record":"untracked_folder","version":1,"folder":` + strconvQuote(strings.ReplaceAll(fin, user, "__USER__")) +
		`,"repository":{"remotes":[{"name":"backup","host":"backup.example","path":"/home/` + user + `/mirror/fin"},{"name":"origin","host":"github.com","path":"acme/fin"}]}` +
		`,"status":"marked","since":"2026-11-29T10:00:00Z","first_seen":"2026-11-29T10:00:00Z","nonce":"` + finRec.Nonce + `"}` + "\n"
	if got := recordBytes(t, repo); got != wantRepo {
		t.Errorf("repository record:\n got %s\nwant %s", got, wantRepo)
	}
	wantPlain := `{"record":"untracked_folder","version":1,"folder":` + strconvQuote(strings.ReplaceAll(notes, user, "__USER__")) +
		`,"status":"marked","since":"2026-11-29T10:00:00Z","first_seen":"2026-11-29T10:00:00Z","nonce":"` + mustRecord(t, w, notes).Nonce + `"}` + "\n"
	if got := recordBytes(t, clients); got != wantPlain {
		t.Errorf("plain folder record:\n got %s\nwant %s", got, wantPlain)
	}
	if len(finRec.Checkouts) != 1 || len(finRec.ProjectDirs) == 0 {
		t.Fatalf("the fixture should have a worktree and project dirs on record: %+v", finRec)
	}
	for _, c := range d.Candidates {
		body := recordBytes(t, c)
		for _, inside := range []string{"ghp_secret", "jane", "c2VjcmV0", "ledger", "acme-audit", "globex", "p-fin", "p-acme", sidA, "fin-hotfix", ".git"} {
			if strings.Contains(body, inside) || strings.Contains(c.RelPath, inside) {
				t.Errorf("%q reached the record %s: %s", inside, c.RelPath, body)
			}
		}
		if !untrackedRelPath.MatchString(c.RelPath) || c.Path != c.RelPath || c.Size != int64(len(body)) || c.Identity != "" || c.Series != "" {
			t.Errorf("candidate %+v, want a generated untracked/<32 hex>.jsonl of the record's size", c)
		}
		if p, _ := c.Load(context.Background()); !p.MTime.Equal(w.now) || !c.MTime.Truncate(time.Second).Equal(w.now) {
			t.Errorf("%s: payload mtime %s, stat mtime %s, want the record's since", c.RelPath, p.MTime, c.MTime)
		}
	}
	if repo.RelPath == clients.RelPath {
		t.Error("two folders share one object name")
	}
	// The record joins to a transcript's manifest by remote, so both must say the same.
	if m := f.Repository(w.transcripts(), candidateFor(w.root, "projects/p-fin/"+sidA+".jsonl")); m == nil || len(m.Remotes) != 2 || m.Remotes[0] != finRec.Remotes[0] || m.Remotes[1] != finRec.Remotes[1] {
		t.Errorf("manifest remotes %+v differ from the record's %+v", m, finRec.Remotes)
	}
}

// Skeptic 1: the object's plaintext hashes are taken over these bytes. One record is the same
// bytes on every run; the same folder and times on another install differ by the nonce alone.
func TestRecordBytesAreStableAcrossRunsAndDifferByNonce(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	start := w.now
	first := w.records(w.seen(fin), "u").Candidates[0]
	// A day later: nothing in the record may follow the clock of the run that sends it.
	w.now = start.Add(26 * time.Hour)
	again := w.records(w.seen(fin), "u").Candidates[0]
	w.now = start
	if recordBytes(t, first) != recordBytes(t, again) || first.RelPath != again.RelPath || first.Size != again.Size || !first.MTime.Equal(again.MTime) {
		t.Errorf("the same record changed between two runs:\n%s%s", recordBytes(t, first), recordBytes(t, again))
	}

	other := *w
	other.state = t.TempDir()
	twin := other.records(other.seen(fin), "u").Candidates[0]
	a, b := mustRecord(t, w, fin), mustRecord(t, &other, fin)
	if a.Dir != b.Dir || !a.Since.Equal(b.Since) || !a.FirstSeen.Equal(b.FirstSeen) || a.Nonce == b.Nonce {
		t.Fatalf("the two installs should differ in the nonce only: %+v, %+v", a, b)
	}
	if sha256.Sum256([]byte(recordBytes(t, first))) == sha256.Sum256([]byte(recordBytes(t, twin))) {
		t.Error("two records of the same folder and times hash alike, so the hash can be guessed from the path")
	}
	if strings.ReplaceAll(recordBytes(t, first), a.Nonce, b.Nonce) != recordBytes(t, twin) {
		t.Errorf("the records differ in more than the nonce:\n%s%s", recordBytes(t, first), recordBytes(t, twin))
	}
}

// T3: the record follows the folder under one name. Marker removed says unmarked, the folder
// deleted says folder_gone and stays a candidate, and an unmarked record leaves after 30 days.
func TestRecordFollowsTheFolderUnderOneName(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	notes := repoDir(t, w.home, "notes", true)
	start := w.now
	marked := w.records(w.seen(fin, notes), "u")
	if len(marked.Candidates) != 2 {
		t.Fatalf("got %v, want two records", relPaths(marked))
	}

	w.now = start.Add(time.Hour)
	w.remove(filepath.Join(fin, notrajectories))
	w.remove(notes)
	d := w.records(w.seen(), "u")
	if len(d.Candidates) != 2 || d.Candidates[0].RelPath != marked.Candidates[0].RelPath || d.Candidates[1].RelPath != marked.Candidates[1].RelPath {
		t.Fatalf("got %v, want the same two names %v", relPaths(d), relPaths(marked))
	}
	for i, want := range []string{`"status":"unmarked","since":"2026-11-29T11:00:00Z","first_seen":"2026-11-29T10:00:00Z"`,
		`"status":"folder_gone","since":"2026-11-29T11:00:00Z","first_seen":"2026-11-29T10:00:00Z"`} {
		if got := recordBytes(t, d.Candidates[i]); !strings.Contains(got, want) {
			t.Errorf("record %d: %s, want %s", i, got, want)
		}
		if d.Candidates[i].MTime.Equal(marked.Candidates[i].MTime) {
			t.Errorf("record %d changed and kept its stat, so the run would not send it", i)
		}
	}

	w.now = start.Add(time.Hour + unmarkedRetention)
	d = w.records(w.seen(), "u")
	if len(d.Candidates) != 1 || !strings.Contains(recordBytes(t, d.Candidates[0]), `"folder_gone"`) {
		t.Errorf("after 30 days: %v, want the deleted folder's record alone", relPaths(d))
	}
}

// The run tells an unchanged file by size and mtime. A remote swapped for one of the same length
// changes neither the size nor since, so the stat has to move with the bytes.
func TestRemoteOfTheSameLengthStillChangesTheStat(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	config := filepath.Join(fin, ".git", "config")
	writeFile(t, config, "[remote \"origin\"]\n\turl = git@github.com:acme/fin.git\n")
	before := w.records(w.seen(fin), "u").Candidates[0]

	writeFile(t, config, "[remote \"origin\"]\n\turl = git@gitlab.com:acme/fib.git\n")
	w.now = w.now.Add(time.Hour)
	after := w.records(w.seen(fin), "u").Candidates[0]
	if !strings.Contains(recordBytes(t, after), `"host":"gitlab.com","path":"acme/fib"`) || !strings.Contains(recordBytes(t, after), `"since":"2026-11-29T10:00:00Z"`) {
		t.Fatalf("the record did not take the new remote and keep its since: %s", recordBytes(t, after))
	}
	if after.Size != before.Size || after.RelPath != before.RelPath {
		t.Fatalf("the fixture needs a change that keeps the size: %d and %d", before.Size, after.Size)
	}
	if after.MTime.Equal(before.MTime) {
		t.Error("size and mtime are unchanged, so the run would never send the new remote")
	}
}

// The username placeholder is for filesystem paths. A remote is sent as the manifest sends it,
// user name included, or the record would not join to the sessions of the same repository.
func TestPlaceholderIsAppliedToTheFolderOnly(t *testing.T) {
	r := UntrackedFolder{Dir: "/Users/jdoe/git/dotfiles", Status: FolderGone, Nonce: strings.Repeat("ab", 16),
		Since: time.Date(2026, 11, 29, 10, 0, 0, 5, time.FixedZone("CET", 3600)), FirstSeen: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC),
		Remotes: []formats.Remote{{Name: "origin", Host: "github.com", Path: "jdoe/dotfiles"}}, Checkouts: []string{"/Users/jdoe/wt"}, ProjectDirs: []string{"-Users-jdoe-git-dotfiles"}}
	c, err := untrackedCandidate(r, "jdoe")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"record":"untracked_folder","version":1,"folder":"/Users/__USER__/git/dotfiles","repository":{"remotes":[{"name":"origin","host":"github.com","path":"jdoe/dotfiles"}]},"status":"folder_gone","since":"2026-11-29T09:00:00Z","first_seen":"2026-11-28T09:00:00Z","nonce":"abababababababababababababababab"}` + "\n"
	if got := recordBytes(t, c); got != want {
		t.Errorf("got %swant %s", got, want)
	}
	if strings.Contains(c.RelPath, "jdoe") || strings.Contains(c.RelPath, "dotfiles") {
		t.Errorf("the object name %s spells the folder", c.RelPath)
	}
}

// A state file that cannot be used is the primitive's error too, naming the file.
func TestRecordsOfAnUnusableStateFileAreAnError(t *testing.T) {
	w := newClaudeWorld(t)
	path := filepath.Join(w.state, untrackedFile)
	writeFile(t, path, `{"untracked_schema": 2, "folders": []}`)
	_, err := untrackedRecords{}.Discover(Request{Ignore: w.filter()})
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("err = %v, want the load error naming %s", err, path)
	}
	if err == nil || !strings.Contains(err.Error(), "removing it forgets the folders deleted while marked, and what their sessions left behind is then collected") {
		t.Errorf("err = %v, want it to say what removing the file costs", err)
	}
}

// A9: re-enrollment forgets the folders that are tracked again, those whose marker went since
// the last run included, and keeps the marked and the deleted ones byte for byte.
func TestForgetUnmarkedKeepsMarkedAndDeletedFolders(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	gone := repoDir(t, w.home, "git/gone", true)
	lifted := repoDir(t, w.home, "git/lifted", true)
	lifting := repoDir(t, w.home, "git/lifting", true)
	w.seen(fin, gone, lifted, lifting)
	w.remove(gone)
	w.remove(filepath.Join(lifted, notrajectories))
	w.now = w.now.Add(time.Hour)
	w.seen()
	keptFin, keptGone := mustRecord(t, w, fin), mustRecord(t, w, gone)
	if r := mustRecord(t, w, lifted); r.Status != FolderUnmarked || keptGone.Status != FolderGone {
		t.Fatalf("fixture: lifted %s, gone %s", r.Status, keptGone.Status)
	}
	w.remove(filepath.Join(lifting, notrajectories))

	if err := ForgetUnmarked(w.state); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lifted, lifting} {
		if _, ok := w.record(dir); ok {
			t.Errorf("%s is tracked again and is still on record", dir)
		}
	}
	if a, b := mustRecord(t, w, fin), mustRecord(t, w, gone); a.Nonce != keptFin.Nonce || a.Status != FolderMarked || b.Nonce != keptGone.Nonce || !b.Since.Equal(keptGone.Since) {
		t.Errorf("the marked and deleted folders changed: %+v, %+v", a, b)
	}
	before := w.stateBytes()
	if err := ForgetUnmarked(w.state); err != nil || w.stateBytes() != before {
		t.Errorf("a second call changed the file: %v", err)
	}
}

// Nothing remembered creates no file, and a file that cannot be used is an error and is left alone.
func TestForgetUnmarkedLeavesAMissingOrUnusableFileAlone(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, untrackedFile)
	if err := ForgetUnmarked(state); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("a missing file was created: %v", err)
	}
	const garbage = `{"untracked_schema": 1, "folders": [`
	writeFile(t, path, garbage)
	if err := ForgetUnmarked(state); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("err = %v, want the load error naming %s", err, path)
	}
	if raw, _ := os.ReadFile(path); string(raw) != garbage {
		t.Errorf("the unusable file was rewritten: %s", raw)
	}
}

// Markers are met while the agent sources are discovered, so the record source has to run after
// all of them for a marker first seen in a run to be reported by that run. Sources run in id order.
func TestRecordSourceRunsAfterEveryAgentSource(t *testing.T) {
	catalog, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	all := catalog.Sources()
	last := all[len(all)-1]
	if last.ID != UntrackedSourceID || last.Gather != "metadata_only" || last.Scrub == nil || *last.Scrub || len(last.Roots) != 0 || last.Emit == "" {
		t.Errorf("the last source by id is %+v, want the unscrubbed, rootless %s", last, UntrackedSourceID)
	}
	if _, err := NewRegistry().For(last.Gather); err != nil {
		t.Errorf("the catalog names a primitive the registry lacks: %v", err)
	}
}

// A linked worktree that was removed is still governed by its repository's marker on disk. That
// is not a remembered deletion: the record reported for it is the repository's, which is there.
func TestRemovedWorktreeOfAMarkedRepositoryIsNotARememberedDeletion(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	wt := writeWorktree(t, fin, filepath.Join(w.home, "wt"), "fin-hotfix")
	w.seen(wt)
	if r := mustRecord(t, w, fin); len(r.Checkouts) != 1 || r.Checkouts[0] != wt {
		t.Fatalf("fixture: the worktree should be on record: %+v", r)
	}
	w.remove(wt)

	f := w.filter()
	if _, marked := f.Marker(wt); !marked {
		t.Fatal("the removed worktree of a marked repository is tracked")
	}
	if r, ok := f.Remembered(wt); ok {
		t.Errorf("Remembered = %+v: the repository's folder exists, nothing was deleted while marked", r)
	}
	if r, ok := f.Reported(wt); !ok || r.Dir != fin {
		t.Errorf("Reported = %+v, %v, want the repository's record", r, ok)
	}
	if _, ok := f.Reported(filepath.Join(w.home, "git")); ok {
		t.Error("a tracked folder has no record")
	}

	w.remove(fin)
	f = w.filter()
	if r, ok := f.Remembered(wt); !ok || r.Dir != fin {
		t.Errorf("with the repository deleted too: Remembered = %+v, %v, want its record", r, ok)
	}
}

// The object name hashes the path as the record states it, so it confirms no guess at the username.
func TestObjectNameHashesThePlaceholderedFolder(t *testing.T) {
	r := UntrackedFolder{Dir: "/Users/jdoe/git/fin", Status: FolderMarked, Nonce: strings.Repeat("ab", 16), Since: time.Unix(0, 0), FirstSeen: time.Unix(0, 0)}
	c, err := untrackedCandidate(r, "jdoe")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("/Users/__USER__/git/fin"))
	if want := "untracked/" + hex.EncodeToString(sum[:16]) + ".jsonl"; c.RelPath != want || c.Path != want {
		t.Errorf("object name %s, want %s", c.RelPath, want)
	}
}
