package transforms_test

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/QuesmaOrg/quesma-shipper/internal/transforms"
)

func newScrubber(t *testing.T) *transforms.Scrubber {
	t.Helper()
	return scrubberWith(t, func(*transforms.Config) {})
}

func scrubJSONL(t *testing.T, s *transforms.Scrubber, family, payload string) transforms.Result {
	t.Helper()
	res, err := s.Scrub([]byte(payload), transforms.Hint{Family: family, JSONL: true})
	if err != nil {
		t.Fatalf("scrub returned an engine error: %v", err)
	}
	return res
}

// --- M3 gate: representative leaks -----------------------------------------

func TestRepresentativeLeaksAreRedacted(t *testing.T) {
	s := newScrubber(t)

	cases := []struct {
		name   string
		secret string
		ruleID string
	}{
		{"github pat", "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "github-pat"},
		{"github fine-grained pat", "github_pat_11ABCDEFG0abcdefghijkl_mnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOP", "github-fine-grained-pat"},
		{"aws access key id", "AKIAIOSFODNN7EXAMPLE", "aws-access-key-id"},
		{"openai key", "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789", "openai-api-key"},
		{"anthropic key", "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789", "anthropic-api-key"},
		{"slack bot token", "xoxb-123456789012-1234567890123-abcdefghijklmnopqrstuvwx", "slack-token"},
		{"stripe live key", "sk_live_abcdefghijklmnopqrstuvwx", "stripe-secret-key"},
		{"google api key", "AIzaSyAbCdEfGhIjKlMnOpQrStUvWxYz0123456", "google-api-key"},
		{"npm token", "npm_abcdefghijklmnopqrstuvwxyz0123456789", "npm-token"},
		{"gitlab pat", "glpat-abcdefghijklmnopqrst", "gitlab-pat"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dBjftJeZ4CVPmB92K27uhbUJU1p1r_wW1gFWFOEjXk", "jwt"},
		{"digitalocean pat", "dop_v1_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "digitalocean-token"},
		{"huggingface token", "hf_AbCdEfGhIjKlMnOpQrStUvWxYzAbCdEfGh", "huggingface-access-token"},
		{"vault service token", "hvs.CAESIJ0123456789abcdefghijklmnopqrstuvwxyz", "vault-token"},
		{"age secret key", "AGE-SECRET-KEY-1QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE", "age-secret-key"},
		{"age pq secret key", "AGE-SECRET-KEY-PQ-1QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE", "age-secret-key"},
		{"groq key", "gsk_abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", "groq-api-key"},
		{"xai key", "xai-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789abcdefghijklmnopqr", "xai-api-key"},
		{"perplexity key", "pplx-abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV", "perplexity-api-key"},
		{"dockerhub pat", "dckr_pat_abcdefghijklmnopqrstuvwxyzA", "dockerhub-token"},
		{"tailscale key", "tskey-auth-kFGiAS7CNTRL-abcdefghijklmnopqrstuv", "tailscale-key"},
		{"gitlab runner token", "glrt-abcdefghijklmnopqrst0", "gitlab-token-family"},
		{"stripe webhook secret", "whsec_abcdefghijklmnopqrstuvwxyzABCDEF", "stripe-webhook-secret"},
		{"atlassian api token", "ATATT3" + strings.Repeat("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 3), "atlassian-api-token"},
		{"azure ad client secret", "abc8Q~dEfGhIjKlMnOpQrStUvWxYz0123456789~", "azure-ad-client-secret"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			line := `{"type":"user","message":{"content":[{"type":"text","text":"the key is ` + c.secret + ` ok"}]}}`
			res := scrubJSONL(t, s, "claude-code", line+"\n")

			if strings.Contains(string(res.Out.Bytes()), c.secret) {
				t.Errorf("secret survived:\n%s", res.Out.Bytes())
			}
			if res.RuleHits[c.ruleID] == 0 {
				t.Errorf("expected rule %q to fire, hits were %v", c.ruleID, res.RuleHits)
			}
			if !strings.Contains(string(res.Out.Bytes()), "__REDACTED:") {
				t.Errorf("no sentinel in output:\n%s", res.Out.Bytes())
			}
		})
	}
}

// The aws CLI labels the secret "SecretAccessKey", with no "aws" anywhere near it, and
// tool output reaches transcripts as JSON-in-string where key-name scrubbing cannot see
// the field. The whole value must go: a secret containing "/" must not survive as
// fragments around the entropy tokenizer's split points.
func TestAWSCliCredentialOutputIsFullyRedacted(t *testing.T) {
	s := newScrubber(t)
	const keyID = "AKIAIOSFODNN7EXAMPLE"
	const secret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"

	cases := []struct {
		name   string
		text   string
		ruleID string
	}{
		{"create-access-key tool output", `{\"AccessKey\": {\"UserName\": \"ingest\", \"AccessKeyId\": \"` + keyID + `\", \"SecretAccessKey\": \"` + secret + `\", \"Status\": \"Active\"}}`, "secret-access-key"},
		{"yaml-style label", "SecretAccessKey: " + secret, "secret-access-key"},
		{"env-style with aws prefix", "aws_secret_access_key = " + secret, "aws-secret-key"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			line := `{"type":"user","message":{"content":[{"type":"tool_result","content":"` + c.text + `"}]}}`
			res := scrubJSONL(t, s, "claude-code", line+"\n")
			out := string(res.Out.Bytes())
			if strings.Contains(out, secret) {
				t.Errorf("secret survived:\n%s", out)
			}
			if strings.Contains(out, "wJalrXUtnFEMI") {
				t.Errorf("secret fragment survived:\n%s", out)
			}
			if res.RuleHits[c.ruleID] == 0 {
				t.Errorf("%s did not fire: %v", c.ruleID, res.RuleHits)
			}
			if strings.Contains(out, keyID) {
				t.Errorf("access key id survived:\n%s", out)
			}
		})
	}
}

// A PEM block spans lines inside one JSON string value, the shape a byte-level regex
// over the raw file would mangle.
func TestPrivateKeyBlockIsRedacted(t *testing.T) {
	s := newScrubber(t)
	pem := "-----BEGIN RSA PRIVATE KEY-----\\nMIIEowIBAAKCAQEA3x2n\\n-----END RSA PRIVATE KEY-----"
	line := `{"type":"user","message":{"content":[{"type":"text","text":"` + pem + `"}]}}`

	res := scrubJSONL(t, s, "claude-code", line+"\n")
	if strings.Contains(string(res.Out.Bytes()), "MIIEowIBAAKCAQEA3x2n") {
		t.Errorf("key body survived:\n%s", res.Out.Bytes())
	}
	if res.RuleHits["private-key-block"] == 0 {
		t.Errorf("private-key-block did not fire: %v", res.RuleHits)
	}
}

// printenv and kubectl output: the value has no recognisable shape but the key does,
// and only the value goes.
func TestKeyNameRulesCatchShapelessValues(t *testing.T) {
	s := newScrubber(t)

	cases := []string{
		"AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY",
		"DATABASE_URL=postgres://app:hunter2@db.internal:5432/prod",
		"MY_SERVICE_TOKEN=plain-looking-value-1234",
		"ACME_PASSWORD: correct-horse-battery",
		"internal_secret = abcdefghijklmno",
	}
	for _, env := range cases {
		t.Run(env, func(t *testing.T) {
			line := `{"type":"user","toolUseResult":{"stdout":"` + env + `"}}`
			res := scrubJSONL(t, s, "claude-code", line+"\n")
			out := string(res.Out.Bytes())

			name := env[:strings.IndexAny(env, "=:")]
			name = strings.TrimSpace(name)
			if !strings.Contains(out, name) {
				t.Errorf("the key name should survive — it is useful signal and not the secret:\n%s", out)
			}
			if !strings.Contains(out, "__REDACTED:") {
				t.Errorf("the value was not redacted:\n%s", out)
			}
		})
	}
}

// --- M3 gate: the exemption fixture ----------------------------------------

// A planted secret in EVERY structurally exempt field is still caught, which is only
// satisfiable because exemptions are detector-scoped: the pattern packs scan every
// field regardless.
func TestPlantedSecretInEveryExemptFieldIsStillCaught(t *testing.T) {
	s := newScrubber(t)
	const planted = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"

	for family, paths := range transforms.CompiledExemptions() {
		for _, path := range paths {
			t.Run(family+"/"+path, func(t *testing.T) {
				line := buildRecordWithValueAt(t, path, planted)
				fam := family
				if fam == "*" {
					fam = "claude-code"
				}
				res := scrubJSONL(t, s, fam, line+"\n")

				if strings.Contains(string(res.Out.Bytes()), planted) {
					t.Errorf("a planted secret survived in exempt field %q:\n%s", path, res.Out.Bytes())
				}
			})
		}
	}
}

// The other half of the same rule: the identifiers those exemptions protect must
// survive an ordinary scrub, or the causal graph dies.
func TestExemptIdentifiersSurvive(t *testing.T) {
	s := newScrubber(t)

	line := `{"type":"assistant","uuid":"9f2c4e10-3b7a-4c19-8f2e-1a2b3c4d5e6f",` +
		`"parentUuid":"1a2b3c4d-5e6f-4718-9a0b-1c2d3e4f5a6b",` +
		`"sessionId":"3f2504e0-4f89-41d3-9a0c-0305e82c3301",` +
		`"requestId":"req_011CQ8xKp3mNvRtY7wZa2bCd",` +
		`"timestamp":"2026-07-30T10:00:00.123Z","version":"2.1.220",` +
		`"message":{"id":"msg_01ABcdEfGhIjKlMnOpQrStUv","content":[{"type":"text","text":"hello"}]}}`

	res := scrubJSONL(t, s, "claude-code", line+"\n")
	out := string(res.Out.Bytes())

	for _, id := range []string{
		"9f2c4e10-3b7a-4c19-8f2e-1a2b3c4d5e6f",
		"1a2b3c4d-5e6f-4718-9a0b-1c2d3e4f5a6b",
		"3f2504e0-4f89-41d3-9a0c-0305e82c3301",
		"req_011CQ8xKp3mNvRtY7wZa2bCd",
		"msg_01ABcdEfGhIjKlMnOpQrStUv",
		"2026-07-30T10:00:00.123Z",
		"2.1.220",
	} {
		if !strings.Contains(out, id) {
			t.Errorf("exempt identifier %q was redacted — the causal graph would not reassemble:\n%s", id, out)
		}
	}
}

// A redacted multi-record trajectory still reassembles: the join keys are what make a
// DAG out of a line-oriented file.
func TestGraphReassemblesAfterScrub(t *testing.T) {
	s := newScrubber(t)

	// The id must stay production-length: below the backstop's 24-char floor it passed
	// with an EMPTY exemption set while real archives shipped every tool_use id redacted.
	const toolUseID = "toolu_0183yENGzL6di289E8QTzyxi"

	payload := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"sessionId":"s1","message":{"content":[{"type":"text","text":"read the env"}]}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"s1","message":{"id":"m1","content":[{"type":"tool_use","id":"` + toolUseID + `","name":"Bash","input":{"command":"printenv"}}]}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","sessionId":"s1","message":{"content":[{"type":"tool_result","tool_use_id":"` + toolUseID + `","content":"ok"}]},"toolUseResult":{"tool_use_id":"` + toolUseID + `","stdout":"AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY"}}`,
	}, "\n") + "\n"

	res := scrubJSONL(t, s, "claude-code", payload)
	if strings.Contains(string(res.Out.Bytes()), "wJalrXUtnFEMIK7MDENGbPxRfiCYEXAMPLEKEY") {
		t.Fatalf("secret survived:\n%s", res.Out.Bytes())
	}

	// Walk the redacted output the way a downstream parser would.
	byUUID := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(string(res.Out.Bytes())), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("scrubbed output is not valid JSON: %v\n%s", err, line)
		}
		byUUID[rec["uuid"].(string)] = rec
	}
	if len(byUUID) != 3 {
		t.Fatalf("expected 3 records, got %d", len(byUUID))
	}
	if byUUID["a1"]["parentUuid"] != "u1" || byUUID["u2"]["parentUuid"] != "a1" {
		t.Error("parent chain broken")
	}
	content := byUUID["a1"]["message"].(map[string]any)["content"].([]any)
	if content[0].(map[string]any)["id"] != toolUseID {
		t.Error("tool_use block id broken — nothing can point at this call")
	}
	toolResult := byUUID["u2"]["toolUseResult"].(map[string]any)
	if toolResult["tool_use_id"] != toolUseID {
		t.Error("tool_use_id broken — the subagent join would fail")
	}
}

