package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/config"
	"github.com/QuesmaOrg/quesma-shipper/internal/controlplane"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

// The doctor line counts the folders that are not tracked now, says how many of them are only
// remembered, and says what is reported about them. It is advisory: never a warning.
func TestUntrackedRowCountsAndSaysWhatIsReported(t *testing.T) {
	marked := sources.UntrackedFolder{Status: sources.FolderMarked}
	gone := sources.UntrackedFolder{Status: sources.FolderGone}
	lifted := sources.UntrackedFolder{Status: sources.FolderUnmarked}
	const reported = "; the path and git remotes of each are reported to your organisation, nothing from inside"
	for _, c := range []struct {
		name     string
		folders  []sources.UntrackedFolder
		reported bool
		want     string
	}{
		{"one marked", []sources.UntrackedFolder{marked}, true, "1 folder" + reported},
		{"one deleted among three", []sources.UntrackedFolder{marked, gone, marked, lifted}, true, "3 folders (1 deleted, remembered)" + reported},
		{"only deleted", []sources.UntrackedFolder{gone, gone}, true, "2 folders (2 deleted, remembered)" + reported},
		{"record disabled", []sources.UntrackedFolder{marked, gone}, false,
			"2 folders (1 deleted, remembered); not reported, shipper-untracked is disabled by configuration"},
	} {
		rows := untrackedRows(c.folders, c.reported)
		if len(rows) != 1 || rows[0].Label != "not tracked" || rows[0].Detail != c.want || rows[0].Sev != SevDim || rows[0].Fix != "" {
			t.Errorf("%s: %+v, want one dim row saying %q", c.name, rows, c.want)
		}
	}
	for name, folders := range map[string][]sources.UntrackedFolder{"nothing remembered": nil, "only folders tracked again": {lifted, lifted}} {
		if rows := untrackedRows(folders, true); len(rows) != 0 {
			t.Errorf("%s: %+v, want no row", name, rows)
		}
	}
}

// Held files are stated, in the agent view and the technical one, and never read as drift: a
// source emptied by them is not "nothing found, the agent may have changed where it writes".
func TestHeldFilesAreStatedAndAreNotDrift(t *testing.T) {
	src := config.ResolvedSource{Source: sources.Source{ID: "claude-code-context", Family: "claude-code"}, Enabled: true}
	const want = "12 files held back, not sent: the folder could not be established (usually the transcript is gone)"
	collected := sources.Discovery{Health: sources.Collected, Sniff: sources.SniffOK, Candidates: make([]sources.Candidate, 3), Held: 12}
	emptied := sources.Discovery{Health: sources.RootPresentNoMatch, Held: 12, Reason: "for every file this source found, the folder could not be established (usually the transcript is gone)"}

	rows, collecting, _ := familyRows("Claude Code", []sourceProbe{{src: src, d: collected}}, familyUpload{}, time.Now(), false)
	if !collecting || len(rows) != 2 || rows[0].Sev != SevOK || rows[0].Rollup || rows[1].Sev != SevDim || !rows[1].Sub || rows[1].Detail != want {
		t.Errorf("collected with held files: %+v, want a healthy headline and one dim line %q", rows, want)
	}
	rows, collecting, _ = familyRows("Claude Code", []sourceProbe{{src: src, d: emptied}}, familyUpload{}, time.Now(), false)
	if collecting || len(rows) != 2 || rows[1].Detail != emptied.Reason {
		t.Errorf("emptied by held files: %+v, want the reason", rows)
	}
	for _, row := range rows {
		if row.Sev >= SevWarn || strings.Contains(row.Detail+row.Brief, "nothing found") {
			t.Errorf("held files read as drift: %+v", row)
		}
	}

	tech := discoveryRows(src, collected)
	if len(tech) != 2 || tech[1].Label != "  held" || tech[1].Detail != want || tech[1].Sev != SevDim {
		t.Errorf("technical rows %+v, want a dim held line", tech)
	}
	if tech := discoveryRows(src, emptied); len(tech) != 1 || tech[0].Sev != SevDim || tech[0].Fix != "" {
		t.Errorf("technical row for a source emptied by held files: %+v, want it dim and with no fix", tech)
	}
	if got := heldDetail(1); !strings.HasPrefix(got, "1 file held back") {
		t.Errorf("singular: %q", got)
	}
}

