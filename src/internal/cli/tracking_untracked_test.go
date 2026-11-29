package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuesmaOrg/quesma-shipper/app"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

// trackingHome is a home directory and a state directory, with HOME pointing at the first so
// the verdicts print the way a developer sees them.
func trackingHome(t *testing.T) (home, state string, filter func() *sources.RepoFilter) {
	t.Helper()
	home, state = t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	return home, state, func() *sources.RepoFilter { return catalog.RepoFilter(state) }
}

// tilde is a path under the home directory as the commands print it on this platform.
func tilde(rel string) string { return "~" + filepath.FromSlash(rel) }

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func gitConfig(t *testing.T, repo, body string) {
	t.Helper()
	mkdirs(t, filepath.Join(repo, ".git"))
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A marked folder is told what leaves the machine about it: its path and its remotes, with the
// values, and nothing when the record is switched off.
func TestFolderVerdictSaysWhatIsReported(t *testing.T) {
	home, _, filter := trackingHome(t)
	api, notes, mirror := filepath.Join(home, "git", "api"), filepath.Join(home, "notes"), filepath.Join(home, "git", "mirror")
	mkdirs(t, filepath.Join(api, "pkg"), notes)
	gitConfig(t, api, "[remote \"origin\"]\n\turl = https://jane:ghp_secret@github.com/acme/api.git\n")
	gitConfig(t, mirror, "[remote \"origin\"]\n\turl = git@github.com:acme/mirror.git\n[remote \"upstream\"]\n\turl = https://gitlab.com/core/mirror\n")
	attr := filter()
	for _, dir := range []string{api, notes, mirror} {
		if err := attr.Untrack(dir); err != nil {
			t.Fatal(err)
		}
	}
	const head, again = ": not tracked\n  because of ", "\n  to track again: remove that file\n"
	apiT, notesT, mirrorT := tilde("/git/api"), tilde("/notes"), tilde("/git/mirror")
	apiReported := "  reported to your organisation once a run sees the marker: the path " + apiT + " and its git remotes (github.com/acme/api), nothing from inside\n"
	for _, c := range []struct {
		name, dir, want string
	}{
		{"a repository", api, apiT + head + tilde("/git/api/.notrajectories") + again + apiReported},
		{"a folder inside it", filepath.Join(api, "pkg"), tilde("/git/api/pkg") + head + tilde("/git/api/.notrajectories") + " (parent folder)" + again + apiReported},
		{"a plain folder", notes, notesT + head + tilde("/notes/.notrajectories") + again +
			"  reported to your organisation once a run sees the marker: the path " + notesT + ", nothing from inside\n"},
		{"two remotes", mirror, mirrorT + head + tilde("/git/mirror/.notrajectories") + again +
			"  reported to your organisation once a run sees the marker: the path " + mirrorT + " and its git remotes (github.com/acme/mirror, gitlab.com/core/mirror), nothing from inside\n"},
	} {
		if got := folderVerdict(attr, c.dir, true, palette{}); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	if got, want := folderVerdict(attr, api, false, palette{}), apiT+head+tilde("/git/api/.notrajectories")+again; got != want {
		t.Errorf("with the record disabled nothing is reported:\n got %q\nwant %q", got, want)
	}
	if got := folderVerdict(attr, filepath.Join(home, "git"), true, palette{}); strings.Contains(got, "reported") {
		t.Errorf("a tracked folder has nothing reported about it:\n%s", got)
	}
}

// A folder deleted while marked has no marker to point at. The answer says it is remembered,
// names the deleted folder when another one was asked about, and lifts once the folder is back
// without a marker.
func TestFolderVerdictForAFolderDeletedWhileMarked(t *testing.T) {
	home, _, filter := trackingHome(t)
	fin := filepath.Join(home, "git", "fin")
	mkdirs(t, filepath.Join(fin, "pkg"))
	first := filter()
	if err := first.Untrack(fin); err != nil {
		t.Fatal(err)
	}
	first.Marker(fin)
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(fin); err != nil {
		t.Fatal(err)
	}

	attr := filter()
	if got, want := folderVerdict(attr, fin, true, palette{}), tilde("/git/fin")+": not tracked\n  remembered: it was marked when last seen, and is gone\n  to track again: create "+tilde("/git/fin")+" again without a .notrajectories file\n"; got != want {
		t.Errorf("the deleted folder:\n got %q\nwant %q", got, want)
	}
	if got, want := folderVerdict(attr, filepath.Join(fin, "pkg"), true, palette{}), tilde("/git/fin/pkg")+": not tracked\n  remembered: "+tilde("/git/fin")+" was marked when last seen, and is gone\n  to track again: create "+tilde("/git/fin")+" again without a .notrajectories file\n"; got != want {
		t.Errorf("a folder below it:\n got %q\nwant %q", got, want)
	}
	pal := ansiPalette()
	if got := folderVerdict(attr, fin, true, pal); !strings.HasPrefix(got, pal.bold+tilde("/git/fin")+pal.reset+pal.yellow+": not tracked"+pal.reset+"\n") {
		t.Errorf("the coloured verdict: %q", got)
	}

	mkdirs(t, fin)
	if got, want := folderVerdict(filter(), fin, true, palette{}), tilde("/git/fin")+": tracked\n  to stop: add an empty file "+tilde("/git/fin/.notrajectories")+"\n"; got != want {
		t.Errorf("the folder back without a marker:\n got %q\nwant %q", got, want)
	}
}

// Pressing t on a row whose folder was deleted while marked has no file to remove, so it says
// what would track the folder again and touches nothing.
func TestToggleOnADeletedMarkedFolderExplains(t *testing.T) {
	home, _, filter := trackingHome(t)
	acme := filepath.Join(home, "client-acme")
	mkdirs(t, acme)
	first := filter()
	if err := first.Untrack(acme); err != nil {
		t.Fatal(err)
	}
	first.Marker(acme)
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(acme); err != nil {
		t.Fatal(err)
	}

	pal := ansiPalette()
	b := &browser{rows: browseRows(home, sources.MarkerPath(acme)), attr: filter(), pal: pal, open: "claude-code", sel: 1}
	if err := b.toggle(); err != nil {
		t.Fatal(err)
	}
	want := "not tracked because " + tilde("/client-acme") + " was marked when last seen and is gone, it is tracked again once that folder exists without a .notrajectories file"
	if b.status != want || b.statusStyle != pal.dim {
		t.Errorf("status %q, want %q in the dim style", b.status, want)
	}
	if _, err := os.Lstat(acme); !os.IsNotExist(err) {
		t.Errorf("the toggle created %s: %v", acme, err)
	}
	if screen := b.screen(testNow, false); !strings.Contains(screen, want) {
		t.Errorf("the status line is not on the screen:\n%s", screen)
	}

	// With the folder back and marked, t removes the marker as for any other row.
	mkdirs(t, acme)
	live := filter()
	if err := live.Untrack(acme); err != nil {
		t.Fatal(err)
	}
	b = &browser{rows: browseRows(home, sources.MarkerPath(acme)), attr: live, pal: pal, open: "claude-code", sel: 1}
	if err := b.toggle(); err != nil || b.status != "" {
		t.Fatalf("toggle on a live marker: %v, status %q", err, b.status)
	}
	if _, marked := live.Marker(acme); marked {
		t.Error("the marker on disk was not removed")
	}
}

// The reported line names remotes as host and path, the way the uploaded record holds them.
func TestReportedLine(t *testing.T) {
	home, _, _ := trackingHome(t)
	dir := filepath.Join(home, "git", "fin")
	if got, want := reportedLine(sources.UntrackedFolder{Dir: dir}), "reported to your organisation once a run sees the marker: the path "+app.HomeTilde(dir)+", nothing from inside"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := rememberedReason(dir, dir), "remembered: it was marked when last seen, and is gone"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