// --- opaque binary payloads -------------------------------------------------

// Cursor stores a hex-encoded image inside the assembled request: a declared opaque
// payload, exempt via the NESTED PATH content[].image.hex rather than a field name.
func TestDeclaredOpaqueBinaryPayloadSurvivesTheEntropyBackstop(t *testing.T) {
	s := newScrubber(t)

	// Generated rather than repeated: repeating hex has LOW Shannon entropy and would
	// never reach the backstop, so the test would pass for the wrong reason.
	imageHex := randomHex(&xorshift{state: 0x2545F4914F6CDD1D}, 6000)
	line := `{"composerId":"c8cbeb0b","content":[{"type":"image","image":{"hex":"` + imageHex + `"}}]}`

	res := scrubJSONL(t, s, "cursor", line+"\n")
	if !strings.Contains(string(res.Out.Bytes()), imageHex) {
		t.Error("the declared opaque payload was redacted; the entropy exemption did not apply")
	}

	// The same bytes in a field that is NOT declared opaque are fair game.
	other := `{"composerId":"c8cbeb0b","content":[{"type":"text","text":"` + imageHex + `"}]}`
	res2 := scrubJSONL(t, s, "cursor", other+"\n")
	if strings.Contains(string(res2.Out.Bytes()), imageHex) {
		t.Error("a high-entropy blob in an undeclared field should hit the backstop")
	}
}

