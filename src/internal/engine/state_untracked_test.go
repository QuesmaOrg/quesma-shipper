package engine_test

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/engine"
	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

// twoRemembered is a repository with everything a record can carry and a plain deleted folder.
func twoRemembered(base string) []sources.UntrackedFolder {
	at := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	fin := sources.UntrackedFolder{Dir: filepath.Join(base, "git", "fin"), Status: sources.FolderMarked, Since: at, FirstSeen: at.Add(-24 * time.Hour), Nonce: strings.Repeat("ab", 16)}
	gone := fin
	gone.Dir, gone.Status = filepath.Join(base, "git", "gone"), sources.FolderGone
	fin.Remotes, fin.ProjectDirs = []formats.Remote{{Name: "origin", Host: "github.com", Path: "acme/fin"}}, []string{"-Users-u-git-fin"}
	return []sources.UntrackedFolder{fin, gone}
}

// The section is written only when it changes, sorted by dir, never in a shape its own load would
// refuse, and round-trips field for field through Peek and the next Open. It outlives what else
// rewrites the document (a spec change, the vanished-file sweep), and emptied it is dropped.
func TestRememberedFoldersAreStoredOnChangeAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, engine.FileName)
	want := twoRemembered(dir)
	s := open(t, dir)
	set := func(recs ...sources.UntrackedFolder) {
		t.Helper()
		if err := s.SetUntracked(recs); err != nil {
			t.Fatal(err)
		}
	}
	set()
	set([]sources.UntrackedFolder{}...)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("nothing to remember wrote the document: %v", err)
	}
	set(want[1], want[0])
	before, stat := readFile(t, path), statMTime(t, path)
	if info, _ := os.Lstat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode %#o, want 0600", info.Mode().Perm())
	}
	set(want...)
	set(want[1], want[0])
	set(s.Untracked()...)
	bad := want[0]
	bad.Dir = "rel"
	err := s.SetUntracked(append(twoRemembered(dir), bad))
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "dir is not an absolute, cleaned path") {
		t.Errorf("SetUntracked = %v, want an error naming %s and the field", err, path)
	}
	if string(readFile(t, path)) != string(before) || !statMTime(t, path).Equal(stat) || !reflect.DeepEqual(s.Untracked(), want) {
		t.Error("storing the same folders, or a refused record, rewrote fingerprints.json or changed the store")
	}

	if err := commit(s, key("/x/a.jsonl"), fingerprint()); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{strings.Repeat("a", 64), strings.Repeat("c", 64)} {
		if _, err := s.EnsureSpec("claude-code-transcripts", spec); err != nil {
			t.Fatal(err)
		}
	}
	if err := commit(s, key("/x/b.jsonl"), fingerprint()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DropVanished("claude-code-transcripts", map[string]bool{}); err != nil || n != 1 {
		t.Fatalf("DropVanished = %d, %v", n, err)
	}
	s.Close()
	if doc, err := engine.Peek(dir); err != nil || !reflect.DeepEqual(doc.Untracked, want) {
		t.Errorf("Peek read %+v, %v\nwant      %+v", doc.Untracked, err, want)
	}
	s = open(t, dir)
	if got := s.Untracked(); !reflect.DeepEqual(got, want) {
		t.Errorf("Open read %+v\nwant      %+v", got, want)
	}
	set()
	if raw := readFile(t, path); strings.Contains(string(raw), "untracked_folders") {
		t.Errorf("an emptied section is still written:\n%s", raw)
	}
}

// A document written by hand or by a later build in the frozen shape loads field for field.
func TestFrozenRememberedFolderLoads(t *testing.T) {
	dir := t.TempDir()
	gone := filepath.Join(dir, "git", "gone")
	doc := `{"state_schema": 1, "entries": [], "untracked_folders": [{"dir": ` + jsonString(gone) + `, "status": "gone",
		"since": "2026-11-20T08:00:00Z", "first_seen": "2026-11-01T09:30:00Z", "nonce": "00112233445566778899aabbccddeeff",
		"remotes": [{"name": "origin", "host": "github.com", "path": "acme/gone"}], "project_dirs": ["-Users-u-git-gone"]}]}`
	writeFile(t, filepath.Join(dir, engine.FileName), []byte(doc))
	if err := formats.ValidateRaw(formats.FingerprintState, []byte(doc)); err != nil {
		t.Fatalf("the frozen document does not satisfy the schema: %v", err)
	}
	want := []sources.UntrackedFolder{{
		Dir: gone, Status: sources.FolderGone,
		Since: time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC), FirstSeen: time.Date(2026, 11, 1, 9, 30, 0, 0, time.UTC),
		Nonce:   "00112233445566778899aabbccddeeff",
		Remotes: []formats.Remote{{Name: "origin", Host: "github.com", Path: "acme/gone"}}, ProjectDirs: []string{"-Users-u-git-gone"},
	}}
	if got, err := engine.Peek(dir); err != nil || !reflect.DeepEqual(got.Untracked, want) {
		t.Fatalf("loaded %+v, %v\nwant   %+v", got.Untracked, err, want)
	}
}

