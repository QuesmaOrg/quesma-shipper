package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
)

const untrackedSource = "shipper-untracked"

// stageMarkedRepo is a marked checkout with a remote, under a folder named after the OS user so
// the record has a name to replace, and one session run in it.
func stageMarkedRepo(t *testing.T, w *world, username string) string {
	t.Helper()
	repo := filepath.Join(w.Home, username, "ledgerkeep")
	stageAbs(t, filepath.Join(repo, ".git", "config"), "[remote \"origin\"]\n\turl = https://jane:ghp_secret@github.com/acme/ledgerkeep.git\n")
	stageAbs(t, filepath.Join(repo, ".notrajectories"), "")
	stageAbs(t, filepath.Join(repo, "balances.py"), "ledgermarker = 1\n")
	stageFile(t, w, ".claude/projects/p-ledger/"+markedSessionID+".jsonl",
		fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"role":"user","content":"ledgermarker-transcript"}}`+"\n", markedSessionID, repo))
	return repo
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

// T1, T3, T6 through the real command tree and the protocol peer: a marked folder is reported by
// one object the control plane authorizes like any other, nothing of the folder is readable
// without the key, an idle run sends it no second time, and deleting the folder rewrites it once.
func TestAMarkedFolderIsReportedOnceAndFollowed(t *testing.T) {
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	repo := stageMarkedRepo(t, w, user)

	runOneShot(t)
	o, line := theRecord(t, w)
	if !regexp.MustCompile(`^` + regexp.QuoteMeta(w.KeyRoot) + `/mirror/source=shipper-untracked/[0-9a-f]{64}\.age$`).MatchString(o.Key) {
		t.Errorf("key %s is not a mirror key of the source", o.Key)
	}
	if m := o.Manifest; m.Gather != "metadata_only" || m.ArtifactClass != "context" || m.SourceFamily != "shipper" || m.Repository != nil || m.Redaction != nil {
		t.Errorf("manifest %+v", m)
	}
	folder := formats.ApplyUserPlaceholder(repo, user)
	if line.Record != "untracked_folder" || line.Version != 1 || line.Folder != folder || !strings.Contains(folder, "__USER__") || line.Status != "marked" ||
		line.Since != line.FirstSeen || len(line.Nonce) != 32 || line.Repository == nil || len(line.Repository.Remotes) != 1 ||
		line.Repository.Remotes[0] != (formats.Remote{Name: "origin", Host: "github.com", Path: "acme/ledgerkeep"}) {
		t.Errorf("record %s", o.Payload)
	}
	for _, inside := range []string{"ghp_secret", "jane", "ledgermarker", "balances", "p-ledger", markedSessionID, user} {
		if strings.Contains(string(o.Payload), inside) {
			t.Errorf("%q reached the record: %s", inside, o.Payload)
		}
	}
	for _, put := range w.store.mirrorPuts() {
		if put.Key != o.Key {
			continue
		}
		plain := put.Key
		for k, v := range put.Headers {
			plain += " " + k + "=" + v
		}
		for _, private := range []string{"ledgerkeep", "acme", "github.com", line.Nonce} {
			if strings.Contains(plain, private) {
				t.Errorf("%q is readable without a key: %s", private, plain)
			}
		}
	}
	for _, other := range collect(t, w) {
		if strings.Contains(string(other.Payload), "ledgermarker") {
			t.Errorf("%s: a file of the marked folder shipped", other.Key)
		}
	}

	if got := summary(t, runOneShot(t)); got["shipped"] != 0 || w.store.versions(o.Key) != 1 {
		t.Errorf("an idle run: %v with %d versions of the record, want nothing sent", got, w.store.versions(o.Key))
	}

	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	runOneShot(t)
	after, gone := theRecord(t, w)
	if after.Key != o.Key || gone.Status != "folder_gone" || gone.Nonce != line.Nonce || gone.FirstSeen != line.FirstSeen || gone.Folder != folder || w.store.versions(o.Key) != 2 {
		t.Errorf("after the folder was deleted: %s on %s with %d versions, want folder_gone once on the first key", after.Payload, after.Key, w.store.versions(o.Key))
	}
	if got := summary(t, runOneShot(t)); got["shipped"] != 0 || w.store.versions(o.Key) != 2 {
		t.Errorf("a run after that: %v with %d versions", got, w.store.versions(o.Key))
	}
	w.plane.assertClean(t)
}

// `tracking <folder>` resolves a link to the folder sessions really run in, says what is
// reported about a marked folder, answers for one deleted while marked, and still refuses a
// folder it never heard of.
func TestTrackingAnswersThroughALinkAndForADeletedFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need a privilege on Windows")
	}
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	repo := stageMarkedRepo(t, w, user)
	link := filepath.Join(w.Home, "ledger-link")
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
	nowhere := filepath.Join(w.Home, "nowhere")
	if out, err := runExpectingFailure(t, "tracking", nowhere); err == nil || !strings.Contains(err.Error(), "no such directory") {
		t.Errorf("a folder that never existed: %v\n%s", err, out)
	}

	runOneShot(t)
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	if got, want := run(t, "tracking", repo), shown+": not tracked\n  remembered: it was marked when last seen, and is gone\n  to track again: create "+shown+" again without a .notrajectories file\n"; got != want {
		t.Errorf("the folder deleted while marked:\n got %q\nwant %q", got, want)
	}
	if out, err := runExpectingFailure(t, "tracking", nowhere); err == nil || !strings.Contains(err.Error(), "no such directory") {
		t.Errorf("an unknown missing folder must keep its error: %v\n%s", err, out)
	}
}

// A linked worktree that was removed is missing on disk, yet collection still withholds what its
// sessions left: the verdict is the repository's marker, not "no such directory".
func TestTrackingAnswersForARemovedWorktreeOfAMarkedRepository(t *testing.T) {
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	repo := stageMarkedRepo(t, w, user)
	wt := filepath.Join(w.Home, "wt", "ledger-hotfix")
	admin := filepath.Join(repo, ".git", "worktrees", "ledger-hotfix")
	stageAbs(t, filepath.Join(admin, "commondir"), "../..\n")
	stageAbs(t, filepath.Join(wt, ".git"), "gitdir: "+admin+"\n")
	const session = "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0002"
	stageFile(t, w, ".claude/projects/p-hotfix/"+session+".jsonl",
		fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"role":"user","content":"ledgermarker-hotfix"}}`+"\n", session, wt))
	runOneShot(t)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}

	shown := "~/" + user + "/ledgerkeep"
	want := "~/wt/ledger-hotfix: not tracked\n  because of " + shown + "/.notrajectories (main checkout)\n  to track again: remove that file\n" +
		"  reported to your organisation once a run sees the marker: the path " + shown + " and its git remotes (github.com/acme/ledgerkeep), nothing from inside\n"
	if got := run(t, "tracking", wt); got != want {
		t.Errorf("tracking a removed worktree:\n got %q\nwant %q", got, want)
	}
	if out, err := runExpectingFailure(t, "tracking", wt+"-other"); err == nil || !strings.Contains(err.Error(), "no such directory") {
		t.Errorf("a missing folder beside it must keep its error: %v\n%s", err, out)
	}
}

