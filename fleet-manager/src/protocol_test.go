package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	protocol "github.com/QuesmaOrg/quesma-shipper/shipper-protocol"
	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The wire contract comes from the published module, not from a sibling directory. These are
// contract tests: they should assert against the authority, and not against wherever this
// repository happens to sit relative to a checkout of it.
func readProtocol(parts ...string) ([]byte, error) {
	return fs.ReadFile(protocol.FS, path.Join(parts...))
}

type fakeSigner struct{}

func (fakeSigner) Authorize(_ context.Context, _ InstallScope, batch UploadBatch) (TicketBatch, error) {
	out := TicketBatch{Tickets: make([]uploadTicket, 0, len(batch.Objects))}
	for _, object := range batch.Objects {
		headers := map[string]string{}
		for name, value := range object.Metadata {
			headers["x-amz-meta-"+name] = value
		}
		if object.Tagging != "" {
			headers["x-amz-tagging"] = object.Tagging
		}
		out.Tickets = append(out.Tickets, uploadTicket{TicketID: object.TicketID, ObjectID: object.ObjectID,
			Method: http.MethodPut, URL: "https://objects.example.invalid/" + object.Key + "?sig=secret", ExpiresAt: batch.ExpiresAt,
			RequiredHeaders: headers, ContentLength: object.Size, ContentLengthSigned: true})
	}
	return out, nil
}

func compileSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	raw, err := readProtocol("schemas", name)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(name, doc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(name)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}
func validateSchema(t *testing.T, name string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := compileSchema(t, name).Validate(doc); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, raw)
	}
}

func TestWireStructsMatchSchemas(t *testing.T) {
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	validateSchema(t, "enroll-request.schema.json", enrollRequest{Invite: "fmi2.acme.id.secret", InstallID: "3f2504e0-4f89-41d3-9a0c-0305e82c3301",
		DevicePublicKey: "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=", AgeRecipient: "age1cpx4grz9j4fkn36cfurggwcg4l0da5fyqadl8fwagtcwy55gt44qlclfa5"})
	pqID, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	validateSchema(t, "enroll-request.schema.json", enrollRequest{Invite: "fmi2.acme.id.secret", InstallID: "3f2504e0-4f89-41d3-9a0c-0305e82c3301",
		DevicePublicKey: "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=", AgeRecipient: pqID.Recipient().String()})
	validateSchema(t, "enroll-response.schema.json", enrollResponse{Organization: "acme"})
	validateSchema(t, "config-request.schema.json", configRequest{AgentVersion: "test", ConfigVersions: []int{1}})
	validateSchema(t, "config-request.schema.json", configRequest{AgentVersion: "test", ConfigVersions: []int{1}, Catalog: catalogJSON(t, testCatalog())})
	validateSchema(t, "config-response.schema.json", configResponse{Config: []byte("config_version: 1\n"), ExpiresAt: now})
	validateSchema(t, "v2/uploads-authorize-request.schema.json", uploadAuthorizeRequest{WriterID: "8403c1de-6940-4e35-a19b-5c91c45fc379", IssuedAt: now,
		Objects: []uploadObject{{ObjectID: "heartbeat", Key: "v1/organization=acme/install=3f2504e0-4f89-41d3-9a0c-0305e82c3301/state/heartbeat.json.age",
			Size: 10, SourceHash: strings.Repeat("a", 64), Metadata: map[string]string{"kind": "heartbeat"}}}})
	validateSchema(t, "v2/uploads-authorize-response.schema.json", uploadAuthorizeResponse{
		Tickets: []uploadTicket{{TicketID: "8403c1de-6940-4e35-a19b-5c91c45fc379", ObjectID: "heartbeat", AlreadyPresent: true}}})
}

