// Package controlplane is the optional control-plane client: with no endpoint configured it is
// never constructed and the build makes zero network calls. It offers enroll, config, upload
// authorization and telemetry submission, and must never offer an upload-status endpoint, a cursor
// API or per-object acks.
//
// Telemetry says how collection is going and is forwarded without being read. The rule above still
// holds: what is forbidden is a channel revealing what was collected, and this is not one.
package controlplane

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/QuesmaOrg/quesma-shipper/internal/config"
	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
)

// maxResponseBytes bounds what the client will read: a large response is either a bug or a
// hostile server trying to exhaust memory.
const maxResponseBytes = 4 << 20

// defaultTimeout keeps a hung control plane from stalling collection: a backend that never
// answers costs one timeout rather than a tick.
const defaultTimeout = 30 * time.Second

// VersionHeader carries the client version on every request. A header, not a body field: the
// server must know which build is talking even on a request it is about to refuse.
const VersionHeader = "X-Shipper-Version"

// OSHeader and BootHeader follow the same contract as VersionHeader: best-effort
// machine facts ("macOS 26.5.1", boot as RFC3339) recorded per install.
const (
	OSHeader   = "X-Shipper-OS"
	BootHeader = "X-Shipper-Boot"
)

var (
	// ErrNotEnrolled means no enrollment record exists locally.
	ErrNotEnrolled = errors.New("backend: this install is not enrolled")

	// ErrUnsupportedVersion is the 409 case: the server has no config this client can execute
	// and says so, instead of serving one that would partly apply.
	ErrUnsupportedVersion = errors.New("backend: server has no config this client can execute")

	ErrEnrollmentConflict = errors.New("backend: enrollment conflicts with an existing server record (HTTP 409)")

	// ErrAuthorizeUnavailable is authorize answering 429 or 5xx: the batch commits nothing and a
	// later run retries it. No in-run retry, no backoff loop.
	ErrAuthorizeUnavailable = errors.New("backend: upload authorization is unavailable")
)

// Client talks to the control plane.
type Client struct {
	endpoint string
	stateDir string
	revoked  atomic.Pointer[Revocation]
	http     *http.Client

	installID    string
	organization string
	deviceKey    ed25519.PrivateKey
}

// AllowLoopbackHTTPEnv opts into http:// control-plane endpoints on loopback hosts for local
// development and testing. Non-loopback endpoints always require https.
const AllowLoopbackHTTPEnv = "SHIPPER_ALLOW_LOOPBACK_HTTP"

// Options configures the client.
type Options struct {
	StateDir     string
	Endpoint     string
	InstallID    string
	Organization string

	// AllowLoopbackHTTP admits http:// for a loopback host. Development only.
	AllowLoopbackHTTP bool

	// DeviceKey signs requests after enrollment, verified against the public key in the record the
	// server reads fresh per request, so a client cannot present a scope it was not granted.
	DeviceKey ed25519.PrivateKey
}

// normalizeEndpoint is the one spelling of a Server URL that requests use and saved state compares.
func normalizeEndpoint(endpoint string) string { return strings.TrimSuffix(endpoint, "/") }