// seedUntracked leaves three records in the state directory: a marked folder, one deleted while
// marked, and one whose marker was removed.
func seedUntracked(t *testing.T, stateDir string) (marked, gone, lifted string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	marked, gone, lifted = filepath.Join(home, "git", "fin"), filepath.Join(home, "git", "gone"), filepath.Join(home, "git", "lifted")
	first := catalog.RepoFilter(stateDir)
	for _, dir := range []string{marked, gone, lifted} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := first.Untrack(dir); err != nil {
			t.Fatal(err)
		}
		first.Marker(dir)
	}
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	if err := first.Track(lifted); err != nil {
		t.Fatal(err)
	}
	if err := catalog.RepoFilter(stateDir).Save(); err != nil {
		t.Fatal(err)
	}
	return marked, gone, lifted
}

// reenrollmentServer refuses everything but enrollment, which it accepts once accept is set.
func reenrollmentServer(t *testing.T, accept *bool) (config.Paths, *controlplane.Enrollment) {
	t.Helper()
	paths := enrolledConfigServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/enroll" || !*accept {
			http.Error(w, "response lost", 503)
			return
		}
		_ = json.NewEncoder(w).Encode(controlplane.EnrollResponse{Organization: "new-org"})
	})
	_, old := enrolledIdentity(t, paths.StateDir)
	revoked := &controlplane.Revocation{InstallID: old.InstallID, Organization: old.Organization, Endpoint: old.Endpoint, DetectedAt: time.Now(), Notified: true}
	if err := revoked.Save(paths.StateDir); err != nil {
		t.Fatal(err)
	}
	return paths, old
}

// A9: joining another organisation does not carry the name of a folder that is tracked again.
// The marked and the deleted folders stay, a failed attempt changes nothing, and the archive of
// the revoked install keeps the file as it was.
func TestReenrollmentForgetsFoldersThatAreTrackedAgain(t *testing.T) {
	accept := false
	paths, old := reenrollmentServer(t, &accept)
	marked, gone, lifted := seedUntracked(t, paths.StateDir)
	live := filepath.Join(paths.StateDir, "untracked.json")
	before, err := os.ReadFile(live)
	if err != nil || !strings.Contains(string(before), lifted) || !strings.Contains(string(before), `"unmarked"`) {
		t.Fatalf("fixture: %v\n%s", err, before)
	}

	if _, err := testLogin(old.Endpoint, "new-token", false); err == nil {
		t.Fatal("expected the enrollment to fail")
	}
	if now, _ := os.ReadFile(live); !bytes.Equal(now, before) {
		t.Errorf("a failed login changed %s", live)
	}

	accept = true
	if res, err := testLogin(old.Endpoint, "new-token", false); err != nil || res.Organization != "new-org" {
		t.Fatalf("reenroll: %+v, %v", res, err)
	}
	after, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(after), lifted) || strings.Contains(string(after), `"unmarked"`) {
		t.Errorf("the folder that is tracked again is still on record:\n%s", after)
	}
	if !strings.Contains(string(after), marked) || !strings.Contains(string(after), gone) || !strings.Contains(string(after), `"gone"`) {
		t.Errorf("the marked and the deleted folders must stay:\n%s", after)
	}
	archived, err := os.ReadFile(filepath.Join(paths.StateDir, "revoked-installs", old.InstallID, "untracked.json"))
	if err != nil || !bytes.Equal(archived, before) {
		t.Errorf("the archive does not hold the file as it was: %v", err)
	}
}

// An untracked.json that cannot be used stops the re-enrollment with the error naming it, and
// the login goes through once the file is repaired or removed.
func TestReenrollmentStopsOnAnUnusableUntrackedFile(t *testing.T) {
	accept := true
	paths, old := reenrollmentServer(t, &accept)
	live := filepath.Join(paths.StateDir, "untracked.json")
	const garbage = `{"untracked_schema": 7}`
	if err := os.WriteFile(live, []byte(garbage), 0o600); err != nil {
		t.Fatal(err)
	}
	record, _ := os.ReadFile(filepath.Join(paths.StateDir, controlplane.EnrollmentFile))

	_, err := testLogin(old.Endpoint, "new-token", false)
	if err == nil || !strings.Contains(err.Error(), live) {
		t.Fatalf("err = %v, want the load error naming %s", err, live)
	}
	if raw, _ := os.ReadFile(live); string(raw) != garbage {
		t.Errorf("the unusable file was rewritten: %s", raw)
	}
	if now, _ := os.ReadFile(filepath.Join(paths.StateDir, controlplane.EnrollmentFile)); !bytes.Equal(now, record) {
		t.Error("the new enrollment was committed past the error")
	}

	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	if res, err := testLogin(old.Endpoint, "new-token", false); err != nil || res.Organization != "new-org" {
		t.Fatalf("after the file was removed: %+v, %v", res, err)
	}
	if _, err := os.Lstat(live); !os.IsNotExist(err) {
		t.Errorf("re-enrollment created %s: %v", live, err)
	}
}
