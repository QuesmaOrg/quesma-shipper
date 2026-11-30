package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/engine"
	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/platform/auditlog"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
	"github.com/QuesmaOrg/quesma-shipper/internal/transforms"
)

// trackingFixture is a fixture whose runs build the catalog's filter from the folders the open
// store remembers, as the app does for every flush. With record set the plan ends with the
// catalog's own shipper-untracked source.
func trackingFixture(t *testing.T, record bool) (*fixture, func(*engine.Options)) {
	t.Helper()
	f := newFixture(t)
	t.Setenv("HOME", f.home)
	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := catalog.Source(sources.UntrackedSourceID); record {
		f.eff = f.effective([]sources.Resolved{{Source: s, Enabled: true, SpecFingerprint: sources.SpecFingerprint(s)}})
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

// shippedRecord is one uploaded line, decoded strictly: a field the record should not have fails.
type shippedRecord struct {
	key      string
	manifest transforms.Manifest
	payload  string
	Record   string `json:"record"`
	Version  int    `json:"version"`
	Folder   string `json:"folder"`
	Remotes  *struct {
		Remotes []formats.Remote `json:"remotes"`
	} `json:"repository"`
	Status    string `json:"status"`
	Since     string `json:"since"`
	FirstSeen string `json:"first_seen"`
	Nonce     string `json:"nonce"`
}

// shippedRecords opens every object of the record source, keyed by the folder it is about.
func (f *fixture) shippedRecords() map[string]shippedRecord {
	f.t.Helper()
	out := map[string]shippedRecord{}
	for _, key := range f.port.keys() {
		m, payload := f.plaintext(key)
		if m.SourceID != sources.UntrackedSourceID {
			continue
		}
		rec := shippedRecord{key: key, manifest: m, payload: payload}
		dec := json.NewDecoder(strings.NewReader(payload))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil || !strings.HasSuffix(payload, "\n") || strings.Count(payload, "\n") != 1 {
			f.t.Fatalf("%s is not one record line: %v\n%s", key, err, payload)
		}
		out[strings.ReplaceAll(rec.Folder, formats.UserPlaceholder, engine.UsernameFromStateDir(f.stateDir))] = rec
	}
	return out
}

func mtimeOf(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

func outcomeOf(rep engine.Report, sourceID string) engine.SourceOutcome {
	for _, so := range rep.Sources {
		if so.SourceID == sourceID {
			return so
		}
	}
	return engine.SourceOutcome{}
}

// R3: a preview remembers nothing. A real run writes the mark after discovery and before the first
// object of that source goes out, so a crash in between cannot leave the mark unrecorded. Deleted,
// the folder stays not tracked from fingerprints.json alone, run after run with nothing rewritten.
func TestRunRemembersAMarkedFolderBeforeItShips(t *testing.T) {
	f, withFilter := trackingFixture(t, false)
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

	if err := os.RemoveAll(fin); err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 3; run++ {
		before := readFile(t, state)
		f.reopen()
		if run == 3 {
			preview()
		} else if rep := f.runWith(withFilter); rep.Shipped != 0 {
			t.Fatalf("run %d after the folder was deleted shipped %d", run, rep.Shipped)
		}
		if raw := readFile(t, state); !strings.Contains(string(raw), `"status": "gone"`) || len(f.port.keys()) != 1 {
			t.Fatalf("run %d: the deleted folder is not on record, or its session went out:\n%s", run, raw)
		} else if run > 1 && string(raw) != string(before) {
			t.Errorf("run %d rewrote fingerprints.json with nothing changed", run)
		}
	}
}

// A mark that cannot be put on record stops the run with the file named, before anything is
// sent: the run that honours a mark has to be the one that remembers it.
func TestRunStopsWhenTheMarkCannotBeRecorded(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that denies writing")
	}
	f, withFilter := trackingFixture(t, false)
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
// line that names none of them; without a filter nothing is held. A context file whose folder is
// known names the repository in its manifest the way its session's transcript does.
func TestHeldFilesAreCountedAndContextFilesNameTheirRepository(t *testing.T) {
	const known = "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0009"
	f, withFilter := trackingFixture(t, false)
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
	if rep := f.run(); lines != 1 || rep.Shipped != 2 {
		t.Errorf("%d audit lines about held files, want 1; without a filter %d shipped, want the two snapshots", lines, rep.Shipped)
	}
}

// T3: the object follows the folder on its one key. An idle run tells every record by its stat
// and writes nothing. The folder deleted is sent once as folder_gone, a remote swapped for one
// of the same length (same size, same since) is sent once more, the marker removed sends nothing
// more about the folder, and after that nothing again.
func TestRecordIsRewrittenOnItsKeyWhenTheFolderChanges(t *testing.T) {
	f, withFilter := trackingFixture(t, true)
	fin := f.markedRepo("git/fin", "git@github.com:acme/fin.git")
	notes := f.markedRepo("notes", "git@github.com:acme/notes.git")
	swap := f.markedRepo("git/swap", "git@github.com:acme/fin.git")
	// A preview shows the records it would send and sends nothing.
	o := f.opts()
	withFilter(&o)
	o.DryRun = true
	if rep, err := engine.Run(context.Background(), f.store, o); err != nil || len(outcomeOf(rep, sources.UntrackedSourceID).Files) != 3 || len(f.port.keys()) != 0 {
		t.Fatalf("preview: %v with %d objects stored, want three records that would ship", err, len(f.port.keys()))
	}
	f.runWith(withFilter)
	first := f.shippedRecords()
	fingerprints := filepath.Join(f.stateDir, engine.FileName)
	before, stat := readFile(t, fingerprints), mtimeOf(t, fingerprints)
	rep := f.runWith(withFilter)
	so := outcomeOf(rep, sources.UntrackedSourceID)
	if len(first) != 3 || rep.Shipped != 0 || len(so.Files) != 3 || string(readFile(t, fingerprints)) != string(before) || !mtimeOf(t, fingerprints).Equal(stat) {
		t.Fatalf("an idle run over %d records shipped %d and decided %d, or rewrote fingerprints.json", len(first), rep.Shipped, len(so.Files))
	}
	for _, fo := range so.Files {
		if fo.Decision != "unchanged" || fo.Reason != "size and mtime unchanged" {
			t.Errorf("%s: %s (%s), want it told by its stat", fo.RelPath, fo.Decision, fo.Reason)
		}
	}

	if err := os.Remove(filepath.Join(fin, ".notrajectories")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(notes); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(swap, ".git", "config"), []byte("[remote \"origin\"]\n\turl = git@gitlab.com:acme/fib.git\n"))
	rep = f.runWith(withFilter)
	second := f.shippedRecords()
	for folder, want := range map[string]struct {
		status, host string
		versions     int
	}{fin: {"marked", "github.com", 1}, notes: {"folder_gone", "github.com", 2}, swap: {"marked", "gitlab.com", 2}} {
		was, now := first[folder], second[folder]
		if now.Status != want.status || now.key != was.key || now.Nonce != was.Nonce || now.FirstSeen != was.FirstSeen || now.Remotes.Remotes[0].Host != want.host {
			t.Errorf("%s: %s on %s, want %s naming %s on the first key %s with the same nonce", folder, now.payload, now.key, want.status, want.host, was.key)
		}
		if obj, _ := f.port.get(now.key); obj.Versions != want.versions {
			t.Errorf("%s: %d versions, want %d", folder, obj.Versions, want.versions)
		}
	}
	if now, was := second[swap], first[swap]; len(now.payload) != len(was.payload) || now.Since != was.Since {
		t.Fatalf("the fixture needs a remote change that keeps the size and since:\n%s%s", was.payload, now.payload)
	}
	// The folder tracked again sends its session, the deleted one's stays out.
	if rep.Shipped != 3 || len(second) != 3 {
		t.Errorf("shipped %d with %d records, want the unmarked folder's session and the two changed records", rep.Shipped, len(second))
	}
	f.port.reset()
	if rep := f.runWith(withFilter); rep.Shipped != 0 || f.port.putCount() != 0 {
		t.Errorf("a third run shipped %d", rep.Shipped)
	}
}

// A10: the record is outside max_files_per_run. A backlog that uses the whole budget still
// lets it out, and it takes nothing from the budget it does not use.
func TestRecordIsNotHeldBackByTheFileBudget(t *testing.T) {
	f, withFilter := trackingFixture(t, true)
	f.markedRepo("git/fin", "git@github.com:acme/fin.git")
	for i := range 3 {
		f.writeTranscript(fmt.Sprintf("p-open/s%d.jsonl", i), session(filepath.Join(f.home, "work", "open")))
	}
	f.eff.MaxFilesPerRun = 1

	rep := f.runWith(withFilter)
	transcripts := outcomeOf(rep, "claude-code-transcripts")
	if len(transcripts.Files) != 1 || transcripts.Remaining != 2 || !rep.Truncated || rep.Remaining != 2 {
		t.Fatalf("transcripts decided %d with %d remaining, want the budget of one spent", len(transcripts.Files), transcripts.Remaining)
	}
	if recs := f.shippedRecords(); len(recs) != 1 || rep.Shipped != 2 || outcomeOf(rep, sources.UntrackedSourceID).Remaining != 0 {
		t.Errorf("shipped %d with %d records, want the record sent in the run that exhausted the budget", rep.Shipped, len(recs))
	}
}