// The golden catalog decodes into this service's own struct with no field left over, and what the
// service stores from it is still a valid catalog.
func TestCatalogRequestFixtureDecodesWhole(t *testing.T) {
	raw, err := readProtocol("fixtures/v1/config", "request-catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var req configRequest
	if err := strictDecode(raw, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var whole sourceCatalog
	if err := strictDecode(req.Catalog, &whole); err != nil {
		t.Fatalf("a catalog field this service does not know: %v", err)
	}
	catalog, err := decodeCatalog(req.Catalog)
	if err != nil || catalog == nil || len(catalog.Sources) != 2 || catalog.Features == nil {
		t.Fatalf("decoded %+v: %v", catalog, err)
	}
	req.Catalog = catalogJSON(t, catalog)
	var golden, ours any
	_ = json.Unmarshal(raw, &golden)
	_ = json.Unmarshal(mustJSON(t, req), &ours)
	if !reflect.DeepEqual(golden, ours) {
		t.Fatalf("re-encoding changed the request:\n%s", mustJSON(t, req))
	}
	validateSchema(t, "config-request.schema.json", req)
}

// A source carrying a field the schema forbids -- here a resolved root, which names the machine --
// is decoded tolerantly, and the field never reaches storage: the stored catalog is re-encoded from
// this service's struct. A source without an id leaves the catalog unusable, so it is not acted on.
func TestCatalogRejectionFixtures(t *testing.T) {
	raw, _ := readProtocol("fixtures/v1/config", "bad-request-catalog-resolved-root.json")
	var req configRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("tolerant decode: %v", err)
	}
	catalog, err := decodeCatalog(req.Catalog)
	if err != nil || catalog == nil {
		t.Fatalf("tolerant catalog decode: %v", err)
	}
	reported, err := catalog.reported()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(reported.Record, []byte("resolved_root")) || bytes.Contains(reported.Record, []byte("/Users/ada")) {
		t.Fatalf("the stored catalog kept a resolved root:\n%s", reported.Record)
	}

	raw, _ = readProtocol("fixtures/v1/config", "bad-request-catalog-source-without-id.json")
	req = configRequest{}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("a fault in the catalog failed the request: %v", err)
	}
	if catalog, err := decodeCatalog(req.Catalog); err == nil {
		t.Fatalf("a source without an id was usable: %+v", catalog)
	}
}

func TestExcludeAddRoundTripsThroughCollection(t *testing.T) {
	raw := []byte(`{"config_version":1,"sources":[{"id":"claude-code-transcripts","exclude_add":["a/**"]}]}`)
	if err := protocol.ValidateConfigDocument(raw); err != nil {
		t.Fatal(err)
	}
	var document struct {
		ConfigVersion int `json:"config_version"`
		CollectionConfig
	}
	if err := strictDecode(raw, &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Sources) != 1 || len(document.Sources[0].ExcludeAdd) != 1 || document.Sources[0].ExcludeAdd[0] != "a/**" {
		t.Fatalf("lost additions: %+v", document)
	}
}

func TestUploadFixturesUseTheExistingContract(t *testing.T) {
	install := InstallRecord{Organization: "acme", InstallID: "3f2504e0-4f89-41d3-9a0c-0305e82c3301"}
	for _, name := range []string{"request.json", "request-batch.json", "request-heartbeat.json"} {
		raw, err := readProtocol("fixtures/v2/uploads-authorize", name)
		if err != nil {
			t.Fatal(err)
		}
		var req uploadAuthorizeRequest
		if err := strictDecode(raw, &req); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
		if _, err := validateUploadRequest(req, install, req.IssuedAt); err != nil {
			t.Fatalf("%s validate: %v", name, err)
		}
	}
	for _, name := range []string{"bad-request-unknown-field.json", "bad-request-missing-source-hash.json", "bad-request-size-zero.json"} {
		raw, _ := readProtocol("fixtures/v2/uploads-authorize", name)
		var req uploadAuthorizeRequest
		if err := strictDecode(raw, &req); err == nil {
			if _, err = validateUploadRequest(req, install, req.IssuedAt); err == nil {
				t.Fatalf("accepted %s", name)
			}
		}
	}
}

func enrolledServer(t *testing.T) (*Server, *Manager, ed25519.PrivateKey, string) {
	t.Helper()
	manager, _ := testManager(t)
	identity, _ := age.GenerateX25519Identity()
	if err := manager.Init(context.Background(), FleetConfig{AgeRecipients: testAgeRecipients(t, 2), IncludeInstallRecipient: true}); err != nil {
		t.Fatal(err)
	}
	public, private, _ := ed25519.GenerateKey(rand.Reader)
	installID := uuid.NewString()
	token, _ := manager.CreateGrant(context.Background(), manager.time().Add(time.Hour))
	req := enrollRequest{Grant: token, InstallID: installID, DevicePublicKey: base64.StdEncoding.EncodeToString(public), AgeRecipient: identity.Recipient().String()}
	body, _ := json.Marshal(req)
	server, _ := NewServer(manager, fakeSigner{}, nil)
	attachTelemetryProxy(t, server)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("enroll: %d %s", recorder.Code, recorder.Body.String())
	}
	return server, manager, private, installID
}

