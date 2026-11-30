package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuesmaOrg/quesma-shipper/app"
	"github.com/QuesmaOrg/quesma-shipper/internal/config"
	"github.com/QuesmaOrg/quesma-shipper/internal/engine"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

// trackingHome is a home directory and a state directory, with HOME pointing at the first so
// the verdicts print the way a developer sees them. filter is the one the commands build: the
// remembered folders come from fingerprints.json through the lock-free Peek.
func trackingHome(t *testing.T) (home, state string, filter func() *sources.RepoFilter) {
	t.Helper()
	home, state = t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	return home, state, func() *sources.RepoFilter {
		return app.PeekFilter(&config.Effective{Catalog: catalog}, config.Paths{StateDir: state})
	}
}

// deletedWhileMarked marks dir, stores what a run would have seen under the state lock, and deletes it.
func deletedWhileMarked(t *testing.T, state string, f *sources.RepoFilter, dir string) {
	t.Helper()
	write(t, sources.MarkerPath(dir), "")
	f.Marker(dir)
	store, err := engine.Open(state, "")
	if err == nil {
		err = store.SetUntracked(f.Untracked())
		store.Close()
	}
	if err == nil {
		err = os.RemoveAll(dir)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// tilde is a path under the home directory as the commands print it on this platform.
func tilde(rel string) string { return "~" + filepath.FromSlash(rel) }

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A tracked folder is told how to stop, at the repository when it is inside one. A marked folder
// is told which file does it and what leaves the machine about it: its path and its remotes, with
// the values, and nothing when the record is switched off.
func TestFolderVerdict(t *testing.T) {
	home, _, filter := trackingHome(t)
	api, notes, mirror, hot := filepath.Join(home, "git", "api"), filepath.Join(home, "notes"), filepath.Join(home, "git", "mirror"), filepath.Join(home, "wt", "hot")
	write(t, filepath.Join(api, "pkg", "x.go"), "")
	write(t, filepath.Join(api, ".git", "config"), "[remote \"origin\"]\n\turl = https://jane:ghp_secret@github.com/acme/api.git\n")
	write(t, filepath.Join(api, ".git", "worktrees", "hot", "commondir"), "../..\n")
	write(t, filepath.Join(hot, ".git"), "gitdir: "+filepath.Join(api, ".git", "worktrees", "hot")+"\n")
	write(t, filepath.Join(mirror, ".git", "config"), "[remote \"origin\"]\n\turl = git@github.com:acme/mirror.git\n[remote \"upstream\"]\n\turl = https://gitlab.com/core/mirror\n")
	write(t, filepath.Join(notes, "x.md"), "")
	attr := filter()
	apiT, notesT, mirrorT := tilde("/git/api"), tilde("/notes"), tilde("/git/mirror")
	if got, want := folderVerdict(attr, notes, true, palette{}), notesT+": tracked\n  to stop: add an empty file "+tilde("/notes/.notrajectories")+"\n"; got != want {
		t.Errorf("a tracked folder:\n got %q\nwant %q", got, want)
	}
	if got := folderVerdict(attr, filepath.Join(api, "pkg"), true, palette{}); !strings.Contains(got, tilde("/git/api/.notrajectories")+" (stops the whole repository)") {
		t.Errorf("a folder inside a checkout should be pointed at the repository's marker:\n%s", got)
	}

	for _, dir := range []string{api, notes, mirror} {
		if err := attr.Untrack(dir); err != nil {
			t.Fatal(err)
		}
	}
	const head, again, reported = ": not tracked\n  because of ", "\n  to track again: remove that file\n", "  reported to your organisation once a run sees the marker: the path "
	apiReported := reported + apiT + " and its git remotes (github.com/acme/api), nothing from inside\n"
	for _, c := range []struct {
		name, dir, want string
	}{
		{"a repository", api, apiT + head + tilde("/git/api/.notrajectories") + again + apiReported},
		{"a folder inside it", filepath.Join(api, "pkg"), tilde("/git/api/pkg") + head + tilde("/git/api/.notrajectories") + " (parent folder)" + again + apiReported},
		{"a worktree of it", hot, tilde("/wt/hot") + head + tilde("/git/api/.notrajectories") + " (main checkout)" + again + apiReported},
		{"a plain folder", notes, notesT + head + tilde("/notes/.notrajectories") + again + reported + notesT + ", nothing from inside\n"},
		{"two remotes", mirror, mirrorT + head + tilde("/git/mirror/.notrajectories") + again + reported + mirrorT + " and its git remotes (github.com/acme/mirror, gitlab.com/core/mirror), nothing from inside\n"},
	} {
		if got := folderVerdict(attr, c.dir, true, palette{}); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	if got, want := folderVerdict(attr, api, false, palette{}), apiT+head+tilde("/git/api/.notrajectories")+again; got != want {
		t.Errorf("with the record disabled nothing is reported:\n got %q\nwant %q", got, want)
	}
	if got := folderVerdict(attr, filepath.Join(home, "git"), true, palette{}); strings.Contains(got, "reported") || !strings.Contains(got, ": tracked\n") {
		t.Errorf("a marker in a folder below must not count, and a tracked folder has nothing reported:\n%s", got)
	}
}

// A folder deleted while marked has no marker to point at. The answer says it is remembered,
// names the deleted folder when another one was asked about, and lifts once the folder is back
// without a marker. Pressing t on its row says what would track it again and touches nothing.
func TestVerdictAndToggleForAFolderDeletedWhileMarked(t *testing.T) {
	home, state, filter := trackingHome(t)
	fin := filepath.Join(home, "client-acme")
	deletedWhileMarked(t, state, filter(), fin)

	attr, pal, finT := filter(), ansiPalette(), tilde("/client-acme")
	const again = " again without a .notrajectories file\n"
	if got, want := folderVerdict(attr, fin, true, palette{}), finT+": not tracked\n  remembered: it was marked when last seen, and is gone\n  to track again: create "+finT+again; got != want {
		t.Errorf("the deleted folder:\n got %q\nwant %q", got, want)
	}
	if got, want := folderVerdict(attr, filepath.Join(fin, "pkg"), true, palette{}), tilde("/client-acme/pkg")+": not tracked\n  remembered: "+finT+" was marked when last seen, and is gone\n  to track again: create "+finT+again; got != want {
		t.Errorf("a folder below it:\n got %q\nwant %q", got, want)
	}
	if got := folderVerdict(attr, fin, true, pal); !strings.HasPrefix(got, pal.bold+finT+pal.reset+pal.yellow+": not tracked"+pal.reset+"\n") {
		t.Errorf("the coloured verdict: %q", got)
	}

	b := &browser{rows: browseRows(home, sources.MarkerPath(fin)), attr: attr, pal: pal, open: "claude-code", sel: 1}
	want := "not tracked because " + finT + " was marked when last seen and is gone, it is tracked again once that folder exists without a .notrajectories file"
	if err := b.toggle(); err != nil || b.status != want || b.statusStyle != pal.dim || !strings.Contains(b.screen(testNow, false), want) {
		t.Errorf("toggle: %v, status %q, want %q in the dim style and on the screen", err, b.status, want)
	}
	if _, err := os.Lstat(fin); !os.IsNotExist(err) {
		t.Errorf("the toggle created %s: %v", fin, err)
	}

	// A run holding the state lock does not keep the command from answering.
	store, err := engine.Open(state, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, deleted, _ := filter().Record(fin); !deleted {
		t.Error("the remembered folder is not seen while a run holds the lock")
	}
	store.Close()

	write(t, filepath.Join(fin, "x"), "")
	if got, want := folderVerdict(filter(), fin, true, palette{}), finT+": tracked\n  to stop: add an empty file "+tilde("/client-acme/.notrajectories")+"\n"; got != want {
		t.Errorf("the folder back without a marker:\n got %q\nwant %q", got, want)
	}

	// A fingerprints.json that cannot be loaded remembers nothing: the deleted folder has no answer left.
	if err := os.RemoveAll(fin); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(state, engine.FileName), "{")
	if _, off := filter().Marker(fin); off {
		t.Error("an unloadable fingerprints.json still remembers the folder")
	}
}
