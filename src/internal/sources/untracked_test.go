package sources

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
)

const (
	sidA = "11111111-2222-4333-8444-555555555555"
	sidB = "66666666-7777-4888-8999-aaaaaaaaaaaa"
)

// claudeWorld is a home with a Claude Code store in it and a state directory beside it.
type claudeWorld struct {
	t                 *testing.T
	home, root, state string
	now               time.Time
}

func newClaudeWorld(t *testing.T) *claudeWorld {
	t.Helper()
	w := &claudeWorld{t: t, home: t.TempDir(), state: t.TempDir(), now: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	w.root = filepath.Join(w.home, ".claude")
	if err := os.MkdirAll(filepath.Join(w.root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	return w
}

// filter is what one run builds: nothing cached, the state file read once.
func (w *claudeWorld) filter() *RepoFilter {
	f := newRepoFilter(testProbe(), true, w.home)
	f.mem = loadUntracked(w.state)
	f.mem.now = func() time.Time { return w.now }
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

func memoryOf(enc string) string  { return "projects/" + enc + "/memory/MEMORY.md" }
func historyOf(sid string) string { return "file-history/" + sid + "/0f2c6e18461d6b17@v1" }
func todoOf(sid string) string    { return "todos/" + sid + "-agent-" + sid + ".json" }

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

func (w *claudeWorld) save(f *RepoFilter) {
	w.t.Helper()
	if err := f.Save(); err != nil {
		w.t.Fatal(err)
	}
}

// record reads dir's record back from the state file, the way the next run will.
func (w *claudeWorld) record(dir string) (UntrackedFolder, bool) {
	w.t.Helper()
	u := loadUntracked(w.state)
	if u.err != nil {
		w.t.Fatal(u.err)
	}
	r := u.folders[dir]
	if r == nil {
		return UntrackedFolder{}, false
	}
	return *r, true
}

func (w *claudeWorld) stateBytes() string {
	w.t.Helper()
	raw, err := os.ReadFile(filepath.Join(w.state, untrackedFile))
	if err != nil {
		w.t.Fatal(err)
	}
	return string(raw)
}

func relPaths(d Discovery) []string {
	var out []string
	for _, c := range d.Candidates {
		out = append(out, c.RelPath)
	}
	return out
}

func (w *claudeWorld) remove(path string) {
	w.t.Helper()
	if err := os.RemoveAll(path); err != nil {
		w.t.Fatal(err)
	}
}

// S1: a marked folder with a session from yesterday. The context source is asked first, on a
// fresh filter, and the mark is on record before the transcripts source is asked.
func TestMarkedFolderDropsItsContextBeforeAnyTranscriptIsAsked(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, ".git", "config"), "[remote \"origin\"]\n\turl = https://jane:ghp_secret@github.com/acme/fin.git\n")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	keeper := gitRepo(t, w.home, "git/keeper")
	w.session("p-fin", sidA, fin)
	w.leftovers("p-fin", sidA)
	w.session("p-keeper", sidB, keeper)
	w.leftovers("p-keeper", sidB)

	f := w.filter()
	d := w.discover(f, w.context())
	want := []string{historyOf(sidB), memoryOf("p-keeper"), todoOf(sidB)}
	got := relPaths(d)
	if len(got) != 3 || !d.Ignored || d.Held != 0 {
		t.Fatalf("context: got %v ignored=%v held=%d, want only the tracked folder's three files", got, d.Ignored, d.Held)
	}
	for _, rel := range want {
		if !strings.Contains(strings.Join(got, "\n"), rel) {
			t.Errorf("the tracked folder's %s was not offered", rel)
		}
	}
	w.save(f)
	r, ok := w.record(fin)
	if !ok || r.Status != FolderMarked || !r.Since.Equal(w.now) || !r.FirstSeen.Equal(w.now) || len(r.Nonce) != 32 {
		t.Fatalf("record after the first source: %+v, found=%v", r, ok)
	}
	if !reflect.DeepEqual(r.Remotes, []formats.Remote{{Name: "origin", Host: "github.com", Path: "acme/fin"}}) {
		t.Errorf("remotes = %+v, want the origin without its credentials", r.Remotes)
	}
	if !reflect.DeepEqual(r.ProjectDirs, []string{"p-fin"}) || len(r.Checkouts) != 0 {
		t.Errorf("project_dirs = %v, checkouts = %v", r.ProjectDirs, r.Checkouts)
	}
	if strings.Contains(w.stateBytes(), "ghp_secret") {
		t.Error("the remote's token reached the state file")
	}
	if got := relPaths(w.discover(f, w.transcripts())); len(got) != 1 || got[0] != "projects/p-keeper/"+sidB+".jsonl" {
		t.Errorf("transcripts: got %v, want only the tracked folder's", got)
	}
}

// S2: forty days on the transcript is reaped. Memory is still dropped through the remembered
// project directory name, the orphan snapshots are held, and a neighbour is untouched.
func TestReapedTranscriptLeavesMemoryDroppedAndSnapshotsHeld(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	tools := repoDir(t, w.home, "git/fin-tools", false)
	w.session("p-fin", sidA, fin)
	w.leftovers("p-fin", sidA)
	w.session("p-fin-tools", sidB, tools)
	w.leftovers("p-fin-tools", sidB)
	f := w.filter()
	w.discover(f, w.context())
	w.save(f)

	w.remove(filepath.Join(w.root, "projects", "p-fin", sidA+".jsonl"))
	w.now = w.now.Add(40 * 24 * time.Hour)
	f = w.filter()
	d := w.discover(f, w.context())
	if got := relPaths(d); len(got) != 3 || !d.Ignored || d.Held != 2 {
		t.Fatalf("got %v ignored=%v held=%d, want the neighbour's three files, memory ignored, two snapshots held", got, d.Ignored, d.Held)
	}
	for _, rel := range relPaths(d) {
		if !strings.Contains(rel, "p-fin-tools") && !strings.Contains(rel, sidB) {
			t.Errorf("%s belongs to the marked folder and was offered", rel)
		}
	}
	if held, _, err := f.Unknown(w.context(), candidateFor(w.root, memoryOf("p-fin"))); held || err != nil {
		t.Errorf("memory is never held: held=%v err=%v", held, err)
	}
}

// S3: the marked folder is deleted while its leftovers remain. Every later run keeps dropping
// them, the record turns gone once, and the file is not rewritten after that.
func TestDeletedMarkedFolderStaysNotTracked(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	w.session("p-fin", sidA, filepath.Join(fin, "internal", "db"))
	w.leftovers("p-fin", sidA)
	f := w.filter()
	w.discover(f, w.context())
	w.save(f)

	w.remove(fin)
	seen := w.now
	w.now = w.now.Add(time.Hour)
	for run := 1; run <= 2; run++ {
		f = w.filter()
		for _, src := range []Resolved{w.context(), w.transcripts()} {
			if d := w.discover(f, src); len(d.Candidates) != 0 || !d.Ignored || d.Held != 0 {
				t.Fatalf("run %d, %s: got %v ignored=%v held=%d, want everything dropped", run, src.ID, relPaths(d), d.Ignored, d.Held)
			}
		}
		before := ""
		if run == 2 {
			before = w.stateBytes()
		}
		w.save(f)
		if run == 2 && before != w.stateBytes() {
			t.Error("a run that changed nothing rewrote the state file")
		}
	}
	r, _ := w.record(fin)
	if r.Status != FolderGone || !r.Since.Equal(seen.Add(time.Hour)) || !r.FirstSeen.Equal(seen) {
		t.Errorf("record = %+v, want gone since the run that missed the folder", r)
	}
	if got, ok := f.Remembered(filepath.Join(fin, "internal")); !ok || got.Dir != fin {
		t.Errorf("Remembered(below the deleted folder) = %+v, %v", got, ok)
	}
	if p, ok := f.Marker(fin); !ok || p != MarkerPath(fin) {
		t.Errorf("Marker(deleted folder) = %q, %v", p, ok)
	}

	// Once the transcript is reaped too, memory goes by the remembered name and the snapshots wait.
	w.remove(filepath.Join(w.root, "projects", "p-fin", sidA+".jsonl"))
	if d := w.discover(w.filter(), w.context()); len(d.Candidates) != 0 || !d.Ignored || d.Held != 2 || d.Reason != ignoredOrHeldReason {
		t.Errorf("after the reaper: got %v ignored=%v held=%d reason %q", relPaths(d), d.Ignored, d.Held, d.Reason)
	}
}

// S4: the marker is removed and the folder kept. The same filter tracks it at once, the record
// says unmarked, and thirty days later it leaves the file.
func TestRemovedMarkerTracksAgainAndTheRecordExpires(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	w.session("p-fin", sidA, fin)
	w.leftovers("p-fin", sidA)
	f := w.filter()
	if d := w.discover(f, w.context()); len(d.Candidates) != 0 {
		t.Fatalf("marked: got %v", relPaths(d))
	}
	w.save(f)

	if err := f.Track(fin); err != nil {
		t.Fatal(err)
	}
	if d := w.discover(f, w.context()); len(d.Candidates) != 3 || d.Ignored || d.Held != 0 {
		t.Fatalf("unmarked on the same filter: got %v ignored=%v held=%d", relPaths(d), d.Ignored, d.Held)
	}
	w.now = w.now.Add(time.Hour)
	f = w.filter()
	w.save(f)
	r, ok := w.record(fin)
	if !ok || r.Status != FolderUnmarked || !r.Since.Equal(w.now) {
		t.Fatalf("record = %+v found=%v, want unmarked since this run", r, ok)
	}
	if _, ok := f.Remembered(fin); ok {
		t.Error("an unmarked folder is not remembered as not tracked")
	}

	w.now = w.now.Add(unmarkedRetention - time.Second)
	w.save(w.filter())
	if _, ok := w.record(fin); !ok {
		t.Fatal("the unmarked record left before thirty days")
	}
	w.now = w.now.Add(time.Second)
	w.save(w.filter())
	if _, ok := w.record(fin); ok {
		t.Error("the unmarked record outlived thirty days")
	}
	if !strings.Contains(w.stateBytes(), `"folders": []`) {
		t.Errorf("an emptied file must keep its shape: %s", w.stateBytes())
	}
}

// S5: a subfolder and both kinds of linked worktree follow the repository's marker, alive or gone.
func TestSubfolderAndWorktreesFollowTheRepository(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	sub := repoDir(t, w.home, "git/fin/internal/db", false)
	nested := writeWorktree(t, fin, filepath.Join(fin, ".claude", "worktrees"), "nested")
	stray := writeWorktree(t, fin, filepath.Join(w.home, "wt"), "stray")

	f := w.filter()
	for _, dir := range []string{sub, nested, stray} {
		if p, ok := f.Marker(dir); !ok || p != MarkerPath(fin) {
			t.Fatalf("Marker(%s) = %q, %v", dir, p, ok)
		}
	}
	w.save(f)
	r, _ := w.record(fin)
	if !reflect.DeepEqual(r.Checkouts, []string{stray}) {
		t.Fatalf("checkouts = %v, want only the worktree outside the repository", r.Checkouts)
	}
	if n := len(loadUntracked(w.state).folders); n != 1 {
		t.Fatalf("%d records, want the repository's alone", n)
	}

	// git worktree remove: the repository is still there, so its marker answers.
	w.remove(stray)
	w.remove(nested)
	w.remove(filepath.Join(fin, "internal"))
	f = w.filter()
	for _, dir := range []string{sub, nested, stray, filepath.Join(stray, "pkg")} {
		if _, ok := f.Marker(dir); !ok {
			t.Errorf("Marker(%s) lost with its directory", dir)
		}
	}
	if _, ok := f.Marker(stray + "-other"); ok {
		t.Error("a folder that only shares the worktree's prefix is not the worktree")
	}
	if err := f.Track(fin); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.Marker(stray); ok {
		t.Error("unmarking the repository must lift its removed worktree")
	}
	if err := f.Untrack(fin); err != nil {
		t.Fatal(err)
	}
	w.save(f)

	// The repository gone, a worktree still lying around, its pointer naming it, answers from the record.
	w.remove(fin)
	writeFile(t, filepath.Join(stray, ".git"), "gitdir: "+filepath.Join(fin, ".git", "worktrees", "stray")+"\n")
	f = w.filter()
	for _, dir := range []string{fin, sub, nested, stray} {
		if _, ok := f.Marker(dir); !ok {
			t.Errorf("Marker(%s) lost with the whole repository", dir)
		}
	}
}

// S6: leftovers older than the install, transcript and folder both gone, nothing on record.
// Memory ships as a cwd-less transcript does; the snapshots wait.
func TestLeftoversOfAnUnknownFolder(t *testing.T) {
	w := newClaudeWorld(t)
	w.leftovers("-nowhere-old", sidA)
	f := w.filter()
	d := w.discover(f, w.context())
	if got := relPaths(d); len(got) != 1 || got[0] != memoryOf("-nowhere-old") || d.Ignored || d.Held != 2 {
		t.Fatalf("got %v ignored=%v held=%d, want memory offered and two snapshots held", got, d.Ignored, d.Held)
	}
	w.remove(filepath.Join(w.root, "projects", "-nowhere-old"))
	d = w.discover(f, w.context())
	if len(d.Candidates) != 0 || d.Health != RootPresentNoMatch || d.Reason != heldReason {
		t.Errorf("a source emptied by held files: health %s, reason %q", d.Health, d.Reason)
	}
	for _, name := range []string{sidA, "0f2c6e18461d6b17", "todos", "file-history"} {
		if strings.Contains(d.Reason, name) {
			t.Errorf("the held reason names a file (%s): %q", name, d.Reason)
		}
	}
	if held, _, _ := (*RepoFilter)(nil).Unknown(w.context(), candidateFor(w.root, historyOf(sidA))); held {
		t.Error("with no filter nothing is held")
	}
	if held, _, _ := f.Unknown(w.context(), candidateFor(w.root, "todos/not-a-session.json")); !held {
		t.Error("a todos file that names no session has no folder either")
	}
	other := w.context()
	other.ID = "copilot-cli-context"
	if held, _, _ := f.Unknown(other, candidateFor(w.root, historyOf(sidA))); held {
		t.Error("only Claude Code's context files name a session this way, no other source is held")
	}
	w.save(f)
	if _, err := os.Lstat(filepath.Join(w.state, untrackedFile)); !os.IsNotExist(err) {
		t.Errorf("nothing was marked, so no state file is written: %v", err)
	}
}

// S7: the file is its own document in a format a later build must keep reading. A frozen
// schema-1 file loads field for field, and saving it unchanged writes nothing.
func TestFrozenSchemaOneFileLoads(t *testing.T) {
	w := newClaudeWorld(t)
	gone := filepath.Join(w.home, "git", "gone")
	doc := `{
  "untracked_schema": 1,
  "folders": [
    {
      "dir": ` + strconvQuote(gone) + `,
      "status": "gone",
      "since": "2026-11-20T08:00:00Z",
      "first_seen": "2026-11-01T09:30:00Z",
      "nonce": "00112233445566778899aabbccddeeff",
      "remotes": [
        {
          "name": "origin",
          "host": "github.com",
          "path": "acme/gone"
        }
      ],
      "checkouts": [
        ` + strconvQuote(filepath.Join(w.home, "wt", "x")) + `
      ],
      "project_dirs": [
        "-Users-u-git-gone"
      ]
    }
  ]
}
`
	writeFile(t, filepath.Join(w.state, untrackedFile), doc)
	f := w.filter()
	got, err := f.Untracked()
	if err != nil {
		t.Fatal(err)
	}
	want := []UntrackedFolder{{
		Dir: gone, Status: FolderGone,
		Since:     time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC),
		FirstSeen: time.Date(2026, 11, 1, 9, 30, 0, 0, time.UTC),
		Nonce:     "00112233445566778899aabbccddeeff",
		Remotes:   []formats.Remote{{Name: "origin", Host: "github.com", Path: "acme/gone"}},
		Checkouts: []string{filepath.Join(w.home, "wt", "x")}, ProjectDirs: []string{"-Users-u-git-gone"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loaded %+v\nwant   %+v", got, want)
	}
	w.save(f)
	if w.stateBytes() != doc {
		t.Errorf("an unchanged document was rewritten:\n%s", w.stateBytes())
	}
	// What this build writes is the same shape, so the fixture above is not a private dialect.
	repoDir(t, w.home, "git/new", true)
	f.Marker(filepath.Join(w.home, "git", "new"))
	w.save(f)
	if !strings.HasPrefix(w.stateBytes(), doc[:strings.Index(doc, "    }\n  ]")]) {
		t.Errorf("a rewrite changed the bytes of an untouched record:\n%s", w.stateBytes())
	}
}

func strconvQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// S8: a folder that was never marked, or was unmarked at last sight, is deleted. Its leftovers
// stay tracked.
func TestDeletedUnmarkedFolderStaysTracked(t *testing.T) {
	w := newClaudeWorld(t)
	plain := repoDir(t, w.home, "git/plain", false)
	once := repoDir(t, w.home, "git/once", true)
	w.session("p-plain", sidA, plain)
	w.leftovers("p-plain", sidA)
	w.session("p-once", sidB, once)
	f := w.filter()
	w.discover(f, w.transcripts())
	w.save(f)
	if err := f.Track(once); err != nil {
		t.Fatal(err)
	}
	w.save(w.filter())
	if r, _ := w.record(once); r.Status != FolderUnmarked {
		t.Fatalf("record = %+v, want unmarked", r)
	}

	w.remove(plain)
	w.remove(once)
	f = w.filter()
	if got := relPaths(w.discover(f, w.transcripts())); len(got) != 2 {
		t.Errorf("transcripts: got %v, want both sessions", got)
	}
	if d := w.discover(f, w.context()); len(d.Candidates) != 3 || d.Ignored || d.Held != 0 {
		t.Errorf("context: got %v ignored=%v held=%d, want all three through the transcript", relPaths(d), d.Ignored, d.Held)
	}
	w.save(f)
	if r, _ := w.record(once); r.Status != FolderUnmarked {
		t.Errorf("an unmarked folder that is deleted stays unmarked, got %+v", r)
	}
	if _, ok := w.record(plain); ok {
		t.Error("a folder never seen marked has no record")
	}
}

// Skeptic 2: a folder marked after its transcripts were reaped. The project directory name is
// decoded against the disk from home, so memory is dropped and the marker gets on record.
func TestFolderMarkedAfterItsTranscriptsWereReapedIsFoundByName(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin.app", true)
	keeper := repoDir(t, w.home, "git/keeper", false)
	encFin, encKeeper := encodeProjectDir(fin), encodeProjectDir(keeper)
	for _, enc := range []string{encFin, encKeeper, encodeProjectDir(w.home) + "-git-missing", "-elsewhere-git-fin"} {
		writeFile(t, filepath.Join(w.root, memoryOf(enc)), "notes\n")
	}
	f := w.filter()
	ctx := w.context()
	if got := f.CWD(ctx, candidateFor(w.root, memoryOf(encKeeper))); got != keeper {
		t.Errorf("CWD(keeper's memory) = %q, want %q", got, keeper)
	}
	d := w.discover(f, ctx)
	if got := relPaths(d); len(got) != 3 || !d.Ignored || strings.Contains(strings.Join(got, "\n"), encFin) {
		t.Fatalf("got %v ignored=%v, want every memory file but the marked folder's", got, d.Ignored)
	}
	w.save(f)
	if r, ok := w.record(fin); !ok || !reflect.DeepEqual(r.ProjectDirs, []string{encFin}) {
		t.Errorf("record = %+v found=%v, want the marker observed with its project directory", r, ok)
	}

	// a-b, a/b and a.b encode alike: a marked one wins, two unmarked ones answer nothing.
	ab := repoDir(t, w.home, "work/a-b", false)
	nested := repoDir(t, w.home, "work/a/b", false)
	enc := encodeProjectDir(ab)
	if enc != encodeProjectDir(nested) {
		t.Fatal("the fixture needs two folders with one encoded name")
	}
	c := candidateFor(w.root, memoryOf(enc))
	if got := w.filter().CWD(ctx, c); got != "" {
		t.Errorf("two unmarked folders share the name, got %q", got)
	}
	writeFile(t, filepath.Join(nested, notrajectories), "")
	if f := w.filter(); f.CWD(ctx, c) != nested || !f.Match(ctx, c) {
		t.Error("the marked folder of an ambiguous name must win")
	}
	if os.Symlink(fin, filepath.Join(w.home, "link")) == nil {
		enc := encodeProjectDir(filepath.Join(w.home, "link"))
		if got := w.filter().CWD(ctx, candidateFor(w.root, memoryOf(enc))); got != "" {
			t.Errorf("the walk followed a symlink to %q", got)
		}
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

// Skeptic 3: a marker on a plain parent folder governs the sessions run below it. Their project
// directory is remembered literally, so memory stays dropped when the transcripts, the subfolder
// and at last the parent are gone.
func TestMemoryOfAGovernedSubfolderOutlivesItsTranscripts(t *testing.T) {
	w := newClaudeWorld(t)
	clients := repoDir(t, w.home, "clients", true)
	notes := repoDir(t, w.home, "clients/acme-notes", false)
	w.session("p-acme-notes", sidA, notes)
	writeFile(t, filepath.Join(w.root, memoryOf("p-acme-notes")), "notes\n")
	f := w.filter()
	w.discover(f, w.context())
	w.save(f)
	if r, _ := w.record(clients); !reflect.DeepEqual(r.ProjectDirs, []string{"p-acme-notes"}) {
		t.Fatalf("project_dirs = %v", r.ProjectDirs)
	}

	c := candidateFor(w.root, memoryOf("p-acme-notes"))
	w.remove(filepath.Join(w.root, "projects", "p-acme-notes", sidA+".jsonl"))
	for _, step := range []struct{ what, remove string }{
		{"the transcripts are reaped", ""},
		{"the subfolder is deleted", notes},
		{"the marked parent is deleted", clients},
	} {
		if step.remove != "" {
			w.remove(step.remove)
		}
		f := w.filter()
		if !f.Match(w.context(), c) {
			t.Errorf("after %s the memory file is offered", step.what)
		}
		w.save(f)
	}
	if r, _ := w.record(clients); r.Status != FolderGone {
		t.Errorf("record = %+v, want gone", r)
	}
}

// Skeptic 4: a marker committed to the repository appears in every worktree. That is one record,
// the repository's; a marker that only a worktree carries is that worktree's own.
func TestCommittedMarkerInWorktreesIsOneRecord(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	var worktrees []string
	for _, at := range []string{filepath.Join(fin, ".claude", "worktrees"), filepath.Join(w.home, "wt")} {
		for _, name := range []string{"floating-pudding", "woolly-kindling"} {
			wt := writeWorktree(t, fin, at, name+filepath.Base(at))
			writeFile(t, filepath.Join(wt, notrajectories), "")
			worktrees = append(worktrees, wt)
		}
	}
	other := gitRepo(t, w.home, "git/other")
	lone := writeWorktree(t, other, filepath.Join(w.home, "wt"), "lone")
	writeFile(t, filepath.Join(lone, notrajectories), "")

	f := w.filter()
	for _, wt := range worktrees {
		if p, ok := f.Marker(filepath.Join(wt, "pkg")); !ok || p != MarkerPath(wt) {
			t.Fatalf("Marker(%s) = %q, %v", wt, p, ok)
		}
	}
	if _, ok := f.Marker(lone); !ok {
		t.Fatal("the worktree's own marker must count")
	}
	recs, err := f.Untracked()
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, r := range recs {
		dirs = append(dirs, r.Dir)
	}
	if !reflect.DeepEqual(dirs, []string{fin, lone}) {
		t.Fatalf("records for %v, want the repository and the lone worktree", dirs)
	}
	if got := recs[0].Checkouts; len(got) != 2 || !within(got[0], filepath.Join(w.home, "wt")) || !within(got[1], filepath.Join(w.home, "wt")) {
		t.Errorf("checkouts = %v, want the two worktrees outside the repository", got)
	}
}

// Skeptic 5, decided as D3: the folder on disk decides. A folder deleted while marked and created
// again without a marker is tracked, a new checkout inside it and its old leftovers included.
func TestRecreatedFolderWithoutAMarkerIsTracked(t *testing.T) {
	w := newClaudeWorld(t)
	clients := repoDir(t, w.home, "clients", true)
	w.session("p-clients", sidA, clients)
	w.leftovers("p-clients", sidA)
	f := w.filter()
	w.discover(f, w.context())
	w.save(f)
	w.remove(clients)
	f = w.filter()
	if d := w.discover(f, w.context()); len(d.Candidates) != 0 {
		t.Fatalf("while the folder is absent its leftovers are dropped, got %v", relPaths(d))
	}
	w.save(f)

	api := gitRepo(t, w.home, "clients/api")
	w.session("p-api", sidB, api)
	w.now = w.now.Add(time.Hour)
	f = w.filter()
	if got := relPaths(w.discover(f, w.transcripts())); len(got) != 2 {
		t.Errorf("transcripts: got %v, want the old session and the new checkout's", got)
	}
	if d := w.discover(f, w.context()); len(d.Candidates) != 3 || d.Ignored {
		t.Errorf("context: got %v ignored=%v, want the old leftovers offered", relPaths(d), d.Ignored)
	}
	if _, ok := f.Remembered(api); ok {
		t.Error("a record must not govern a folder that exists again")
	}
	w.save(f)
	if r, _ := w.record(clients); r.Status != FolderUnmarked || !r.Since.Equal(w.now) {
		t.Errorf("record = %+v, want unmarked since the run that saw the folder back", r)
	}

	// Marked again, it is marked again: nothing sticks either way.
	writeFile(t, filepath.Join(clients, notrajectories), "")
	f = w.filter()
	w.save(f)
	if r, _ := w.record(clients); r.Status != FolderMarked {
		t.Errorf("record = %+v, want marked", r)
	}
}

// Skeptic 6: a marker that cannot be looked at is not a marker that was removed. The recorded
// folder stays not tracked and its record stays marked.
func TestUnreadableMarkerKeepsARecordedMark(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that denies search")
	}
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	other := repoDir(t, w.home, "git/other", false)
	w.session("p-fin", sidA, fin)
	f := w.filter()
	w.discover(f, w.transcripts())
	w.save(f)
	before := w.stateBytes()

	for _, dir := range []string{fin, other} {
		if err := os.Chmod(dir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	if err := markerAt(fin); err == nil || absent(err) {
		t.Fatalf("the fixture needs a marker whose lstat fails for another reason than absence: %v", err)
	}
	w.now = w.now.Add(time.Hour)
	f = w.filter()
	if !f.Match(w.transcripts(), candidateFor(w.root, "projects/p-fin/"+sidA+".jsonl")) {
		t.Error("a recorded folder whose marker cannot be read was tracked")
	}
	if _, ok := f.Remembered(fin); ok {
		t.Error("the folder is there, so it is not a remembered deletion")
	}
	if _, ok := f.Marker(other); ok {
		t.Error("a folder never recorded does not become marked by being unreadable")
	}
	w.save(f)
	if before != w.stateBytes() {
		t.Errorf("an unreadable marker changed the record:\n%s", w.stateBytes())
	}
}

// Skeptic 10: a project directory that cannot be listed leaves a session's folder unproven, which
// is reported as unreadable, never as held; and a symlinked project directory is not followed.
func TestSessionIndexFailureIsUnreadableNotHeld(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that denies listing")
	}
	w := newClaudeWorld(t)
	keeper := repoDir(t, w.home, "git/keeper", false)
	w.session("p-keeper", sidB, keeper)
	w.session("p-locked", sidA, keeper)
	for _, sid := range []string{sidA, sidB} {
		writeFile(t, filepath.Join(w.root, historyOf(sid)), "snapshot\n")
	}
	locked := filepath.Join(w.root, "projects", "p-locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	f := w.filter()
	held, failed, err := f.Unknown(w.context(), candidateFor(w.root, historyOf(sidA)))
	if held || err == nil || failed != locked {
		t.Fatalf("Unknown = held %v, failed %q, err %v; want the unlistable directory named", held, failed, err)
	}
	d := w.discover(f, w.context())
	if got := relPaths(d); len(got) != 1 || got[0] != historyOf(sidB) {
		t.Errorf("got %v, want the session found in a readable directory", got)
	}
	// Counted twice: once by the walk that could not enter it, once for the snapshot left unproven.
	if d.Held != 0 || d.Unreadable != 2 || d.UnreadableExample != locked {
		t.Errorf("held=%d unreadable=%d example %q, want the directory and the unproven snapshot unreadable", d.Held, d.Unreadable, d.UnreadableExample)
	}

	// A symlinked project directory is outside the walk, so it speaks for no session.
	outside := t.TempDir()
	marked := repoDir(t, w.home, "git/marked", true)
	sidC := "cccccccc-dddd-4eee-8fff-000000000000"
	writeSession(t, filepath.Join(outside, sidC+".jsonl"), marked)
	if err := os.Symlink(outside, filepath.Join(w.root, "projects", "p-link")); err != nil {
		t.Skip("symlinks unavailable")
	}
	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w.root, historyOf(sidC)), "snapshot\n")
	f = w.filter()
	c := candidateFor(w.root, historyOf(sidC))
	if held, _, err := f.Unknown(w.context(), c); !held || err != nil || f.Match(w.context(), c) {
		t.Errorf("a session reachable only through a symlink: held=%v err=%v, want held and not attributed", held, err)
	}
}

// Skeptic 11 and D4: a record that could blanket-ignore, or a file that cannot be read at all, is
// a load error naming the file. Nothing is remembered from it and it is never written over.
func TestUnusableStateFileIsReportedAndLeftAlone(t *testing.T) {
	const nonce = `"nonce":"00112233445566778899aabbccddeeff"`
	const times = `"since":"2026-11-20T08:00:00Z","first_seen":"2026-11-01T09:30:00Z"`
	abs := filepath.Join(t.TempDir(), "secret-client")
	dir := `"dir":` + strconvQuote(abs)
	for name, doc := range map[string]string{
		"not json":            `{"untracked_schema": 1, "folders": [`,
		"newer schema":        `{"untracked_schema": 2, "folders": []}`,
		"no schema":           `{"folders": []}`,
		"relative dir":        `{"untracked_schema":1,"folders":[{"dir":"secret-client","status":"gone",` + times + `,` + nonce + `}]}`,
		"empty dir":           `{"untracked_schema":1,"folders":[{"dir":"","status":"gone",` + times + `,` + nonce + `}]}`,
		"unclean dir":         `{"untracked_schema":1,"folders":[{"dir":` + strconvQuote(abs+string(filepath.Separator)+".."+string(filepath.Separator)+"secret-client") + `,"status":"gone",` + times + `,` + nonce + `}]}`,
		"unknown status":      `{"untracked_schema":1,"folders":[{` + dir + `,"status":"sticky",` + times + `,` + nonce + `}]}`,
		"missing since":       `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone","first_seen":"2026-11-01T09:30:00Z",` + nonce + `}]}`,
		"missing first_seen":  `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone","since":"2026-11-20T08:00:00Z",` + nonce + `}]}`,
		"unparseable time":    `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone","since":"yesterday","first_seen":"2026-11-01T09:30:00Z",` + nonce + `}]}`,
		"missing status":      `{"untracked_schema":1,"folders":[{` + dir + `,` + times + `,` + nonce + `}]}`,
		"missing nonce":       `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `}]}`,
		"long nonce":          `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,"nonce":"00112233445566778899aabbccddeeff00"}]}`,
		"unclean checkout":    `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,` + nonce + `,"checkouts":[` + strconvQuote(filepath.Join(filepath.Dir(abs), "wt")+string(filepath.Separator)) + `]}]}`,
		"empty project dir":   `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,` + nonce + `,"project_dirs":["p-fin",""]}]}`,
		"folders not a list":  `{"untracked_schema":1,"folders":{"dir":"x"}}`,
		"short nonce":         `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,"nonce":"abcd"}]}`,
		"nonce not hex":       `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,"nonce":"zz112233445566778899aabbccddeeff"}]}`,
		"repeated dir":        `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,` + nonce + `},{` + dir + `,"status":"marked",` + times + `,` + nonce + `}]}`,
		"checkout inside dir": `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,` + nonce + `,"checkouts":[` + strconvQuote(filepath.Join(abs, "wt")) + `]}]}`,
		"relative checkout":   `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,` + nonce + `,"checkouts":["wt"]}]}`,
		"project dir is path": `{"untracked_schema":1,"folders":[{` + dir + `,"status":"gone",` + times + `,` + nonce + `,"project_dirs":["a/b"]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newClaudeWorld(t)
			path := filepath.Join(w.state, untrackedFile)
			writeFile(t, path, doc)
			f := w.filter()
			err := f.Err()
			if err == nil || !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "\n") {
				t.Fatalf("Err() = %v, want one line naming %s", err, path)
			}
			if strings.Contains(err.Error(), "secret-client") {
				t.Errorf("the error carries a folder name: %v", err)
			}
			if _, uerr := f.Untracked(); uerr == nil || uerr.Error() != err.Error() {
				t.Errorf("Untracked() = %v, want the load error", uerr)
			}
			// Nothing in a refused file governs, and a marker seen meanwhile must not replace it.
			if _, ok := f.Marker(abs); ok {
				t.Error("a refused file still governs a folder")
			}
			f.Marker(repoDir(t, w.home, "git/fin", true))
			if serr := f.Save(); serr == nil || serr.Error() != err.Error() {
				t.Errorf("Save() = %v, want the load error", serr)
			}
			if w.stateBytes() != doc {
				t.Error("a file that could not be loaded was rewritten")
			}
		})
	}
}