// doctor counts the folders that are not tracked on one advisory line and does not list the
// shipper's own record among the agents. With the record switched off it says so, the object
// is not sent, and `tracking` promises no report.
func TestDoctorCountsFoldersNotTracked(t *testing.T) {
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	repo := stageMarkedRepo(t, w, user)
	runOneShot(t)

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

	writeConfig(t, w, "sources:\n  - id: shipper-untracked\n    enabled: false\n")
	if out := run(t, "doctor"); !strings.Contains(out, "1 folder; not reported, shipper-untracked is disabled by configuration") {
		t.Errorf("doctor does not say the record is off:\n%s", out)
	}
	if out := run(t, "tracking", repo); strings.Contains(out, "reported") || !strings.Contains(out, ": not tracked\n") {
		t.Errorf("tracking promises a report that is switched off:\n%s", out)
	}
}

// The record can be switched off like any source: nothing is sent about the folder, and the
// mark keeps its sessions out all the same.
func TestTheRecordCanBeSwitchedOff(t *testing.T) {
	w := stageWorld(t)
	user := realUsername(t)
	stageClaude(t, w, user)
	stageMarkedRepo(t, w, user)
	writeConfig(t, w, "sources:\n  - id: shipper-untracked\n    enabled: false\n")
	runOneShot(t)

	objects := collect(t, w)
	if len(bySourceID(mirrorObjects(objects), untrackedSource)) != 0 {
		t.Error("a record shipped from a disabled source")
	}
	if len(bySourceID(mirrorObjects(objects), claudeSource)) == 0 {
		t.Fatal("the tracked session beside the marked folder did not ship")
	}
	for _, o := range objects {
		if strings.Contains(string(o.Payload), "ledgermarker") || strings.Contains(string(o.Payload), "ledgerkeep") {
			t.Errorf("%s names the marked folder or carries its session", o.Key)
		}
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
