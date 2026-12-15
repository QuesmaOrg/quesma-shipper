package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/QuesmaOrg/quesma-shipper/internal/engine"
	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/platform/auditlog"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

// trackingFixture is a fixture whose runs build the catalog's filter from the folders the open
// store remembers, as the app does for every flush.
func trackingFixture(t *testing.T) (*fixture, func(*engine.Options)) {
	t.Helper()
	f := newFixture(t)
	t.Setenv("HOME", f.home)
	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	return f, func(o *engine.Options) { o.Plan.Ignore = catalog.RepoFilter(f.store.Untracked()) }
}

func session(cwd string) string { return `{"type":"user","cwd":` + jsonString(cwd) + "}\n" }

// markedRepo is a checkout under home with a remote, the marker and a session run in it.
func (f *fixture) markedRepo(rel, remote string) string {
	f.t.Helper()
	dir := filepath.Join(f.home, filepath.FromSlash(rel))
	writeFile(f.t, filepath.Join(dir, ".git", "config"), []byte("[remote \"origin\"]\n\turl = "+remote+"\n"))
	writeFile(f.t, filepath.Join(dir, ".notrajectories"), nil)
	f.writeTranscript("p-"+strings.ReplaceAll(rel, "/", "-")+"/s.jsonl", session(dir))
	return dir
}

// R3: a preview remembers nothing. A real run writes the mark after discovery and before the first
// object of that source goes out, so a crash in between cannot leave the mark unrecorded. An idle
// run after it rewrites nothing.
func TestRunRemembersAMarkedFolderBeforeItShips(t *testing.T) {
	f, withFilter := trackingFixture(t)
	fin := f.markedRepo("work/fin", "git@github.com:acme/fin.git")
	f.writeTranscript("p-open/s.jsonl", session(filepath.Join(f.home, "work", "open")))
	state := filepath.Join(f.stateDir, engine.FileName)
	preview := func() {
		t.Helper()
		o := f.opts()
		withFilter(&o)
		o.DryRun = true
		if _, err := engine.Run(context.Background(), f.store, o); err != nil {
			t.Fatalf("preview: %v", err)
		}
	}
	preview()
	if _, err := os.Lstat(state); !os.IsNotExist(err) {
		t.Fatalf("a preview wrote %s: %v", state, err)
	}

	recordedAtUpload := false
	f.port.verdict = func(int, int, engine.PreparedObject) error {
		raw, _ := os.ReadFile(state)
		recordedAtUpload = strings.Contains(string(raw), jsonString(fin)) && strings.Contains(string(raw), `"status": "marked"`)
		return nil
	}
	if rep := f.runWith(withFilter); rep.Shipped != 1 || len(f.port.keys()) != 1 || !recordedAtUpload {
		t.Fatalf("shipped %d with the mark on record at the first upload = %v, want only the tracked folder's session", rep.Shipped, recordedAtUpload)
	}
	if m, _ := f.plaintext(f.port.keys()[0]); !strings.Contains(m.NativePath, "p-open") {
		t.Errorf("the marked folder's session shipped: %s", m.NativePath)
	}

	before, stat := readFile(t, state), statMTime(t, state)
	f.reopen()
	if rep := f.runWith(withFilter); rep.Shipped != 0 || string(readFile(t, state)) != string(before) || !statMTime(t, state).Equal(stat) {
		t.Errorf("an idle run shipped %d or rewrote fingerprints.json", rep.Shipped)
	}
}

// A mark that cannot be put on record stops the run with the file named, before anything is
// sent: the run that honours a mark has to be the one that remembers it.
func TestRunStopsWhenTheMarkCannotBeRecorded(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that denies writing")
	}
	f, withFilter := trackingFixture(t)
	f.writeTranscript("p-open/s.jsonl", session(filepath.Join(f.home, "work", "open")))
	f.runWith(withFilter)
	f.markedRepo("work/fin", "git@github.com:acme/fin.git")
	f.writeTranscript("p-open/later.jsonl", session(filepath.Join(f.home, "work", "open")))
	state := filepath.Join(f.stateDir, engine.FileName)
	before := readFile(t, state)
	if err := os.Chmod(f.stateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.stateDir, 0o700) })

	o := f.opts()
	withFilter(&o)
	rep, err := engine.Run(context.Background(), f.store, o)
	if err == nil || !strings.Contains(err.Error(), state) || rep.Shipped != 0 || len(f.port.keys()) != 1 {
		t.Fatalf("err = %v with %d shipped, want the run stopped naming %s before anything is sent", err, rep.Shipped, state)
	}
	if string(readFile(t, state)) != string(before) {
		t.Error("the fixture should have kept the file from being written")
	}
}