// A file the process may not read is the same failure: the mark it holds cannot be honoured.
func TestUnreadableStateFileIsALoadError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file mode that denies reading")
	}
	w := newClaudeWorld(t)
	path := filepath.Join(w.state, untrackedFile)
	writeFile(t, path, `{"untracked_schema": 1, "folders": []}`)
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := w.filter().Err(); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("Err() = %v, want the unreadable file named", err)
	}
}

// A7: a spill file or a subagent sidecar is walked before the transcript of its own session
// (the session's directory sorts ahead of <session>.jsonl), and must not ship on that account.
func TestSidecarsAskedBeforeTheTranscriptAreDropped(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	w.session("p-fin", sidA, fin)
	spill := "projects/p-fin/" + sidA + "/tool-results/toolu_01.txt"
	meta := "projects/p-fin/" + sidA + "/subagents/agent-a1.meta.json"
	writeFile(t, filepath.Join(w.root, spill), "tool output\n")
	writeFile(t, filepath.Join(w.root, meta), `{"toolUseId":"toolu_01"}`)

	for _, rel := range []string{spill, meta} {
		if f := w.filter(); !f.Match(w.transcripts(), candidateFor(w.root, rel)) {
			t.Errorf("%s asked first on a fresh filter was not dropped", rel)
		}
	}
	if d := w.discover(w.filter(), w.transcripts()); len(d.Candidates) != 0 || !d.Ignored {
		t.Errorf("discovery offered %v from a marked folder", relPaths(d))
	}

	// A spill file is tool output: a cwd inside it attributes nothing, not even itself.
	keeper := repoDir(t, w.home, "git/keeper", false)
	w.session("p-keeper", sidB, "")
	forged := "projects/p-keeper/" + sidB + "/tool-results/toolu_02.txt"
	writeSession(t, filepath.Join(w.root, forged), fin)
	if f := w.filter(); f.Match(w.transcripts(), candidateFor(w.root, forged)) || f.CWD(w.transcripts(), candidateFor(w.root, forged)) != "" {
		t.Errorf("a cwd found in tool output attributed the file (keeper is %s)", keeper)
	}
}