// The backstop is blind to a long blob with repeating structure, however long it runs:
// it detects random-looking secrets, not binary, which is why the pattern packs stay broad.
func TestEntropyBackstopIsBlindToRepeatingStructure(t *testing.T) {
	s := newScrubber(t)
	repeating := strings.Repeat("89504e470d0a1a0a0000000d49484452", 200)

	res := scrubJSONL(t, s, "claude-code",
		`{"type":"user","message":{"content":[{"type":"text","text":"`+repeating+`"}]}}`+"\n")
	if !strings.Contains(string(res.Out.Bytes()), repeating) {
		t.Error("thresholds were retuned; update this note with the new behaviour")
	}
}

// --- path_user --------------------------------------------------------------

// path_user is a rewriter, not a detector, so it runs on exempt fields too.
func TestPathUserRewritesEverywhereIncludingExemptFields(t *testing.T) {
	s := newScrubber(t)

	line := `{"type":"user","uuid":"u1","cwd":"/Users/jane/work/api",` +
		`"timestamp":"/Users/jane/x","message":{"content":[{"type":"text","text":"see /Users/jane/work/api/db.go"}]}}`

	res := scrubJSONL(t, s, "claude-code", line+"\n")
	out := string(res.Out.Bytes())

	if strings.Contains(out, "/Users/jane") {
		t.Errorf("username survived in a path:\n%s", out)
	}
	if !strings.Contains(out, "/Users/__USER__/work/api") {
		t.Errorf("path shape was not preserved — paths must stay comparable across sessions:\n%s", out)
	}
	if res.RuleHits["path-user"] == 0 {
		t.Errorf("path-user did not register a hit: %v", res.RuleHits)
	}
}

