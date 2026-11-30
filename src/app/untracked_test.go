package app

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/config"
	"github.com/QuesmaOrg/quesma-shipper/internal/controlplane"
	"github.com/QuesmaOrg/quesma-shipper/internal/engine"
	"github.com/QuesmaOrg/quesma-shipper/internal/identity"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

// The doctor line counts the folders that are not tracked now, says how many of them are only
// remembered, and says what is reported about them. It is advisory: never a warning.
func TestUntrackedRowCountsAndSaysWhatIsReported(t *testing.T) {
	marked, gone := sources.UntrackedFolder{Status: sources.FolderMarked}, sources.UntrackedFolder{Status: sources.FolderGone}
	const reported = "; the path and git remotes of each are reported to your organisation, nothing from inside"
	for _, c := range []struct {
		folders  []sources.UntrackedFolder
		reported bool
		want     string
	}{
		{[]sources.UntrackedFolder{marked}, true, "1 folder" + reported},
		{[]sources.UntrackedFolder{marked, gone, marked}, true, "3 folders (1 deleted, remembered)" + reported},
		{[]sources.UntrackedFolder{gone, gone}, true, "2 folders (2 deleted, remembered)" + reported},
		{[]sources.UntrackedFolder{marked, gone}, false, "2 folders (1 deleted, remembered); not reported, shipper-untracked is disabled by configuration"},
	} {
		rows := untrackedRows(c.folders, c.reported)
		if len(rows) != 1 || rows[0].Label != "not tracked" || rows[0].Detail != c.want || rows[0].Sev != SevDim || rows[0].Fix != "" {
			t.Errorf("%+v, want one dim row saying %q", rows, c.want)
		}
	}
	if rows := untrackedRows(nil, true); len(rows) != 0 {
		t.Errorf("nothing remembered: %+v, want no row", rows)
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
	if tech := discoveryRows(src, collected); len(tech) != 2 || tech[1].Label != "  held" || tech[1].Detail != want || tech[1].Sev != SevDim {
		t.Errorf("technical rows %+v, want a dim held line", tech)
	}
	if tech := discoveryRows(src, emptied); len(tech) != 1 || tech[0].Sev != SevDim || tech[0].Fix != "" || !strings.HasPrefix(heldDetail(1), "1 file held back") {
		t.Errorf("technical row for a source emptied by held files: %+v, want it dim and with no fix", tech)
	}
}

// A9: the marked and the deleted folders stay through joining another organisation. The document
// still belongs to the old install, and the new one discards its entries, not its opt-outs.
func TestReenrollmentKeepsRememberedFolders(t *testing.T) {
	paths := enrolledConfigServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(controlplane.EnrollResponse{Organization: "new-org"})
	})
	_, old := enrolledIdentity(t, paths.StateDir)
	revoked := &controlplane.Revocation{InstallID: old.InstallID, Organization: old.Organization, Endpoint: old.Endpoint, DetectedAt: time.Now(), Notified: true}
	if err := revoked.Save(paths.StateDir); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	base := t.TempDir()
	want := []sources.UntrackedFolder{
		{Dir: filepath.Join(base, "fin"), Status: sources.FolderMarked, Since: at, FirstSeen: at, Nonce: strings.Repeat("ab", 16)},
		{Dir: filepath.Join(base, "gone"), Status: sources.FolderGone, Since: at, FirstSeen: at, Nonce: strings.Repeat("cd", 16)},
	}
	store, err := engine.Open(paths.StateDir, old.InstallID)
	if err == nil {
		err = store.SetUntracked(want)
		store.Close()
	}
	if err != nil {
		t.Fatal(err)
	}

	if res, err := testLogin(old.Endpoint, "new-token", false); err != nil || res.Organization != "new-org" {
		t.Fatalf("reenroll: %+v, %v", res, err)
	}
	unit, err := identity.Load(paths.StateDir)
	if err != nil || unit.InstallID.String() == old.InstallID {
		t.Fatalf("the new identity: %v", err)
	}
	store, err = engine.Open(paths.StateDir, unit.InstallID.String())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if recs := store.Untracked(); !store.Corrupt() || !reflect.DeepEqual(recs, want) {
		t.Errorf("the new install's first run remembers %+v (discarded=%v), want the marked and the deleted folder", recs, store.Corrupt())
	}
}
