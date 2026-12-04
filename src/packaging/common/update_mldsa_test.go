//go:build tufstaging

package common

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/theupdateframework/go-tuf/v2/metadata"
)

func TestMLDSAStaging(t *testing.T) {
	dir := t.TempDir()
	platform := runtime.GOOS + "/" + runtime.GOARCH
	cmd := exec.Command("python3", "testdata/mldsa/publish.py", dir, platform)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("publishing staging repositories: %v\n%s", err, out)
	}

	for _, valid := range []string{"valid", "legacy-rsa"} {
		t.Run(valid, func(t *testing.T) {
			useStagingRepository(t, filepath.Join(dir, valid))
			options := Options{Current: "1.0.0"}
			start := time.Now()
			latest, _, available, err := Check(t.Context(), options)
			if err != nil || !available || latest != "1.0.1" {
				t.Fatalf("checking signed release: latest=%q available=%v err=%v", latest, available, err)
			}
			t.Logf("cold loopback check (including root rotation and release.json): %v", time.Since(start))
			for _, name := range []string{"1.root.json", "2.root.json", "1.targets.json", "1.snapshot.json", "timestamp.json"} {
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
	}

	for _, role := range []string{"root", "targets", "snapshot", "timestamp"} {
		faults := []string{"missing", "invalid", "rsa-only"}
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
	root, err := os.ReadFile(filepath.Join(dir, "metadata", "1.root.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(server.Close)
	oldTransport, oldRoot := http.DefaultTransport, trustedRoot
	t.Cleanup(func() { http.DefaultTransport, trustedRoot = oldTransport, oldRoot })
	trustedRoot = root
	http.DefaultTransport = stagingTransport{host: server.Listener.Addr().String(), transport: server.Client().Transport}
}

type stagingTransport struct {
	host      string
	transport http.RoundTripper
}

func (s stagingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme+"://"+req.URL.Host != baseURL {
		return nil, fmt.Errorf("unexpected TUF origin %q", req.URL.Host)
	}
	local := req.Clone(req.Context())
	local.URL.Scheme, local.URL.Host = "http", s.host
	return s.transport.RoundTrip(local)
}