func TestHealthBeforeInitialization(t *testing.T) {
	manager, _ := testManager(t)
	server, err := NewServer(manager, fakeSigner{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/healthz", "/health"} {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK || recorder.Body.String() != "ok\n" {
			t.Fatalf("%s before init: %d %q", path, recorder.Code, recorder.Body.String())
		}
	}
}

func signedRequestForOrg(method, path string, body []byte, org, installID string, key ed25519.PrivateKey, preamble string) *http.Request {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	signature := ed25519.Sign(key, append([]byte(preamble), body...))
	auth := "Shipper-Device "
	if org != "" {
		auth += "org=" + org + ", "
	}
	req.Header.Set("Authorization", auth+"install="+installID+", sig="+base64.StdEncoding.EncodeToString(signature))
	return req
}

func signedRequest(method, path string, body []byte, installID string, key ed25519.PrivateKey, preamble string) *http.Request {
	return signedRequestForOrg(method, path, body, "acme", installID, key, preamble)
}

func TestMultiTenantDeviceAuthenticationUsesOrganizationLocator(t *testing.T) {
	manager, _ := testMultiTenantManager(t)
	acme, _ := manager.ForOrganization("acme")
	if err := acme.Init(context.Background(), FleetConfig{AgeRecipients: testAgeRecipients(t, 2), IncludeInstallRecipient: true}); err != nil {
		t.Fatal(err)
	}
	public, private, _ := ed25519.GenerateKey(rand.Reader)
	identity, _ := age.GenerateX25519Identity()
	token, _ := acme.CreateGrant(context.Background(), manager.time().Add(time.Hour))
	installID := uuid.NewString()
	enroll := enrollRequest{Grant: token, InstallID: installID, DevicePublicKey: base64.StdEncoding.EncodeToString(public), AgeRecipient: identity.Recipient().String()}
	body, _ := json.Marshal(enroll)
	server, _ := NewServer(manager, fakeSigner{}, nil)
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("enroll: %d %s", w.Code, w.Body.String())
	}

	configBody := []byte(`{"agent_version":"test","config_versions":[1]}`)
	for _, tc := range []struct {
		name string
		org  string
		want int
	}{{"matching", "acme", http.StatusOK}, {"missing", "", http.StatusUnauthorized}, {"other", "other", http.StatusUnauthorized}, {"invalid", "../acme", http.StatusUnauthorized}} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, signedRequestForOrg(http.MethodPost, "/v1/config", configBody, tc.org, installID, private, ""))
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
		})
	}
	upload := uploadAuthorizeRequest{WriterID: uuid.NewString(), IssuedAt: manager.time(), Objects: []uploadObject{{
		ObjectID: "heartbeat", Key: "v1/organization=other/install=" + installID + "/state/heartbeat.json.age", Size: 19,
		SourceHash: strings.Repeat("a", 64), Metadata: map[string]string{"kind": "heartbeat"}}}}
	uploadBody, _ := json.Marshal(upload)
	w = httptest.NewRecorder()
	server.Handler().ServeHTTP(w, signedRequestForOrg(http.MethodPost, "/v2/uploads/authorize", uploadBody, "acme", installID, private, uploadAuthorizePreamble))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("cross-organization upload = %d: %s", w.Code, w.Body.String())
	}
}

func TestConfigAndRevocationAreImmediatelyVisible(t *testing.T) {
	server, manager, key, installID := enrolledServer(t)
	body := []byte(`{"agent_version":"test","config_versions":[1]}`)
	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, signedRequest(http.MethodPost, "/v1/config", body, installID, key, ""))
	if first.Code != http.StatusOK {
		t.Fatalf("config: %d %s", first.Code, first.Body.String())
	}
	if err := manager.RevokeInstall(context.Background(), installID); err != nil {
		t.Fatal(err)
	}
	second := httptest.NewRecorder()
	server.Handler().ServeHTTP(second, signedRequest(http.MethodPost, "/v1/config", body, installID, key, ""))
	if second.Code != http.StatusForbidden {
		t.Fatalf("revoked config = %d", second.Code)
	}
}

