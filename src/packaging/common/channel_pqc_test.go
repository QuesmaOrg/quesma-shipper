//go:build tufpqc

package common

import (
	_ "embed"
	"testing"

	"github.com/theupdateframework/go-tuf/v2/metadata/trustedmetadata"
)

//go:embed roots/1.root.json
var legacyTestRoot []byte

func TestMLDSATrustAnchor(t *testing.T) {
	if err := requireMLDSARoles(trustedRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := trustedmetadata.New(trustedRoot); err != nil {
		t.Fatalf("embedded root does not meet its own signature threshold: %v", err)
	}
	if err := requireMLDSARoles(legacyTestRoot); err == nil {
		t.Fatal("accepted the legacy RSA root as an ML-DSA trust anchor")
	}
}