// --- parse-miss versus engine error ---------------------------------

// A torn tail is raw-scanned and ships: a truncated last line is a parse-miss, never
// an engine error.
func TestTornTailIsRawScannedAndShips(t *testing.T) {
	s := newScrubber(t)

	payload := `{"type":"user","uuid":"u1","message":{"content":[{"type":"text","text":"fine"}]}}` + "\n" +
		`{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"ghp_abcdefghijklmnopqrstuvwxyz0123456789 and tru`

	res, err := s.Scrub([]byte(payload), transforms.Hint{Family: "claude-code", JSONL: true})
	if err != nil {
		t.Fatalf("a torn tail must not be an engine error: %v", err)
	}
	out := string(res.Out.Bytes())

	if strings.Contains(out, "ghp_abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Error("the pattern packs must still scan a torn line")
	}
	if res.LinesParsed != 1 || res.LinesRawScanned != 1 {
		t.Errorf("expected 1 parsed and 1 raw-scanned line, got %d and %d",
			res.LinesParsed, res.LinesRawScanned)
	}
	if res.ScanMode != transforms.ScanModeMixed {
		t.Errorf("scan_mode should be mixed, got %q", res.ScanMode)
	}
	if strings.HasSuffix(out, "\n") {
		t.Error("a missing final newline must not be added back: that would be fixing a tail")
	}
}

// --- base64 -----------------------------------------------------------------

// A base64-encoded secret is invisible to every regex, so one level is decoded and
// scanned. One level only: recursion is unbounded work per byte.
func TestOneLevelOfBase64IsDecodedAndScanned(t *testing.T) {
	s := newScrubber(t)

	inner := "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	once := base64.StdEncoding.EncodeToString([]byte(inner))

	res := scrubJSONL(t, s, "claude-code",
		`{"type":"user","message":{"content":[{"type":"text","text":"`+once+`"}]}}`+"\n")
	if strings.Contains(string(res.Out.Bytes()), once) {
		t.Errorf("a base64-wrapped secret must be caught:\n%s", res.Out.Bytes())
	}
}

// A whole base64 value is decoded whatever the bytes around the token: binary framing (a NUL, a
// protobuf length prefix over 127 bytes, a gzip header, a leading byte that encodes to '+' or '/')
// does not hide it.
func TestWholeBase64AroundBinaryBytesIsScanned(t *testing.T) {
	s := newScrubber(t)
	ghp := "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	for name, prefix := range map[string]string{
		"nul":            "\x00\x01",
		"protobuf-field": "\x0a\xa0\x01",
		"gzip-header":    "\x1f\x8b\x08\x00",
		"high-first":     "\xfb\xff",
	} {
		encoded := base64.StdEncoding.EncodeToString([]byte(prefix + ghp))
		res, err := s.Scrub([]byte(encoded), transforms.Hint{Family: "claude-code", JSONL: false})
		if err != nil {
			t.Fatal(err)
		}
		if out := string(res.Out.Bytes()); strings.Contains(out, encoded) {
			t.Errorf("%s: base64 of a binary-framed token survived: %q", name, out)
		}
	}
}

func wrapBase64(encoded string, width int, sep string) string {
	var b strings.Builder
	for i := 0; i < len(encoded); i += width {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(encoded[i:min(i+width, len(encoded))])
	}
	return b.String()
}

