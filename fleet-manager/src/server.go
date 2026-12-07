package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

const (
	requestLimit                 = 1 << 20
	stateObjectLimit             = 4 << 20
	uploadAuthorizePreamble      = "trajectory-shipper-upload-authorize-v2\nPOST\n/v2/uploads/authorize\n"
	forceUploadAuthorizePreamble = "trajectory-shipper-upload-authorize-v3\nPOST\n/v3/uploads/authorize\n"
	domainSeparationNamespace    = "trajectory-shipper-"
)

const configTTL = 24 * time.Hour

type Server struct {
	manager   *Manager
	signer    UploadSigner
	logger    *log.Logger
	telemetry *telemetryProxy
	// defaults fills the settings an organization never stated, wherever one is used.
	defaults OrganizationDefaults
	// analyticsKMSKey is this deployment's analytics key, the only one an analytics identity may name.
	analyticsKMSKey string
	// collectionErrors holds the last unservable-collection error logged per organization, so
	// every install's poll does not log it again.
	collectionErrors sync.Map
	// servedNotes holds, per install, what rendering its document last left out, so a change is
	// logged once rather than on every fetch.
	servedNotes sync.Map
}

func NewServer(manager *Manager, signer UploadSigner, logger *log.Logger) (*Server, error) {
	if manager == nil || signer == nil {
		return nil, errors.New("manager and upload signer are required")
	}
	if logger == nil {
		logger = log.Default()
	}
	return &Server{manager: manager, signer: signer, logger: logger, defaults: defaultOrganizationDefaults()}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	admin := s.adminHandler()
	health := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	}
	mux.HandleFunc("GET /healthz", health)
	// Cloud Run reserves /healthz at its frontend, so its deployment uses this alias.
	mux.HandleFunc("GET /health", health)
	mux.HandleFunc("POST /v1/enroll", s.handleEnroll)
	mux.HandleFunc("GET /v1/telemetry/public-key", s.handleTelemetryPublicKey)
	mux.HandleFunc("POST /v1/telemetry", s.telemetryAdmission(s.deviceAuth(telemetryShipperPreamble, s.handleTelemetry)))
	mux.HandleFunc("POST /v1/config", s.deviceAuth("", s.handleConfig))
	mux.HandleFunc("POST /v2/uploads/authorize", s.deviceAuth(uploadAuthorizePreamble, s.handleUploadAuthorize))
	mux.HandleFunc("POST /v3/uploads/authorize", s.deviceAuth(forceUploadAuthorizePreamble, s.handleForceUploadAuthorize))
	mux.Handle("/v1/admin", admin)
	mux.Handle("/v1/admin/", admin)
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusMovedPermanently)
	})
	mux.Handle("/admin/", adminUIHandler())
	return mux
}

type enrollRequest struct {
	Invite          string `json:"invite,omitempty"`
	Grant           string `json:"grant,omitempty"`
	InstallID       string `json:"install_id"`
	DevicePublicKey string `json:"device_public_key"`
	AgeRecipient    string `json:"age_recipient"`
	Hostname        string `json:"hostname,omitempty"`
	Platform        string `json:"platform,omitempty"`
}
type enrollResponse struct {
	Organization string `json:"organization"`
}
type configRequest struct {
	AgentVersion   string `json:"agent_version"`
	ConfigVersions []int  `json:"config_versions"`
	// Catalog is decoded on its own, so a fault in it cannot fail the request; see decodeCatalog.
	Catalog json.RawMessage `json:"catalog,omitempty"`
}
type configResponse struct {
	Config    []byte    `json:"config"`
	ExpiresAt time.Time `json:"expires_at"`
}

func readRequest(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, requestLimit+1))
	if err != nil {
		http.Error(w, "read request", http.StatusBadRequest)
		return nil, false
	}
	if len(body) > requestLimit {
		http.Error(w, "request exceeds 1 MiB", http.StatusBadRequest)
		return nil, false
	}
	return body, true
}

