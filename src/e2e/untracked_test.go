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

// stageMarkedRepo is a marked checkout with a remote, with a session run in it and what Claude Code
// keeps for it. The marker's text names the OS user and holds a token, for the scrubber to take out.
func stageMarkedRepo(t *testing.T, w *world, username string) string {
	t.Helper()
	repo := filepath.Join(w.Home, username, "ledgerkeep")
	stageAbs(t, filepath.Join(repo, ".git", "config"), "[remote \"origin\"]\n\turl = https://jane:ghp_secret@github.com/acme/ledgerkeep.git\n")
	stageAbs(t, filepath.Join(repo, ".notrajectories"), "client work of "+username+", token "+seededGitHubToken+"\n")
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
	Record          string `json:"record"`
	Version         int    `json:"version"`
	ID              string `json:"id"`
	Reason          string `json:"reason"`
	ReasonTruncated bool   `json:"reason_truncated"`
	Status          string `json:"status"`
	Since           string `json:"since"`
	FirstSeen       string `json:"first_seen"`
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
// like any other: a random id and the marker's text, scrubbed like everything sent, with no path,
// remote or name of the folder in it, and nothing readable without the key. Deleted, it still sends
// nothing, even after a state reset, and the record is rewritten once. Back without the marker it
// is collected again, and nothing more is reported about it.
func TestAMarkedFolderIsReportedAndStaysOutOfTheArchive(t *testing.T) {
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	repo := stageMarkedRepo(t, w, user)

	runOneShot(t)
	assertNothingFromTheMarkedFolder(t, w)
	if state := fingerprints(t, w); !strings.Contains(state, `"status": "marked"`) || !strings.Contains(state, `"p-fin"`) || !strings.Contains(state, `"reason_sum"`) || strings.Contains(state, "client work") {
		t.Fatalf("the mark was not recorded:\n%s", state)
	}
	o, line := theRecord(t, w)
	if !regexp.MustCompile(`^` + regexp.QuoteMeta(w.KeyRoot) + `/mirror/source=shipper-untracked/[0-9a-f]{64}\.age$`).MatchString(o.Key) {
		t.Errorf("key %s is not a mirror key of the source", o.Key)
	}
	if m := o.Manifest; m.Gather != "metadata_only" || m.ArtifactClass != "context" || m.SourceFamily != "shipper" || m.Repository != nil ||
		m.Redaction == nil || m.Redaction.RuleHits["github-pat"] != 1 || m.Redaction.RuleHits["generic-entropy"] != 0 ||
		m.NativePath != "untracked/"+line.ID+".jsonl" || m.ShippedHash != transforms.Hash(o.Payload) || m.SourceHash == m.ShippedHash ||
		m.PayloadMTime == nil || m.PayloadMTime.UTC().Format("2006-01-02T15:04:05Z") != line.Since {
		t.Errorf("manifest %+v, want a scrubbed metadata_only object named by the id, with no repository block, dated since", m)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(line.ID) || !strings.Contains(fingerprints(t, w), `"nonce": "`+line.ID+`"`) ||
		line.Record != "untracked_folder" || line.Version != 1 || line.Status != "marked" || line.Since != line.FirstSeen || line.ReasonTruncated ||
		line.Reason != "client work of __USER__, token __REDACTED:github-pat__" {
		t.Errorf("record %s", o.Payload)
	}
	for _, inside := range []string{seededGitHubToken, user, "ledgerkeep", "acme", "github.com", "ghp_secret", "jane", "balances", filepath.Base(w.Home)} {
		if strings.Contains(string(o.Payload)+o.Manifest.NativePath, inside) {
			t.Errorf("%q reached the record: %s", inside, o.Payload)
		}
	}
	for _, put := range w.store.mirrorPuts() {
		plain := put.Key
		for k, v := range put.Headers {
			plain += " " + k + "=" + v
		}
		for _, private := range []string{"ledgerkeep", "acme", "github.com", line.ID} {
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
	if after.Key != o.Key || gone.Status != "folder_gone" || gone.ID != line.ID || gone.FirstSeen != line.FirstSeen || gone.Reason != "" || w.store.versions(o.Key) != 2 || !strings.Contains(fingerprints(t, w), `"status": "gone"`) {
		t.Errorf("after the folder was deleted: %s on %s with %d versions, want folder_gone once on the first key, with no reason", after.Payload, after.Key, w.store.versions(o.Key))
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

// `tracking <folder>` resolves a link to the folder sessions really run in, says what is reported
// about a marked folder, answers for one deleted while marked, and still refuses a folder it never
// heard of. The remembered folders live in fingerprints.json, where status finds them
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
		"  reported to your organisation once a run sees the marker: that a folder is marked, and any text in the .notrajectories file as the reason; not its path or contents\n"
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

// The record can be switched off like any source: nothing is sent about the folder, `tracking`
// promises no report, and the mark keeps its sessions out and is remembered all the same. On, the
// shipper's own record is not listed among doctor's agents, only in the technical section.
func TestTheRecordCanBeSwitchedOffAndIsNoAgent(t *testing.T) {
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
	if out := run(t, "tracking", repo); strings.Contains(out, "reported") || !strings.Contains(out, ": not tracked\n") {
		t.Errorf("tracking promises a report that is switched off:\n%s", out)
	}

	writeConfig(t, w, "")
	runOneShot(t)
	theRecord(t, w)
	if out := run(t, "doctor"); regexp.MustCompile(`(?m)^\s+\S\s+Quesma Shipper\b`).MatchString(out) {
		t.Errorf("the shipper's own record is listed as an agent:\n%s", out)
	}
	if all := run(t, "doctor", "--all"); !regexp.MustCompile(`shipper-untracked\s+collected - 1 candidate`).MatchString(all) {
		t.Errorf("the technical section does not list the source:\n%s", all)
	}
}

// D2: a snapshot or todo list whose session transcript is gone is held back, because its folder
// may be a marked one. Memory of a folder nobody can name is sent, as a transcript is.
func TestSnapshotsOfAnUnknownSessionAreHeld(t *testing.T) {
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
		"That a\nfolder is marked is itself reported to your organisation, with any text in the file as\nthe reason (at most 1024 bytes, scrubbed like everything sent): not its path, its git\nremotes or its contents.",
		"what was already sent stays sent",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the help lacks %q:\n%s", want, out)
		}
	}
}