func TestBase64RecallAcrossWrappedEmbeddedAndSlashBearingPayloads(t *testing.T) {
	s := newScrubber(t)

	ghp := "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	ghpB64 := base64.StdEncoding.EncodeToString([]byte(ghp))
	ghpRawURL := base64.RawURLEncoding.EncodeToString([]byte(ghp))
	awsB64 := base64.StdEncoding.EncodeToString([]byte("AKIAIOSFODNN7EXAMPLE"))

	// Contains '/' in std base64 so entropy splits it into fragments and fires on the high-entropy
	// fragment; whole-value base64 second-look must still redact the entire encoded secret.
	slashSecret := "prefix???" + ghp + "???suffix-9xK2mQ7vL4pR8wN3tY6z"
	slashB64 := base64.StdEncoding.EncodeToString([]byte(slashSecret))
	if !strings.Contains(slashB64, "/") {
		t.Fatalf("test fixture did not produce '/': %s", slashB64)
	}

	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpQIBAAKCAQEA0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ\n-----END RSA PRIVATE KEY-----\n"
	pemB64 := base64.StdEncoding.EncodeToString([]byte(pem))
	pemWrapped64 := wrapBase64(pemB64, 64, "\n")
	pemWrapped76 := wrapBase64(pemB64, 76, "\r\n")

	// Multi-byte UTF-8 rune straddling byte 36 of the decoded prefix before the secret.
	utf8Prefix := strings.Repeat("a", 35) + "é" + " " + ghp
	utf8B64 := base64.StdEncoding.EncodeToString([]byte(utf8Prefix))
	// A complete 4-byte rune ending exactly at byte 36 of the decoded head: nothing to trim.
	emojiPrefix := strings.Repeat("a", 32) + "\U0001F600" + " " + ghp
	emojiB64 := base64.StdEncoding.EncodeToString([]byte(emojiPrefix))

	cases := []struct {
		name     string
		text     string
		mustDrop []string
		mustKeep []string
	}{
		{
			name:     "standalone-wrapped-64-LF",
			text:     pemWrapped64,
			mustDrop: []string{pemB64[:24], pemB64[len(pemB64)-16:]},
		},
		{
			name:     "standalone-wrapped-76-CRLF",
			text:     pemWrapped76,
			mustDrop: []string{pemB64[:24], pemB64[len(pemB64)-16:]},
		},
		{
			name:     "standalone-slash-bearing-not-suppressed-by-entropy",
			text:     slashB64,
			mustDrop: []string{slashB64[:12], slashB64[len(slashB64)-12:]},
		},
		{
			name:     "standalone-short-28-char-aws-key",
			text:     awsB64,
			mustDrop: []string{awsB64},
		},
		{
			name:     "embedded-kubectl-yaml",
			text:     "apiVersion: v1\nkind: Secret\ndata:\n  token: " + ghpB64 + "\n  aws: " + awsB64 + "\n",
			mustDrop: []string{ghpB64, awsB64},
			mustKeep: []string{"apiVersion: v1", "kind: Secret", "token:"},
		},
		{
			name:     "embedded-shell-assignment-and-pipe",
			text:     "export VAL=" + awsB64 + "\necho \"" + ghpRawURL + "\" | base64 -d\n",
			mustDrop: []string{awsB64, ghpRawURL},
			mustKeep: []string{"export VAL=", "| base64 -d"},
		},
		{
			name:     "embedded-wrapped-block-after-command",
			text:     "$ base64 key.pem\n" + pemWrapped64 + "\ndone\n",
			mustDrop: []string{pemB64[:24], pemB64[len(pemB64)-16:]},
			mustKeep: []string{"$ base64 key.pem", "done"},
		},
		{
			name:     "embedded-indented-yaml-wrapped-block",
			text:     "data:\n  key.pem: |-\n    " + strings.ReplaceAll(pemWrapped64, "\n", "\n    ") + "\nmetadata:\n  name: prod\n",
			mustDrop: []string{pemB64[:24], pemB64[len(pemB64)-16:]},
			mustKeep: []string{"key.pem: |-", "name: prod"},
		},
		{
			name:     "embedded-multibyte-utf8-straddling-head-cut",
			text:     "payload=" + utf8B64,
			mustDrop: []string{utf8B64},
			mustKeep: []string{"payload="},
		},
		{
			name:     "embedded-complete-4-byte-rune-at-head-cut",
			text:     "payload=" + emojiB64,
			mustDrop: []string{emojiB64},
			mustKeep: []string{"payload="},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			line := `{"type":"user","message":{"content":[{"type":"text","text":` + string(raw) + `}]}}` + "\n"
			res := scrubJSONL(t, s, "claude-code", line)
			out := string(res.Out.Bytes())
			for _, secret := range tc.mustDrop {
				if strings.Contains(out, secret) {
					t.Errorf("encoded secret fragment %q leaked:\n%s", secret, out)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(out, keep) {
					t.Errorf("surrounding context %q was lost:\n%s", keep, out)
				}
			}
		})
	}

	// Non-secret base64 and double-encoded base64 (strictly one level) must not trigger pattern hits.
	cleanB64 := base64.StdEncoding.EncodeToString([]byte("hello world, ordinary prose with no secrets at all"))
	doubleB64 := base64.StdEncoding.EncodeToString([]byte(ghpB64))
	for _, benign := range []string{cleanB64, doubleB64} {
		line := `{"type":"user","message":{"content":[{"type":"text","text":"note: ` + benign + `"}]}}` + "\n"
		res := scrubJSONL(t, s, "claude-code", line)
		if res.RuleHits["github-pat"] != 0 {
			t.Errorf("unexpected github-pat hit on %q: %v", benign, res.RuleHits)
		}
	}
}