func decodeMachineField(raw json.RawMessage, field string, limit int) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var value string
	// Check the wire bytes before encoding/json replaces malformed UTF-8.
	if !utf8.Valid(raw) || json.Unmarshal(raw, &value) != nil || len(value) > limit || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%s must be valid UTF-8 without control characters and at most %d bytes", field, limit)
	}
	return value, nil
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	body, ok := readRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		enrollRequest
		Hostname json.RawMessage `json:"hostname"`
		Platform json.RawMessage `json:"platform"`
	}
	if err := strictDecode(body, &req); err != nil {
		http.Error(w, "malformed enroll request: "+err.Error(), http.StatusBadRequest)
		return
	}
	hostname, err := decodeMachineField(req.Hostname, "hostname", 255)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	platform, err := decodeMachineField(req.Platform, "platform", 64)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	parsedID, err := uuid.Parse(req.InstallID)
	if err != nil {
		http.Error(w, "install_id is not a UUID", http.StatusBadRequest)
		return
	}
	if parsedID.String() != strings.ToLower(req.InstallID) {
		req.InstallID = parsedID.String()
	}
	if _, err := parseRecipient(req.AgeRecipient); err != nil {
		http.Error(w, "age_recipient does not parse as an age recipient", http.StatusBadRequest)
		return
	}
	pub, err := base64.StdEncoding.DecodeString(req.DevicePublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		http.Error(w, "device_public_key must be a base64 32-byte ed25519 public key", http.StatusBadRequest)
		return
	}
	if (req.Invite == "") == (req.Grant == "") {
		http.Error(w, "pass exactly one of invite or grant", http.StatusBadRequest)
		return
	}
	rec := InstallRecord{InstallID: req.InstallID, DevicePublicKey: req.DevicePublicKey, AgeRecipient: req.AgeRecipient,
		Hostname: hostname, Platform: platform, EnrollmentDigest: enrollmentDigest(body)}
	credential := req.Invite
	if req.Grant != "" {
		credential = req.Grant
	}
	org, err := enrollmentOrganization(credential)
	if err == nil {
		var scoped *Manager
		scoped, err = s.manager.ForOrganization(org)
		if err == nil && req.Grant != "" {
			err = scoped.EnrollGrant(r.Context(), req.Grant, rec)
		} else if err == nil {
			err = scoped.EnrollInvite(r.Context(), req.Invite, rec)
		}
	}
	switch {
	case err == nil:
		s.touch(r, InstallRecord{Organization: org, InstallID: req.InstallID}, seenEnrollment, nil)
		writeJSON(w, enrollResponse{Organization: org})
	case errors.Is(err, ErrForbidden):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, ErrEnrollmentConflict), errors.Is(err, ErrConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		s.logger.Printf("enrollment failed for install %s: %v", req.InstallID, err)
		http.Error(w, "enrollment unavailable", http.StatusInternalServerError)
	}
}

type authenticatedHandler func(http.ResponseWriter, *http.Request, InstallRecord, []byte)