// The file is written 0600, byte for byte the same whatever order the markers were met in, and
// only Save writes it: looking never does.
func TestStateFileIsDeterministicPrivateAndWrittenOnlyBySave(t *testing.T) {
	w := newClaudeWorld(t)
	a := repoDir(t, w.home, "git/a", true)
	b := repoDir(t, w.home, "git/b", true)
	path := filepath.Join(w.state, untrackedFile)

	f := w.filter()
	f.Marker(b)
	f.Marker(a)
	if recs, err := f.Untracked(); err != nil || len(recs) != 2 || recs[0].Dir != a {
		t.Fatalf("Untracked() = %+v, %v", recs, err)
	}
	if _, ok := f.Remembered(a); ok {
		t.Error("a marker on disk is not a remembered one")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("looking wrote the state file: %v", err)
	}
	w.save(f)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode %#o, want 0600", info.Mode().Perm())
	}
	first := w.stateBytes()
	if strings.Index(first, a) > strings.Index(first, b) || !strings.HasSuffix(first, "}\n") {
		t.Errorf("records are not sorted by dir:\n%s", first)
	}
	// A plain folder has no remotes, worktrees or project directories, and the file says nothing of them.
	for _, key := range []string{"remotes", "checkouts", "project_dirs", "null"} {
		if strings.Contains(first, key) {
			t.Errorf("an empty %s is written out:\n%s", key, first)
		}
	}

	// The next run meets them the other way round and has nothing to write.
	w.now = w.now.Add(time.Hour)
	f = w.filter()
	f.Marker(a)
	f.Marker(b)
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(w.state, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(w.state, 0o700) })
	}
	w.save(f)
	if w.stateBytes() != first {
		t.Errorf("an unchanged run changed the bytes:\n%s\n%s", first, w.stateBytes())
	}
	if r, _ := w.record(a); len(r.Nonce) != 32 || r.Nonce == mustRecord(t, w, b).Nonce {
		t.Errorf("nonces must be per record and kept: %q", r.Nonce)
	}
}