// A configuration that says nothing about Quesma is not sealed to Quesma's recipient, and only an
// explicit true adds it, exactly once. The absent and explicit-false cases must render identically.
func TestRenderedConfigDefaultsQuesmaETLOffAndCanEnableIt(t *testing.T) {
	if _, err := age.ParseX25519Recipient(quesmaETLAgeRecipient); err != nil {
		t.Fatalf("compiled Quesma ETL recipient: %v", err)
	}
	recipients := testAgeRecipients(t, 2)
	for _, allow := range []*bool{nil, ptr(false)} {
		off := renderConfig(FleetConfig{Organization: "acme", AgeRecipients: recipients, AllowQuesmaETL: allow})
		if strings.Contains(off, quesmaETLAgeRecipient) {
			t.Fatalf("allow_quesma_etl %v must not contain the Quesma ETL recipient:\n%s", allow, off)
		}
	}
	enabled := renderConfig(FleetConfig{Organization: "acme", AgeRecipients: recipients, AllowQuesmaETL: ptr(true)})
	if strings.Count(enabled, quesmaETLAgeRecipient) != 1 {
		t.Fatalf("enabled config must contain the Quesma ETL recipient once:\n%s", enabled)
	}
}

func TestUploadAuthorizationRefusesReplayAndControlKeys(t *testing.T) {
	server, _, key, installID := enrolledServer(t)
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	req := uploadAuthorizeRequest{WriterID: uuid.NewString(), IssuedAt: now, Objects: []uploadObject{{ObjectID: "x", Key: "v1/organization=acme/control/config.json", Size: 1,
		SourceHash: strings.Repeat("a", 64), Metadata: map[string]string{"kind": "heartbeat"}}}}
	body, _ := json.Marshal(req)
	wrong := httptest.NewRecorder()
	server.Handler().ServeHTTP(wrong, signedRequest(http.MethodPost, "/v2/uploads/authorize", body, installID, key, ""))
	if wrong.Code != http.StatusUnauthorized {
		t.Fatalf("v1 replay = %d", wrong.Code)
	}
	refused := httptest.NewRecorder()
	server.Handler().ServeHTTP(refused, signedRequest(http.MethodPost, "/v2/uploads/authorize", body, installID, key, uploadAuthorizePreamble))
	if refused.Code != http.StatusBadRequest || refused.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("control key = %d, cache=%q", refused.Code, refused.Header().Get("Cache-Control"))
	}
}

func TestUploadAuthorizationReturnsOneExactTicket(t *testing.T) {
	server, _, key, installID := enrolledServer(t)
	req := uploadAuthorizeRequest{WriterID: uuid.NewString(), IssuedAt: time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC), Objects: []uploadObject{{
		ObjectID: "heartbeat", Key: "v1/organization=acme/install=" + installID + "/state/heartbeat.json.age", Size: 19,
		SourceHash: strings.Repeat("a", 64), Metadata: map[string]string{"kind": "heartbeat"}}}}
	body, _ := json.Marshal(req)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, signedRequest(http.MethodPost, "/v2/uploads/authorize", body, installID, key, uploadAuthorizePreamble))
	if recorder.Code != http.StatusOK || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("authorize: %d %s", recorder.Code, recorder.Body.String())
	}
	var response uploadAuthorizeResponse
	if err := strictDecode(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Tickets) != 1 || !strings.Contains(response.Tickets[0].URL, "/"+req.Objects[0].Key+"?") {
		t.Fatalf("ticket does not name exact key: %#v", response.Tickets)
	}
}

type serverAuthFixture struct {
	Organization    string               `json:"organization"`
	InstallID       string               `json:"install_id"`
	DevicePublicKey string               `json:"device_public_key"`
	ServerTime      time.Time            `json:"server_time"`
	Config          serverAuthExchange   `json:"config"`
	Authorize       serverAuthExchange   `json:"authorize"`
	Rejected        []serverAuthExchange `json:"rejected"`
}

type serverAuthExchange struct {
	Name          string `json:"name"`
	Method        string `json:"method"`
	Path          string `json:"path"`
	Body          string `json:"body"`
	Authorization string `json:"authorization"`
}

