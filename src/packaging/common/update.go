// Package common contains the platform-independent release and service lifecycle.
// Every operation starts from the embedded root and keeps no trusted metadata or target cache.
package common

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"time"

	"github.com/Masterminds/semver/v3"
	selfapply "github.com/creativeprojects/go-selfupdate/update"
	"github.com/theupdateframework/go-tuf/v2/metadata/config"
	tufupdater "github.com/theupdateframework/go-tuf/v2/metadata/updater"
)

const (
	baseURL              = "https://updates.quesma.dev"
	defaultCheckTimeout  = 2 * time.Minute
	defaultUpdateTimeout = 5 * time.Minute
)

type Release struct {
	Version     string            `json:"version"`
	PublishedAt time.Time         `json:"published_at"`
	Targets     map[string]string `json:"targets"`
}

// Options carries what a caller knows; zero timeouts get safe defaults.
type Options struct {
	Current string
	Timeout time.Duration
	Out     io.Writer
}

// Result says what Update did.
type Result struct {
	Updated  bool
	From, To string
}

// Check verifies the current TUF repository and reports its signed release.
func Check(ctx context.Context, o Options) (latest string, publishedAt time.Time, available bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeoutOr(o.Timeout, defaultCheckTimeout))
	defer cancel()

	_, release, err := load(ctx)
	if err != nil {
		return "", time.Time{}, false, err
	}
	return release.Version, release.PublishedAt, newer(release.Version, o.Current), nil
}

// BinaryTarget names the plain-binary release target for this OS and architecture.
func BinaryTarget(release Release) string {
	return release.Targets[runtime.GOOS+"/"+runtime.GOARCH]
}

// ApplyBinary swaps the running executable in place: the update path everywhere but a macOS app bundle.
func ApplyBinary(raw []byte) error {
	return selfapply.Apply(bytes.NewReader(raw), selfapply.Options{})
}

// Update replaces this binary only when the signed release is newer than o.Current.
func Update(ctx context.Context, o Options, selectTarget func(Release) string,
	applyTarget func([]byte, string) error) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, timeoutOr(o.Timeout, defaultUpdateTimeout))
	defer cancel()

	repo, release, err := load(ctx)
	if err != nil {
		return Result{}, err
	}
	res := Result{From: o.Current, To: release.Version}
	if !newer(release.Version, o.Current) {
		return res, nil
	}
	binary, err := download(ctx, repo, release, selectTarget, o.Out)
	if err != nil {
		return res, err
	}
	if err := applyTarget(binary, release.Version); err != nil {
		return res, fmt.Errorf("installing update: %w", err)
	}
	res.Updated = true
	return res, nil
}

func download(ctx context.Context, repo *tufupdater.Updater, release Release, selectTarget func(Release) string, out io.Writer) ([]byte, error) {
	target := selectTarget(release)
	if target == "" {
		return nil, fmt.Errorf("release %s has no binary for %s/%s", release.Version, runtime.GOOS, runtime.GOARCH)
	}
	info, err := repo.GetTargetInfoContext(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("finding %s: %w", target, err)
	}
	if out != nil {
		fmt.Fprintf(out, "downloading shipper %s\n", release.Version)
	}
	_, binary, err := repo.DownloadTargetContext(ctx, info, "", "")
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", target, err)
	}
	return binary, nil
}

func load(ctx context.Context) (*tufupdater.Updater, Release, error) {
	cfg, err := config.New(baseURL+"/metadata", trustedRoot)
	if err != nil {
		return nil, Release{}, fmt.Errorf("configuring TUF: %w", err)
	}
	cfg.RemoteTargetsURL = baseURL + "/targets"
	cfg.DisableLocalCache = true
	if err := configureChannel(cfg); err != nil {
		return nil, Release{}, fmt.Errorf("configuring TUF channel: %w", err)
	}
	repo, err := tufupdater.NewContext(ctx, cfg)
	if err != nil {
		return nil, Release{}, fmt.Errorf("loading embedded TUF root: %w", err)
	}
	if err := repo.RefreshContext(ctx); err != nil {
		return nil, Release{}, fmt.Errorf("refreshing TUF metadata: %w", err)
	}
	if err := checkRootPolicy(repo.GetTrustedMetadataSet().Root); err != nil {
		return nil, Release{}, fmt.Errorf("checking refreshed TUF root: %w", err)
	}
	info, err := repo.GetTargetInfoContext(ctx, "release.json")
	if err != nil {
		return nil, Release{}, fmt.Errorf("finding release.json: %w", err)
	}
	_, raw, err := repo.DownloadTargetContext(ctx, info, "", "")
	if err != nil {
		return nil, Release{}, fmt.Errorf("downloading release.json: %w", err)
	}
	var release Release
	if err := json.Unmarshal(raw, &release); err != nil {
		return nil, Release{}, fmt.Errorf("parsing release.json: %w", err)
	}
	if _, err := semver.NewVersion(release.Version); err != nil {
		return nil, Release{}, fmt.Errorf("release.json has invalid version %q: %w", release.Version, err)
	}
	return repo, release, nil
}

func newer(latest, current string) bool {
	l, err := semver.NewVersion(latest)
	if err != nil {
		return false
	}
	c, err := semver.NewVersion(current)
	if err != nil {
		return false
	}
	return l.GreaterThan(c)
}

func timeoutOr(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}
