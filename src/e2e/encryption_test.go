package e2e

import (
	"bytes"
	"testing"

	"filippo.io/age"
	"github.com/QuesmaOrg/quesma-shipper/internal/transforms"
)

func TestPostQuantumHybridRecipientsEndToEnd(t *testing.T) {
	w := stageForceWorld(t)
	stageClaudeSession(t, w, realUsername(t), claudeSessionID)
	pq, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	writeConfig(t, w, "sources:\n  - id: claude-account\n    enabled: false\n")
	w.plane.mu.Lock()
	w.plane.config = "config_version: 1\nencryption:\n  include_install_recipient: false\n  additional_recipients:\n    - " + pq.Recipient().String() + "\n"
	w.plane.mu.Unlock()

	runOneShot(t)
	puts := w.store.mirrorPuts()
	if len(puts) != 1 {
		t.Fatalf("uploads: %d, want 1", len(puts))
	}
	if !bytes.Contains(puts[0].Body, []byte("-> mlkem768x25519 ")) {
		t.Fatal("uploaded ciphertext is missing mlkem768x25519 stanza")
	}
	m, payload, err := transforms.Open(puts[0].Body, pq)
	if err != nil {
		t.Fatalf("open PQ upload: %v", err)
	}
	if len(payload) == 0 || m.Encryption == nil || len(m.Encryption.RecipientKeyIDs) != 1 || m.Encryption.RecipientKeyIDs[0] != pq.Recipient().String() {
		t.Fatalf("unexpected manifest/payload: %+v", m.Encryption)
	}
}