// --- fidelity ---------------------------------------------------------------

// A record with nothing to redact must come out byte-identical, so a re-shipped file
// differs downstream only where something was actually redacted.
func TestUntouchedRecordsAreByteIdentical(t *testing.T) {
	s := newScrubber(t)

	payload := `{"type":"user","uuid":"u1","timestamp":"2026-07-30T10:00:00Z","nested":{"b":2,"a":1},` +
		`"big":1234567890123456789,"float":1.5,"esc":"tab\there \"quoted\" <html>","nil":null,"arr":[3,2,1]}` + "\n"

	res := scrubJSONL(t, s, "claude-code", payload)
	if string(res.Out.Bytes()) != payload {
		t.Errorf("an untouched record was rewritten:\n got %s\nwant %s", res.Out.Bytes(), payload)
	}
	if res.BytesRedacted != 0 {
		t.Errorf("nothing should have been redacted, got %d bytes", res.BytesRedacted)
	}
}

// When a record IS modified, key order and number literals must still survive: 1.23e+18
// for a large integer is gratuitous damage to bytes the shipper preserves.
func TestModifiedRecordsPreserveKeyOrderAndNumbers(t *testing.T) {
	s := newScrubber(t)

	payload := `{"zeta":1,"alpha":"ghp_abcdefghijklmnopqrstuvwxyz0123456789","mid":1234567890123456789,"beta":true}` + "\n"
	res := scrubJSONL(t, s, "claude-code", payload)
	out := string(res.Out.Bytes())

	if strings.Index(out, `"zeta"`) > strings.Index(out, `"alpha"`) {
		t.Errorf("key order was not preserved:\n%s", out)
	}
	if !strings.Contains(out, "1234567890123456789") {
		t.Errorf("a large integer lost precision:\n%s", out)
	}
}

// --- the ledger -------------------------------------------------------------

func TestDensityAndRuleHitLedger(t *testing.T) {
	s := newScrubber(t)

	clean := `{"type":"user","message":{"content":[{"type":"text","text":"nothing to see"}]}}` + "\n"
	res := scrubJSONL(t, s, "claude-code", clean)
	if res.Density() != 0 {
		t.Errorf("a clean record should have zero density, got %v", res.Density())
	}

	dirty := `{"type":"user","message":{"content":[{"type":"text","text":"ghp_abcdefghijklmnopqrstuvwxyz0123456789"}]}}` + "\n"
	res = scrubJSONL(t, s, "claude-code", dirty)
	if res.Density() <= 0 || res.Density() > 1 {
		t.Errorf("density out of range: %v", res.Density())
	}
	if res.RuleHits["github-pat"] != 1 {
		t.Errorf("rule hits should count per rule: %v", res.RuleHits)
	}
	if res.BytesTotal != len(dirty) {
		t.Errorf("bytes_total %d, want %d", res.BytesTotal, len(dirty))
	}
}

// The sentinel's width depends only on the rule id, so it cannot leak the secret's
// length, and nothing in it derives from the value.
func TestSentinelLeaksNeitherLengthNorValue(t *testing.T) {
	s := newScrubber(t)

	short := "ghp_" + strings.Repeat("a", 36)
	long := "ghp_" + strings.Repeat("b", 200)

	outShort := scrubJSONL(t, s, "claude-code", `{"t":"`+short+`"}`+"\n")
	outLong := scrubJSONL(t, s, "claude-code", `{"t":"`+long+`"}`+"\n")

	if len(outShort.Out.Bytes()) != len(outLong.Out.Bytes()) {
		t.Errorf("sentinel width tracks the secret length: %d vs %d bytes",
			len(outShort.Out.Bytes()), len(outLong.Out.Bytes()))
	}
	if !strings.Contains(string(outShort.Out.Bytes()), transforms.Sentinel("github-pat")) {
		t.Errorf("sentinel should carry the rule id: %s", outShort.Out.Bytes())
	}
	for _, frag := range []string{"aaaa", "bbbb"} {
		if strings.Contains(string(outShort.Out.Bytes()), frag) || strings.Contains(string(outLong.Out.Bytes()), frag) {
			t.Error("a fragment of the secret survived in the placeholder")
		}
	}
}

