//go:build tufstaging

package common

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theupdateframework/go-tuf/v2/metadata"
)

func TestMLDSAPublisher(t *testing.T) {
	useStagingRepository(t, os.Getenv("TUF_STAGING_DIR"))
	result, err := Update(t.Context(), Options{Current: "1.0.0"}, BinaryTarget, func(raw []byte, version string) error {
		if string(raw) != "publisher staging artifact" || version != "1.0.1-2.222222222222" {
			return fmt.Errorf("unexpected publisher artifact for %q", version)
		}
		return nil
	})
	if err != nil || !result.Updated {
		t.Fatalf("applying the published and refreshed release: result=%+v, err=%v", result, err)
	}
}

func TestMLDSAStaging(t *testing.T) {
	dir := os.Getenv("TUF_STAGING_DIR")
	if dir == "" {
		t.Fatal("run make test-mldsa to generate the signed repositories and embedded roots")
	}
	valid := os.Getenv("TUF_STAGING_REPOSITORY")
	if valid != "legacy-rsa" && valid != "mldsa" {
		t.Fatal("run make test-mldsa to select the matching trust anchor")
	}
	t.Run(valid, func(t *testing.T) {
		useStagingRepository(t, filepath.Join(dir, valid))
		options := Options{Current: "1.0.0"}
		start := time.Now()
		latest, _, available, err := Check(t.Context(), options)
		if err != nil || !available || latest != "1.0.1" {
			t.Fatalf("checking signed release: latest=%q available=%v err=%v", latest, available, err)
		}
		t.Logf("cold loopback check (including root rotation and release.json): %v", time.Since(start))
		version := 1
		if valid == "mldsa" {
			version = 3
		}
		for _, name := range []string{
			fmt.Sprintf("%d.root.json", version), fmt.Sprintf("%d.root.json", version+1),
			fmt.Sprintf("%d.targets.json", version), fmt.Sprintf("%d.snapshot.json", version), "timestamp.json",
		} {
			info, err := os.Stat(filepath.Join(dir, valid, "metadata", name))
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: %d bytes", name, info.Size())
		}
		applied := false
		res, err := Update(t.Context(), options, BinaryTarget, func(raw []byte, version string) error {
			applied = true
			if string(raw) != "staging platform artifact" || version != latest {
				return fmt.Errorf("unexpected artifact %q for %q", raw, version)
			}
			return nil
		})
		if err != nil || !res.Updated || !applied {
			t.Fatalf("updating platform target: applied=%v, result=%+v, err=%v", applied, res, err)
		}
	})
	if valid == "legacy-rsa" {
		t.Run("rsa-install-after-cutover", func(t *testing.T) {
			useStagingRepository(t, filepath.Join(dir, "mldsa"))
			_, err := Update(t.Context(), Options{Current: "1.0.0"}, BinaryTarget, func([]byte, string) error {
				t.Fatal("RSA installation applied a post-cutover update")
				return nil
			})
			var threshold *metadata.ErrUnsignedMetadata
			if !errors.As(err, &threshold) || !strings.Contains(threshold.Msg, "root") {
				t.Fatalf("expected the RSA trust chain to reject the ML-DSA root, got %v", err)
			}
		})
		return
	}

	for _, tc := range []struct{ fixture, targetPrefix string }{
		{"delegated-manifest", "release.json"},
		{"delegated-artifact", "quesma-shipper-"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			useStagingRepository(t, filepath.Join(dir, tc.fixture))
			_, err := Update(t.Context(), Options{Current: "1.0.0"}, BinaryTarget, func([]byte, string) error {
				t.Fatal("delegated target reached the installer")
				return nil
			})
			if err == nil || !strings.HasPrefix(err.Error(), "finding "+tc.targetPrefix) || !strings.HasSuffix(err.Error(), " not found") {
				t.Fatalf("expected a top-level target lookup miss, got %v", err)
			}
		})
	}

	for _, role := range []string{"root", "targets", "snapshot", "timestamp"} {
		faults := []string{"missing", "invalid", "rsa-only", "allow-rsa"}
		if role == "root" {
			faults = append(faults, "without-previous", "without-incoming")
		}
		for _, fault := range faults {
			t.Run(role+"-"+fault, func(t *testing.T) {
				useStagingRepository(t, filepath.Join(dir, role+"-"+fault))
				for attempt := 0; attempt < 2; attempt++ {
					_, err := Update(t.Context(), Options{Current: "1.0.0"}, BinaryTarget, func([]byte, string) error {
						t.Fatal("unverified artifact reached the installer")
						return nil
					})
					if fault == "allow-rsa" {
						if err == nil || !strings.Contains(err.Error(), "TUF role "+role+" requires exclusively ML-DSA keys") {
							t.Fatalf("expected the rotated root to reject an RSA key for %s, got %v", role, err)
						}
						continue
					}
					var threshold *metadata.ErrUnsignedMetadata
					if !errors.As(err, &threshold) || !strings.Contains(threshold.Msg, role) {
						t.Fatalf("expected a %s signature threshold failure, got %v", role, err)
					}
				}
			})
		}
	}
}

// Redirect only the ephemeral test process to a repository signed with disposable keys.
func useStagingRepository(t *testing.T, dir string) {
	t.Helper()
	files := http.FileServer(http.Dir(dir))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metadata/1.packages.json" {
			t.Errorf("unexpected delegated metadata request: %s", r.URL.Path)
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = stagingTransport{host: server.Listener.Addr().String(), transport: server.Client().Transport}
}

type stagingTransport struct {
	host      string
	transport http.RoundTripper
}

func (s stagingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	path, ok := strings.CutPrefix(req.URL.String(), "https://updates.quesma.dev/")
	if !ok {
		return nil, fmt.Errorf("unexpected TUF URL %q", req.URL)
	}
	local := req.Clone(req.Context())
	local.URL.Scheme, local.URL.Host, local.URL.Path = "http", s.host, "/"+path
	return s.transport.RoundTrip(local)
}
