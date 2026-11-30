package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/QuesmaOrg/quesma-shipper/internal/engine"
	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/transforms"
)

const (
	markedSessionID = "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0000"
	untrackedSource = "shipper-untracked"
	recordOff       = "sources:\n  - id: shipper-untracked\n    enabled: false\n"
)

// The five things a session leaves behind, by the marker each carries in its content.
var finLeftovers = []string{"finmarker-transcript", "finmarker-spill", "finmarker-memory", "finmarker-history", "finmarker-todo"}

func fingerprints(t *testing.T, w *world) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(statePath(w), engine.FileName))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// stageMarkedRepo is a marked checkout with a remote, under a folder named after the OS user so
// the record has a name to replace, with a session run in it and what Claude Code keeps for it.
func stageMarkedRepo(t *testing.T, w *world, username string) string {
	t.Helper()
	repo := filepath.Join(w.Home, username, "ledgerkeep")
	stageAbs(t, filepath.Join(repo, ".git", "config"), "[remote \"origin\"]\n\turl = https://jane:ghp_secret@github.com/acme/ledgerkeep.git\n")
	stageAbs(t, filepath.Join(repo, ".notrajectories"), "")
	stageAbs(t, filepath.Join(repo, "balances.py"), "finmarker = 1\n")
	stageFile(t, w, ".claude/projects/p-fin/"+markedSessionID+".jsonl",
		fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"role":"user","content":"finmarker-transcript"}}`+"\n", markedSessionID, repo))
	stageFile(t, w, ".claude/projects/p-fin/"+markedSessionID+"/tool-results/toolu_01.txt", "finmarker-spill\n")
	stageFile(t, w, ".claude/projects/p-fin/memory/MEMORY.md", "finmarker-memory\n")
	stageFile(t, w, ".claude/file-history/"+markedSessionID+"/0f2c6e18461d6b17@v1", "finmarker-history\n")
	stageFile(t, w, ".claude/todos/"+markedSessionID+"-agent-"+markedSessionID+".json", `[{"content":"finmarker-todo"}]`)
	return repo
}

// everyPayload is all that was sent, decrypted, for asking whether a file's content went out.
func everyPayload(t *testing.T, w *world) string {
	t.Helper()
	var all strings.Builder
	for _, o := range collect(t, w) {
		all.Write(o.Payload)
		all.WriteString("\n" + o.Manifest.NativePath + "\n")
	}
	return all.String()
}

func assertNothingFromTheMarkedFolder(t *testing.T, w *world) {
	t.Helper()
	if len(bySourceID(mirrorObjects(collect(t, w)), claudeSource)) == 0 {
		t.Fatal("the tracked session beside the marked folder did not ship")
	}
	for _, inside := range []string{"finmarker", "p-fin", markedSessionID} {
		if strings.Contains(everyPayload(t, w), inside) {
			t.Errorf("a file of the marked folder shipped: %q is in the archive", inside)
		}
	}
}

type untrackedLine struct {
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

// theRecord is the one shipper-untracked object in the store, decoded strictly.
func theRecord(t *testing.T, w *world) (object, untrackedLine) {
	t.Helper()
	recs := bySourceID(mirrorObjects(collect(t, w)), untrackedSource)
	if len(recs) != 1 {
		t.Fatalf("%d records in the store, want one", len(recs))
	}
	var line untrackedLine
	dec := json.NewDecoder(strings.NewReader(string(recs[0].Payload)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&line); err != nil {
		t.Fatalf("%s: %v\n%s", recs[0].Key, err, recs[0].Payload)
	}
	return recs[0], line
}

// T1, T3, T6, D3 through the real command tree and the protocol peer. A marked folder sends
// nothing, transcripts or context, and is reported by one object the control plane authorizes
// like any other, with nothing of the folder readable without the key. Deleted, it still sends
// nothing, even after a state reset, and the record is rewritten once. Back without the marker it
// is collected again, and nothing more is reported about it.
func TestAMarkedFolderIsReportedAndStaysOutOfTheArchive(t *testing.T) {
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	repo := stageMarkedRepo(t, w, user)

	runOneShot(t)
	assertNothingFromTheMarkedFolder(t, w)
	if state := fingerprints(t, w); !strings.Contains(state, `"status": "marked"`) || !strings.Contains(state, `"p-fin"`) {
		t.Fatalf("the mark was not recorded:\n%s", state)
	}
	o, line := theRecord(t, w)
	if !regexp.MustCompile(`^` + regexp.QuoteMeta(w.KeyRoot) + `/mirror/source=shipper-untracked/[0-9a-f]{64}\.age$`).MatchString(o.Key) {
		t.Errorf("key %s is not a mirror key of the source", o.Key)
	}
	if m := o.Manifest; m.Gather != "metadata_only" || m.ArtifactClass != "context" || m.SourceFamily != "shipper" || m.Repository != nil || m.Redaction != nil ||
		!regexp.MustCompile(`^untracked/[0-9a-f]{32}\.jsonl$`).MatchString(m.NativePath) || m.SourceHash != transforms.Hash(o.Payload) || m.SourceHash != m.ShippedHash ||
		m.PayloadMTime == nil || m.PayloadMTime.UTC().Format("2006-01-02T15:04:05Z") != line.Since {
		t.Errorf("manifest %+v, want an unscrubbed metadata_only object with no repository block, dated since", m)
	}
	folder := formats.ApplyUserPlaceholder(repo, user)
	if line.Record != "untracked_folder" || line.Version != 1 || line.Folder != folder || !strings.Contains(folder, "__USER__") || line.Status != "marked" ||
		line.Since != line.FirstSeen || len(line.Nonce) != 32 || line.Repository == nil || len(line.Repository.Remotes) != 1 ||
		line.Repository.Remotes[0] != (formats.Remote{Name: "origin", Host: "github.com", Path: "acme/ledgerkeep"}) {
		t.Errorf("record %s", o.Payload)
	}
	for _, inside := range []string{"ghp_secret", "jane", "balances", user} {
		if strings.Contains(string(o.Payload), inside) {
			t.Errorf("%q reached the record: %s", inside, o.Payload)
		}
	}
	for _, put := range w.store.mirrorPuts() {
		plain := put.Key
		for k, v := range put.Headers {
			plain += " " + k + "=" + v
		}
		for _, private := range []string{"ledgerkeep", "acme", "github.com", line.Nonce} {
			if put.Key == o.Key && strings.Contains(plain, private) {
				t.Errorf("%q is readable without a key: %s", private, plain)
			}
		}
	}
	if got := summary(t, runOneShot(t)); got["shipped"] != 0 || w.store.versions(o.Key) != 1 {
		t.Errorf("an idle run: %v with %d versions of the record, want nothing sent", got, w.store.versions(o.Key))
	}

	// A reset forgets fingerprints, not opt-outs.
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	run(t, "state", "reset", "--apply")
	runOneShot(t)
	assertNothingFromTheMarkedFolder(t, w)
	after, gone := theRecord(t, w)
	if after.Key != o.Key || gone.Status != "folder_gone" || gone.Nonce != line.Nonce || gone.FirstSeen != line.FirstSeen || gone.Folder != folder || w.store.versions(o.Key) != 2 || !strings.Contains(fingerprints(t, w), `"status": "gone"`) {
		t.Errorf("after the folder was deleted: %s on %s with %d versions, want folder_gone once on the first key", after.Payload, after.Key, w.store.versions(o.Key))
	}
	if got := summary(t, runOneShot(t)); got["shipped"] != 0 || w.store.versions(o.Key) != 2 {
		t.Errorf("a run after that: %v with %d versions", got, w.store.versions(o.Key))
	}

	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runOneShot(t)
	sent := everyPayload(t, w)
	for _, left := range finLeftovers {
		if !strings.Contains(sent, left) {
			t.Errorf("%s was not sent once the folder was back without its marker", left)
		}
	}
	if _, line := theRecord(t, w); line.Status != "folder_gone" || w.store.versions(o.Key) != 2 {
		t.Errorf("the record of the folder that is tracked again says %q, want it left as last sent", line.Status)
	}
	w.plane.assertClean(t)
}

// Plans are no longer collected, whatever folder they were written for.
func TestClaudePlansAreNotCollected(t *testing.T) {
	w := stageWorld(t)
	stageClaude(t, w, realUsername(t))
	stageFile(t, w, ".claude/plans/rotate-keys.md", "# Plan\n\nplanmarker\n")
	runOneShot(t)

	if len(bySourceID(mirrorObjects(collect(t, w)), claudeSource)) == 0 {
		t.Fatal("the transcript beside the plan did not ship")
	}
	if sent := everyPayload(t, w); strings.Contains(sent, "planmarker") || strings.Contains(sent, "plans") {
		t.Error("a plan shipped")
	}
}

// `tracking <folder>` resolves a link to the folder sessions really run in, says what is reported
// about a marked folder, answers for one deleted while marked, and still refuses a folder it never
// heard of. The remembered folders live in fingerprints.json, where doctor and status find them
// too; a document that cannot be loaded is discarded as it always was, and that forgets the
// folder: what its sessions left behind is then collected.
func TestTrackingAnswersForAMarkedAndADeletedFolderUntilTheDocumentIsLost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need a privilege on Windows")
	}
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	repo := stageMarkedRepo(t, w, user)
	link, nowhere := filepath.Join(w.Home, "ledger-link"), filepath.Join(w.Home, "nowhere")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	shown := "~/" + user + "/ledgerkeep"
	marked := shown + ": not tracked\n  because of " + shown + "/.notrajectories\n  to track again: remove that file\n" +
		"  reported to your organisation once a run sees the marker: the path " + shown + " and its git remotes (github.com/acme/ledgerkeep), nothing from inside\n"
	for _, arg := range []string{repo, link} {
		if got := run(t, "tracking", arg); got != marked {
			t.Errorf("tracking %s:\n got %q\nwant %q", arg, got, marked)
		}
	}
	runOneShot(t)
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	if got, want := run(t, "tracking", repo), shown+": not tracked\n  remembered: it was marked when last seen, and is gone\n  to track again: create "+shown+" again without a .notrajectories file\n"; got != want {
		t.Errorf("the folder deleted while marked:\n got %q\nwant %q", got, want)
	}
	if out := run(t, "doctor"); !strings.Contains(out, "1 folder (1 deleted, remembered)") {
		t.Errorf("doctor does not count the remembered folder:\n%s", out)
	}
	if out := run(t, "status"); !slices.ContainsFunc(strings.Split(out, "\n"), func(line string) bool {
		return strings.Contains(line, "not tracked  ") && strings.HasSuffix(strings.TrimSpace(line), "ledgerkeep")
	}) {
		t.Errorf("status does not list the remembered folder:\n%s", out)
	}

	stageAbs(t, filepath.Join(statePath(w), engine.FileName), "this is not a document\n")
	for _, missing := range []string{repo, nowhere} {
		if out, err := runExpectingFailure(t, "tracking", missing); err == nil || !strings.Contains(err.Error(), "no such directory") {
			t.Errorf("tracking %s over an unloadable document: %v, want the folder unknown\n%s", missing, err, out)
		}
	}
	run(t, "status")
	runOneShot(t)
	sent := everyPayload(t, w)
	for _, left := range finLeftovers {
		if !strings.Contains(sent, left) {
			t.Errorf("%s was not collected once the document that remembered the folder was lost", left)
		}
	}
}

// doctor counts the folders that are not tracked on one advisory line and does not list the
// shipper's own record among the agents. The record can be switched off like any source: nothing
// is sent about the folder, doctor says so, `tracking` promises no report, and the mark keeps its
// sessions out and is remembered all the same.
func TestDoctorCountsFoldersNotTrackedAndTheRecordCanBeSwitchedOff(t *testing.T) {
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	repo := stageMarkedRepo(t, w, user)
	writeConfig(t, w, recordOff)
	runOneShot(t)

	assertNothingFromTheMarkedFolder(t, w)
	if sent := everyPayload(t, w); len(bySourceID(mirrorObjects(collect(t, w)), untrackedSource)) != 0 || strings.Contains(sent, "ledgerkeep") || !strings.Contains(fingerprints(t, w), `"status": "marked"`) {
		t.Errorf("a disabled record source: want no record and no name of the folder sent, and the mark remembered:\n%s", fingerprints(t, w))
	}
	if out := run(t, "doctor"); !strings.Contains(out, "1 folder; not reported, shipper-untracked is disabled by configuration") {
		t.Errorf("doctor does not say the record is off:\n%s", out)
	}
	if out := run(t, "tracking", repo); strings.Contains(out, "reported") || !strings.Contains(out, ": not tracked\n") {
		t.Errorf("tracking promises a report that is switched off:\n%s", out)
	}

	writeConfig(t, w, "")
	runOneShot(t)
	theRecord(t, w)
	out := run(t, "doctor")
	if !regexp.MustCompile(`not tracked\s+1 folder; the path and git remotes of each are reported to your organisation, nothing from inside`).MatchString(out) {
		t.Errorf("doctor does not count the marked folder:\n%s", out)
	}
	if regexp.MustCompile(`(?m)^\s+\S\s+Quesma Shipper\b`).MatchString(out) {
		t.Errorf("the shipper's own record is listed as an agent:\n%s", out)
	}
	if all := run(t, "doctor", "--all"); !regexp.MustCompile(`shipper-untracked\s+collected - 1 candidate`).MatchString(all) {
		t.Errorf("the technical section does not list the source:\n%s", all)
	}
}

// D2: a snapshot or todo list whose session transcript is gone is held back and counted, because
// its folder may be a marked one. Memory of a folder nobody can name is sent, as a transcript is.
func TestSnapshotsOfAnUnknownSessionAreHeldAndCounted(t *testing.T) {
	w := stageWorld(t)
	stageClaude(t, w, realUsername(t))
	const orphan = "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0001"
	stageFile(t, w, ".claude/file-history/"+orphan+"/0f2c6e18461d6b17@v1", "orphanmarker-history\n")
	stageFile(t, w, ".claude/todos/"+orphan+"-agent-"+orphan+".json", `[{"content":"orphanmarker-todo"}]`)
	stageFile(t, w, ".claude/projects/-nowhere-old/memory/MEMORY.md", "orphanmarker-memory\n")
	runOneShot(t)

	if sent := everyPayload(t, w); strings.Contains(sent, "orphanmarker-history") || strings.Contains(sent, "orphanmarker-todo") || !strings.Contains(sent, "orphanmarker-memory") {
		t.Error("want the snapshot and the todo list of an unknown folder held back and its memory sent")
	}
	const count = "2 files held back, not sent: the folder could not be established (usually the transcript is gone)"
	if out := run(t, "doctor"); !strings.Contains(out, count) {
		t.Errorf("doctor does not count the held files:\n%s", out)
	}
	if state := fingerprints(t, w); strings.Contains(state, "untracked_folders") {
		t.Errorf("nothing was marked, yet the document has the section:\n%s", state)
	}
}

// The long help states what a mark covers, that the folder is remembered, and what is reported.
func TestTrackingHelpStatesWhatAMarkDoes(t *testing.T) {
	stageWorld(t)
	out := run(t, "tracking", "--help")
	for _, want := range []string{
		"A .notrajectories file stops the sessions run in that folder and, for Claude Code, the\nfolder's memory, todos and file-history.",
		"The folder is remembered once a run has seen the\nfile, so deleting the folder later does not send what its sessions left behind.",
		"That a\nfolder is marked is itself reported to your organisation: its path and git remotes,\nnothing from inside.",
		"what was already sent stays sent",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the help lacks %q:\n%s", want, out)
		}
	}
}