func mustRecord(t *testing.T, w *claudeWorld, dir string) UntrackedFolder {
	t.Helper()
	r, ok := w.record(dir)
	if !ok {
		t.Fatalf("no record for %s", dir)
	}
	return r
}

// A filter built without a state directory remembers nothing on disk and Save is a no-op.
func TestFilterWithoutAStateDirectoryKeepsNothing(t *testing.T) {
	home := t.TempDir()
	fin := repoDir(t, home, "git/fin", true)
	f := newRepoFilter(testProbe(), false, home)
	if _, ok := f.Marker(fin); !ok {
		t.Fatal("the marker on disk must count")
	}
	if err := f.Save(); err != nil || f.Err() != nil {
		t.Errorf("Save() = %v, Err() = %v", err, f.Err())
	}
	var none *RepoFilter
	if recs, err := none.Untracked(); recs != nil || err != nil || none.Save() != nil || none.Err() != nil {
		t.Error("a nil filter has nothing to report")
	}
}

// A2: a record governs its folder and what lies below it on a separator boundary. A neighbour
// whose name only starts the same way stays tracked, while it exists and after it is deleted too.
func TestNeighbourOfADeletedMarkedFolderIsTracked(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	tools := repoDir(t, w.home, "git/fin-tools", false)
	w.session("p-fin", sidA, fin)
	w.session("p-fin-tools", sidB, filepath.Join(tools, "pkg"))
	f := w.filter()
	w.discover(f, w.transcripts())
	w.save(f)
	w.remove(fin)

	for _, state := range []string{"exists", "is deleted as well"} {
		f = w.filter()
		if got := relPaths(w.discover(f, w.transcripts())); len(got) != 1 || got[0] != "projects/p-fin-tools/"+sidB+".jsonl" {
			t.Errorf("while the neighbour %s: got %v, want its session alone", state, got)
		}
		for _, dir := range []string{tools, filepath.Join(tools, "pkg"), fin + "x"} {
			if p, ok := f.Marker(dir); ok {
				t.Errorf("while the neighbour %s: Marker(%s) = %q, the record of %s reached past its own folder", state, dir, p, fin)
			}
		}
		if _, ok := f.Marker(filepath.Join(fin, "pkg")); !ok {
			t.Errorf("while the neighbour %s: the deleted folder itself is tracked", state)
		}
		w.remove(tools)
	}
}

