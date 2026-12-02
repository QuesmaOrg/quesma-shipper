package main

import (
	"bytes"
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
