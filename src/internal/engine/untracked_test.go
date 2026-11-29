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

// trackingFixture is a fixture whose runs build the catalog's filter over the fixture's state
// directory, as the app does for every flush.
func trackingFixture(t *testing.T) (*fixture, func(*engine.Options)) {
	t.Helper()
	f := newFixture(t)
	t.Setenv("HOME", f.home)
	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	return f, func(o *engine.Options) { o.Plan.Ignore = catalog.RepoFilter(f.stateDir) }
}

func session(cwd string) string { return `{"type":"user","cwd":` + jsonString(cwd) + "}\n" }

// A preview remembers nothing. A real run writes the mark after discovery and before the first
// object of that source goes out, so a crash in between cannot leave the mark unrecorded.
func TestRunRemembersAMarkedFolderBeforeItShips(t *testing.T) {
	f, withFilter := trackingFixture(t)
	fin := filepath.Join(f.home, "work", "fin")
	writeFile(t, filepath.Join(fin, ".notrajectories"), nil)
	f.writeTranscript("p-fin/s.jsonl", session(fin))
	f.writeTranscript("p-open/s.jsonl", session(filepath.Join(f.home, "work", "open")))
	state := filepath.Join(f.stateDir, "untracked.json")

	o := f.opts()
	withFilter(&o)
	o.DryRun = true
	if _, err := engine.Run(context.Background(), f.store, o); err != nil {
		t.Fatalf("preview: %v", err)
	}
	if _, err := os.Lstat(state); !os.IsNotExist(err) {
		t.Fatalf("a preview wrote %s: %v", state, err)
	}

	recordedAtUpload := false
	f.port.verdict = func(int, int, engine.PreparedObject) error {
		raw, _ := os.ReadFile(state)
		recordedAtUpload = strings.Contains(string(raw), jsonString(fin)) && strings.Contains(string(raw), `"status": "marked"`)
		return nil
	}
	rep := f.runWith(withFilter)
	if rep.Shipped != 1 || len(f.port.keys()) != 1 {
		t.Fatalf("shipped %d, want only the tracked folder's session", rep.Shipped)
	}
	if !recordedAtUpload {
		t.Error("the first upload went out before the mark was on record")
	}
	if m, _ := f.plaintext(f.port.keys()[0]); !strings.Contains(m.NativePath, "p-open") {
		t.Errorf("the marked folder's session shipped: %s", m.NativePath)
	}
}

// A state file that cannot be used stops a real run and a preview alike with one line naming it;
// nothing is collected, and the file is left exactly as it was.
func TestRunStopsOnAnUnusableUntrackedFile(t *testing.T) {
	f, withFilter := trackingFixture(t)
	f.writeTranscript("p-open/s.jsonl", session(filepath.Join(f.home, "work", "open")))
	state := filepath.Join(f.stateDir, "untracked.json")
	const garbage = `{"untracked_schema": 1, "folders": [{"dir": "relative"`
	writeFile(t, state, []byte(garbage))

	for _, dryRun := range []bool{false, true} {
		o := f.opts()
		withFilter(&o)
		o.DryRun = dryRun
		rep, err := engine.Run(context.Background(), f.store, o)
		if err == nil || !strings.Contains(err.Error(), state) || strings.Contains(err.Error(), "\n") {
			t.Fatalf("dryRun=%v: err = %v, want one line naming %s", dryRun, err, state)
		}
		if rep.Shipped != 0 || len(rep.Sources) != 0 || len(f.port.keys()) != 0 {
			t.Errorf("dryRun=%v: the run went on to collect: %+v", dryRun, rep)
		}
	}
	if string(readFile(t, state)) != garbage {
		t.Error("the unusable file was rewritten")
	}
}