// A1: a folder that cannot be reached is not a folder that was deleted. With its parent closed
// the recorded folder stays not tracked and its record stays marked, so nothing says folder_gone.
func TestUnreachableFolderIsNotADeletedOne(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that denies search")
	}
	w := newClaudeWorld(t)
	vault := repoDir(t, w.home, "vault", false)
	fin := repoDir(t, w.home, "vault/fin", true)
	w.session("p-fin", sidA, filepath.Join(fin, "pkg"))
	f := w.filter()
	w.discover(f, w.transcripts())
	w.save(f)
	before := w.stateBytes()

	if err := os.Chmod(vault, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(vault, 0o700) })
	if _, err := os.Lstat(fin); err == nil || absent(err) {
		t.Fatalf("the fixture needs a folder whose lstat fails for another reason than absence: %v", err)
	}
	w.now = w.now.Add(time.Hour)
	f = w.filter()
	if d := w.discover(f, w.transcripts()); len(d.Candidates) != 0 || !d.Ignored {
		t.Errorf("a recorded folder that cannot be reached was tracked: %v", relPaths(d))
	}
	if _, ok := f.Remembered(fin); ok {
		t.Error("nothing says the folder was deleted")
	}
	recs, err := f.Untracked()
	if err != nil || len(recs) != 1 || recs[0].Status != FolderMarked || !recs[0].Since.Equal(w.now.Add(-time.Hour)) {
		t.Errorf("records = %+v, %v, want the one record still marked since the first run", recs, err)
	}
	w.save(f)
	if before != w.stateBytes() {
		t.Errorf("an unreachable folder changed the record:\n%s", w.stateBytes())
	}
}