// Idempotence: a second pass must not redact the first pass's placeholders, which would
// destroy the ledger's meaning.
func TestScrubIsIdempotent(t *testing.T) {
	s := newScrubber(t)
	// Deliberately long and mixed-case: the first pass turns "jane" into "__USER__", which
	// ADDS entropy, and the second pass must not eat that.
	payload := `{"type":"user","cwd":"/Users/jane/Work2026/SampleOrg/blink-UI","message":{"content":[{"type":"text","text":"ghp_abcdefghijklmnopqrstuvwxyz0123456789 in ~/.claude/projects/-Users-jane-Work2026-SampleOrg-blink-UI/f00.jsonl"}]}}` + "\n"

	first := scrubJSONL(t, s, "claude-code", payload)
	second := scrubJSONL(t, s, "claude-code", string(first.Out.Bytes()))

	if string(second.Out.Bytes()) != string(first.Out.Bytes()) {
		t.Errorf("second pass changed the output:\n first %s\nsecond %s", first.Out.Bytes(), second.Out.Bytes())
	}
}

// A pack named in config but absent from the corpus must fail loudly: running with fewer
// rules than configured weakens the floor with no signal.
func TestUnknownPackIsAnError(t *testing.T) {
	cfg := transforms.DefaultConfig()
	cfg.RulePacks = append(cfg.RulePacks, "acme-invented")
	if _, err := transforms.New(cfg); err == nil {
		t.Fatal("an unknown rule pack must be refused at compile time")
	}
}

