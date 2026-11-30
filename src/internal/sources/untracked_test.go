package sources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
)

const (
	sidA = "11111111-2222-4333-8444-555555555555"
	sidB = "66666666-7777-4888-8999-aaaaaaaaaaaa"
	sidC = "cccccccc-dddd-4eee-8fff-000000000000"
)

// claudeWorld is a home with a Claude Code store in it, and the records the engine keeps between runs.
type claudeWorld struct {
	t          *testing.T
	home, root string
	now        time.Time
	stored     []UntrackedFolder
}

func newClaudeWorld(t *testing.T) *claudeWorld {
	t.Helper()
	w := &claudeWorld{t: t, home: t.TempDir(), now: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	w.root = filepath.Join(w.home, ".claude")
	if err := os.MkdirAll(filepath.Join(w.root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	return w
}

// filter is what one run builds: nothing cached, the stored records handed in once.
func (w *claudeWorld) filter() *RepoFilter {
	f := newRepoFilter(testProbe(), true, w.home)
	for _, r := range w.stored {
		f.folders[r.Dir] = &r
	}
	f.now = func() time.Time { return w.now }
	return f
}

func (w *claudeWorld) transcripts() Resolved {
	return Resolved{Source: Source{ID: claudeTranscripts, Include: []string{"projects/**/*.jsonl", "projects/**/*.meta.json", "projects/**/tool-results/**"}}, Root: w.root, Enabled: true}
}

func (w *claudeWorld) context() Resolved {
	return Resolved{Source: Source{ID: claudeContext, Include: []string{"projects/**/memory/**", "todos/**", "file-history/**"}}, Root: w.root, Enabled: true}
}

func (w *claudeWorld) session(enc, sid, cwd string) {
	w.t.Helper()
	writeSession(w.t, filepath.Join(w.root, "projects", enc, sid+".jsonl"), cwd)
}

func transcriptOf(enc, sid string) string { return "projects/" + enc + "/" + sid + ".jsonl" }
func memoryOf(enc string) string          { return "projects/" + enc + "/memory/MEMORY.md" }
func historyOf(sid string) string         { return "file-history/" + sid + "/0f2c6e18461d6b17@v1" }
func todoOf(sid string) string            { return "todos/" + sid + "-agent-" + sid + ".json" }

// leftovers writes the three context files Claude Code keeps for a project and a session.
func (w *claudeWorld) leftovers(enc, sid string) {
	w.t.Helper()
	for _, rel := range []string{memoryOf(enc), historyOf(sid), todoOf(sid)} {
		writeFile(w.t, filepath.Join(w.root, rel), "notes\n")
	}
}

func (w *claudeWorld) discover(f *RepoFilter, src Resolved) Discovery {
	w.t.Helper()
	d, err := discoverByGlob(Request{Source: src, Deny: New(w.t.TempDir()), Ignore: f})
	if err != nil {
		w.t.Fatal(err)
	}
	return d
}

// offers checks what one discovery offered, whether it dropped anything, and how much it held back.
func (w *claudeWorld) offers(what string, d Discovery, n int, ignored bool, held int) {
	w.t.Helper()
	if len(d.Candidates) != n || d.Ignored != ignored || d.Held != held {
		w.t.Errorf("%s: offered %v ignored=%v held=%d, want %d offered, ignored=%v, held=%d", what, relPaths(d), d.Ignored, d.Held, n, ignored, held)
	}
}

// save is what a real run does after discovery; the store refuses records that would not load.
func (w *claudeWorld) save(f *RepoFilter) {
	w.t.Helper()
	recs := f.Untracked()
	if err := ValidateUntracked(recs); err != nil {
		w.t.Fatal(err)
	}
	w.stored = recs
}

// run is one whole run: both sources discovered, the markers of dirs met, the records stored.
func (w *claudeWorld) run(dirs ...string) *RepoFilter {
	w.t.Helper()
	f := w.filter()
	w.discover(f, w.context())
	w.discover(f, w.transcripts())
	for _, dir := range dirs {
		f.Marker(dir)
	}
	w.save(f)
	return f
}

// record is dir's stored record, the zero value when there is none.
func (w *claudeWorld) record(dir string) UntrackedFolder {
	i := slices.IndexFunc(w.stored, func(r UntrackedFolder) bool { return r.Dir == dir })
	if i < 0 {
		return UntrackedFolder{}
	}
	return w.stored[i]
}

// stateBytes is the stored records in the JSON the fingerprint store writes them as.
func (w *claudeWorld) stateBytes() string {
	raw, _ := json.MarshalIndent(w.stored, "", "  ")
	return string(raw)
}

// governed checks whether each dir is kept not tracked by a marker or a record.
func (w *claudeWorld) governed(what string, f *RepoFilter, want bool, dirs ...string) {
	w.t.Helper()
	for _, dir := range dirs {
		if p, ok := f.Marker(dir); ok != want {
			w.t.Errorf("%s: Marker(%s) = %q, %v, want %v", what, dir, p, ok, want)
		}
	}
}

// records asks the metadata_only primitive the way a run does.
func (w *claudeWorld) records(f *RepoFilter, username string) []Candidate {
	w.t.Helper()
	d, err := untrackedRecords{}.Discover(Request{Ignore: f, Username: username})
	if err != nil || (len(d.Candidates) > 0) != (d.Health == Collected && d.Reason == "" && d.Sniff == SniffOK) {
		w.t.Fatalf("records: %s %q with %d candidates, %v", d.Health, d.Reason, len(d.Candidates), err)
	}
	return d.Candidates
}

func recordBytes(c Candidate) string {
	p, _ := c.Load(context.Background())
	return string(p.Bytes)
}

// projectDirs is what a record of dir holds: the folder's own encoded name and the names noted for it.
func projectDirs(dir string, noted ...string) []string {
	out := append([]string{encodeProjectDir(dir)}, noted...)
	slices.Sort(out)
	return out
}

func relPaths(d Discovery) []string {
	var out []string
	for _, c := range d.Candidates {
		out = append(out, c.RelPath)
	}
	return out
}

func (w *claudeWorld) remove(paths ...string) {
	w.t.Helper()
	for _, path := range paths {
		if err := os.RemoveAll(path); err != nil {
			w.t.Fatal(err)
		}
	}
}

// S1: a marked folder with a session from yesterday. The context source is asked first, on a
// fresh filter, and the mark is on record before the transcripts source is asked.
func TestMarkedFolderDropsItsContextBeforeAnyTranscriptIsAsked(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, ".git", "config"), "[remote \"origin\"]\n\turl = https://jane:ghp_secret@github.com/acme/fin.git\n")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	w.session("p-fin", sidA, fin)
	w.leftovers("p-fin", sidA)
	w.session("p-keeper", sidB, gitRepo(t, w.home, "git/keeper"))
	w.leftovers("p-keeper", sidB)

	f := w.filter()
	d := w.discover(f, w.context())
	w.offers("context", d, 3, true, 0)
	if got := strings.Join(relPaths(d), " "); strings.Contains(got, "p-fin") || strings.Contains(got, sidA) {
		t.Errorf("the marked folder's context was offered: %s", got)
	}
	w.save(f)
	r := w.record(fin)
	if r.Status != FolderMarked || !r.Since.Equal(w.now) || !r.FirstSeen.Equal(w.now) || len(r.Nonce) != 32 ||
		!reflect.DeepEqual(r.Remotes, []formats.Remote{{Name: "origin", Host: "github.com", Path: "acme/fin"}}) ||
		!reflect.DeepEqual(r.ProjectDirs, projectDirs(fin, "p-fin")) || strings.Contains(w.stateBytes(), "ghp_secret") {
		t.Errorf("record after the first source, want marked now with the origin and no credentials: %s", w.stateBytes())
	}
	if got := relPaths(w.discover(f, w.transcripts())); !slices.Equal(got, []string{transcriptOf("p-keeper", sidB)}) {
		t.Errorf("transcripts: got %v, want only the tracked folder's", got)
	}
}

// S2, S3, A2: the marked folder is deleted while its leftovers remain. Every later run keeps
// dropping them, the record turns gone once and is not rewritten after that, and it ends on a
// separator boundary: a neighbour whose name only starts the same way stays tracked, deleted or not.
func TestDeletedMarkedFolderStaysNotTracked(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	tools := repoDir(t, w.home, "git/fin-tools", false)
	w.session("p-fin", sidA, filepath.Join(fin, "internal", "db"))
	w.leftovers("p-fin", sidA)
	w.session("p-fin-tools", sidB, filepath.Join(tools, "pkg"))
	seen := w.now
	w.run()

	w.remove(fin)
	w.now = seen.Add(time.Hour)
	var f *RepoFilter
	for run := 1; run <= 2; run++ {
		before := w.stateBytes()
		f = w.filter()
		w.offers("deleted, context", w.discover(f, w.context()), 0, true, 0)
		if got := relPaths(w.discover(f, w.transcripts())); !slices.Equal(got, []string{transcriptOf("p-fin-tools", sidB)}) {
			t.Errorf("run %d: transcripts %v, want the neighbour's session alone", run, got)
		}
		w.governed("the neighbour", f, false, tools, filepath.Join(tools, "pkg"), fin+"x")
		w.save(f)
		if run == 2 && before != w.stateBytes() {
			t.Error("a run that changed nothing changed the stored records")
		}
		w.remove(tools)
	}
	if r := w.record(fin); r.Status != FolderGone || !r.Since.Equal(seen.Add(time.Hour)) || !r.FirstSeen.Equal(seen) {
		t.Errorf("record = %+v, want gone since the run that missed the folder", r)
	}
	if r, deleted, _ := f.Record(filepath.Join(fin, "internal")); !deleted || r.Dir != fin {
		t.Errorf("Record(below the deleted folder) = %+v, %v", r, deleted)
	}
	if p, ok := f.Marker(fin); !ok || p != MarkerPath(fin) {
		t.Errorf("Marker(deleted folder) = %q, %v", p, ok)
	}

	// Once the transcript is reaped too, memory goes by the remembered name and the snapshots wait.
	w.remove(filepath.Join(w.root, transcriptOf("p-fin", sidA)))
	f = w.filter()
	d := w.discover(f, w.context())
	w.offers("after the reaper", d, 0, true, 2)
	if held, _, err := f.Unknown(w.context(), candidateFor(w.root, memoryOf("p-fin"))); held || err != nil || d.Reason != ignoredOrHeldReason {
		t.Errorf("memory is never held: held=%v err=%v, reason %q", held, err, d.Reason)
	}
}

// S4, S8, D3: the folder on disk decides and nothing sticks either way. Deleted while marked it
// stays dropped; back without a marker, or with the marker removed, it is tracked again and its
// record goes. A folder never marked stays tracked through its deletion. Looking stores nothing.
func TestTheFolderOnDiskDecides(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "clients", true)
	plain := repoDir(t, w.home, "git/plain", false)
	w.session("p-fin", sidA, fin)
	w.leftovers("p-fin", sidA)
	w.session("p-plain", sidB, plain)
	w.leftovers("p-plain", sidB)
	w.run()

	w.remove(fin, plain)
	w.now = w.now.Add(time.Hour)
	if recs := w.filter().Untracked(); len(recs) != 1 || recs[0].Status != FolderGone || !recs[0].Since.Equal(w.now) || w.record(fin).Status != FolderMarked {
		t.Errorf("Untracked() = %+v, want the deleted folder gone as of now and the stored record untouched", recs)
	}
	f := w.filter()
	w.offers("deleted, context", w.discover(f, w.context()), 3, true, 0)
	w.offers("deleted, transcripts", w.discover(f, w.transcripts()), 1, true, 0)
	w.save(f)

	api := gitRepo(t, w.home, "clients/api")
	w.session("p-api", sidC, api)
	f = w.filter()
	w.offers("recreated, transcripts", w.discover(f, w.transcripts()), 3, false, 0)
	w.offers("recreated, context", w.discover(f, w.context()), 6, false, 0)
	if _, _, ok := f.Record(api); ok {
		t.Error("a record must not govern a folder that exists again")
	}
	w.save(f)
	if len(w.stored) != 0 {
		t.Errorf("the record of a folder back without its marker was kept: %s", w.stateBytes())
	}

	writeFile(t, filepath.Join(fin, notrajectories), "")
	f = w.run()
	if r := w.record(fin); r.Status != FolderMarked || !r.FirstSeen.Equal(w.now) {
		t.Errorf("marked again: %+v, want a new record", r)
	}
	if err := f.Track(fin); err != nil {
		t.Fatal(err)
	}
	w.offers("unmarked on the same filter", w.discover(f, w.context()), 6, false, 0)
	if recs := w.filter().Untracked(); len(recs) != 0 || len(w.stored) != 1 {
		t.Errorf("Untracked() = %+v, want the unmarked folder dropped and the stored record untouched", recs)
	}
	w.run()
	if len(w.stored) != 0 {
		t.Errorf("the record of a folder that exists without its marker was kept: %s", w.stateBytes())
	}
}

