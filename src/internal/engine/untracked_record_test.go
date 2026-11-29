package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/engine"
	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
	"github.com/QuesmaOrg/quesma-shipper/internal/transforms"
)

var recordNativePath = regexp.MustCompile(`^untracked/[0-9a-f]{32}\.jsonl$`)

// recordFixture is a trackingFixture whose plan ends with the catalog's own shipper-untracked
// source, in the order a resolved config runs them.
func recordFixture(t *testing.T) (*fixture, func(*engine.Options)) {
	t.Helper()
	f, withFilter := trackingFixture(t)
	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	s, ok := catalog.Source(sources.UntrackedSourceID)
	if !ok {
		t.Fatalf("the catalog has no %s source", sources.UntrackedSourceID)
	}
	f.eff = f.effective([]sources.Resolved{{Source: s, Enabled: true, SpecFingerprint: sources.SpecFingerprint(s)}})
	return f, withFilter
}

// wireRecord is the uploaded line, decoded strictly: a field the record should not have fails.
type wireRecord struct {
	Record     string `json:"record"`
	Version    int    `json:"version"`
	Folder     string `json:"folder"`
	Repository *struct {
		Remotes []formats.Remote `json:"remotes"`
	} `json:"repository"`
	Status    string `json:"status"`
	Since     string `json:"since"`
	FirstSeen string `json:"first_seen"`
	Nonce     string `json:"nonce"`
}

type shippedRecord struct {
	key      string
	manifest transforms.Manifest
	payload  string
	wireRecord
}

// shippedRecords opens every object of the source, keyed by the folder it reports.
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
		if err := dec.Decode(&rec.wireRecord); err != nil || !strings.HasSuffix(payload, "\n") || strings.Count(payload, "\n") != 1 {
			f.t.Fatalf("%s is not one record line: %v\n%s", key, err, payload)
		}
		out[rec.Folder] = rec
	}
	return out
}

func outcomeOf(rep engine.Report, sourceID string) engine.SourceOutcome {
	for _, so := range rep.Sources {
		if so.SourceID == sourceID {
			return so
		}
	}
	return engine.SourceOutcome{}
}