// Files held back for want of a folder are counted on the source's outcome and audited as one
// line that names none of them; without a filter nothing is held.
func TestHeldFilesAreCountedAndAuditedOnce(t *testing.T) {
	f, withFilter := trackingFixture(t)
	root := filepath.Join(f.home, ".claude")
	for _, name := range []string{"a@v1", "b@v1"} {
		writeFile(t, filepath.Join(root, "file-history", canaryUUID, name), []byte("snapshot\n"))
	}
	writeFile(t, filepath.Join(root, "projects", "-work-api", "memory", "notes.md"), []byte("# Notes\n"))
	f.eff = f.effective([]sources.Resolved{{
		Source: sources.Source{
			ID: "claude-code-context", Family: "claude-code", Gather: "file_glob", ArtifactClass: "context",
			Include: []string{"projects/**/memory/**", "file-history/**"}, Sniff: &sources.Sniff{Kind: "none"},
		},
		Root: root, Enabled: true, SpecFingerprint: strings.Repeat("b", 64),
	}})

	rep := f.runWith(withFilter)
	for _, so := range rep.Sources {
		want := 0
		if so.SourceID == "claude-code-context" {
			want = 2
			if len(so.Files) != 1 || !strings.HasSuffix(so.Files[0].RelPath, "notes.md") {
				t.Errorf("context files decided: %+v, want the memory file alone", so.Files)
			}
		}
		if so.Held != want {
			t.Errorf("%s: held %d, want %d", so.SourceID, so.Held, want)
		}
	}
	entries, err := auditlog.Tail(f.log.Path(), 100)
	if err != nil {
		t.Fatal(err)
	}
	lines := 0
	for _, e := range entries {
		if !strings.Contains(e.Reason, "held back") {
			continue
		}
		lines++
		if e.SourceID != "claude-code-context" || e.File != "" || !strings.Contains(e.Reason, "2 file(s)") || strings.Contains(e.Reason, canaryUUID) {
			t.Errorf("audit line %+v, want the source and a count, no file", e)
		}
	}
	if lines != 1 {
		t.Errorf("%d audit lines about held files, want 1", lines)
	}

	if rep := f.run(); rep.Shipped != 2 {
		t.Errorf("without a filter nothing is held: shipped %d, want the two snapshots", rep.Shipped)
	}
}

// Now that a context file is attributed to its folder, its manifest names the repository the way
// its session's transcript does. New metadata on these objects, pinned on purpose.
func TestContextFileManifestNamesItsRepository(t *testing.T) {
	f, withFilter := trackingFixture(t)
	repo := filepath.Join(f.home, "work", "api")
	writeFile(t, filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\n\turl = git@github.com:Acme/api.git\n"))
	f.writeTranscript("p-api/"+canaryUUID+".jsonl", session(repo))
	root := filepath.Join(f.home, ".claude")
	writeFile(t, filepath.Join(root, "projects", "p-api", "memory", "notes.md"), []byte("# Notes\n"))
	writeFile(t, filepath.Join(root, "file-history", canaryUUID, "a@v1"), []byte("snapshot\n"))
	f.eff = f.effective([]sources.Resolved{{
		Source: sources.Source{
			ID: "claude-code-context", Family: "claude-code", Gather: "file_glob", ArtifactClass: "context",
			Include: []string{"projects/**/memory/**", "file-history/**"}, Sniff: &sources.Sniff{Kind: "none"},
		},
		Root: root, Enabled: true, SpecFingerprint: strings.Repeat("b", 64),
	}})

	f.runWith(withFilter)
	want := []formats.Remote{{Name: "origin", Host: "github.com", Path: "Acme/api"}}
	seen := 0
	for _, k := range f.port.keys() {
		m, _ := f.plaintext(k)
		if m.SourceID != "claude-code-context" {
			continue
		}
		seen++
		if m.Repository == nil || !reflect.DeepEqual(m.Repository.Remotes, want) {
			t.Errorf("%s: repository %+v, want the session's", m.NativePath, m.Repository)
		}
	}
	if seen != 2 {
		t.Errorf("%d context objects, want the memory file and the snapshot", seen)
	}
}

// A mark that cannot be put on record stops the run with the file named, before anything is
// sent: the run that honours a mark has to be the one that remembers it.
func TestRunStopsWhenTheMarkCannotBeRecorded(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that denies writing")
	}
	f, withFilter := trackingFixture(t)
	fin := filepath.Join(f.home, "work", "fin")
	writeFile(t, filepath.Join(fin, ".notrajectories"), nil)
	f.writeTranscript("p-fin/s.jsonl", session(fin))
	f.writeTranscript("p-open/s.jsonl", session(filepath.Join(f.home, "work", "open")))
	state := filepath.Join(f.stateDir, "untracked.json")
	if err := os.Chmod(f.stateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.stateDir, 0o700) })

	o := f.opts()
	withFilter(&o)
	rep, err := engine.Run(context.Background(), f.store, o)
	if err == nil || !strings.Contains(err.Error(), state) {
		t.Fatalf("err = %v, want the run stopped naming %s", err, state)
	}
	if rep.Shipped != 0 || len(f.port.keys()) != 0 {
		t.Errorf("shipped %d from a run that could not record the mark", rep.Shipped)
	}
	if _, err := os.Lstat(state); !os.IsNotExist(err) {
		t.Errorf("the fixture should have kept the file from being written: %v", err)
	}
}
