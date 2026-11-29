package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const markedSessionID = "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0000"

func untrackedStatePath(w *world) string { return filepath.Join(statePath(w), "untracked.json") }

// stageMarkedFolder is a real folder under HOME carrying the marker, with a session run in it
// and the context files Claude Code keeps for that session and project.
func stageMarkedFolder(t *testing.T, w *world) string {
	t.Helper()
	fin := filepath.Join(w.Home, "work", "fin")
	stageAbs(t, filepath.Join(fin, ".notrajectories"), "")
	stageFile(t, w, ".claude/projects/p-fin/"+markedSessionID+".jsonl",
		fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"role":"user","content":"finmarker-transcript"}}`+"\n", markedSessionID, fin))
	stageFile(t, w, ".claude/projects/p-fin/"+markedSessionID+"/tool-results/toolu_01.txt", "finmarker-spill\n")
	stageFile(t, w, ".claude/projects/p-fin/memory/MEMORY.md", "finmarker-memory\n")
	stageFile(t, w, ".claude/file-history/"+markedSessionID+"/0f2c6e18461d6b17@v1", "finmarker-history\n")
	stageFile(t, w, ".claude/todos/"+markedSessionID+"-agent-"+markedSessionID+".json", `[{"content":"finmarker-todo"}]`)
	return fin
}

func assertNothingFromTheMarkedFolder(t *testing.T, w *world) {
	t.Helper()
	for _, o := range collect(t, w) {
		if strings.Contains(string(o.Payload), "finmarker") || strings.Contains(o.Manifest.NativePath, "p-fin") || strings.Contains(o.Manifest.NativePath, markedSessionID) {
			t.Errorf("%s: a file of the marked folder shipped (%s)", o.Key, o.Manifest.NativePath)
		}
	}
}

// A marked folder sends nothing, transcripts or context, and still sends nothing after it is
// deleted and the fingerprint state is reset: the mark lives in its own file.
func TestAMarkedFolderStaysOutOfTheArchiveAfterItIsDeleted(t *testing.T) {
	w := stageWorld(t)
	stageClaude(t, w, realUsername(t))
	fin := stageMarkedFolder(t, w)

	runOneShot(t)
	if len(bySourceID(mirrorObjects(collect(t, w)), claudeSource)) == 0 {
		t.Fatal("the tracked session beside the marked folder did not ship")
	}
	assertNothingFromTheMarkedFolder(t, w)
	state, err := os.ReadFile(untrackedStatePath(w))
	if err != nil || !strings.Contains(string(state), `"status": "marked"`) || !strings.Contains(string(state), `"p-fin"`) {
		t.Fatalf("the mark was not recorded: %v\n%s", err, state)
	}

	if err := os.RemoveAll(fin); err != nil {
		t.Fatal(err)
	}
	run(t, "state", "reset", "--apply")
	runOneShot(t)
	assertNothingFromTheMarkedFolder(t, w)
	if state, _ := os.ReadFile(untrackedStatePath(w)); !strings.Contains(string(state), `"status": "gone"`) {
		t.Errorf("the record did not turn gone:\n%s", state)
	}

	// With the transcript reaped as well, memory is still withheld and the snapshots wait.
	if err := os.Remove(filepath.Join(w.Home, ".claude", "projects", "p-fin", markedSessionID+".jsonl")); err != nil {
		t.Fatal(err)
	}
	runOneShot(t)
	assertNothingFromTheMarkedFolder(t, w)
}

// Plans are no longer collected, whatever folder they were written for.
func TestClaudePlansAreNotCollected(t *testing.T) {
	w := stageWorld(t)
	stageClaude(t, w, realUsername(t))
	stageFile(t, w, ".claude/plans/rotate-keys.md", "# Plan\n\nplanmarker\n")
	runOneShot(t)

	objects := collect(t, w)
	if len(bySourceID(mirrorObjects(objects), claudeSource)) == 0 {
		t.Fatal("the transcript beside the plan did not ship")
	}
	for _, o := range objects {
		if strings.Contains(string(o.Payload), "planmarker") || strings.Contains(o.Manifest.NativePath, "plans") {
			t.Errorf("%s: a plan shipped (%s)", o.Key, o.Manifest.NativePath)
		}
	}
}

// An untracked.json that cannot be used stops collection and every command that reads it says
// so, naming the file; it is never repaired behind the owner's back.
func TestAnUnusableUntrackedFileStopsCollectionLoudly(t *testing.T) {
	w := stageWorld(t)
	stageClaude(t, w, realUsername(t))
	const garbage = `{"untracked_schema": 99, "folders": []}`
	stageAbs(t, untrackedStatePath(w), garbage)

	for _, args := range [][]string{{"run", "--once"}, {"preview"}, {"status"}, {"tracking"}, {"tracking", w.Home}} {
		out, err := runExpectingFailure(t, args...)
		if err == nil || !strings.Contains(err.Error()+out, untrackedStatePath(w)) {
			t.Errorf("%v: err = %v, want a failure naming the file\n%s", args, err, out)
		}
	}
	if got := len(bySourceID(mirrorObjects(collect(t, w)), claudeSource)); got != 0 {
		t.Errorf("%d transcripts shipped past an unusable file", got)
	}
	out, _ := runExpectingFailure(t, "doctor")
	if !strings.Contains(out, "not tracked folders") || !strings.Contains(out, "untracked.json") {
		t.Errorf("doctor does not report the file:\n%s", out)
	}
	if state, _ := os.ReadFile(untrackedStatePath(w)); string(state) != garbage {
		t.Errorf("the file was rewritten:\n%s", state)
	}
}

// everyPayload is all that was sent, decrypted, for asking whether a file's content went out.
func everyPayload(t *testing.T, w *world) string {
	t.Helper()
	var all strings.Builder
	for _, o := range collect(t, w) {
		all.Write(o.Payload)
		all.WriteByte('\n')
	}
	return all.String()
}

// D3: the folder on disk decides. Deleted while marked it sends nothing; once it exists again
// without the marker it is tracked, what its sessions left behind is sent, and the record says so.
func TestARecreatedFolderWithoutTheMarkerIsCollectedAgain(t *testing.T) {
	w := stageWorld(t)
	stageClaude(t, w, realUsername(t))
	fin := stageMarkedFolder(t, w)
	runOneShot(t)
	if err := os.RemoveAll(fin); err != nil {
		t.Fatal(err)
	}
	runOneShot(t)
	assertNothingFromTheMarkedFolder(t, w)
	if _, line := theRecord(t, w); line.Status != "folder_gone" {
		t.Fatalf("the record of the deleted folder says %q", line.Status)
	}

	if err := os.MkdirAll(fin, 0o700); err != nil {
		t.Fatal(err)
	}
	runOneShot(t)
	sent := everyPayload(t, w)
	for _, left := range []string{"finmarker-transcript", "finmarker-spill", "finmarker-memory", "finmarker-history", "finmarker-todo"} {
		if !strings.Contains(sent, left) {
			t.Errorf("%s was not sent once the folder was back without its marker", left)
		}
	}
	if _, line := theRecord(t, w); line.Status != "unmarked" {
		t.Errorf("the record of the folder that is tracked again says %q", line.Status)
	}
	w.plane.assertClean(t)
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

	sent := everyPayload(t, w)
	for _, held := range []string{"orphanmarker-history", "orphanmarker-todo"} {
		if strings.Contains(sent, held) {
			t.Errorf("%s was sent although its folder is unknown", held)
		}
	}
	if !strings.Contains(sent, "orphanmarker-memory") {
		t.Error("memory of an unknown folder was not sent")
	}
	const count = "2 files held back, not sent: the folder could not be established (usually the transcript is gone)"
	if out := run(t, "doctor"); !strings.Contains(out, count) {
		t.Errorf("doctor does not count the held files:\n%s", out)
	}
	if _, err := os.Lstat(untrackedStatePath(w)); !os.IsNotExist(err) {
		t.Errorf("nothing was marked, yet the state file exists: %v", err)
	}
}

// A7: a session's spill files and subagent sidecars are walked before its transcript, and here
// nothing else of the project (no memory, no earlier run) has named the folder first.
func TestSidecarsOfAMarkedFolderWalkedBeforeItsTranscriptAreNotSent(t *testing.T) {
	w := stageWorld(t)
	stageClaude(t, w, realUsername(t))
	fin := filepath.Join(w.Home, "work", "fin")
	stageAbs(t, filepath.Join(fin, ".notrajectories"), "")
	project := ".claude/projects/p-fin/"
	stageFile(t, w, project+markedSessionID+"/tool-results/toolu_01.txt", "finmarker-spill\n")
	stageFile(t, w, project+markedSessionID+"/subagents/agent-a1.meta.json", `{"description":"finmarker-meta"}`)
	stageFile(t, w, project+markedSessionID+".jsonl",
		fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"role":"user","content":"finmarker-transcript"}}`+"\n", markedSessionID, fin))
	runOneShot(t)

	if len(bySourceID(mirrorObjects(collect(t, w)), claudeSource)) == 0 {
		t.Fatal("the tracked session beside the marked folder did not ship")
	}
	assertNothingFromTheMarkedFolder(t, w)
}