func TestServerConsumesAuthorizationHeaderGoldens(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		t.Run(version, func(t *testing.T) {
			raw, err := readProtocol("fixtures", version, "auth", "headers.json")
			if err != nil {
				t.Fatal(err)
			}
			var fx serverAuthFixture
			if err := json.Unmarshal(raw, &fx); err != nil {
				t.Fatal(err)
			}
			manager, store := testMultiTenantManager(t)
			if !fx.ServerTime.IsZero() {
				manager.now = func() time.Time { return fx.ServerTime }
			}
			scoped, _ := manager.ForOrganization(fx.Organization)
			if err := scoped.Init(context.Background(), FleetConfig{AgeRecipients: testAgeRecipients(t, 2), IncludeInstallRecipient: true}); err != nil {
				t.Fatal(err)
			}
			now := manager.time()
			rec := InstallRecord{Schema: schemaVersion, Organization: fx.Organization, InstallID: fx.InstallID,
				DevicePublicKey: fx.DevicePublicKey, Status: InstallActive, CreatedAt: now, UpdatedAt: now}
			if err := createRecord(context.Background(), store, installKey(fx.Organization, fx.InstallID), rec); err != nil {
				t.Fatal(err)
			}
			server, _ := NewServer(manager, fakeSigner{}, nil)
			valid := fx.Config
			if version == "v2" {
				valid = fx.Authorize
			}
			method, path := valid.Method, valid.Path
			if method == "" {
				method = http.MethodPost
			}
			if path == "" {
				path = "/v1/config"
			}
			request := httptest.NewRequest(method, path, strings.NewReader(valid.Body))
			request.Header.Set("Authorization", valid.Authorization)
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, request)
			if w.Code != http.StatusOK {
				t.Fatalf("valid golden = %d: %s", w.Code, w.Body.String())
			}
			for _, rejected := range fx.Rejected {
				t.Run(rejected.Name, func(t *testing.T) {
					method, path := rejected.Method, rejected.Path
					if method == "" {
						method = http.MethodPost
					}
					if path == "" {
						path = "/v1/config"
					}
					request := httptest.NewRequest(method, path, strings.NewReader(rejected.Body))
					request.Header.Set("Authorization", rejected.Authorization)
					w := httptest.NewRecorder()
					server.Handler().ServeHTTP(w, request)
					if w.Code == http.StatusOK {
						t.Fatalf("rejected golden was accepted: %s", w.Body.String())
					}
				})
			}
		})
	}
}