// S5, Skeptic 4: a subfolder and a linked worktree follow the repository's marker while they
// exist, and a worktree carrying the marker file is a marked folder in its own right. Once
// deleted, only what lay inside a recorded folder is still answered for, by the nearest record.
func TestSubfoldersAndWorktreesFollowTheRepository(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	sub := repoDir(t, w.home, "git/fin/internal/db", false)
	inside, outside := filepath.Join(fin, ".claude", "worktrees"), filepath.Join(w.home, "wt")
	nested, stray := writeWorktree(t, fin, inside, "nested"), writeWorktree(t, fin, outside, "stray")
	own := []string{writeWorktree(t, fin, inside, "own-nested"), writeWorktree(t, fin, outside, "own-stray"), writeWorktree(t, gitRepo(t, w.home, "git/other"), outside, "lone")}
	for _, wt := range own {
		writeFile(t, filepath.Join(wt, notrajectories), "")
	}

	f := w.filter()
	for dir, at := range map[string]string{sub: fin, nested: fin, stray: fin, filepath.Join(own[0], "pkg"): own[0], filepath.Join(own[1], "pkg"): own[1], own[2]: own[2]} {
		if p, ok := f.Marker(dir); !ok || p != MarkerPath(at) {
			t.Errorf("Marker(%s) = %q, %v, want the marker of %s", dir, p, ok, at)
		}
	}
	if r, deleted, ok := f.Record(stray); !ok || deleted || r.Dir != fin {
		t.Errorf("Record(worktree) = %+v deleted=%v, want the repository's record with nothing deleted", r, deleted)
	}
	if _, _, ok := f.Record(filepath.Join(w.home, "git")); ok {
		t.Error("a tracked folder has no record")
	}
	w.save(f)
	var dirs []string
	for _, r := range w.stored {
		dirs = append(dirs, r.Dir)
	}
	if want := slices.Sorted(slices.Values(append([]string{fin}, own...))); !slices.Equal(dirs, want) {
		t.Fatalf("records for %v, want the repository and each worktree that carries a marker: %v", dirs, want)
	}

	// git worktree remove: the repository's marker answers for what lay inside it. The documented
	// limit: a removed worktree outside the repository is not remembered.
	w.remove(stray, nested, filepath.Join(fin, "internal"))
	f = w.filter()
	w.governed("worktrees removed", f, true, sub, nested)
	w.governed("worktrees removed", f, false, stray, filepath.Join(stray, "pkg"))
	w.save(f)
	w.remove(fin)
	f = w.filter()
	w.governed("repository deleted", f, true, fin, sub, nested)
	w.governed("repository deleted", f, false, stray)

	// Two markers, one folder inside the other, both deleted: the nearer one answers, as it did on disk.
	clients, acme := repoDir(t, w.home, "clients", true), repoDir(t, w.home, "clients/acme", true)
	w.run(acme, clients)
	w.remove(clients)
	f = w.filter()
	for dir, want := range map[string]string{filepath.Join(acme, "notes"): acme, acme: acme, filepath.Join(clients, "globex"): clients} {
		if r, deleted, _ := f.Record(dir); !deleted || r.Dir != want {
			t.Errorf("Record(%s) = %s, %v, want %s", dir, r.Dir, deleted, want)
		}
	}
}