func (s *Server) deviceAuth(preamble string, next authenticatedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if preamble != "" {
			w.Header().Set("Cache-Control", "no-store")
		}
		body, ok := readRequest(w, r)
		if !ok {
			return
		}
		if preamble == "" && bytes.HasPrefix(body, []byte(domainSeparationNamespace)) {
			http.Error(w, "body is not a v1 request", http.StatusBadRequest)
			return
		}
		auth := r.Header.Get("Authorization")
		const scheme = "Shipper-Device "
		if !strings.HasPrefix(auth, scheme) {
			http.Error(w, "missing Shipper-Device authorization", http.StatusUnauthorized)
			return
		}
		var org, installID, signature string
		for _, field := range strings.Split(strings.TrimPrefix(auth, scheme), ",") {
			key, value, found := strings.Cut(strings.TrimSpace(field), "=")
			if !found {
				continue
			}
			switch key {
			case "org":
				org = value
			case "install":
				installID = value
			case "sig":
				signature = value
			}
		}
		org, orgErr := deviceOrganization(org)
		if _, err := uuid.Parse(installID); err != nil || signature == "" || orgErr != nil {
			http.Error(w, "invalid Shipper-Device authorization", http.StatusUnauthorized)
			return
		}
		scoped, _ := s.manager.ForOrganization(org)
		rec, err := scoped.LoadActiveInstall(r.Context(), installID)
		if errors.Is(err, ErrUnknownInstall) {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		if errors.Is(err, ErrRevokedInstall) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if err != nil {
			s.logger.Printf("device authentication state read failed for install %s: %v", installID, err)
			http.Error(w, "authentication unavailable", http.StatusInternalServerError)
			return
		}
		pub, err := base64.StdEncoding.DecodeString(rec.DevicePublicKey)
		sig, sigErr := base64.StdEncoding.DecodeString(signature)
		if err != nil || sigErr != nil || len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, append([]byte(preamble), body...), sig) {
			http.Error(w, "signature does not verify", http.StatusUnauthorized)
			return
		}
		next(w, r, rec, body)
	}
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request, rec InstallRecord, body []byte) {
	var req configRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "malformed config request", http.StatusBadRequest)
		return
	}
	if req.AgentVersion == "" || len(req.ConfigVersions) == 0 {
		http.Error(w, "agent_version and config_versions are required", http.StatusBadRequest)
		return
	}
	if !slices.Contains(req.ConfigVersions, 1) {
		http.Error(w, "this service serves config_version 1 only", http.StatusConflict)
		return
	}
	// A catalog this service cannot act on is treated as absent: the build still resolves whatever
	// it is served, so a fault in its report must not cost it the document.
	var notes []string
	var reported *reportedCatalog
	catalog, err := decodeCatalog(req.Catalog)
	if err == nil && catalog != nil {
		reported, err = catalog.reported()
	}
	if err != nil {
		notes = append(notes, "ignored its catalog: "+err.Error())
		catalog = nil
	}
	scoped, _ := s.manager.ForOrganization(rec.Organization)
	cfg, _, err := scoped.LoadConfig(r.Context())
	if err != nil {
		s.logger.Printf("config state read failed for install %s: %v", rec.InstallID, err)
		http.Error(w, "config unavailable", http.StatusInternalServerError)
		return
	}
	// The install did check in; only the configuration is unservable until an admin repairs it.
	s.touch(r, rec, seenConfig, reported)
	if cfg.CollectionError != "" {
		s.logCollectionError(rec.Organization, cfg.CollectionError)
		http.Error(w, "config unavailable", http.StatusInternalServerError)
		return
	}
	s.collectionErrors.Delete(rec.Organization)
	cfg = s.defaults.resolve(cfg)
	if err := validateConfig(cfg); err != nil {
		s.logCollectionError(rec.Organization, err.Error())
		http.Error(w, "config unavailable", http.StatusInternalServerError)
		return
	}
	collection, rendered := collectionForBuild(cfg.Collection, catalog)
	s.logServedNotes(rec, append(notes, rendered...))
	cfg.Collection = collection
	doc := renderConfig(cfg)
	writeJSON(w, configResponse{Config: []byte(doc), ExpiresAt: s.manager.time().Add(configTTL)})
}

func (s *Server) logCollectionError(org, message string) {
	if previous, loaded := s.collectionErrors.Swap(org, message); !loaded || previous != message {
		s.logger.Printf("config for organization %s is unservable until an admin repairs it: %s", org, message)
	}
}

func (s *Server) logServedNotes(rec InstallRecord, notes []string) {
	key := rec.Organization + "/" + rec.InstallID
	if len(notes) == 0 {
		s.servedNotes.Delete(key)
		return
	}
	message := strings.Join(notes, "; ")
	if previous, loaded := s.servedNotes.Swap(key, message); !loaded || previous != message {
		s.logger.Printf("config for install %s of organization %s: %s", rec.InstallID, rec.Organization, message)
	}
}

