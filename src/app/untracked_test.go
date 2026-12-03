package app

import (
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/config"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

// A source emptied by held files is not drift: never "nothing found, the agent may have changed
// where it writes", in the agent view or the technical one.
func TestASourceEmptiedByHeldFilesIsNotDrift(t *testing.T) {
	src := config.ResolvedSource{Source: sources.Source{ID: "claude-code-context", Family: "claude-code"}, Enabled: true}
	emptied := sources.Discovery{Health: sources.RootPresentNoMatch, Held: 12, Reason: "for every file this source found, the folder could not be established (usually the transcript is gone)"}
	rows, collecting, _ := familyRows("Claude Code", []sourceProbe{{src: src, d: emptied}}, familyUpload{}, time.Now(), false)
	if collecting || len(rows) != 2 || rows[1].Detail != emptied.Reason {
		t.Errorf("emptied by held files: %+v, want the reason", rows)
	}
	for _, row := range rows {
		if row.Sev >= SevWarn || strings.Contains(row.Detail+row.Brief, "nothing found") {
			t.Errorf("held files read as drift: %+v", row)
		}
	}
	if tech := discoveryRows(src, emptied); len(tech) != 1 || tech[0].Sev != SevDim || tech[0].Fix != "" {
		t.Errorf("technical row for a source emptied by held files: %+v, want it dim and with no fix", tech)
	}
}