func mtimeOf(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

// markedRepo is a checkout under home with a remote, the marker and a session run in it.
func (f *fixture) markedRepo(rel, remote string) string {
	f.t.Helper()
	dir := filepath.Join(f.home, filepath.FromSlash(rel))
	writeFile(f.t, filepath.Join(dir, ".git", "config"), []byte("[remote \"origin\"]\n\turl = "+remote+"\n"))
	writeFile(f.t, filepath.Join(dir, ".notrajectories"), nil)
	f.writeTranscript("p-"+strings.ReplaceAll(rel, "/", "-")+"/s.jsonl", session(dir))
	return dir
}

// T1, T5, T6: a marked repository ships one small object under the ordinary mirror key of a new
// source id. Whoever holds the key reads the path, the remotes and the times. Whoever does not
// sees the source id, hashes and a size, and neither the key nor the metadata spells the folder.
func TestMarkedFolderShipsOneRecord(t *testing.T) {
	f, withFilter := recordFixture(t)
	user := engine.UsernameFromStateDir(f.stateDir)
	if len(user) < 2 {
		t.Skipf("no OS user name to replace (%q)", user)
	}
	fin := f.markedRepo(user+"/ledgerkeep", "https://jane:ghp_secret@github.com/acme/ledgerkeep.git")
	writeFile(t, filepath.Join(fin, "balances.py"), []byte("total = 1\n"))
	f.writeTranscript("p-open/s.jsonl", session(filepath.Join(f.home, "work", "open")))

	rep := f.runWith(withFilter)
	recs := f.shippedRecords()
	if rep.Shipped != 2 || len(recs) != 1 || len(f.port.keys()) != 2 {
		t.Fatalf("shipped %d objects and %d records, want the tracked session and one record", rep.Shipped, len(recs))
	}
	folder := formats.ApplyUserPlaceholder(fin, user)
	if !strings.Contains(folder, formats.UserPlaceholder) {
		t.Fatalf("the fixture's folder %s should carry the placeholder", folder)
	}
	rec, ok := recs[folder]
	if !ok {
		t.Fatalf("no record for %s among %v", folder, recs)
	}
	wantKey := regexp.MustCompile(`^v1/organization=default/install=` + regexp.QuoteMeta(f.unit.InstallID.String()) + `/mirror/source=shipper-untracked/[0-9a-f]{64}\.age$`)
	if !wantKey.MatchString(rec.key) {
		t.Errorf("key %s is not a mirror key of the source", rec.key)
	}
	m := rec.manifest
	if m.Gather != "metadata_only" || m.SourceFamily != "shipper" || m.ArtifactClass != "context" || m.Repository != nil || m.Redaction != nil ||
		!recordNativePath.MatchString(m.NativePath) || m.SourceHash != transforms.Hash([]byte(rec.payload)) || m.SourceHash != m.ShippedHash {
		t.Errorf("manifest %+v, want an unscrubbed metadata_only object with no repository block", m)
	}
	want := wireRecord{Record: "untracked_folder", Version: 1, Folder: folder, Status: "marked", Since: rec.Since, FirstSeen: rec.Since, Nonce: rec.Nonce}
	want.Repository = &struct {
		Remotes []formats.Remote `json:"remotes"`
	}{[]formats.Remote{{Name: "origin", Host: "github.com", Path: "acme/ledgerkeep"}}}
	if !reflect.DeepEqual(rec.wireRecord, want) || len(rec.Nonce) != 32 || m.PayloadMTime == nil || m.PayloadMTime.UTC().Format("2006-01-02T15:04:05Z") != rec.Since {
		t.Errorf("record %s\nwant %+v and a payload mtime equal to since", rec.payload, want)
	}
	for _, inside := range []string{"ghp_secret", "jane", "balances", "p-" + user, user} {
		if strings.Contains(rec.payload, inside) {
			t.Errorf("%q reached the record: %s", inside, rec.payload)
		}
	}

	obj, _ := f.port.get(rec.key)
	if obj.Metadata["source-id"] != sources.UntrackedSourceID || obj.Metadata["artifact-class"] != "context" || obj.Metadata["source-hash"] != m.SourceHash {
		t.Errorf("plaintext metadata %v", obj.Metadata)
	}
	plain := rec.key
	for k, v := range obj.Metadata {
		plain += " " + k + "=" + v
	}
	for _, private := range []string{"ledgerkeep", "acme", "github", rec.Nonce} {
		if strings.Contains(plain, private) {
			t.Errorf("%q is readable without a key: %s", private, plain)
		}
	}
	f.port.storedOnce(t)
}

// A record already sent is told by its stat alone: the next run sends nothing, reads nothing
// and leaves fingerprints.json as it was, however many folders are marked.
func TestSteadyStateSendsAndWritesNothing(t *testing.T) {
	f, withFilter := recordFixture(t)
	const marks = 50
	for i := range marks {
		f.markedRepo(fmt.Sprintf("git/r%02d", i), fmt.Sprintf("git@github.com:acme/r%02d.git", i))
	}
	if rep := f.runWith(withFilter); rep.Shipped != marks || len(f.shippedRecords()) != marks {
		t.Fatalf("shipped %d, want one record per marked folder", rep.Shipped)
	}
	fingerprints := filepath.Join(f.stateDir, engine.FileName)
	before, stat := readFile(t, fingerprints), mtimeOf(t, fingerprints)
	f.port.reset()

	rep := f.runWith(withFilter)
	so := outcomeOf(rep, sources.UntrackedSourceID)
	if rep.Shipped != 0 || f.port.putCount() != 0 || len(so.Files) != marks {
		t.Fatalf("second run shipped %d with %d PUTs over %d records", rep.Shipped, f.port.putCount(), len(so.Files))
	}
	for _, fo := range so.Files {
		if fo.Decision != "unchanged" || fo.Reason != "size and mtime unchanged" {
			t.Errorf("%s: %s (%s), want it told by its stat", fo.RelPath, fo.Decision, fo.Reason)
		}
	}
	if string(readFile(t, fingerprints)) != string(before) || !mtimeOf(t, fingerprints).Equal(stat) {
		t.Error("an idle run rewrote fingerprints.json")
	}
	f.port.versions(t, 1)
}

// T3: the object follows the folder on its one key. The marker removed is sent once as unmarked,
// the folder deleted once as folder_gone, and after that nothing again.
func TestRecordIsRewrittenOnItsKeyWhenTheFolderChanges(t *testing.T) {
	f, withFilter := recordFixture(t)
	fin := f.markedRepo("git/fin", "git@github.com:acme/fin.git")
	notes := f.markedRepo("notes", "git@github.com:acme/notes.git")
	f.runWith(withFilter)
	first := f.shippedRecords()
	if len(first) != 2 {
		t.Fatalf("got %d records, want two", len(first))
	}

	if err := os.Remove(filepath.Join(fin, ".notrajectories")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(notes); err != nil {
		t.Fatal(err)
	}
	rep := f.runWith(withFilter)
	second := f.shippedRecords()
	for folder, wantStatus := range map[string]string{fin: "unmarked", notes: "folder_gone"} {
		reported := formats.ApplyUserPlaceholder(folder, engine.UsernameFromStateDir(f.stateDir))
		was, now := first[reported], second[reported]
		if now.Status != wantStatus || now.key != was.key || now.Nonce != was.Nonce || now.FirstSeen != was.FirstSeen {
			t.Errorf("%s: %s on %s, want %s on the first key %s with the same nonce", folder, now.payload, now.key, wantStatus, was.key)
		}
		if obj, _ := f.port.get(now.key); obj.Versions != 2 {
			t.Errorf("%s: %d versions, want the record sent twice", folder, obj.Versions)
		}
	}
	// The folder tracked again sends its session, the deleted one's stays out.
	if rep.Shipped != 3 || len(second) != 2 {
		t.Errorf("shipped %d with %d records, want the unmarked folder's session and both records", rep.Shipped, len(second))
	}
	f.port.reset()
	if rep := f.runWith(withFilter); rep.Shipped != 0 || f.port.putCount() != 0 {
		t.Errorf("a third run shipped %d", rep.Shipped)
	}
}

// A10: the record is outside max_files_per_run. A backlog that uses the whole budget still
// lets it out, and it takes nothing from the budget it does not use.
func TestRecordIsNotHeldBackByTheFileBudget(t *testing.T) {
	f, withFilter := recordFixture(t)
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

// T5: it is an ordinary source, so configuration can switch the record off. The mark is still
// honoured and still remembered.
func TestDisabledRecordSourceStillHonoursTheMark(t *testing.T) {
	f, withFilter := recordFixture(t)
	f.markedRepo("git/fin", "git@github.com:acme/fin.git")
	f.writeTranscript("p-open/s.jsonl", session(filepath.Join(f.home, "work", "open")))
	i := slices.IndexFunc(f.eff.Sources, func(s sources.Resolved) bool { return s.ID == sources.UntrackedSourceID })
	f.eff.Sources[i].Enabled = false

	rep := f.runWith(withFilter)
	if rep.Shipped != 1 || len(f.shippedRecords()) != 0 {
		t.Fatalf("shipped %d and %d records, want the tracked session alone", rep.Shipped, len(f.shippedRecords()))
	}
	if m, _ := f.plaintext(f.port.keys()[0]); !strings.Contains(m.NativePath, "p-open") {
		t.Errorf("the marked folder's session shipped: %s", m.NativePath)
	}
	if raw := readFile(t, filepath.Join(f.stateDir, "untracked.json")); !strings.Contains(string(raw), `"status": "marked"`) {
		t.Errorf("the mark was not remembered:\n%s", raw)
	}
}

// A preview shows the record it would send and sends nothing; a plan with no filter has none.
func TestPreviewShowsTheRecordAndSendsNothing(t *testing.T) {
	f, withFilter := recordFixture(t)
	f.markedRepo("git/fin", "git@github.com:acme/fin.git")

	o := f.opts()
	withFilter(&o)
	o.DryRun = true
	rep, err := engine.Run(context.Background(), f.store, o)
	if err != nil {
		t.Fatal(err)
	}
	so := outcomeOf(rep, sources.UntrackedSourceID)
	if so.Health != sources.Collected || len(so.Files) != 1 || so.Files[0].Decision != "shipped" || !recordNativePath.MatchString(so.Files[0].RelPath) || len(f.port.keys()) != 0 {
		t.Errorf("preview: %+v with %d objects stored, want one record that would ship", so, len(f.port.keys()))
	}
	if so := outcomeOf(f.run(), sources.UntrackedSourceID); so.Health != sources.AgentAbsent || so.Reason != "no folder is marked as not tracked" || len(so.Files) != 0 {
		t.Errorf("without a filter: %s %q, want the expected silence", so.Health, so.Reason)
	}
}

// T4: the same repository marked on two machines is two objects under two install roots, and
// the remote inside is what makes them one repository to a reader.
func TestSameRepositoryOnTwoInstallsIsTwoObjects(t *testing.T) {
	var keys []string
	var remotes [][]formats.Remote
	for range 2 {
		f, withFilter := recordFixture(t)
		f.markedRepo("git/fin", "git@github.com:acme/fin.git")
		f.runWith(withFilter)
		for _, rec := range f.shippedRecords() {
			if !strings.Contains(rec.key, "install="+f.unit.InstallID.String()+"/") {
				t.Errorf("key %s is outside its install's root", rec.key)
			}
			keys = append(keys, rec.key)
			remotes = append(remotes, rec.Repository.Remotes)
		}
	}
	if len(keys) != 2 || keys[0] == keys[1] || !reflect.DeepEqual(remotes[0], remotes[1]) {
		t.Errorf("keys %v, remotes %v: want two objects naming one remote", keys, remotes)
	}
}

// A remote swapped for one of the same length changes neither the record's size nor its since.
// The run tells an unchanged file by its stat, so the new remote has to go out all the same.
func TestRecordIsSentAgainWhenARemoteOfTheSameLengthReplacesIt(t *testing.T) {
	f, withFilter := recordFixture(t)
	fin := f.markedRepo("git/fin", "git@github.com:acme/fin.git")
	f.runWith(withFilter)
	reported := formats.ApplyUserPlaceholder(fin, engine.UsernameFromStateDir(f.stateDir))
	was, ok := f.shippedRecords()[reported]
	if !ok {
		t.Fatalf("no record for %s", reported)
	}

	writeFile(t, filepath.Join(fin, ".git", "config"), []byte("[remote \"origin\"]\n\turl = git@gitlab.com:acme/fib.git\n"))
	rep := f.runWith(withFilter)
	now := f.shippedRecords()[reported]
	if now.key != was.key || len(now.payload) != len(was.payload) || now.Since != was.Since || now.Nonce != was.Nonce {
		t.Fatalf("the fixture needs a change that keeps the key, the size and since:\n%s%s", was.payload, now.payload)
	}
	want := []formats.Remote{{Name: "origin", Host: "gitlab.com", Path: "acme/fib"}}
	if rep.Shipped != 1 || now.Repository == nil || !reflect.DeepEqual(now.Repository.Remotes, want) {
		t.Errorf("shipped %d, record %s, want the record sent once more with the new remote", rep.Shipped, now.payload)
	}
	if obj, _ := f.port.get(now.key); obj.Versions != 2 {
		t.Errorf("%d versions of the record, want two", obj.Versions)
	}
	f.port.reset()
	if rep := f.runWith(withFilter); rep.Shipped != 0 || f.port.putCount() != 0 {
		t.Errorf("a third run shipped %d", rep.Shipped)
	}
}