// D2: files held back for want of a folder are counted on the source's outcome and audited as one
// line that names none of them. A context file whose folder is
// known names the repository in its manifest the way its session's transcript does.
func TestHeldFilesAreCountedAndContextFilesNameTheirRepository(t *testing.T) {
	const known = "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0009"
	f, withFilter := trackingFixture(t)
	root := filepath.Join(f.home, ".claude")
	f.eff = f.effective([]sources.Resolved{{
		Source: sources.Source{
			ID: "claude-code-context", Family: "claude-code", Gather: "file_glob", ArtifactClass: "context",
			Include: []string{"projects/**/memory/**", "file-history/**"}, Sniff: &sources.Sniff{Kind: "none"},
		},
		Root: root, Enabled: true, SpecFingerprint: strings.Repeat("b", 64),
	}})
	repo := filepath.Join(f.home, "work", "api")
	writeFile(t, filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\n\turl = git@github.com:Acme/api.git\n"))
	f.writeTranscript("p-api/"+known+".jsonl", session(repo))
	for _, rel := range []string{"projects/p-api/memory/notes.md", "file-history/" + known + "/a@v1", "file-history/" + canaryUUID + "/a@v1", "file-history/" + canaryUUID + "/b@v1"} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(rel)), []byte("snapshot\n"))
	}

	rep := f.runWith(withFilter)
	for _, so := range rep.Sources {
		if want := map[string]int{"claude-code-context": 2}[so.SourceID]; so.Held != want {
			t.Errorf("%s: held %d, want %d", so.SourceID, so.Held, want)
		}
	}
	seen := 0
	for _, k := range f.port.keys() {
		if m, _ := f.plaintext(k); m.SourceID == "claude-code-context" {
			seen++
			if m.Repository == nil || !reflect.DeepEqual(m.Repository.Remotes, []formats.Remote{{Name: "origin", Host: "github.com", Path: "Acme/api"}}) {
				t.Errorf("%s: repository %+v, want the session's", m.NativePath, m.Repository)
			}
		}
	}
	if seen != 2 {
		t.Errorf("%d context objects, want the known session's memory file and snapshot", seen)
	}
	entries, err := auditlog.Tail(f.log.Path(), 100)
	if err != nil {
		t.Fatal(err)
	}
	lines := 0
	for _, e := range entries {
		if strings.Contains(e.Reason, "held back") {
			lines++
			if e.SourceID != "claude-code-context" || e.File != "" || !strings.Contains(e.Reason, "2 file(s)") || strings.Contains(e.Reason, canaryUUID) {
				t.Errorf("audit line %+v, want the source and a count, no file", e)
			}
		}
	}
	if lines != 1 {
		t.Errorf("%d audit lines about held files, want 1", lines)
	}
}

// The record draws on max_files_per_run like any file: a backlog that spends the budget leaves it for the next run.
func TestRecordCountsAgainstTheFileBudget(t *testing.T) {
	f, withFilter := trackingFixture(t)
	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	s, _ := catalog.Source(sources.UntrackedSourceID)
	f.eff = f.effective([]sources.Resolved{{Source: s, Enabled: true, SpecFingerprint: sources.SpecFingerprint(s)}})
	f.eff.MaxFilesPerRun = 1
	f.markedRepo("git/fin", "git@github.com:acme/fin.git")
	f.writeTranscript("p-open/s.jsonl", session(filepath.Join(f.home, "work", "open")))
	records := func() (n int) {
		for _, k := range f.port.keys() {
			if m, _ := f.plaintext(k); m.SourceID == sources.UntrackedSourceID {
				n++
			}
		}
		return n
	}
	if rep := f.runWith(withFilter); rep.Shipped != 1 || !rep.Truncated || records() != 0 {
		t.Fatalf("shipped %d (truncated %v) with %d records, want the budget of one spent on the session", rep.Shipped, rep.Truncated, records())
	}
	if rep := f.runWith(withFilter); rep.Shipped != 1 || rep.Truncated || records() != 1 {
		t.Errorf("the next run shipped %d (truncated %v) with %d records, want the record", rep.Shipped, rep.Truncated, records())
	}
}