// S6: leftovers older than the install, transcript and folder both gone, nothing on record.
// Memory ships as a cwd-less transcript does; the snapshots wait, and only Claude Code's.
func TestLeftoversOfAnUnknownFolder(t *testing.T) {
	w := newClaudeWorld(t)
	w.leftovers("-nowhere-old", sidA)
	f := w.filter()
	d := w.discover(f, w.context())
	w.offers("unknown folder", d, 1, false, 2)
	if got := relPaths(d); !slices.Equal(got, []string{memoryOf("-nowhere-old")}) {
		t.Errorf("offered %v, want the memory file", got)
	}
	w.remove(filepath.Join(w.root, "projects", "-nowhere-old"))
	if d = w.discover(f, w.context()); len(d.Candidates) != 0 || d.Health != RootPresentNoMatch || d.Reason != heldReason {
		t.Errorf("a source emptied by held files: health %s, reason %q", d.Health, d.Reason)
	}
	ctx, other, orphan := w.context(), w.context(), candidateFor(w.root, historyOf(sidA))
	other.ID = "copilot-cli-context"
	if held, _, _ := (*RepoFilter)(nil).Unknown(ctx, orphan); held {
		t.Error("with no filter nothing is held")
	}
	if held, _, _ := f.Unknown(other, orphan); held {
		t.Error("only Claude Code's context files name a session this way, no other source is held")
	}
	if held, _, _ := f.Unknown(ctx, candidateFor(w.root, "todos/not-a-session.json")); !held {
		t.Error("a todos file that names no session has no folder either")
	}
	w.save(f)
	if len(w.stored) != 0 {
		t.Errorf("nothing was marked, so nothing is stored: %s", w.stateBytes())
	}
}