func renderConfig(cfg FleetConfig) string {
	recipients := append([]string{}, cfg.AgeRecipients...)
	if cfg.quesmaETLEnabled() {
		recipients = append(recipients, quesmaETLAgeRecipient)
	}
	if cfg.AnalyticsIdentity != nil {
		recipients = append(recipients, cfg.AnalyticsIdentity.Recipient)
	}
	endpoint := ""
	if cfg.telemetryCollectorURL() != "" {
		endpoint = telemetryPath
	}
	collection := cfg.Collection
	if collection == nil {
		collection = &CollectionConfig{}
	}
	doc := struct {
		ConfigVersion int    `yaml:"config_version"`
		IssuedAt      string `yaml:"issued_at"`
		Org           string `yaml:"org"`
		Encryption    struct {
			AdditionalRecipients    []string `yaml:"additional_recipients"`
			IncludeInstallRecipient *bool    `yaml:"include_install_recipient,omitempty"`
		} `yaml:"encryption"`
		*CollectionConfig `yaml:",inline"`
		TelemetryEndpoint string `yaml:"telemetry_endpoint"`
	}{ConfigVersion: 1, IssuedAt: cfg.UpdatedAt.UTC().Format(time.RFC3339), Org: cfg.Organization,
		CollectionConfig: collection, TelemetryEndpoint: endpoint}
	doc.Encryption.AdditionalRecipients = recipients
	if !cfg.IncludeInstallRecipient {
		doc.Encryption.IncludeInstallRecipient = &cfg.IncludeInstallRecipient
	}
	// Every value has a statically supported YAML type.
	raw, _ := yaml.Marshal(doc)
	return string(raw)
}

