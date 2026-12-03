// A release carries a post-quantum signature beside TUF: release.json is signed with ML-DSA-87 and
// pins every target's SHA-256. TUF still decides freshness; a forged TUF chain (RSA is its root key
// type today) can withhold or replay releases but cannot get an unsigned binary installed.
package common

import (
	"bufio"
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	ReleaseManifestTarget   = "release.json"
	ReleaseSignatureTarget  = "release.json.mldsa87"
	releaseSignatureContext = "quesma-shipper release.json v1"
)

// One base64 ML-DSA-87 public key per line; any listed key may sign, so an offline backup key can
// replace a lost or compromised CI key.
//
//go:embed roots/release-mldsa87.pub
var embeddedReleaseKeys []byte

// ReleaseKeys returns the embedded keys that may sign release.json.
func ReleaseKeys() ([]*mldsa.PublicKey, error) {
	return ParseReleaseKeys(embeddedReleaseKeys)
}

// ParseReleaseKeys decodes one base64 public key per line, skipping blank lines and '#' comments.
func ParseReleaseKeys(text []byte) ([]*mldsa.PublicKey, error) {
	var keys []*mldsa.PublicKey
	scanner := bufio.NewScanner(bytes.NewReader(text))
	scanner.Buffer(nil, 1<<16)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			return nil, fmt.Errorf("release key line %d is not base64: %w", n, err)
		}
		key, err := mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
		if err != nil {
			return nil, fmt.Errorf("release key line %d is not an ML-DSA-87 public key: %w", n, err)
		}
		keys = append(keys, key)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading release keys: %w", err)
	}
	if len(keys) == 0 {
		return nil, errors.New("no release signing key is embedded in this build")
	}
	return keys, nil
}

// EncodeReleaseKey renders a public key as one line of the embedded key file.
func EncodeReleaseKey(key *mldsa.PublicKey) string {
	return base64.StdEncoding.EncodeToString(key.Bytes())
}

// NewReleaseSigner decodes a 32-byte ML-DSA-87 seed.
func NewReleaseSigner(seed []byte) (*mldsa.PrivateKey, error) {
	return mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
}

// SignRelease signs the exact release.json bytes.
func SignRelease(key *mldsa.PrivateKey, manifest []byte) ([]byte, error) {
	return key.Sign(nil, manifest, &mldsa.Options{Context: releaseSignatureContext})
}

// VerifyRelease accepts the exact release.json bytes when any trusted key signed them.
func VerifyRelease(keys []*mldsa.PublicKey, manifest, signature []byte) error {
	opts := &mldsa.Options{Context: releaseSignatureContext}
	for _, key := range keys {
		if mldsa.Verify(key, manifest, signature, opts) == nil {
			return nil
		}
	}
	return fmt.Errorf("%s has no valid ML-DSA-87 signature from a trusted release key", ReleaseManifestTarget)
}

// PinTargets returns manifest with a "sha256" object mapping every target name to its digest.
func PinTargets(manifest []byte, digest func(target string) (string, error)) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(manifest, &fields); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", ReleaseManifestTarget, err)
	}
	if _, ok := fields["sha256"]; ok {
		return nil, fmt.Errorf("%s is already pinned", ReleaseManifestTarget)
	}
	var targets map[string]string
	if err := json.Unmarshal(fields["targets"], &targets); err != nil || len(targets) == 0 {
		return nil, fmt.Errorf("%s has no targets object", ReleaseManifestTarget)
	}
	pins := make(map[string]string, len(targets))
	for _, name := range targets {
		if _, done := pins[name]; done {
			continue
		}
		sum, err := digest(name)
		if err != nil {
			return nil, fmt.Errorf("hashing target %s: %w", name, err)
		}
		pins[name] = sum
	}
	encoded, err := json.Marshal(pins)
	if err != nil {
		return nil, err
	}
	fields["sha256"] = encoded
	out, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// checkTarget fails unless body is the target the signed manifest pinned.
func checkTarget(release Release, target string, body []byte) error {
	want, ok := release.SHA256[target]
	if !ok {
		return fmt.Errorf("signed %s pins no SHA-256 for %s", ReleaseManifestTarget, target)
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != strings.ToLower(want) {
		return fmt.Errorf("%s has SHA-256 %s, signed %s pins %s", target, got, ReleaseManifestTarget, want)
	}
	return nil
}

// CheckSignerTrusted fails unless the signer's public key is embedded, so CI cannot publish a
// release no shipped build will accept.
func CheckSignerTrusted(keys []*mldsa.PublicKey, signer *mldsa.PrivateKey) error {
	pub := signer.PublicKey()
	if !slices.ContainsFunc(keys, func(k *mldsa.PublicKey) bool { return k.Equal(pub) }) {
		return errors.New("the release signing seed's public key is not in packaging/common/roots/release-mldsa87.pub")
	}
	return nil
}