// D1 and A1: the remotes are kept in the state file, so the record of a deleted repository still
// names them. Back with its marker the folder is marked again under the same nonce and first_seen.
func TestDeletedRepositoryKeepsItsRemotesAndComesBackMarked(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, ".git", "config"), "[remote \"origin\"]\n\turl = git@github.com:acme/fin.git\n")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	w.session("p-fin", sidA, fin)
	f := w.filter()
	w.discover(f, w.transcripts())
	w.save(f)
	first := mustRecord(t, w, fin)
	const remotes = `"repository":{"remotes":[{"name":"origin","host":"github.com","path":"acme/fin"}]}`

	w.remove(fin)
	for run := 1; run <= 2; run++ {
		w.now = w.now.Add(time.Hour)
		f = w.filter()
		w.discover(f, w.transcripts())
		w.save(f)
		r := mustRecord(t, w, fin)
		if r.Status != FolderGone || !reflect.DeepEqual(r.Remotes, first.Remotes) || len(r.Remotes) != 1 {
			t.Fatalf("run %d after the repository was deleted: %+v, want gone with the remotes it had", run, r)
		}
		if got := recordBytes(t, w.records(f, "u").Candidates[0]); !strings.Contains(got, remotes+`,"status":"folder_gone"`) {
			t.Errorf("run %d: the uploaded record lost its remotes: %s", run, got)
		}
	}

	repoDir(t, w.home, "git/fin", true)
	w.now = w.now.Add(time.Hour)
	w.save(w.filter())
	if r := mustRecord(t, w, fin); r.Status != FolderMarked || !r.Since.Equal(w.now) || !r.FirstSeen.Equal(first.FirstSeen) || r.Nonce != first.Nonce {
		t.Errorf("back with its marker: %+v, want marked since this run under the first nonce and first_seen", r)
	}
}

// A5: a folder on the way that cannot be listed ends the search of that branch. The memory is
// then of an unknown folder and is sent, which is the documented limit, not a silent drop.
func TestDecodeWalkEndsAtAFolderItCannotList(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that denies listing")
	}
	w := newClaudeWorld(t)
	vault := repoDir(t, w.home, "vault", false)
	fin := repoDir(t, w.home, "vault/fin", true)
	c := candidateFor(w.root, memoryOf(encodeProjectDir(fin)))
	writeFile(t, c.Path, "notes\n")
	if f := w.filter(); f.CWD(w.context(), c) != fin || !f.Match(w.context(), c) {
		t.Fatal("the fixture needs a folder the walk finds while it can be listed")
	}

	if err := os.Chmod(vault, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(vault, 0o700) })
	f := w.filter()
	if got := f.CWD(w.context(), c); got != "" {
		t.Errorf("CWD = %q, want no folder: a branch that cannot be listed proves nothing", got)
	}
	if d := w.discover(f, w.context()); len(d.Candidates) != 1 || d.Ignored || d.Held != 0 {
		t.Errorf("got %v ignored=%v held=%d, want the memory offered as of an unknown folder", relPaths(d), d.Ignored, d.Held)
	}
}

// A6: the session index takes regular files only. A transcript that is a symlink names no
// session, so a snapshot reachable only through it is held, never attributed to the link's folder.
func TestSymlinkedTranscriptNamesNoSession(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	w.session("p-fin", sidA, fin)
	outside := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	writeSession(t, outside, fin)
	if err := os.Symlink(outside, filepath.Join(w.root, "projects", "p-fin", sidB+".jsonl")); err != nil {
		t.Skip("symlinks unavailable")
	}
	writeFile(t, filepath.Join(w.root, historyOf(sidA)), "snapshot\n")
	writeFile(t, filepath.Join(w.root, historyOf(sidB)), "snapshot\n")

	f := w.filter()
	if !f.Match(w.context(), candidateFor(w.root, historyOf(sidA))) {
		t.Fatal("the fixture needs a session the index does find")
	}
	c := candidateFor(w.root, historyOf(sidB))
	if held, _, err := f.Unknown(w.context(), c); !held || err != nil || f.Match(w.context(), c) || f.CWD(w.context(), c) != "" {
		t.Errorf("a session named only by a symlink: held=%v err=%v cwd=%q, want held with no folder", held, err, f.CWD(w.context(), c))
	}
}

