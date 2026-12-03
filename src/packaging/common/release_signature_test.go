package common

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func testSigner(t *testing.T, fill byte) *mldsa.PrivateKey {
	t.Helper()
	key, err := NewReleaseSigner(bytes.Repeat([]byte{fill}, mldsa.PrivateKeySize))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// The shipped key file must name a real key: a build without one refuses every update.
func TestEmbeddedReleaseKeys(t *testing.T) {
	if _, err := ReleaseKeys(); err != nil {
		t.Fatalf("%v: run the key ceremony in RELEASE_DOWNLOADS.md", err)
	}
}

func TestVerifyRelease(t *testing.T) {
	ci, backup, stranger := testSigner(t, 1), testSigner(t, 2), testSigner(t, 3)
	keys, err := ParseReleaseKeys([]byte("# comment\n\n" + EncodeReleaseKey(ci.PublicKey()) + "\n" + EncodeReleaseKey(backup.PublicKey()) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`{"version":"0.0.2-1.abcdef123456"}`)
	sign := func(k *mldsa.PrivateKey, m []byte) []byte {
		sig, err := SignRelease(k, m)
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}

	for _, tc := range []struct {
		name      string
		manifest  []byte
		signature []byte
		ok        bool
	}{
		{"CI key", manifest, sign(ci, manifest), true},
		{"backup key", manifest, sign(backup, manifest), true},
		{"untrusted key", manifest, sign(stranger, manifest), false},
		{"manifest changed after signing", []byte(`{"version":"9.9.9"}`), sign(ci, manifest), false},
		{"no signature", manifest, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := VerifyRelease(keys, tc.manifest, tc.signature); (err == nil) != tc.ok {
				t.Fatalf("VerifyRelease = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestParseReleaseKeysRejects(t *testing.T) {
	for name, text := range map[string]string{
		"comments only":  "# nothing here\n",
		"not base64":     "!!!\n",
		"wrong key size": "AAAA\n",
	} {
		if _, err := ParseReleaseKeys([]byte(text)); err == nil {
			t.Errorf("%s: ParseReleaseKeys accepted %q", name, text)
		}
	}
}

func TestCheckSignerTrusted(t *testing.T) {
	ci := testSigner(t, 1)
	keys, err := ParseReleaseKeys([]byte(EncodeReleaseKey(ci.PublicKey())))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckSignerTrusted(keys, ci); err != nil {
		t.Errorf("embedded signer refused: %v", err)
	}
	if err := CheckSignerTrusted(keys, testSigner(t, 2)); err == nil {
		t.Error("a signer whose key is not embedded was accepted")
	}
}

func TestPinTargets(t *testing.T) {
	files := map[string][]byte{"shipper-linux": []byte("linux"), "setup.exe": []byte("windows")}
	manifest := []byte(`{"version":"1.0.0","published_at":"2026-12-03T00:00:00Z",` +
		`"targets":{"linux/amd64":"shipper-linux","windows/amd64/setup":"setup.exe","linux/alias":"shipper-linux"}}`)
	hashed := 0
	pinned, err := PinTargets(manifest, func(name string) (string, error) {
		hashed++
		body, ok := files[name]
		if !ok {
			return "", errors.New("missing")
		}
		return hexSHA256(body), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if hashed != 2 {
		t.Errorf("hashed %d files, want 2: a target named twice is hashed once", hashed)
	}
	var release Release
	if err := json.Unmarshal(pinned, &release); err != nil {
		t.Fatal(err)
	}
	if release.Version != "1.0.0" || len(release.Targets) != 3 {
		t.Errorf("pinning lost fields: %+v", release)
	}
	for name, body := range files {
		if err := checkTarget(release, name, body); err != nil {
			t.Error(err)
		}
	}

	if _, err := PinTargets(pinned, func(string) (string, error) { return "", nil }); err == nil {
		t.Error("pinning an already pinned manifest succeeded")
	}
	if _, err := PinTargets(manifest, func(string) (string, error) { return "", errors.New("missing") }); err == nil {
		t.Error("pinning succeeded with a target file missing")
	}
}

func TestCheckTarget(t *testing.T) {
	body := []byte("binary")
	release := Release{SHA256: map[string]string{"shipper": strings.ToUpper(hexSHA256(body))}}
	if err := checkTarget(release, "shipper", body); err != nil {
		t.Errorf("pinned body refused: %v", err)
	}
	if err := checkTarget(release, "shipper", []byte("tampered")); err == nil {
		t.Error("a body with another digest was accepted")
	}
	if err := checkTarget(release, "unpinned", body); err == nil {
		t.Error("a target the manifest does not pin was accepted")
	}
}