// A6, Skeptic 10: the session index takes what the walk takes. A transcript or a project directory
// that is a symlink names no session, so its snapshot is held. A project directory that cannot be
// listed leaves every miss unproven, which is reported as unreadable, never as held.
func TestSessionIndexFollowsNoLinkAndAdmitsWhatItCouldNotList(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs symlinks and a directory mode that denies listing")
	}
	w := newClaudeWorld(t)
	keeper, marked, outside := repoDir(t, w.home, "git/keeper", false), repoDir(t, w.home, "git/marked", true), t.TempDir()
	w.session("p-keeper", sidB, keeper)
	w.session("p-locked", sidA, keeper)
	writeSession(t, filepath.Join(outside, sidC+".jsonl"), marked)
	const sidD = "dddddddd-eeee-4fff-8000-111111111111"
	for link, target := range map[string]string{"p-link": outside, filepath.Join("p-keeper", sidD+".jsonl"): filepath.Join(outside, sidC+".jsonl")} {
		if err := os.Symlink(target, filepath.Join(w.root, "projects", link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, sid := range []string{sidA, sidB, sidC, sidD} {
		writeFile(t, filepath.Join(w.root, historyOf(sid)), "snapshot\n")
	}
	f, ctx := w.filter(), w.context()
	for _, sid := range []string{sidC, sidD} {
		c := candidateFor(w.root, historyOf(sid))
		if held, _, err := f.Unknown(ctx, c); !held || err != nil || f.Match(ctx, c) || f.CWD(ctx, c) != "" {
			t.Errorf("a session named only through a symlink: held=%v err=%v cwd=%q, want held with no folder", held, err, f.CWD(ctx, c))
		}
	}

	locked := filepath.Join(w.root, "projects", "p-locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	f = w.filter()
	if held, failed, err := f.Unknown(ctx, candidateFor(w.root, historyOf(sidA))); held || err == nil || failed != locked {
		t.Fatalf("Unknown = held %v, failed %q, err %v; want the unlistable directory named", held, failed, err)
	}
	d := w.discover(f, ctx)
	// Unreadable: the directory the walk could not enter, and each of the three snapshots left unproven.
	if got := relPaths(d); !slices.Equal(got, []string{historyOf(sidB)}) || d.Held != 0 || d.Unreadable != 4 || d.UnreadableExample != locked {
		t.Errorf("got %v held=%d unreadable=%d example %q, want the one proven session and nothing held", got, d.Held, d.Unreadable, d.UnreadableExample)
	}
}

// Memory names only its project directory, so with no transcript left it is attributed by the
// names on record: the ones seen attributing to the folder (Skeptic 3) and the folder's own.
func TestMemoryFollowsTheProjectNamesOnRecord(t *testing.T) {
	w := newClaudeWorld(t)
	late := repoDir(t, w.home, "git/fin.app", true)
	writeFile(t, filepath.Join(w.root, memoryOf(encodeProjectDir(late))), "notes\n")
	clients := repoDir(t, w.home, "clients", true)
	notes := repoDir(t, w.home, "clients/acme-notes", false)
	w.session("p-acme-notes", sidA, notes)
	writeFile(t, filepath.Join(w.root, memoryOf("p-acme-notes")), "notes\n")
	odd := repoDir(t, w.home, "git/odd", true)
	if runtime.GOOS != "windows" {
		w.session(`we\ird`, sidB, odd)
	}

	// The documented limit: marked only after its transcripts were cleaned up, a folder is never
	// seen marked, so its memory is sent and nothing is on record for it.
	f := w.filter()
	d := w.discover(f, w.context())
	w.offers("first run, context", d, 1, true, 0)
	w.offers("first run, transcripts", w.discover(f, w.transcripts()), 0, true, 0)
	w.save(f)
	if got := relPaths(d); !slices.Equal(got, []string{memoryOf(encodeProjectDir(late))}) || w.record(late).Dir != "" {
		t.Errorf("offered %v with record %+v, want the memory of the folder no run saw marked", got, w.record(late))
	}
	if r := w.record(clients); !reflect.DeepEqual(r.ProjectDirs, projectDirs(clients, "p-acme-notes")) {
		t.Errorf("project_dirs = %v, want the governed subfolder's project noted on the marked parent", r.ProjectDirs)
	}
	// A name the store would refuse is not recorded, so it cannot stop every run at the store.
	if r := w.record(odd); runtime.GOOS != "windows" && !reflect.DeepEqual(r.ProjectDirs, projectDirs(odd)) {
		t.Errorf("project_dirs = %q, want the folder's own name alone", r.ProjectDirs)
	}

	w.run(late)
	if r := w.record(late); !reflect.DeepEqual(r.ProjectDirs, []string{encodeProjectDir(late)}) {
		t.Fatalf("project_dirs = %v, want the folder's own name once a run saw the marker", r.ProjectDirs)
	}
	w.remove(filepath.Join(w.root, transcriptOf("p-acme-notes", sidA)))
	for _, step := range []string{"", notes, clients, late} {
		w.remove(step)
		f := w.filter()
		w.offers("transcripts reaped, then deleted "+step, w.discover(f, w.context()), 0, true, 0)
		w.save(f)
	}
	if r := w.record(clients); r.Status != FolderGone {
		t.Errorf("record = %+v, want gone", r)
	}
}

// Two folders can meet in one project directory (their paths encode alike), and one session in
// two (resumed from another folder). Each session's files follow that session's own folder, and a
// session known to a marked folder is dropped, whichever name sorts first.
func TestSessionsAreToldApartWithinAndAcrossProjects(t *testing.T) {
	for _, markedFirst := range []bool{false, true} {
		w := newClaudeWorld(t)
		open, closed := gitRepo(t, w.home, "work/a-b"), gitRepo(t, w.home, "work/a/b")
		writeFile(t, filepath.Join(closed, notrajectories), "")
		enc := encodeProjectDir(open)
		if enc != encodeProjectDir(closed) {
			t.Fatal("the fixture needs two folders with one encoded name")
		}
		openSid, closedSid := sidA, sidB
		if markedFirst {
			openSid, closedSid = sidB, sidA
		}
		for sid, cwd := range map[string]string{openSid: open, closedSid: closed} {
			w.session(enc, sid, cwd)
			w.leftovers(enc, sid)
			writeFile(t, filepath.Join(w.root, "projects", enc, sid, "tool-results", "x.txt"), "out")
		}
		f := w.filter()
		if got, want := relPaths(w.discover(f, w.transcripts())), []string{transcriptOf(enc, openSid), "projects/" + enc + "/" + openSid + "/tool-results/x.txt"}; !slices.Equal(got, want) {
			t.Errorf("markedFirst=%v: transcripts %v, want %v", markedFirst, got, want)
		}
		got := relPaths(w.discover(f, w.context()))
		if !slices.Contains(got, historyOf(openSid)) || !slices.Contains(got, todoOf(openSid)) || slices.Contains(got, historyOf(closedSid)) || slices.Contains(got, todoOf(closedSid)) {
			t.Errorf("markedFirst=%v: context %v, want the tracked session's snapshots and not the marked one's", markedFirst, got)
		}

		w = newClaudeWorld(t)
		fin, tracked := repoDir(t, w.home, "git/fin", true), repoDir(t, w.home, "git/open", false)
		encs := map[bool][2]string{false: {"p-a-open", "p-z-fin"}, true: {"p-z-open", "p-a-fin"}}[markedFirst]
		w.session(encs[0], sidA, tracked)
		w.session(encs[1], sidA, fin)
		writeFile(t, filepath.Join(w.root, historyOf(sidA)), "snapshot\n")
		writeFile(t, filepath.Join(w.root, todoOf(sidA)), "[]\n")
		f = w.filter()
		w.offers("a session in two projects", w.discover(f, w.context()), 0, true, 0)
		w.save(f)
		if r := w.record(fin); !reflect.DeepEqual(r.ProjectDirs, projectDirs(fin, encs[1])) {
			t.Errorf("%v: record = %+v, want the marked folder's own project directory", encs, r)
		}
	}
}

// A7: only a transcript names the folder. A spill file or sidecar is walked before its session's
// transcript and is still dropped; a cwd inside tool output attributes nothing; a project whose
// transcripts name no folder is asked once per run; a cwd that is not absolute names no folder.
func TestOnlyATranscriptNamesTheFolder(t *testing.T) {
	w := newClaudeWorld(t)
	fin, keeper, src := repoDir(t, w.home, "git/fin", true), repoDir(t, w.home, "git/keeper", false), w.transcripts()
	w.session("p-fin", sidA, fin)
	for _, rel := range []string{"projects/p-fin/" + sidA + "/tool-results/toolu_01.txt", "projects/p-fin/" + sidA + "/subagents/agent-a1.meta.json"} {
		writeFile(t, filepath.Join(w.root, rel), `{"toolUseId":"toolu_01"}`)
		if !w.filter().Match(src, candidateFor(w.root, rel)) {
			t.Errorf("%s asked first on a fresh filter was not dropped", rel)
		}
	}

	w.session("p-quiet", sidB, "")
	forged := candidateFor(w.root, "projects/p-quiet/"+sidB+"/tool-results/toolu_02.txt")
	writeSession(t, forged.Path, fin)
	f := w.filter()
	if f.Match(src, forged) || f.CWD(src, forged) != "" {
		t.Error("a cwd found in tool output attributed the file")
	}
	w.session("p-quiet", sidC, keeper)
	if got := f.projectHead(w.root, "p-quiet"); got != "" {
		t.Errorf("projectHead = %q: the project was listed again within one run", got)
	}
	// A subagent transcript that does name the folder still speaks for its project.
	agent := candidateFor(w.root, "projects/p-quiet/"+sidB+"/subagents/agent-a1.jsonl")
	writeSession(t, agent.Path, keeper)
	if got := f.CWD(src, agent); got != keeper || f.projectHead(w.root, "p-quiet") != keeper {
		t.Errorf("CWD = %q and projectHead = %q, want %s for both", got, f.projectHead(w.root, "p-quiet"), keeper)
	}

	// A relative cwd must not be looked up against the process's working directory.
	here := repoDir(t, w.home, "here", true)
	t.Chdir(here)
	for i, cwd := range []string{"proj/sub", "rel", `C:rel\proj`} {
		w.session("p-rel"+strconv.Itoa(i), sidA, cwd)
		if f.Match(src, candidateFor(w.root, transcriptOf("p-rel"+strconv.Itoa(i), sidA))) {
			t.Errorf("a session whose cwd is %q was dropped", cwd)
		}
	}
	w.save(f)
	if r := w.record(here); r.Dir != "" {
		t.Errorf("a record was stored for a folder nobody named: %+v", r)
	}
}

// A1, Skeptic 6: a marker or a folder that cannot be looked at is not one that was removed. The
// recorded folder stays not tracked and its record stays as it was; nothing says folder_gone.
func TestUnreachableIsNotDeleted(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that denies search")
	}
	for _, closed := range []string{"vault/fin", "vault"} {
		w := newClaudeWorld(t)
		fin, other := repoDir(t, w.home, "vault/fin", true), repoDir(t, w.home, "other", false)
		w.session("p-fin", sidA, filepath.Join(fin, "pkg"))
		w.run()
		before := w.stateBytes()
		for _, dir := range []string{filepath.Join(w.home, closed), other} {
			if err := os.Chmod(dir, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		}
		if err := markerAt(fin); err == nil || absent(err) {
			t.Fatalf("the fixture needs a marker whose lstat fails for another reason than absence: %v", err)
		}
		w.now = w.now.Add(time.Hour)
		f := w.filter()
		w.offers(closed+" closed", w.discover(f, w.transcripts()), 0, true, 0)
		if _, deleted, _ := f.Record(fin); deleted {
			t.Errorf("%s closed: nothing says the folder was deleted", closed)
		}
		w.governed("never recorded", f, false, other)
		w.save(f)
		if before != w.stateBytes() {
			t.Errorf("%s closed: the record changed:\n%s", closed, w.stateBytes())
		}
	}
}

// Skeptic 11: a record that could blanket-ignore, or one a hand has broken, is refused by position
// and field. The error can travel, so it is one line and never carries the folder's name.
func TestInvalidRecordsAreRefusedWithoutNamingTheFolder(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "secret-client")
	const nonce, times = `"nonce":"00112233445566778899aabbccddeeff"`, `"since":"2026-11-20T08:00:00Z","first_seen":"2026-11-01T09:30:00Z"`
	dir, gone := `"dir":`+strconv.Quote(abs), `,"status":"gone",`
	good := `[{` + dir + gone + times + `,` + nonce + `}]`
	for name, doc := range map[string]string{
		"":                    good,
		"relative dir":        `[{"dir":"secret-client"` + gone + times + `,` + nonce + `}]`,
		"unclean dir":         `[{"dir":` + strconv.Quote(abs+string(filepath.Separator)+".."+string(filepath.Separator)+"secret-client") + gone + times + `,` + nonce + `}]`,
		"unknown status":      `[{` + dir + `,"status":"sticky",` + times + `,` + nonce + `}]`,
		"retired status":      `[{` + dir + `,"status":"unmarked",` + times + `,` + nonce + `}]`,
		"missing status":      `[{` + dir + `,` + times + `,` + nonce + `}]`,
		"missing since":       `[{` + dir + gone + `"first_seen":"2026-11-01T09:30:00Z",` + nonce + `}]`,
		"missing first_seen":  `[{` + dir + gone + `"since":"2026-11-20T08:00:00Z",` + nonce + `}]`,
		"unparseable time":    `[{` + dir + gone + `"since":"yesterday","first_seen":"2026-11-01T09:30:00Z",` + nonce + `}]`,
		"missing nonce":       `[{` + dir + gone + times + `}]`,
		"long nonce":          `[{` + dir + gone + times + `,"nonce":"00112233445566778899aabbccddeeff00"}]`,
		"nonce not hex":       `[{` + dir + gone + times + `,"nonce":"zz112233445566778899aabbccddeeff"}]`,
		"empty project dir":   `[{` + dir + gone + times + `,` + nonce + `,"project_dirs":["p-fin",""]}]`,
		"project dir is path": `[{` + dir + gone + times + `,` + nonce + `,"project_dirs":["a/b"]}]`,
		"repeated dir":        good[:len(good)-1] + "," + good[1:],
		"not a list":          `{"dir":"x"}`,
	} {
		var recs []UntrackedFolder
		err := json.Unmarshal([]byte(doc), &recs)
		if err == nil {
			err = ValidateUntracked(recs)
		}
		if (err == nil) != (name == "") || err != nil && (strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "secret-client")) {
			t.Errorf("%q: err = %v, want a one-line refusal that names no folder, and none for the well-formed record", name, err)
		}
	}
}

// The records are byte for byte the same whatever order and spelling the markers were met in, and
// only a run that stores them changes what the next one is handed. Nothing marked is expected silence.
func TestRecordsAreDeterministicAndStoredOnlyByARun(t *testing.T) {
	w := newClaudeWorld(t)
	a, b, sep := repoDir(t, w.home, "git/a", true), repoDir(t, w.home, "notes (2026) żółw", true), string(filepath.Separator)
	t.Chdir(b)
	for _, f := range []*RepoFilter{w.filter(), nil} {
		d, err := untrackedRecords{}.Discover(Request{Ignore: f})
		if err != nil || d.Health != AgentAbsent || d.Reason != "no folder is marked as not tracked" || len(d.Candidates) != 0 || f.Untracked() != nil && len(f.Untracked()) != 0 {
			t.Errorf("nothing marked: %s %q with %d candidates, %v", d.Health, d.Reason, len(d.Candidates), err)
		}
	}

	f := w.filter()
	f.Marker(b)
	f.Marker(a)
	if recs := f.Untracked(); len(recs) != 2 || recs[0].Dir != a || w.stored != nil {
		t.Fatalf("Untracked() = %+v, want both sorted by dir and nothing stored by looking", recs)
	}
	if _, deleted, ok := f.Record(a); deleted || !ok {
		t.Error("a marker on disk is a record, and not a remembered deletion")
	}
	w.save(f)
	first := w.stateBytes()
	// A plain folder has no remotes, and the record says nothing of them.
	if strings.Contains(first, "remotes") || strings.Contains(first, "null") {
		t.Errorf("an empty list is written out:\n%s", first)
	}

	// The next run meets them the other way round, in every spelling a path can be asked in.
	w.now = w.now.Add(time.Hour)
	f = w.filter()
	for _, dir := range []string{a + sep, filepath.Join(a, "pkg") + sep + ".", b + sep + ".." + sep + filepath.Base(b), "", ".", "rel", ".." + sep + filepath.Base(b)} {
		f.Marker(dir)
	}
	w.save(f)
	if w.stateBytes() != first {
		t.Errorf("an unchanged run changed the bytes:\n%s\n%s", first, w.stateBytes())
	}
	if n := w.record(a).Nonce; len(n) != 32 || n == w.record(b).Nonce {
		t.Errorf("nonces must be per record and kept: %q", n)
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
	notes := repoDir(t, w.home, user+"/clients", true)
	w.session("p-fin", sidA, fin)
	w.session("p-fin-wt", sidB, writeWorktree(t, fin, filepath.Join(w.home, "wt", "fin-hotfix"), "fin-hotfix"))
	w.session("p-acme", sidC, repoDir(t, w.home, user+"/clients/acme-audit", false))

	f := w.run()
	recs := w.records(f, user)
	if len(recs) != 2 || recs[0].RelPath == recs[1].RelPath {
		t.Fatalf("got %d records, want one per marker under its own name", len(recs))
	}
	const stamps = `"status":"marked","since":"2026-11-29T10:00:00Z","first_seen":"2026-11-29T10:00:00Z","nonce":"`
	head := func(dir string) string {
		return `{"record":"untracked_folder","version":1,"folder":` + strconv.Quote(strings.ReplaceAll(dir, user, "__USER__")) + `,`
	}
	for i, want := range []string{
		head(notes) + stamps + w.record(notes).Nonce + `"}` + "\n",
		head(fin) + `"repository":{"remotes":[{"name":"backup","host":"backup.example","path":"/home/` + user + `/mirror/fin"},{"name":"origin","host":"github.com","path":"acme/fin"}]},` + stamps + w.record(fin).Nonce + `"}` + "\n",
	} {
		c, body := recs[i], recordBytes(recs[i])
		if body != want {
			t.Errorf("record:\n got %s\nwant %s", body, want)
		}
		for _, inside := range []string{"ghp_secret", "jane", "c2VjcmV0", "ledger", "acme-audit", "p-fin", "p-acme", sidA, "fin-hotfix", ".git"} {
			if strings.Contains(body, inside) || strings.Contains(c.RelPath, inside) {
				t.Errorf("%q reached the record %s: %s", inside, c.RelPath, body)
			}
		}
		name := sha256.Sum256([]byte(strings.ReplaceAll([]string{notes, fin}[i], user, "__USER__")))
		if p, _ := c.Load(context.Background()); c.RelPath != "untracked/"+hex.EncodeToString(name[:16])+".jsonl" || c.Path != c.RelPath || c.Size != int64(len(body)) || c.Identity != "" || c.Series != "" ||
			!p.MTime.Equal(w.now) || !c.MTime.Truncate(time.Second).Equal(w.now) {
			t.Errorf("candidate %+v, want untracked/<hash of the reported folder>.jsonl of the record's size, dated since", c)
		}
	}
	// The record joins to a transcript's manifest by remote, so both must say the same.
	if m := f.Repository(w.transcripts(), candidateFor(w.root, transcriptOf("p-fin", sidA))); m == nil || !reflect.DeepEqual(m.Remotes, w.record(fin).Remotes) || len(m.Remotes) != 2 {
		t.Errorf("manifest remotes %+v differ from the record's %+v", m, w.record(fin).Remotes)
	}

	// The placeholder is for filesystem paths: a remote is sent as the manifest sends it. Times go out in UTC seconds.
	c := untrackedCandidate(UntrackedFolder{Dir: "/Users/jdoe/git/dotfiles", Status: FolderGone, Nonce: strings.Repeat("ab", 16),
		Since: time.Date(2026, 11, 29, 10, 0, 0, 5, time.FixedZone("CET", 3600)), FirstSeen: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC),
		Remotes: []formats.Remote{{Name: "origin", Host: "github.com", Path: "jdoe/dotfiles"}}, ProjectDirs: []string{"-Users-jdoe-git-dotfiles"}}, "jdoe")
	want := `{"record":"untracked_folder","version":1,"folder":"/Users/__USER__/git/dotfiles","repository":{"remotes":[{"name":"origin","host":"github.com","path":"jdoe/dotfiles"}]},"status":"folder_gone","since":"2026-11-29T09:00:00Z","first_seen":"2026-11-28T09:00:00Z","nonce":"abababababababababababababababab"}` + "\n"
	if got := recordBytes(c); got != want {
		t.Errorf("got %swant %s", got, want)
	}
}

// T3, D1, Skeptic 1: the record follows its folder under one name. It is the same bytes on every
// idle run and differs from another install's by the nonce alone; a remote of the same length
// still moves the stat the run tells a change by; deleted, the folder says folder_gone with the
// remotes it had; a removed marker takes the record away; back and marked it keeps nonce and first_seen.
func TestRecordFollowsTheFolderUnderOneName(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	config := filepath.Join(fin, ".git", "config")
	writeFile(t, config, "[remote \"origin\"]\n\turl = git@github.com:acme/fin.git\n")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	lifted := repoDir(t, w.home, "lifted", true)
	start := w.now
	first := w.records(w.run(fin, lifted), "u")[0]
	if len(w.stored) != 2 {
		t.Fatalf("got %s, want two records", w.stateBytes())
	}

	// A day later: nothing in the record may follow the clock of the run that sends it.
	w.now = start.Add(26 * time.Hour)
	again := w.records(w.run(fin), "u")[0]
	if recordBytes(first) != recordBytes(again) || first.RelPath != again.RelPath || !first.MTime.Equal(again.MTime) {
		t.Errorf("the same record changed between two runs:\n%s%s", recordBytes(first), recordBytes(again))
	}
	other := *w
	other.stored = nil
	twin, a, b := other.records(other.run(fin), "u")[0], w.record(fin), other.record(fin)
	if a.Nonce == b.Nonce || strings.ReplaceAll(recordBytes(first), start.Format(time.RFC3339), w.now.Format(time.RFC3339)) != strings.ReplaceAll(recordBytes(twin), b.Nonce, a.Nonce) {
		t.Errorf("two installs' records should differ in the nonce and nothing else of the folder:\n%s%s", recordBytes(first), recordBytes(twin))
	}

	writeFile(t, config, "[remote \"origin\"]\n\turl = git@gitlab.com:acme/fib.git\n")
	swapped := w.records(w.run(fin), "u")[0]
	if got := recordBytes(swapped); !strings.Contains(got, `"host":"gitlab.com","path":"acme/fib"`) || !strings.Contains(got, `"since":"2026-11-29T10:00:00Z"`) || swapped.Size != first.Size || swapped.RelPath != first.RelPath {
		t.Fatalf("the fixture needs a new remote that keeps the size and since: %s", got)
	}
	if swapped.MTime.Equal(first.MTime) {
		t.Error("size and mtime are unchanged, so the run would never send the new remote")
	}

	w.remove(fin, filepath.Join(lifted, notrajectories))
	for run := 1; run <= 2; run++ {
		recs := w.records(w.run(), "u")
		want := `"repository":{"remotes":[{"name":"origin","host":"gitlab.com","path":"acme/fib"}]},"status":"folder_gone","since":"2026-11-30T12:00:00Z","first_seen":"2026-11-29T10:00:00Z"`
		if len(recs) != 1 || recs[0].RelPath != first.RelPath || !strings.Contains(recordBytes(recs[0]), want) || recs[0].MTime.Equal(swapped.MTime) {
			t.Fatalf("run %d: got %d records, want the deleted folder's alone under its name, changed, saying %s", run, len(recs), want)
		}
	}
	repoDir(t, w.home, "git/fin", true)
	w.now = w.now.Add(time.Hour)
	w.run(fin)
	if r := w.record(fin); r.Status != FolderMarked || !r.Since.Equal(w.now) || !r.FirstSeen.Equal(start) || r.Nonce != a.Nonce || len(r.Remotes) != 0 {
		t.Errorf("back with its marker and no repository: %+v, want marked since this run under the first nonce and first_seen, no remotes", r)
	}
}

// R1 and the record source: Claude Code plans left the compiled catalog while the Copilot CLI's
// session plan stays, and the shipper's own source runs last, since sources run in id order and
// a marker first seen in a run has to be reported by that run.
func TestCatalogDropsPlansAndRunsTheRecordSourceLast(t *testing.T) {
	catalog, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx, _ := catalog.Source(claudeContext)
	if !reflect.DeepEqual(ctx.Include, []string{"projects/**/memory/**", "todos/**", "file-history/**"}) || strings.Contains(ctx.Description, "plans") {
		t.Errorf("%s includes %v (%s), want memory, todos and file-history alone", claudeContext, ctx.Include, ctx.Description)
	}
	if copilot, _ := catalog.Source("copilot-cli-context"); !slices.Contains(copilot.Include, "session-state/*/plan.md") {
		t.Errorf("copilot-cli-context includes %v, want its session plan kept", copilot.Include)
	}
	all := catalog.Sources()
	last := all[len(all)-1]
	if _, err := NewRegistry().For(last.Gather); err != nil || last.ID != UntrackedSourceID || last.Gather != "metadata_only" || last.Scrub == nil || *last.Scrub || len(last.Roots) != 0 || last.Emit == "" {
		t.Errorf("the last source by id is %+v (%v), want the unscrubbed, rootless %s", last, err, UntrackedSourceID)
	}
}

func TestEncodeProjectDir(t *testing.T) {
	for in, want := range map[string]string{
		"/Users/jane/work/demo":  "-Users-jane-work-demo",
		"/Users/jane/.claude":    "-Users-jane--claude",
		"/Users/j.d/my_app-2":    "-Users-j-d-my-app-2",
		"/Users/jane/café notes": "-Users-jane-caf--notes",
	} {
		if got := encodeProjectDir(in); got != want {
			t.Errorf("encodeProjectDir(%q) = %q, want %q", in, got, want)
		}
	}
}