// A5: a name is resolved from home when it starts with home's own encoding, else from the root. The
// memory of a path elsewhere must not land on a folder under home that merely ends the same way.
func TestDecodeWalkResolvesOnlyNamesUnderHome(t *testing.T) {
	w := newClaudeWorld(t)
	repoDir(t, w.home, "srv/app", true)
	c := candidateFor(w.root, memoryOf("-srv-app"))
	writeFile(t, c.Path, "notes\n")
	f := w.filter()
	if got := f.CWD(w.context(), c); got != "" || f.Match(w.context(), c) {
		t.Errorf("memory of /srv/app was attributed to %q, a marked folder under home", got)
	}
	if recs, _ := f.Untracked(); len(recs) != 0 {
		t.Errorf("a marker no file was attributed to got on record: %+v", recs)
	}
}

// A command that only looks (doctor, tracking, a preview) sees the records as the disk has them
// now, a folder deleted since the last run included, and writes nothing.
func TestLookingReconcilesInMemoryAndWritesNothing(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	lifted := repoDir(t, w.home, "git/lifted", true)
	w.seen(fin, lifted)
	before := w.stateBytes()
	w.remove(fin)
	w.remove(filepath.Join(lifted, notrajectories))

	w.now = w.now.Add(time.Hour)
	recs, err := w.filter().Untracked()
	if err != nil || len(recs) != 2 || recs[0].Status != FolderGone || recs[1].Status != FolderUnmarked || !recs[0].Since.Equal(w.now) {
		t.Errorf("Untracked() = %+v, %v, want the deleted folder gone and the other unmarked as of now", recs, err)
	}
	if before != w.stateBytes() {
		t.Error("looking rewrote the state file")
	}
}

// A6: a session whose transcript lies in two project directories (resumed from another folder)
// belongs to the marked one if either is, whichever name sorts first.
func TestSessionKnownToTwoProjectsFollowsTheMarkedOne(t *testing.T) {
	for _, encs := range [][2]string{{"p-a-open", "p-z-fin"}, {"p-z-open", "p-a-fin"}} {
		w := newClaudeWorld(t)
		fin := repoDir(t, w.home, "git/fin", true)
		open := repoDir(t, w.home, "git/open", false)
		w.session(encs[0], sidA, open)
		w.session(encs[1], sidA, fin)
		writeFile(t, filepath.Join(w.root, historyOf(sidA)), "snapshot\n")
		writeFile(t, filepath.Join(w.root, todoOf(sidA)), "[]\n")
		f := w.filter()
		if d := w.discover(f, w.context()); len(d.Candidates) != 0 || !d.Ignored || d.Held != 0 {
			t.Errorf("%v: got %v ignored=%v held=%d, want the session's files dropped with the marked folder", encs, relPaths(d), d.Ignored, d.Held)
		}
		w.save(f)
		if r, ok := w.record(fin); !ok || !reflect.DeepEqual(r.ProjectDirs, []string{encs[1]}) {
			t.Errorf("%v: record = %+v found=%v, want the marked folder's own project directory", encs, r, ok)
		}
	}
}

// Two markers, one folder inside the other, both deleted: the nearer one answers, as it did on disk.
func TestTheDeepestRememberedFolderAnswers(t *testing.T) {
	w := newClaudeWorld(t)
	clients := repoDir(t, w.home, "clients", true)
	acme := repoDir(t, w.home, "clients/acme", true)
	w.seen(acme, clients)
	w.remove(clients)
	f := w.filter()
	for dir, want := range map[string]string{filepath.Join(acme, "notes"): acme, acme: acme, filepath.Join(clients, "globex"): clients} {
		if r, ok := f.Remembered(dir); !ok || r.Dir != want {
			t.Errorf("Remembered(%s) = %s, %v, want %s", dir, r.Dir, ok, want)
		}
		if p, ok := f.Marker(dir); !ok || p != MarkerPath(want) {
			t.Errorf("Marker(%s) = %q, %v, want %s", dir, p, ok, MarkerPath(want))
		}
	}
}

// R1: Claude Code plans left the compiled catalog. The Copilot CLI's session plan is another
// source and stays collected.
func TestPlansLeftTheClaudeCodeCatalogOnly(t *testing.T) {
	catalog, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx, ok := catalog.Source(claudeContext)
	if !ok || !reflect.DeepEqual(ctx.Include, []string{"projects/**/memory/**", "todos/**", "file-history/**"}) {
		t.Errorf("%s includes %v, want memory, todos and file-history alone", claudeContext, ctx.Include)
	}
	if strings.Contains(ctx.Description, "plans") {
		t.Errorf("the description still promises plans: %s", ctx.Description)
	}
	copilot, ok := catalog.Source("copilot-cli-context")
	if !ok || !slices.Contains(copilot.Include, "session-state/*/plan.md") {
		t.Errorf("copilot-cli-context includes %v, want its session plan kept", copilot.Include)
	}
}

// A marked folder outside home is resolved by name from the filesystem root, as one under home is.
func TestDecodeWalkResolvesAFolderOutsideHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("on Windows only names under home are resolved")
	}
	w := newClaudeWorld(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	acme := repoDir(t, base, "code/acme", true)
	c := candidateFor(w.root, memoryOf(encodeProjectDir(acme)))
	writeFile(t, c.Path, "notes\n")
	f := w.filter()
	if got := f.CWD(w.context(), c); got != acme {
		t.Fatalf("CWD = %q, want %s", got, acme)
	}
	if d := w.discover(f, w.context()); len(d.Candidates) != 0 || !d.Ignored {
		t.Errorf("memory of a marked folder outside home was offered: %v", relPaths(d))
	}
}

// Sessions record the physical folder, so a home spelled through a symlink is resolved too. The
// parent that cannot be listed leaves the resolved home as the only start that reaches the folder.
func TestDecodeWalkResolvesUnderASymlinkedHome(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a symlink and a directory mode that denies listing")
	}
	w := newClaudeWorld(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	vault := repoDir(t, base, "vault", false)
	real := repoDir(t, vault, "home/j", false)
	acme := repoDir(t, real, "code/acme", true)
	w.home = filepath.Join(t.TempDir(), "j")
	if err := os.Symlink(real, w.home); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(vault, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(vault, 0o700) })
	c := candidateFor(w.root, memoryOf(encodeProjectDir(acme)))
	writeFile(t, c.Path, "notes\n")
	f := w.filter()
	if got := f.CWD(w.context(), c); got != acme || !f.Match(w.context(), c) {
		t.Errorf("CWD = %q, want %s and its marker to answer", got, acme)
	}
}

// A cwd that is not absolute on this system names no folder. It must not be looked up against
// the process's working directory, and it must not put a record on file that the next run refuses.
func TestRelativeCWDAttributesToNoFolder(t *testing.T) {
	w := newClaudeWorld(t)
	t.Chdir(repoDir(t, w.home, "marked", true))
	for i, cwd := range []string{"proj/sub", "rel", `C:rel\proj`} {
		w.session("p-"+string(rune('a'+i)), sidA, cwd)
	}
	f := w.filter()
	if d := w.discover(f, w.transcripts()); len(d.Candidates) != 3 || d.Ignored {
		t.Errorf("got %v ignored=%v, want the three sessions offered", relPaths(d), d.Ignored)
	}
	w.save(f)
	if _, err := os.Lstat(filepath.Join(w.state, untrackedFile)); !os.IsNotExist(err) {
		t.Errorf("a state file was written for a folder nobody named: %v\n%s", err, w.stateBytes())
	}
}

