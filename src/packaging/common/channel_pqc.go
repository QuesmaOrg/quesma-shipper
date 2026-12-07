//go:build tufpqc

package common

import (
	"context"
	_ "embed"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/theupdateframework/go-tuf/v2/metadata"
	"github.com/theupdateframework/go-tuf/v2/metadata/config"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"
)

//go:embed roots/pqc.root.json
var trustedRoot []byte

const baseURL = "https://updates.quesma.dev/pqc"

func configureChannel(cfg *config.UpdaterConfig) error {
	if err := requireMLDSARoles(cfg.LocalTrustedRoot); err != nil {
		return err
	}
	// Release manifests and artifacts must be listed directly in the top-level targets metadata.
	cfg.MaxDelegations = 0
	cfg.Fetcher = rootPolicyFetcher{fetcher.NewDefaultFetcher(), cfg.RemoteMetadataURL + "/"}
	return nil
}

// Check every intermediate root before go-tuf applies its outgoing and incoming signature thresholds.
type rootPolicyFetcher struct {
	inner          *fetcher.DefaultFetcher
	metadataPrefix string
}

var versionedRoot = regexp.MustCompile(`^[0-9]+\.root\.json$`)

func (f rootPolicyFetcher) DownloadFile(url string, limit int64, _ time.Duration) ([]byte, error) {
	return f.DownloadFileContext(context.Background(), url, limit)
}

func (f rootPolicyFetcher) DownloadFileContext(ctx context.Context, url string, limit int64) ([]byte, error) {
	body, err := f.inner.DownloadFileContext(ctx, url, limit)
	if err != nil {
		return nil, err
	}
	if name, ok := strings.CutPrefix(url, f.metadataPrefix); ok && versionedRoot.MatchString(name) {
		if err := requireMLDSARoles(body); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	return body, nil
}

func requireMLDSARoles(raw []byte) error {
	root, err := metadata.Root().FromBytes(raw)
	if err != nil {
		return err
	}
	return checkRootPolicy(root)
}

func checkRootPolicy(root *metadata.Metadata[metadata.RootType]) error {
	for _, name := range []string{metadata.ROOT, metadata.TARGETS, metadata.SNAPSHOT, metadata.TIMESTAMP} {
		role := root.Signed.Roles[name]
		if role == nil || role.Threshold < 1 || role.Threshold > len(role.KeyIDs) {
			return fmt.Errorf("invalid threshold for TUF role %s", name)
		}
		for _, id := range role.KeyIDs {
			key := root.Signed.Keys[id]
			if key == nil || key.Type != metadata.KeyTypeMLDSA {
				return fmt.Errorf("TUF role %s requires exclusively ML-DSA keys", name)
			}
		}
	}
	return nil
}