func (s *Server) handleUploadAuthorize(w http.ResponseWriter, r *http.Request, rec InstallRecord, body []byte) {
	w.Header().Set("Cache-Control", "no-store")
	var req uploadAuthorizeRequest
	if err := strictDecode(body, &req); err != nil {
		http.Error(w, "malformed upload authorization request: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.authorizeUploads(w, r, rec, req, false)
}

func (s *Server) handleForceUploadAuthorize(w http.ResponseWriter, r *http.Request, rec InstallRecord, body []byte) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		uploadAuthorizeRequest
		ForceResend bool `json:"force_resend"`
	}
	if err := strictDecode(body, &req); err != nil {
		http.Error(w, "malformed upload authorization request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !req.ForceResend {
		http.Error(w, "v3 upload authorization requires force_resend: true", http.StatusBadRequest)
		return
	}
	s.authorizeUploads(w, r, rec, req.uploadAuthorizeRequest, true)
}

func (s *Server) authorizeUploads(w http.ResponseWriter, r *http.Request, rec InstallRecord, req uploadAuthorizeRequest, forceResend bool) {
	now := s.manager.time()
	objects, err := validateUploadRequest(req, rec, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for i := range objects {
		objects[i].TicketID = uuid.NewString()
		objects[i].Metadata["ticket-id"] = objects[i].TicketID
	}
	batch := UploadBatch{IssuedAt: now, ExpiresAt: now.Add(uploadTicketLifetime), Objects: objects}
	var settled []uploadTicket
	if !forceResend {
		batch.Objects, settled = splitAlreadyStored(r.Context(), s.manager.store, s.logger, rec.InstallID, batch.Objects)
	}
	// A batch the store already holds whole leaves nothing to sign.
	var tickets TicketBatch
	if len(batch.Objects) > 0 {
		var err error
		tickets, err = s.signer.Authorize(r.Context(), InstallScope{Organization: rec.Organization, InstallID: rec.InstallID}, batch)
		if err != nil {
			s.logger.Printf("upload authorization failed for install %s: %s", rec.InstallID, scrubURLs(err.Error()))
			http.Error(w, "upload authorization failed", http.StatusInternalServerError)
			return
		}
		if err := validateTicketBatch(batch, tickets); err != nil {
			s.logger.Printf("upload signer returned invalid tickets for install %s: %s", rec.InstallID, scrubURLs(err.Error()))
			http.Error(w, "upload authorization failed", http.StatusInternalServerError)
			return
		}
	}
	s.touch(r, rec, seenVend, nil)
	if forceResend {
		s.logger.Printf("forced upload authorized for install %s: objects=%d", rec.InstallID, len(objects))
	}
	writeJSON(w, uploadAuthorizeResponse{Tickets: append(tickets.Tickets, settled...)})
}

func validateTicketBatch(batch UploadBatch, response TicketBatch) error {
	if len(response.Tickets) != len(batch.Objects) {
		return errors.New("ticket count does not match request")
	}
	objects := make(map[string]UploadObjectRequest, len(batch.Objects))
	for _, object := range batch.Objects {
		objects[object.ObjectID] = object
	}
	seen := map[string]bool{}
	for _, ticket := range response.Tickets {
		object, ok := objects[ticket.ObjectID]
		if !ok || seen[ticket.ObjectID] {
			return errors.New("ticket object_id is unknown or duplicated")
		}
		seen[ticket.ObjectID] = true
		if ticket.TicketID != object.TicketID || ticket.Method != http.MethodPut || ticket.ContentLength != object.Size || !ticket.ContentLengthSigned {
			return errors.New("ticket does not preserve the requested capability")
		}
		if ticket.ExpiresAt.After(batch.ExpiresAt) || !ticket.ExpiresAt.After(batch.IssuedAt) {
			return errors.New("ticket expiry is outside the authorization window")
		}
		u, err := url.Parse(ticket.URL)
		if err != nil || u.Host == "" || u.User != nil || !ticketSchemeAllowed(u) {
			return errors.New("ticket URL is not an https origin, nor a loopback http one")
		}
		if !strings.HasSuffix(u.Path, "/"+object.Key) {
			return errors.New("ticket URL does not name the exact requested key")
		}
		if err := validateTicketHeaders(object, ticket.RequiredHeaders); err != nil {
			return err
		}
	}
	return nil
}

// Loopback http is the one exemption, and it is what makes a store on the same machine — MinIO in
// a local stack — reachable at all: bytes addressed to loopback cannot leave it, so there is no
// transport to protect. Everything else must be https. The client still refuses such a ticket
// unless its own upload_targets pin admits loopback http, so this widens nothing on its own.
func ticketSchemeAllowed(u *url.URL) bool {
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateTicketHeaders(object UploadObjectRequest, headers map[string]string) error {
	if len(headers) == 0 {
		return errors.New("ticket carries no required headers")
	}
	var dialect string
	for name := range headers {
		if name != strings.ToLower(name) {
			return errors.New("ticket header names must be lowercase")
		}
		switch {
		case strings.HasPrefix(name, "x-amz-"):
			if dialect != "" && dialect != "aws" {
				return errors.New("ticket mixes provider header dialects")
			}
			dialect = "aws"
		case strings.HasPrefix(name, "x-goog-"):
			if dialect != "" && dialect != "gcp" {
				return errors.New("ticket mixes provider header dialects")
			}
			dialect = "gcp"
		case strings.HasPrefix(name, "x-ms-"):
			if dialect != "" && dialect != "azure" {
				return errors.New("ticket mixes provider header dialects")
			}
			dialect = "azure"
		default:
			return fmt.Errorf("ticket header %q is outside the protocol", name)
		}
	}
	want := map[string]string{}
	for name, value := range object.Metadata {
		switch dialect {
		case "aws":
			want["x-amz-meta-"+strings.ToLower(name)] = value
		case "gcp":
			want["x-goog-meta-"+strings.ToLower(name)] = value
		case "azure":
			want["x-ms-meta-"+strings.ReplaceAll(strings.ToLower(name), "-", "_")] = value
		default:
			return errors.New("ticket carries no recognized provider headers")
		}
	}
	switch dialect {
	case "aws":
		if object.Tagging != "" {
			want["x-amz-tagging"] = object.Tagging
		}
	case "azure":
		want["x-ms-blob-type"] = "BlockBlob"
		if object.Tagging != "" {
			want["x-ms-tags"] = object.Tagging
		}
	}
	if len(headers) != len(want) {
		return errors.New("ticket required headers do not exactly match the validated object")
	}
	for name, value := range want {
		if headers[name] != value {
			return fmt.Errorf("ticket header %q does not match the validated object", name)
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, value any) {
	writeJSONStatus(w, http.StatusOK, value)
}

func writeJSONStatus(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
}