// buildRecordWithValueAt plants a value at a dotted path ("[]" meaning an array element),
// so the fixture can hit exactly the path an exemption names.
func buildRecordWithValueAt(t *testing.T, path, value string) string {
	t.Helper()

	segments := strings.Split(path, ".")
	var build func(i int) any
	build = func(i int) any {
		if i == len(segments) {
			return value
		}
		seg := segments[i]
		if strings.HasSuffix(seg, "[]") {
			return map[string]any{
				strings.TrimSuffix(seg, "[]"): []any{build(i + 1)},
			}
		}
		return map[string]any{seg: build(i + 1)}
	}

	rec, ok := build(0).(map[string]any)
	if !ok {
		t.Fatalf("could not build a record for path %q", path)
	}
	rec["type"] = "user"
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The compiled default must protect the identifier spine on its own: exemptions once
// reached the scrubber through config resolution only, so DefaultConfig() redacted the ids
// joining a subagent transcript to its parent. Both ends redact to the same sentinel, which
// is what makes it silent.
func TestTheCompiledDefaultProtectsTheIdentifierSpine(t *testing.T) {
	s, err := transforms.New(transforms.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	// High-entropy on purpose: this is the shape the backstop fires on.
	const id = "toolu_01FcSqsnNxWeeDGKyfZKjJHbXk9QwErTyU"
	for _, field := range []string{"toolUseId", "sessionId", "uuid", "requestId"} {
		in := `{"` + field + `":"` + id + `"}` + "\n"
		res, err := s.Scrub([]byte(in), transforms.Hint{Family: "claude-code", JSONL: true})
		if err != nil {
			t.Fatal(err)
		}
		if string(res.Out.Bytes()) != in {
			t.Errorf("%s was redacted by the compiled default:\n got %s\nwant %s",
				field, res.Out.Bytes(), in)
		}
	}

	// Exemption is detector-scoped: a credential planted in an exempt field is still caught.
	res, err := s.Scrub([]byte(`{"toolUseId":"AKIAIOSFODNN7EXAMPLE"}`+"\n"),
		transforms.Hint{Family: "claude-code", JSONL: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(res.Out.Bytes()), "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("a credential in an exempt field survived: %s", res.Out.Bytes())
	}

	// And a field nobody exempted is still scanned, or the test above proves nothing.
	res, err = s.Scrub([]byte(`{"someField":"`+id+`"}`+"\n"),
		transforms.Hint{Family: "claude-code", JSONL: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res.Out.Bytes()), "__REDACTED:") {
		t.Errorf("an unexempted high-entropy value was not redacted: %s", res.Out.Bytes())
	}
}

// A pattern that backtracks pathologically stalls an install for seconds without erroring, so the
// worst case has to be kept. One Scrubber serves every worker, hence the atomic.
func TestTheScrubberKeepsItsWorstCase(t *testing.T) {
	s, err := transforms.New(transforms.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if d, n := s.Slowest(); d != 0 || n != 0 {
		t.Fatalf("a fresh Scrubber claims a slowest scrub: %v over %d bytes", d, n)
	}

	big := make([]byte, 0, 64<<10)
	for len(big) < 64<<10 {
		big = append(big, `{"msg":"the quick brown fox jumps over the lazy dog"}`+"\n"...)
	}
	if _, err := s.Scrub(big, transforms.Hint{JSONL: true}); err != nil {
		t.Fatal(err)
	}
	if _, n := s.Slowest(); n != int64(len(big)) {
		t.Errorf("slowest scrub is attributed to %d bytes, want %d", n, len(big))
	}
}

func TestNonJSONLValidJSONIsWalkedAsJSON(t *testing.T) {
	s := newScrubber(t)
	highEntropy := "k9Px2mQ7vL4nR8tW1zY6bC3fH5jS0eAu"
	payload := "{\n" +
		`  "env": {` + "\n" +
		`    "MY_API_KEY": "plain-secret-value",` + "\n" +
		`    "Authorization": "Bearer ` + highEntropy + `",` + "\n" +
		`    "CUSTOM_VAR": "` + highEntropy + `"` + "\n" +
		"  },\n" +
		`  "card": 4111111111111111` + "\n" +
		"}\n"

	res, err := s.Scrub([]byte(payload), transforms.Hint{Family: "claude-code", JSONL: false})
	if err != nil {
		t.Fatal(err)
	}
	out := string(res.Out.Bytes())
	if res.ScanMode != transforms.ScanModeDecodedJSON || res.LinesParsed != 1 {
		t.Fatalf("expected decoded_json_values with 1 parsed doc, got %s (%d)", res.ScanMode, res.LinesParsed)
	}
	if !json.Valid(res.Out.Bytes()) {
		t.Fatalf("scrubbed JSON is invalid:\n%s", out)
	}
	for _, leaked := range []string{"plain-secret-value", highEntropy, "4111111111111111"} {
		if strings.Contains(out, leaked) {
			t.Errorf("secret %q survived in non-JSONL JSON:\n%s", leaked, out)
		}
	}
}

func TestRawTextKeyNameMatchesQuotedBareAndSingleQuoted(t *testing.T) {
	s := newScrubber(t)

	redact := []struct{ in, secret string }{
		{`{"API_KEY": "plain-api-secret", "torn":`, "plain-api-secret"},
		{`{"password": "hunter2", "torn":`, "hunter2"},
		{`API_KEY=plain-env-value`, "plain-env-value"},
		{`password=hunter2`, "hunter2"},
		{`secret='correct-horse-battery'`, "correct-horse-battery"},
		{`DB_PASSWORD='single-quoted-pass'`, "single-quoted-pass"},
		{`token: plain-token-value`, "plain-token-value"},
		{`x-api-key: plain-header-key`, "plain-header-key"},
		{`DB_PASSWORD=$ummer2024x`, "$ummer2024x"},
	}
	for _, tc := range redact {
		res, err := s.Scrub([]byte(tc.in), transforms.Hint{Family: "claude-code", JSONL: false})
		if err != nil {
			t.Fatal(err)
		}
		out := string(res.Out.Bytes())
		if strings.Contains(out, tc.secret) {
			t.Errorf("secret %q survived in %q -> %q", tc.secret, tc.in, out)
		}
		// Raw-text redaction must remain idempotent on a second pass.
		res2, err := s.Scrub(res.Out.Bytes(), transforms.Hint{Family: "claude-code", JSONL: false})
		if err != nil {
			t.Fatal(err)
		}
		if string(res2.Out.Bytes()) != out || res2.BytesRedacted != 0 {
			t.Errorf("second pass altered raw-text output for %q: %q (%d redacted)", tc.in, res2.Out.Bytes(), res2.BytesRedacted)
		}
	}

	keep := []string{
		`token := bearerToken(r)`,
		`if password == "expected" {`,
		`API_KEY=$API_KEY`,
		`API_KEY=${API_KEY}`,
		`token=<token>`,
		`secret: false`,
		`password: null`,
		`token=undefined`,
	}
	for _, line := range keep {
		res, err := s.Scrub([]byte(line), transforms.Hint{Family: "claude-code", JSONL: false})
		if err != nil {
			t.Fatal(err)
		}
		if got := string(res.Out.Bytes()); got != line {
			t.Errorf("non-secret expression %q was redacted to %q (%v)", line, got, res.RuleHits)
		}
	}
}

func TestJSONLFallbackPreservesMultiLinePEMAndPrettyJSON(t *testing.T) {
	s := newScrubber(t)

	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA3x2n\n-----END RSA PRIVATE KEY-----\n"
	res := scrubJSONL(t, s, "claude-code", pem)
	if strings.Contains(string(res.Out.Bytes()), "MIIEowIBAAKCAQEA3x2n") {
		t.Fatalf("multi-line PEM key survived JSONL fallback:\n%s", res.Out.Bytes())
	}
	if res.RuleHits["private-key-block"] != 1 {
		t.Fatalf("expected private-key-block hit, got %v", res.RuleHits)
	}

	pretty := "{\n  \"toolUseId\": \"toolu_01\",\n  \"env\": {\n    \"CUSTOM_SECRET\": \"plainval\"\n  }\n}\n"
	res = scrubJSONL(t, s, "claude-code", pretty)
	if res.ScanMode != transforms.ScanModeDecodedJSON || strings.Contains(string(res.Out.Bytes()), "plainval") {
		t.Fatalf("pretty-printed JSON under JSONL hint was not walked:\nmode=%s out=%s", res.ScanMode, res.Out.Bytes())
	}
}