// ValidateEndpoint checks that raw is an https control-plane URL with no userinfo, query, or
// fragment. Plain http is allowed only for loopback hosts when allowLoopbackHTTP is true.
func ValidateEndpoint(raw string, allowLoopbackHTTP bool) (string, error) {
	if raw == "" {
		return "", errors.New("backend: no endpoint configured")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("backend: endpoint %q does not parse: %w", raw, err)
	}
	switch {
	case u.Opaque != "":
		return "", fmt.Errorf("backend: endpoint %q must be a hierarchical URL", raw)
	case u.Host == "", u.Hostname() == "":
		return "", fmt.Errorf("backend: endpoint %q names no host", raw)
	case u.User != nil:
		return "", fmt.Errorf("backend: endpoint %q must not carry user information", raw)
	case u.RawQuery != "", u.ForceQuery:
		return "", fmt.Errorf("backend: endpoint %q must not carry a query string", raw)
	case u.Fragment != "", u.RawFragment != "":
		return "", fmt.Errorf("backend: endpoint %q must not carry a fragment", raw)
	case strings.Contains(u.Hostname(), "*"):
		return "", fmt.Errorf("backend: endpoint %q must not be a wildcard host", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
	case "http":
		if !allowLoopbackHTTP {
			return "", fmt.Errorf("backend: endpoint %q must use https (set %s=1 for local loopback development)", raw, AllowLoopbackHTTPEnv)
		}
		if !isLoopbackHost(strings.ToLower(u.Hostname())) {
			return "", fmt.Errorf("backend: http endpoint %q is not a loopback host", raw)
		}
	default:
		return "", fmt.Errorf("backend: endpoint %q uses unsupported scheme %q, want https", raw, u.Scheme)
	}
	return normalizeEndpoint(raw), nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validOrganization enforces the control-plane organization slug grammar so server-supplied
// organization names cannot carry whitespace, path segments, or shell/PowerShell metacharacters.
func validOrganization(org string) bool {
	if len(org) == 0 || len(org) > 64 {
		return false
	}
	for i := 0; i < len(org); i++ {
		c := org[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !alnum {
			return false
		}
		if !alnum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// New builds a client. An empty or non-https endpoint is rejected unless loopback dev mode is on.
func New(o Options) (*Client, error) {
	allowLoopback := o.AllowLoopbackHTTP || os.Getenv(AllowLoopbackHTTPEnv) == "1"
	endpoint, err := ValidateEndpoint(o.Endpoint, allowLoopback)
	if err != nil {
		return nil, err
	}
	return &Client{
		endpoint: endpoint,
		stateDir: o.StateDir,
		http: &http.Client{
			Timeout: defaultTimeout,

			// A control-plane call is never a redirect: following one would strip the device
			// signature or replay it against a host the operator never named.
			CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				return fmt.Errorf("backend: refusing redirect to %s", req.URL.Host)
			},
		},
		installID:    o.InstallID,
		organization: o.Organization,
		deviceKey:    o.DeviceKey,
	}, nil
}

// ConfigRequest is what a config fetch posts: which build is asking, which config schema versions
// it can execute, and its compiled catalog. Not a min-version pin: a floor can brick a fleet that
// cannot move.
type ConfigRequest struct {
	AgentVersion   string `json:"agent_version"`
	ConfigVersions []int  `json:"config_versions"`

	// Catalog is advisory: the client still resolves every served document against its own catalog.
	Catalog *config.CatalogReport `json:"catalog,omitempty"`
}

// EnrollRequest is the one-time registration.
type EnrollRequest struct {
	// Invite is a server-minted claim, bounded expiry and single use. An identical completed
	// enrollment retry succeeds; changed enrollment material is refused.
	Invite string `json:"invite,omitempty"`

	// Grant is the managed-enrollment claim: multi-use, opaque here, and exactly one of Invite or
	// Grant is set. omitempty keeps invite enrollments byte-identical for servers predating grants.
	Grant string `json:"grant,omitempty"`

	InstallID string `json:"install_id"`

	// DevicePublicKey is what later requests are verified against.
	DevicePublicKey string `json:"device_public_key"`

	// AgeRecipient lets the org add this install as a recipient: the PUBLIC half only.
	AgeRecipient string `json:"age_recipient"`

	Hostname string `json:"hostname,omitempty"`
	Platform string `json:"platform,omitempty"`
}

// EnrollResponse is what the server returns once.
type EnrollResponse struct {
	// Organization is server-assigned: an install cannot place itself in another org's subtree.
	Organization string `json:"organization"`
}

// ConfigResponse carries ONE document: the org's config, trusted over TLS from the enrolled plane.
type ConfigResponse struct {
	// Config is the served YAML verbatim, parsed tolerantly: the schema moves ahead of the fleet.
	Config []byte `json:"config"`

	// ExpiresAt lets the client keep collecting on a cached config and stamp config_expired rather
	// than halting, which would lose data: source stores are reaped on their own schedules.
	ExpiresAt time.Time `json:"expires_at"`
}

// Enroll registers this install.
func (c *Client) Enroll(ctx context.Context, req EnrollRequest) (*EnrollResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("backend: encode request: %w", err)
	}
	return c.EnrollJSON(ctx, body)
}

// EnrollJSON sends a previously saved request without changing its digest.
func (c *Client) EnrollJSON(ctx context.Context, body []byte) (*EnrollResponse, error) {
	var out EnrollResponse
	if err := c.postJSON(ctx, "/v1/enroll", body, &out, false); err != nil {
		return nil, err
	}
	if out.Organization == "" {
		return nil, errors.New("backend: enrollment returned no organization")
	}
	if !validOrganization(out.Organization) {
		return nil, fmt.Errorf("backend: enrollment returned invalid organization %q", out.Organization)
	}
	return &out, nil
}

// Fetched is one config fetch. The raw bytes come back beside the parsed document because the
// cache stores them verbatim: re-encoding would drop every field this build does not know.
type Fetched struct {
	Doc *config.Document
	Raw []byte

	ExpiresAt time.Time
}

// FetchConfig posts the config request and returns the served config. A document that does not
// parse is refused here rather than downstream: a config that partly applied is worse than none.
func (c *Client) FetchConfig(ctx context.Context, req ConfigRequest) (Fetched, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return Fetched{}, fmt.Errorf("backend: encode request: %w", err)
	}
	var out ConfigResponse
	if err := c.postJSON(ctx, "/v1/config", payload, &out, true); err != nil {
		return Fetched{}, err
	}

	doc, err := config.ParseServedDocument(out.Config)
	if err != nil {
		return Fetched{}, fmt.Errorf("%w: %w", ErrConfigRejected, err)
	}

	return Fetched{
		Doc:       doc,
		Raw:       out.Config,
		ExpiresAt: out.ExpiresAt,
	}, nil
}

func (c *Client) postJSON(ctx context.Context, path string, payload []byte, out any, signed bool) error {
	status, raw, err := c.exchange(ctx, path, "", payload, signed)
	if err != nil {
		return err
	}

	switch status {
	case http.StatusOK, http.StatusCreated:
	case http.StatusConflict:
		if path == "/v1/enroll" {
			return ErrEnrollmentConflict
		}
		if path == "/v1/config" {
			return fmt.Errorf("%w: %s", ErrUnsupportedVersion, sanitizeErrorBody(raw, 200))
		}
		return &HTTPStatusError{Status: status, Body: sanitizeErrorBody(raw, 200)}
	case http.StatusUnauthorized, http.StatusForbidden:
		// Wrapped, not just described: the engine stops the run on this and cannot match on prose.
		return fmt.Errorf("backend: %s refused this install's credentials (HTTP %d): %w",
			path, status, formats.ErrCredentialsRefused)
	default:
		return fmt.Errorf("backend: %s: %w", path, &HTTPStatusError{Status: status,
			Body: sanitizeErrorBody(raw, 200)})
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("backend: decode %s response: %w", path, err)
	}
	return nil
}

type HTTPStatusError struct {
	Status int
	Body   string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("returned HTTP %d: %s", e.Status, e.Body)
}

// exchange sends one JSON POST and returns its status and bounded body. preamble is the domain
// prefix the signature covers ahead of the body; v1 signs the body alone and passes "".
func (c *Client) exchange(ctx context.Context, path, preamble string, payload []byte, signed bool) (int, []byte, error) {
	// The one not-enrolled guard: a signed call needs the whole record, checked before any byte is sent.
	if signed && (c.installID == "" || c.organization == "" || len(c.deviceKey) == 0) {
		return 0, nil, ErrNotEnrolled
	}
	if signed {
		if err := c.Revocation(); err != nil {
			return 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, fmt.Errorf("backend: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Set in the one function every call goes through, so no endpoint can ship without it.
	req.Header.Set(VersionHeader, platform.Current().String())
	req.Header.Set("User-Agent", "trajectory-shipper/"+platform.Current().String())
	if v := platform.OSVersion(); v != "" {
		req.Header.Set(OSHeader, v)
	}
	if b := platform.BootTime(); b != "" {
		req.Header.Set(BootHeader, b)
	}

	if signed {
		// A detached signature over the exact bytes. Scoping uses the install id in the server's
		// authenticated record, never this header, which makes a wider scope unrequestable.
		sig := ed25519.Sign(c.deviceKey, append([]byte(preamble), payload...))
		req.Header.Set("Authorization", fmt.Sprintf("Shipper-Device org=%s, install=%s, sig=%s",
			c.organization, c.installID, EncodeKey(sig)))
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("backend: %s: %w", path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	// A failure status is the answer even with its body cut short: that body is only a diagnostic.
	if err != nil && resp.StatusCode/100 == 2 {
		return resp.StatusCode, nil, fmt.Errorf("backend: read %s response: %w", path, err)
	}
	if signed && resp.StatusCode == http.StatusForbidden && strings.TrimSpace(string(raw)) == "this install is revoked" {
		return resp.StatusCode, nil, c.recordRevocation()
	}
	return resp.StatusCode, raw, nil
}

// sanitizeErrorBody makes a control-plane error body safe to log or print: single-line,
// printable (stripping ASCII and C1 control bytes), and bounded in rune length.
func sanitizeErrorBody(raw []byte, maxRunes int) string {
	const scanCap = 4 << 10
	truncated := len(raw) > scanCap
	if truncated {
		raw = raw[:scanCap]
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(string(raw)))
	runes := []rune(strings.Join(strings.Fields(cleaned), " "))
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	if truncated {
		return string(runes) + "…"
	}
	return string(runes)
}