// The section is covered by the checksum, and one record that fails validation fails the load
// like any other bad value: nothing is half-trusted. The refusal is one line that names no
// folder, the store continues empty with the usual warning, and the marks are forgotten.
func TestATamperedOrInvalidRememberedFolderDiscardsTheStore(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if err := s.SetUntracked(twoRemembered(dir)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	written := string(readFile(t, filepath.Join(dir, engine.FileName)))
	const rest = `"since": "2026-11-20T08:00:00Z", "first_seen": "2026-11-01T09:30:00Z", "nonce": "00112233445566778899aabbccddeeff"`
	good := `{"dir": "/home/u/git/kept", "status": "marked", ` + rest + `}`
	for name, doc := range map[string]string{
		"checksum":       strings.Replace(written, `"status": "gone"`, `"status": "marked"`, 1),
		"relative dir":   `{"dir": "secret-client", "status": "gone", ` + rest + `}`,
		"retired status": `{"dir": "/home/u/secret-client", "status": "unmarked", ` + rest + `}`,
		"repeated dir":   good,
		"not a record":   `"/home/u/secret-client"`,
	} {
		if name != "checksum" {
			doc = `{"state_schema": 1, "untracked_folders": [` + good + `, ` + doc + `], "entries": [{"source_id": "claude-code-transcripts", "native_path": "/x/a.jsonl"}]}`
		} else if doc == written {
			t.Fatalf("could not tamper with the status; document shape changed:\n%s", written)
		}
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, engine.FileName), []byte(doc))
		_, err := engine.Peek(dir)
		if err == nil || strings.Contains(err.Error(), "secret-client") || strings.Contains(err.Error(), "\n") || name == "checksum" && !strings.Contains(err.Error(), "checksum") {
			t.Errorf("%s: Peek = %v, want a one-line refusal that names no folder", name, err)
		}
		if s := open(t, dir); !s.Corrupt() || s.Len() != 0 || len(s.Untracked()) != 0 {
			t.Errorf("%s: corrupt=%v entries=%d remembered=%d, want the store discarded whole", name, s.Corrupt(), s.Len(), len(s.Untracked()))
		}
	}
}

// Opt-outs outlive what forgets fingerprints. A re-enrolled machine wakes up to another install's
// document: its entries are discarded, its marked and deleted folders are not. `state prune`
// leaves them alone and `state reset` keeps them.
func TestRememberedFoldersSurviveAnotherInstallPruneAndReset(t *testing.T) {
	dir := t.TempDir()
	seedForeignDoc(t, dir, 2)
	foreign, err := engine.Open(dir, otherInstall)
	if err != nil {
		t.Fatal(err)
	}
	want := twoRemembered(t.TempDir())
	if err := foreign.SetUntracked(want); err != nil {
		t.Fatal(err)
	}
	foreign.Close()

	s := open(t, dir)
	if !s.Corrupt() || s.Len() != 0 || !reflect.DeepEqual(s.Untracked(), want) {
		t.Fatalf("corrupt=%v entries=%d remembered %+v, want the foreign entries discarded and the folders kept", s.Corrupt(), s.Len(), s.Untracked())
	}
	if err := commit(s, key(filepath.Join(dir, "missing.jsonl")), fingerprint()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if removed, _, err := engine.Prune(dir, installID, false); err != nil || removed != 1 {
		t.Fatalf("prune removed %d, %v", removed, err)
	}
	if doc, err := engine.Peek(dir); err != nil || doc.InstallID != installID || !reflect.DeepEqual(doc.Untracked, want) {
		t.Errorf("after prune: install %q, remembered %+v, %v", doc.InstallID, doc.Untracked, err)
	}
	s = open(t, dir)
	if err := commit(s, key("/x/a.jsonl"), fingerprint()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if removed, err := engine.Reset(dir, installID, false); err != nil || removed != 1 {
		t.Fatalf("reset removed %d, %v", removed, err)
	}
	if doc, err := engine.Peek(dir); err != nil || len(doc.Entries) != 0 || !reflect.DeepEqual(doc.Untracked, want) {
		t.Errorf("after reset: %d entries, remembered %+v, %v", len(doc.Entries), doc.Untracked, err)
	}
}