func TestUploadAuthorizationAnswersAlreadyPresent(t *testing.T) {
	server, manager, key, installID := enrolledServer(t)
	store := manager.store.(*memoryStore)
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	hash, shipped := strings.Repeat("a", 64), strings.Repeat("d", 64)
	mirrorKey := func(c string) string {
		return "v1/organization=acme/install=" + installID + "/mirror/source=claude/" + strings.Repeat(c, 64) + ".age"
	}
	object := func(id, objectKey string) uploadObject {
		return uploadObject{ObjectID: id, Key: objectKey, Size: 10, SourceHash: hash, Metadata: map[string]string{
			"manifest-version": "1", "source-id": "claude", "shipped-hash": shipped, "artifact-class": "trajectory"}}
	}
	store.setStoredHashes(mirrorKey("b"), StoredHashes{Source: hash, Shipped: shipped})
	store.setStoredHashes(mirrorKey("e"), StoredHashes{Source: strings.Repeat("f", 64), Shipped: shipped})
	store.setStoredHashes(mirrorKey("f"), StoredHashes{Source: hash, Shipped: strings.Repeat("c", 64)})
	store.setStoredHashes(mirrorKey("1"), StoredHashes{Source: hash})

	authorize := func(req uploadAuthorizeRequest) *httptest.ResponseRecorder {
		body, _ := json.Marshal(req)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, signedRequest(http.MethodPost, "/v2/uploads/authorize", body, installID, key, uploadAuthorizePreamble))
		if recorder.Code != http.StatusOK {
			t.Fatalf("authorize: %d %s", recorder.Code, recorder.Body.String())
		}
		return recorder
	}

	// Only a match on both hashes settles; every other stored shape is handed a ticket.
	recorder := authorize(uploadAuthorizeRequest{WriterID: uuid.NewString(), IssuedAt: now,
		Objects: []uploadObject{object("stored", mirrorKey("b")), object("fresh", mirrorKey("c")), object("grown", mirrorKey("e")),
			object("rescrubbed", mirrorKey("f")), object("unhashed", mirrorKey("1"))}})
	var response uploadAuthorizeResponse
	if err := strictDecode(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	byID := map[string]uploadTicket{}
	for _, ticket := range response.Tickets {
		byID[ticket.ObjectID] = ticket
	}
	if len(byID) != 5 || !byID["stored"].AlreadyPresent {
		t.Fatalf("tickets: %#v", response.Tickets)
	}
	for _, id := range []string{"fresh", "grown", "rescrubbed", "unhashed"} {
		if byID[id].AlreadyPresent || byID[id].URL == "" {
			t.Fatalf("%s was not handed a ticket: %#v", id, byID[id])
		}
	}
	var raw struct {
		Tickets []map[string]any `json:"tickets"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, entry := range raw.Tickets {
		if entry["object_id"] == "stored" && len(entry) != 3 {
			t.Fatalf("the already-present answer carries more than its closed shape: %v", entry)
		}
	}

	// A batch the store already holds whole answers without the signer.
	whole := authorize(uploadAuthorizeRequest{WriterID: uuid.NewString(), IssuedAt: now,
		Objects: []uploadObject{object("stored", mirrorKey("b"))}})
	if err := strictDecode(whole.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Tickets) != 1 || !response.Tickets[0].AlreadyPresent {
		t.Fatalf("whole batch: %#v", response.Tickets)
	}

	// A state object is never asked about, even one the store holds under the offered hash: the
	// heartbeat is rewritten every tick, so the answer is a plain ticket and the store sees nothing.
	heartbeatKey := "v1/organization=acme/install=" + installID + "/state/heartbeat.json.age"
	store.setStoredHashes(heartbeatKey, StoredHashes{Source: hash, Shipped: shipped})
	store.mu.Lock()
	store.hashReads = 0
	store.mu.Unlock()
	beat := authorize(uploadAuthorizeRequest{WriterID: uuid.NewString(), IssuedAt: now,
		Objects: []uploadObject{{ObjectID: "heartbeat", Key: heartbeatKey, Size: 10, SourceHash: hash, Metadata: map[string]string{"kind": "heartbeat"}}}})
	var plain uploadAuthorizeResponse
	if err := strictDecode(beat.Body.Bytes(), &plain); err != nil {
		t.Fatal(err)
	}
	if len(plain.Tickets) != 1 || plain.Tickets[0].AlreadyPresent || plain.Tickets[0].URL == "" {
		t.Fatalf("the heartbeat was not handed a plain ticket: %#v", plain.Tickets)
	}
	if store.hashReads != 0 {
		t.Fatalf("a heartbeat authorization probed the store %d times", store.hashReads)
	}
}

type failingHashStore struct{ ObjectStore }

func (failingHashStore) StoredHashes(context.Context, string) (StoredHashes, error) {
	return StoredHashes{}, errorsNew("store answered 500 for https://bucket.example/k?sig=secret")
}

// A probe failure is advisory (the object is authorized as new) and the log never carries URLs.
func TestProbeFailureAuthorizesAsNewAndScrubsTheLog(t *testing.T) {
	var buf bytes.Buffer
	objects := []UploadObjectRequest{{ObjectID: "a", Key: "k", Mirror: true, Metadata: map[string]string{"source-hash": strings.Repeat("a", 64)}}}
	needed, settled := splitAlreadyStored(context.Background(), failingHashStore{newMemoryStore()}, log.New(&buf, "", 0), "install", objects)
	if len(needed) != 1 || settled != nil {
		t.Fatalf("needed %d, settled %v", len(needed), settled)
	}
	if !strings.Contains(buf.String(), "1 of 1") || strings.Contains(buf.String(), "sig=") {
		t.Fatalf("probe log: %s", buf.String())
	}
}

// Validation never lets an empty shipped hash through, and the probe does not rest on that alone.
func TestProbeNeverMatchesOnAnAbsentShippedHash(t *testing.T) {
	store, hash := newMemoryStore(), strings.Repeat("a", 64)
	store.setStoredHashes("k", StoredHashes{Source: hash})
	objects := []UploadObjectRequest{{ObjectID: "a", Key: "k", Mirror: true, Metadata: map[string]string{"source-hash": hash}}}
	needed, settled := splitAlreadyStored(context.Background(), store, log.New(io.Discard, "", 0), "install", objects)
	if len(needed) != 1 || settled != nil {
		t.Fatalf("needed %d, settled %v", len(needed), settled)
	}
}

// A ticket names an origin the client will PUT to, so what schemes are admissible is a boundary,
// not a detail: only https, plus loopback http for a store on the same machine.
func TestTicketOriginAdmitsHTTPSAndLoopbackHTTPOnly(t *testing.T) {
	for _, tc := range []struct {
		url string
		ok  bool
	}{
		{"https://objects.example.invalid/v1/o", true},
		{"http://127.0.0.1:9100/archive/v1/o", true},
		{"http://localhost:9100/archive/v1/o", true},
		{"http://[::1]:9100/archive/v1/o", true},
		{"http://objects.example.invalid/v1/o", false},
		{"http://169.254.169.254/v1/o", false},
		{"ftp://127.0.0.1/v1/o", false},
		{"https://user:pass@objects.example.invalid/v1/o", false},
	} {
		issued := time.Now().UTC()
		object := UploadObjectRequest{ObjectID: "o1", TicketID: "t1", Key: "v1/o", Size: 7,
			Metadata: map[string]string{"source-hash": "sha256:abc"}}
		batch := UploadBatch{IssuedAt: issued, ExpiresAt: issued.Add(time.Minute), Objects: []UploadObjectRequest{object}}
		tickets := TicketBatch{Tickets: []uploadTicket{{TicketID: object.TicketID, ObjectID: object.ObjectID,
			Method: http.MethodPut, URL: tc.url, ExpiresAt: batch.ExpiresAt, ContentLength: object.Size,
			ContentLengthSigned: true, RequiredHeaders: map[string]string{"x-amz-meta-source-hash": "sha256:abc"}}}}
		err := validateTicketBatch(batch, tickets)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", tc.url, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: accepted", tc.url)
		}
	}
}

func TestEnrollAndConfigAcceptPostQuantumRecipients(t *testing.T) {
	manager, _ := testManager(t)
	pq1, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	pq2, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Init(context.Background(), FleetConfig{
		AgeRecipients:           []string{pq1.Recipient().String(), pq2.Recipient().String()},
		IncludeInstallRecipient: false,
	}); err != nil {
		t.Fatalf("init with PQ recipients: %v", err)
	}
	public, priv, _ := ed25519.GenerateKey(rand.Reader)
	token, _ := manager.CreateGrant(context.Background(), manager.time().Add(time.Hour))
	req := enrollRequest{
		Grant:           token,
		InstallID:       uuid.NewString(),
		DevicePublicKey: base64.StdEncoding.EncodeToString(public),
		AgeRecipient:    pq1.Recipient().String(),
	}
	body, _ := json.Marshal(req)
	server, _ := NewServer(manager, fakeSigner{}, nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("enroll with PQ recipient: %d %s", recorder.Code, recorder.Body.String())
	}

	// Mixing classic X25519 and post-quantum recipients is rejected upfront.
	classic := testAgeRecipients(t, 1)[0]
	for name, cfg := range map[string]FleetConfig{
		"mixed age_recipients":      {AgeRecipients: []string{pq1.Recipient().String(), classic}, IncludeInstallRecipient: false},
		"pq with install recipient": {AgeRecipients: []string{pq1.Recipient().String(), pq2.Recipient().String()}, IncludeInstallRecipient: true},
		"pq with quesma etl":        {AgeRecipients: []string{pq1.Recipient().String(), pq2.Recipient().String()}, IncludeInstallRecipient: false, AllowQuesmaETL: ptr(true)},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := testManager(t)
			if err := m.Init(context.Background(), cfg); err == nil {
				t.Fatalf("expected mixed recipient config %q to be rejected", name)
			}
		})
	}

	// Deployment default allow_quesma_etl=true also collides with PQ recipients on write and read.
	server.defaults.AllowQuesmaETL = true
	w := httptest.NewRecorder()
	if server.validateAdminConfig(w, manager, FleetConfig{
		AgeRecipients:           []string{pq1.Recipient().String(), pq2.Recipient().String()},
		IncludeInstallRecipient: false,
	}) {
		t.Fatal("expected PQ config to be rejected when deployment default allow_quesma_etl=true")
	}
	w = httptest.NewRecorder()
	server.Handler().ServeHTTP(w, signedRequest(http.MethodPost, "/v1/config", []byte(`{"agent_version":"test","config_versions":[1]}`), req.InstallID, priv, ""))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("read path with mixed default ETL recipient = %d, want 500: %s", w.Code, w.Body.String())
	}
}