// Whatever a run can observe, in whatever spelling the folder is asked about, Save writes a file
// the next run loads.
func TestEveryObservedRecordLoadsAgain(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	writeFile(t, filepath.Join(fin, ".git", "config"), "[remote \"origin\"]\n\turl = git@github.com:acme/fin.git\n")
	sub := repoDir(t, w.home, "git/fin/internal/db", false)
	nested := writeWorktree(t, fin, filepath.Join(fin, ".claude", "worktrees"), "nested")
	writeFile(t, filepath.Join(nested, notrajectories), "")
	stray := writeWorktree(t, fin, filepath.Join(w.home, "wt"), "stray")
	notes := repoDir(t, w.home, "notes (2026) żółw", true)
	t.Chdir(notes)
	w.session("-odd name.with dots", sidA, notes+string(filepath.Separator))
	w.leftovers(encodeProjectDir(sub), sidB)

	sep := string(filepath.Separator)
	f := w.filter()
	w.discover(f, w.transcripts())
	w.discover(f, w.context())
	for _, dir := range []string{fin, fin + sep, sub + sep + ".", nested, stray, filepath.Join(stray, "pkg"), notes + sep + ".." + sep + filepath.Base(notes),
		"", ".", "rel", "rel" + sep + "sub", ".." + sep + filepath.Base(notes)} {
		f.Marker(dir)
	}
	w.save(f)
	u := loadUntracked(w.state)
	if u.err != nil {
		t.Fatalf("the file this run wrote does not load: %v\n%s", u.err, w.stateBytes())
	}
	if len(u.folders) != 2 || u.folders[fin] == nil || u.folders[notes] == nil {
		t.Errorf("records %s, want the repository and the plain folder under their clean paths", w.stateBytes())
	}
}

// Save never writes a document the loader would refuse: it fails, naming the file, and leaves
// what is on disk alone.
func TestSaveRefusesARecordTheLoaderWouldReject(t *testing.T) {
	w := newClaudeWorld(t)
	f := w.seen(repoDir(t, w.home, "git/fin", true))
	before := w.stateBytes()
	f.mem.folders["rel"] = &UntrackedFolder{Dir: "rel", Status: FolderMarked, Since: w.now, FirstSeen: w.now, Nonce: strings.Repeat("ab", 16)}
	path := filepath.Join(w.state, untrackedFile)
	if err := f.Save(); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "dir is not an absolute, cleaned path") {
		t.Errorf("Save = %v, want an error naming %s and the field", err, path)
	}
	if got := w.stateBytes(); got != before {
		t.Errorf("the file changed:\n%s", got)
	}
}

// Two folders whose paths encode alike share one project directory. Each session's transcript,
// file-history and todos follow that session's own folder, whichever transcript sorts first.
func TestFoldersSharingAProjectDirectoryAreToldApartBySession(t *testing.T) {
	for _, markedFirst := range []bool{false, true} {
		w := newClaudeWorld(t)
		open := gitRepo(t, w.home, "work/a-b")
		closed := gitRepo(t, w.home, "work/a/b")
		writeFile(t, filepath.Join(closed, notrajectories), "")
		enc := encodeProjectDir(open)
		if enc != encodeProjectDir(closed) {
			t.Fatal("the fixture needs two folders with one encoded name")
		}
		openSid, closedSid := sidA, sidB
		if markedFirst {
			openSid, closedSid = sidB, sidA
		}
		w.session(enc, openSid, open)
		w.session(enc, closedSid, closed)
		w.leftovers(enc, openSid)
		w.leftovers(enc, closedSid)
		for _, sid := range []string{openSid, closedSid} {
			writeFile(t, filepath.Join(w.root, "projects", enc, sid, "tool-results", "x.txt"), "out")
		}

		f := w.filter()
		if got, want := relPaths(w.discover(f, w.transcripts())), []string{"projects/" + enc + "/" + openSid + ".jsonl", "projects/" + enc + "/" + openSid + "/tool-results/x.txt"}; !slices.Equal(got, want) {
			t.Errorf("markedFirst=%v: transcripts %v, want %v", markedFirst, got, want)
		}
		got := relPaths(w.discover(f, w.context()))
		for _, rel := range []string{historyOf(openSid), todoOf(openSid)} {
			if !slices.Contains(got, rel) {
				t.Errorf("markedFirst=%v: %s of the tracked folder was not offered: %v", markedFirst, rel, got)
			}
		}
		for _, rel := range []string{historyOf(closedSid), todoOf(closedSid)} {
			if slices.Contains(got, rel) {
				t.Errorf("markedFirst=%v: %s of the marked folder was offered", markedFirst, rel)
			}
		}
	}
}

// D3 at a worktree's old path: with the repository deleted, a folder that exists there answers
// for itself unless it is still a worktree of that repository.
func TestFolderAtAReusedWorktreePathAnswersForItself(t *testing.T) {
	w := newClaudeWorld(t)
	fin := gitRepo(t, w.home, "git/fin")
	writeFile(t, filepath.Join(fin, notrajectories), "")
	stray := writeWorktree(t, fin, filepath.Join(w.home, "wt"), "stray")
	w.seen(stray)
	w.remove(stray)
	w.remove(fin)
	if _, ok := w.filter().Marker(stray); !ok {
		t.Fatal("the removed worktree of a deleted marked repository is tracked")
	}

	repoDir(t, w.home, "wt/stray/pkg", false)
	for _, dir := range []string{stray, filepath.Join(stray, "pkg")} {
		if at, ok := w.filter().Marker(dir); ok {
			t.Errorf("Marker(%s) = %s: a new folder with no marker is tracked", dir, at)
		}
	}
	writeFile(t, filepath.Join(stray, ".git"), "gitdir: "+filepath.Join(fin, ".git", "worktrees", "stray")+"\n")
	if _, ok := w.filter().Marker(filepath.Join(stray, "pkg")); !ok {
		t.Error("a worktree left behind by the deleted repository is tracked")
	}
}

// A project whose transcripts name no folder is asked once per run, not once per file of it.
func TestProjectThatNamesNoFolderIsAskedOnce(t *testing.T) {
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", false)
	w.session("p-quiet", sidA, "")
	f := w.filter()
	if got := f.projectHead(w.root, "p-quiet"); got != "" {
		t.Fatalf("projectHead = %q", got)
	}
	w.session("p-quiet", sidB, fin)
	if got := f.projectHead(w.root, "p-quiet"); got != "" {
		t.Errorf("projectHead = %q: the project was listed again within one run", got)
	}
	// A subagent transcript that does name the folder still speaks for its project.
	agent := "projects/p-quiet/" + sidA + "/subagents/agent-a1.jsonl"
	writeSession(t, filepath.Join(w.root, agent), fin)
	if got := f.CWD(w.transcripts(), candidateFor(w.root, agent)); got != fin || f.projectHead(w.root, "p-quiet") != fin {
		t.Errorf("CWD = %q and projectHead = %q, want %s for both", got, f.projectHead(w.root, "p-quiet"), fin)
	}
}

// A project directory name the loader would refuse is not recorded, so it cannot stop every run at Save.
func TestProjectNameTheLoaderRefusesIsNotRecorded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a backslash cannot be part of a directory name")
	}
	w := newClaudeWorld(t)
	fin := repoDir(t, w.home, "git/fin", true)
	w.session(`we\ird`, sidA, fin)
	f := w.filter()
	if d := w.discover(f, w.transcripts()); len(d.Candidates) != 0 || !d.Ignored {
		t.Errorf("the session of a marked folder was offered: %v", relPaths(d))
	}
	w.save(f)
	if r := mustRecord(t, w, fin); len(r.ProjectDirs) != 0 {
		t.Errorf("project_dirs = %q, want none", r.ProjectDirs)
	}
}
