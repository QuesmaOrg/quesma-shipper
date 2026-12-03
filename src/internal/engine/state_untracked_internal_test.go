package engine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

// An install with no marked folder writes the document it always wrote, so a rollback costs it
// nothing. With one, an older binary decodes without the section, so its checksum fails and the
// store is discarded once, loudly, never half-trusted.
func TestRememberedFoldersChecksumAndDowngrade(t *testing.T) {
	at := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	one := []sources.UntrackedFolder{{Dir: "/home/u/git/fin", Status: sources.FolderGone, Since: at, FirstSeen: at, Nonce: strings.Repeat("ab", 16)}}
	for name, untracked := range map[string][]sources.UntrackedFolder{"nil": nil, "empty": {}, "one": one} {
		raw, err := encode("3f2504e0-4f89-41d3-9a0c-0305e82c3301", at, map[string]string{"claude-code-transcripts": strings.Repeat("a", 64)},
			map[Key]Fingerprint{{SourceID: "test", ID: "/session.jsonl"}: {SourceHash: strings.Repeat("b", 64)}}, untracked)
		if err != nil {
			t.Fatal(err)
		}
		var doc wireDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if sum, err := checksumOf(doc); err != nil || sum != doc.Checksum {
			t.Fatalf("%s: this build rejects its own document: %v", name, err)
		}
		// Older readers omit the new field when verifying their typed document's checksum.
		doc.UntrackedFolders = nil
		if sum, err := checksumOf(doc); err != nil || (sum == doc.Checksum) != (len(untracked) == 0) {
			t.Errorf("%s: unexpected downgrade behaviour: %v", name, err)
		}
		if strings.Contains(string(raw), "untracked_folders") != (len(untracked) > 0) {
			t.Errorf("%s: an install with no mark acquired a new field, or one with a mark lost it:\n%s", name, raw)
		}
	}
}
