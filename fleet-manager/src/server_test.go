package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestEnrollMachineFields(t *testing.T) {
	for _, tc := range []struct {
		name, hostname, platform, invalidField, limit string
	}{
		{"normal", "laptop.local", "linux/amd64", "", ""},
		{"empty", "", "", "", ""},
		{"limits", strings.Repeat("a", 255), strings.Repeat("b", 64), "", ""},
		{"hostname bytes", strings.Repeat("é", 128), "", "hostname", "255"},
		{"platform bytes", "", strings.Repeat("a", 65), "platform", "64"},
		{"newline", "a\nb", "", "hostname", "255"},
		{"nul", "a\x00b", "", "hostname", "255"},
		{"unicode control", "", "a\u0085b", "platform", "64"},
		{"invalid hostname", "INVALID_BYTE", "", "hostname", "255"},
		{"invalid platform", "", "INVALID_BYTE", "platform", "64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, store := testAdminServer(t)
			manager, _ := server.manager.ForOrganization("acme")
			ctx := t.Context()
			grant, err := manager.CreateGrant(ctx, manager.time().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			id := testInstall(t, uuid.NewString(), "")
			req := enrollRequest{Grant: grant, InstallID: id.InstallID, DevicePublicKey: id.DevicePublicKey, AgeRecipient: id.AgeRecipient, Hostname: tc.hostname, Platform: tc.platform}
			body, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.ReplaceAll(body, []byte("INVALID_BYTE"), []byte{0xff})
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/enroll", bytes.NewReader(body)))
			raw, _, err := store.Get(ctx, installKey("acme", id.InstallID))
			if tc.invalidField != "" {
				if w.Code != 400 || !strings.Contains(w.Body.String(), tc.invalidField) || !strings.Contains(w.Body.String(), tc.limit) {
					t.Errorf("status %d, body %s", w.Code, w.Body.String())
				}
				if !errors.Is(err, ErrNotFound) {
					t.Errorf("reading rejected install: got %v, want ErrNotFound", err)
				}
				return
			}
			if w.Code != 200 || err != nil {
				t.Fatalf("status %d, store error %v", w.Code, err)
			}
			var rec InstallRecord
			if err := json.Unmarshal(raw, &rec); err != nil {
				t.Fatal(err)
			}
			if rec.Hostname != tc.hostname || rec.Platform != tc.platform {
				t.Errorf("stored hostname %q and platform %q", rec.Hostname, rec.Platform)
			}
		})
	}
}

func TestInstallIDCanonicalizedAcrossEnrollAuthAndRevocation(t *testing.T) {
	server, store := testAdminServer(t)
	manager, _ := server.manager.ForOrganization("acme")
	ctx := t.Context()
	grant, err := manager.CreateGrant(ctx, manager.time().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	lowerID := "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	upperID := strings.ToUpper(lowerID)
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id1 := testInstall(t, upperID, "")
	id1.DevicePublicKey = base64.StdEncoding.EncodeToString(pub1)

	body, _ := json.Marshal(enrollRequest{
		Grant: grant, InstallID: upperID, DevicePublicKey: id1.DevicePublicKey, AgeRecipient: id1.AgeRecipient,
	})
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/enroll", bytes.NewReader(body)))
	if w.Code != 200 {
		t.Fatalf("enroll uppercase: %d %s", w.Code, w.Body.String())
	}

	// Only the canonical lowercase record may exist; an uppercase key must never be created.
	if _, _, err := store.Get(ctx, installKey("acme", upperID)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("uppercase install key read = %v, want ErrNotFound", err)
	}
	raw, _, err := store.Get(ctx, installKey("acme", lowerID))
	if err != nil {
		t.Fatalf("canonical install key missing: %v", err)
	}
	var stored InstallRecord
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.InstallID != lowerID {
		t.Fatalf("stored InstallID = %q, want %q", stored.InstallID, lowerID)
	}

	// A second device claiming the lowercase form must conflict instead of aliasing the upload prefix.
	id2 := testInstall(t, lowerID, "")
	body2, _ := json.Marshal(enrollRequest{
		Grant: grant, InstallID: lowerID, DevicePublicKey: id2.DevicePublicKey, AgeRecipient: id2.AgeRecipient,
	})
	w = httptest.NewRecorder()
	server.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/enroll", bytes.NewReader(body2)))
	if w.Code != 409 {
		t.Fatalf("conflicting lowercase re-enroll = %d %s, want 409", w.Code, w.Body.String())
	}

	// Both case variants authenticate against the single canonical record until revoked.
	cfgBody := []byte(`{"agent_version":"test","config_versions":[1]}`)
	for _, id := range []string{lowerID, upperID} {
		w = httptest.NewRecorder()
		server.Handler().ServeHTTP(w, signedRequest("POST", "/v1/config", cfgBody, id, priv1, ""))
		if w.Code != 200 {
			t.Fatalf("config auth with %s: %d %s", id, w.Code, w.Body.String())
		}
	}

	// Revoking via the uppercase ID revokes the canonical record and blocks both variants.
	if err := manager.RevokeInstall(ctx, upperID); err != nil {
		t.Fatalf("revoke uppercase: %v", err)
	}
	for _, id := range []string{lowerID, upperID} {
		w = httptest.NewRecorder()
		server.Handler().ServeHTTP(w, signedRequest("POST", "/v1/config", cfgBody, id, priv1, ""))
		if w.Code != 403 {
			t.Fatalf("post-revoke config auth with %s: %d %s, want 403", id, w.Code, w.Body.String())
		}
	}
}
