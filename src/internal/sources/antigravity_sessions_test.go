package sources_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
	"github.com/QuesmaOrg/quesma-shipper/internal/transforms"
)

func writeAntigravityFixture(t *testing.T, root, convID, filename, body string) string {
	t.Helper()
	p := filepath.Join(root, "brain", convID, ".system_generated", "logs", filename)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func fileURI(path string) string {
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

func createAntigravitySummaryDB(t *testing.T, root string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema := `PRAGMA journal_mode=WAL;
CREATE TABLE conversation_summaries (
	conversation_id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT "",
	preview TEXT NOT NULL DEFAULT "",
	step_count INTEGER NOT NULL DEFAULT 0,
	last_modified_time DATETIME NOT NULL DEFAULT "",
	workspace_uris TEXT DEFAULT "[]",
	status TEXT NOT NULL DEFAULT "",
	source TEXT NOT NULL DEFAULT "",
	project_id TEXT NOT NULL DEFAULT "",
	agent_name TEXT NOT NULL DEFAULT "",
	parent_conversation_id TEXT NOT NULL DEFAULT "",
	nesting_depth INTEGER NOT NULL DEFAULT 0,
	raw_summary BLOB
);`
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
}

func execAntigravitySummaryDB(t *testing.T, root string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
}

func discoverAntigravity(t *testing.T, req sources.Request) sources.Discovery {
	t.Helper()
	p, err := sources.NewRegistry().For("sidecar")
	if err != nil {
		t.Fatal(err)
	}
	d, err := p.Discover(req)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func antigravityResolved(t *testing.T, root string, maxBytes int64) sources.Resolved {
	t.Helper()
	cat, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	spec, ok := cat.Source("antigravity-sessions")
	if !ok {
		t.Fatal("antigravity-sessions missing from catalog")
	}
	if maxBytes > 0 {
		spec.MaxFileBytes = maxBytes
	}
	return sources.Resolved{Source: spec, Root: root, Enabled: true}
}

func TestAntigravityPrefersTranscriptFullAndEnrichesSummary(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".gemini", "antigravity")
	repo := filepath.Join(home, "work", "api")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}

	convFull := "11111111-1111-4111-8111-111111111111"
	convFallback := "22222222-2222-4222-8222-222222222222"
	writeAntigravityFixture(t, root, convFull, "transcript.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"compact"}`+"\n")
	writeAntigravityFixture(t, root, convFull, "transcript_full.jsonl",
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","created_at":"2026-12-09T12:00:00Z","content":"full prompt"}`+"\n"+
			`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","created_at":"2026-12-09T12:00:05Z","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":50}`+"\n")
	writeAntigravityFixture(t, root, convFallback, "transcript.jsonl",
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","created_at":"2026-12-09T12:01:00Z","content":"fallback only"}`+"\n")

	urisJSON, _ := json.Marshal([]string{fileURI(repo)})
	createAntigravitySummaryDB(t, root,
		`INSERT INTO conversation_summaries(conversation_id,title,preview,workspace_uris,agent_name,parent_conversation_id,nesting_depth,raw_summary) VALUES ('`+convFull+`','Fix auth','NEVER-SHIP-PREVIEW','`+string(urisJSON)+`','research','`+convFallback+`',1,X'deadbeef')`,
		`INSERT INTO conversation_summaries(conversation_id,title,workspace_uris) VALUES ('`+convFallback+`','Workspace-free chat','[]')`)

	cat, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	disc := discoverAntigravity(t, sources.Request{
		Source: antigravityResolved(t, root, 0),
		Deny:   sources.New(home),
		Ignore: cat.RepoFilter(nil),
	})
	if disc.Health != sources.Collected || len(disc.Candidates) != 2 {
		t.Fatalf("got health=%s candidates=%d (reason=%s)", disc.Health, len(disc.Candidates), disc.Reason)
	}

	got := map[string]string{}
	for _, c := range disc.Candidates {
		p, err := c.Load(context.Background())
		if err != nil {
			t.Fatalf("load %s: %v", c.RelPath, err)
		}
		lines := strings.Split(strings.TrimSpace(string(p.Bytes)), "\n")
		var meta map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &meta); err != nil {
			t.Fatalf("meta line: %v", err)
		}
		id, _ := meta["conversation_id"].(string)
		wantRel := fmt.Sprintf("brain/%x.jsonl", sha256.Sum256([]byte(id)))
		if c.RelPath != wantRel {
			t.Errorf("RelPath=%q, want logical identity %q", c.RelPath, wantRel)
		}
		got[id] = string(p.Bytes)
		if id == convFull {
			if c.CWD != repo {
				t.Errorf("CWD=%q, want %q", c.CWD, repo)
			}
			if meta["title"] != "Fix auth" || meta["parent_conversation_id"] != convFallback || meta["agent_name"] != "research" {
				t.Errorf("unexpected meta: %v", meta)
			}
			if !strings.Contains(string(p.Bytes), `"full prompt"`) || strings.Contains(string(p.Bytes), `"compact"`) {
				t.Errorf("expected transcript_full.jsonl, got: %s", string(p.Bytes))
			}
			if strings.Contains(string(p.Bytes), "NEVER-SHIP-PREVIEW") {
				t.Errorf("preview column leaked into output")
			}
		}
		if id == convFallback && c.CWD != "" {
			t.Errorf("explicitly workspace-free CWD=%q, want empty", c.CWD)
		}
	}
	if !strings.Contains(got[convFallback], `"fallback only"`) {
		t.Errorf("fallback transcript missing: %s", got[convFallback])
	}
}

func TestAntigravityMultiRootNoTrajectoriesVeto(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".gemini", "antigravity")
	repoOK := filepath.Join(home, "work", "ok")
	repoIgnored := filepath.Join(home, "work", "secret")
	for _, d := range []string{repoOK, repoIgnored} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoIgnored, ".notrajectories"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	convID := "33333333-3333-4333-8333-333333333333"
	writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"hi"}`+"\n")
	urisJSON, _ := json.Marshal([]string{fileURI(repoOK), fileURI(repoIgnored)})
	createAntigravitySummaryDB(t, root,
		`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+convID+`','`+string(urisJSON)+`')`)

	cat, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	disc := discoverAntigravity(t, sources.Request{
		Source: antigravityResolved(t, root, 0),
		Deny:   sources.New(home),
		Ignore: cat.RepoFilter(nil),
	})
	if len(disc.Candidates) != 0 || !disc.Ignored {
		t.Fatalf("expected multi-root .notrajectories veto, got candidates=%d ignored=%v", len(disc.Candidates), disc.Ignored)
	}
}

func TestAntigravityWorkspaceAttributionFailClosed(t *testing.T) {
	cat, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("missing summary db defers collection", func(t *testing.T) {
		home := t.TempDir()
		root := filepath.Join(home, ".gemini", "antigravity")
		convID := "44444444-4444-4444-8444-444444444444"
		writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"no db"}`+"\n")

		disc := discoverAntigravity(t, sources.Request{
			Source: antigravityResolved(t, root, 0),
			Deny:   sources.New(home),
			Ignore: cat.RepoFilter(nil),
		})
		if disc.Health != sources.MatchPresentUnreadable || len(disc.Candidates) != 0 || disc.Unreadable == 0 {
			t.Fatalf("missing summary db should fail closed, got health=%s candidates=%d unreadable=%d reason=%q",
				disc.Health, len(disc.Candidates), disc.Unreadable, disc.Reason)
		}
	})

	t.Run("excluded summary db is not opened and defers collection", func(t *testing.T) {
		for _, pattern := range []string{"conversation_summaries.db", "*.db"} {
			home := t.TempDir()
			root := filepath.Join(home, ".gemini", "antigravity")
			convID := "44444444-4444-4444-8444-444444444445"
			writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"excluded db"}`+"\n")
			createAntigravitySummaryDB(t, root,
				`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+convID+`','[]')`)

			src := antigravityResolved(t, root, 0)
			src.Exclude = []string{pattern}
			disc := discoverAntigravity(t, sources.Request{
				Source: src,
				Deny:   sources.New(home),
				Ignore: cat.RepoFilter(nil),
			})
			if disc.Health != sources.MatchPresentUnreadable || len(disc.Candidates) != 0 || !strings.Contains(disc.Reason, "excluded") {
				t.Fatalf("pattern %q: excluded summary db should defer collection, got health=%s candidates=%d reason=%q",
					pattern, disc.Health, len(disc.Candidates), disc.Reason)
			}
		}
	})

	t.Run("corrupt summary db fails closed", func(t *testing.T) {
		home := t.TempDir()
		root := filepath.Join(home, ".gemini", "antigravity")
		convID := "44444444-4444-4444-8444-444444444446"
		writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"corrupt"}`+"\n")
		if err := os.WriteFile(filepath.Join(root, "conversation_summaries.db"), []byte("not sqlite"), 0o600); err != nil {
			t.Fatal(err)
		}
		disc := discoverAntigravity(t, sources.Request{
			Source: antigravityResolved(t, root, 0),
			Deny:   sources.New(home),
			Ignore: cat.RepoFilter(nil),
		})
		if disc.Health != sources.MatchPresentUnreadable || len(disc.Candidates) != 0 {
			t.Fatalf("corrupt summary db should fail closed, got health=%s candidates=%d", disc.Health, len(disc.Candidates))
		}
	})

	t.Run("missing summary row holds transcript until row arrives", func(t *testing.T) {
		home := t.TempDir()
		root := filepath.Join(home, ".gemini", "antigravity")
		secretRepo := filepath.Join(home, "work", "secret")
		if err := os.MkdirAll(secretRepo, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(secretRepo, ".notrajectories"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		convID := "44444444-4444-4444-8444-444444444447"
		writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"pending row"}`+"\n")
		createAntigravitySummaryDB(t, root) // empty table

		req := sources.Request{
			Source: antigravityResolved(t, root, 0),
			Deny:   sources.New(home),
			Ignore: cat.RepoFilter(nil),
		}
		disc := discoverAntigravity(t, req)
		if disc.Health != sources.MatchPresentUnreadable || len(disc.Candidates) != 0 || disc.Unreadable != 1 {
			t.Fatalf("missing row should defer collection, got health=%s candidates=%d unreadable=%d reason=%q",
				disc.Health, len(disc.Candidates), disc.Unreadable, disc.Reason)
		}

		// Once Antigravity writes the summary row pointing at the ignored repo, .notrajectories vetoes it.
		urisJSON, _ := json.Marshal([]string{fileURI(secretRepo)})
		execAntigravitySummaryDB(t, root,
			`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+convID+`','`+string(urisJSON)+`')`)
		disc = discoverAntigravity(t, req)
		if len(disc.Candidates) != 0 || !disc.Ignored || disc.Unreadable != 0 {
			t.Fatalf("after row written for ignored repo, got candidates=%d ignored=%v unreadable=%d",
				len(disc.Candidates), disc.Ignored, disc.Unreadable)
		}
	})

	t.Run("invalid or unresolvable workspace_uris defers collection while empty array collects", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			sqlValue string
		}{
			{"empty string", `''`},
			{"sql null", `NULL`},
			{"json null", `'null'`},
			{"malformed json", `'{bad'`},
			{"non-string array", `'[123]'`},
			{"non-file remote uri", `'["vscode-remote://ssh-remote+box/repo"]'`},
			{"unparseable uri", `'["not-a-uri"]'`},
			{"root path only", `'["file:///"]'`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				root := filepath.Join(home, ".gemini", "antigravity")
				convID := "44444444-4444-4444-8444-444444444448"
				writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"bad uris"}`+"\n")
				createAntigravitySummaryDB(t, root,
					`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+convID+`',`+tc.sqlValue+`)`)

				disc := discoverAntigravity(t, sources.Request{
					Source: antigravityResolved(t, root, 0),
					Deny:   sources.New(home),
					Ignore: cat.RepoFilter(nil),
				})
				if disc.Health != sources.MatchPresentUnreadable || len(disc.Candidates) != 0 || disc.Unreadable != 1 {
					t.Fatalf("%s: should defer collection, got health=%s candidates=%d unreadable=%d reason=%q",
						tc.name, disc.Health, len(disc.Candidates), disc.Unreadable, disc.Reason)
				}
				if strings.Contains(disc.Reason, "vscode-remote") || strings.Contains(disc.Reason, "not-a-uri") || strings.Contains(disc.Reason, "{bad") {
					t.Fatalf("%s: raw workspace metadata leaked into discovery diagnostic: %q", tc.name, disc.Reason)
				}
			})
		}

		home := t.TempDir()
		root := filepath.Join(home, ".gemini", "antigravity")
		convID := "44444444-4444-4444-8444-444444444449"
		writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"no workspace"}`+"\n")
		createAntigravitySummaryDB(t, root,
			`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+convID+`','[]')`)
		disc := discoverAntigravity(t, sources.Request{
			Source: antigravityResolved(t, root, 0),
			Deny:   sources.New(home),
			Ignore: cat.RepoFilter(nil),
		})
		if disc.Health != sources.Collected || len(disc.Candidates) != 1 || disc.Candidates[0].CWD != "" {
			t.Fatalf("explicitly workspace-free transcript should collect, got health=%s candidates=%d", disc.Health, len(disc.Candidates))
		}
	})
}

func TestAntigravityDiscoveryToLoadPolicyConsistency(t *testing.T) {
	cat, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}

	setup := func(t *testing.T) (home, root, repo, convID string, cand sources.Candidate) {
		t.Helper()
		home = t.TempDir()
		root = filepath.Join(home, ".gemini", "antigravity")
		repo = filepath.Join(home, "work", "app")
		if err := os.MkdirAll(repo, 0o700); err != nil {
			t.Fatal(err)
		}
		convID = "66666666-6666-4666-8666-666666666666"
		writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"ok"}`+"\n")
		urisJSON, _ := json.Marshal([]string{fileURI(repo)})
		createAntigravitySummaryDB(t, root,
			`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+convID+`','`+string(urisJSON)+`')`)
		disc := discoverAntigravity(t, sources.Request{
			Source: antigravityResolved(t, root, 0),
			Deny:   sources.New(home),
			Ignore: cat.RepoFilter(nil),
		})
		if disc.Health != sources.Collected || len(disc.Candidates) != 1 {
			t.Fatalf("initial discovery failed: health=%s candidates=%d reason=%q", disc.Health, len(disc.Candidates), disc.Reason)
		}
		return home, root, repo, convID, disc.Candidates[0]
	}

	t.Run("summary row deleted before load", func(t *testing.T) {
		_, root, _, convID, cand := setup(t)
		execAntigravitySummaryDB(t, root, `DELETE FROM conversation_summaries WHERE conversation_id='`+convID+`'`)
		if _, err := cand.Load(context.Background()); err == nil {
			t.Fatal("expected load error after summary row deletion")
		}
	})

	t.Run("summary db removed before load", func(t *testing.T) {
		_, root, _, _, cand := setup(t)
		if err := os.Remove(filepath.Join(root, "conversation_summaries.db")); err != nil {
			t.Fatal(err)
		}
		if _, err := cand.Load(context.Background()); err == nil {
			t.Fatal("expected load error after summary db removal")
		}
	})

	t.Run("workspace changed before load", func(t *testing.T) {
		home, root, _, convID, cand := setup(t)
		other := filepath.Join(home, "work", "other")
		urisJSON, _ := json.Marshal([]string{fileURI(other)})
		execAntigravitySummaryDB(t, root,
			`UPDATE conversation_summaries SET workspace_uris='`+string(urisJSON)+`' WHERE conversation_id='`+convID+`'`)
		if _, err := cand.Load(context.Background()); err == nil {
			t.Fatal("expected load error after workspace change")
		}
	})

	t.Run("workspace_uris became invalid before load", func(t *testing.T) {
		_, root, _, convID, cand := setup(t)
		execAntigravitySummaryDB(t, root,
			`UPDATE conversation_summaries SET workspace_uris='not-json' WHERE conversation_id='`+convID+`'`)
		if _, err := cand.Load(context.Background()); err == nil {
			t.Fatal("expected load error after invalid workspace_uris mutation")
		}
	})

	t.Run("notrajectories created before load", func(t *testing.T) {
		_, _, repo, _, cand := setup(t)
		if err := os.WriteFile(filepath.Join(repo, ".notrajectories"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := cand.Load(context.Background()); err == nil {
			t.Fatal("expected load error after .notrajectories appeared")
		}
	})
}

func TestAntigravityNativeTranscriptValidationAndTornTail(t *testing.T) {
	cat, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("rejects opaque binary and non-jsonl transcripts before wrapping", func(t *testing.T) {
		const validConv = "77777777-7777-4777-8777-777777777770"
		const badConv = "77777777-7777-4777-8777-777777777771"
		badRel := fmt.Sprintf("brain/%x.jsonl", sha256.Sum256([]byte(badConv)))

		cases := []struct {
			name string
			body string
		}{
			{"zstd", "\x28\xb5\x2f\xfdAKIAIOSFODNN7EXAMPLE\n"},
			{"gzip", "\x1f\x8b\x08\x00AKIAIOSFODNN7EXAMPLE\n"},
			{"zip", "PK\x03\x04AKIAIOSFODNN7EXAMPLE\n"},
			{"bzip2", "BZh9\x31\x41\x59\x26\x53\x59AKIAIOSFODNN7EXAMPLE\n"},
			{"xz", "\xfd7zXZ\x00AKIAIOSFODNN7EXAMPLE\n"},
			{"sqlite", "SQLite format 3\x00AKIAIOSFODNN7EXAMPLE\n"},
			{"nul byte after json", `{"step_index":0,"type":"USER_INPUT"}` + "\n\x00binary"},
			{"plain text", "not json at all\n"},
			{"json array", "[1,2,3]\n"},
			{"json null", "null\n"},
			{"single torn first line", `{"step_index":0,"type":"USER_IN`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				root := filepath.Join(home, ".gemini", "antigravity")
				// Include one valid conversation so source-level sniff passes and per-file Load validation is also exercised.
				writeAntigravityFixture(t, root, validConv, "transcript_full.jsonl",
					`{"step_index":0,"type":"USER_INPUT","content":"good"}`+"\n")
				writeAntigravityFixture(t, root, badConv, "transcript_full.jsonl", tc.body)
				createAntigravitySummaryDB(t, root,
					`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+validConv+`','[]')`,
					`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+badConv+`','[]')`)

				disc := discoverAntigravity(t, sources.Request{
					Source: antigravityResolved(t, root, 0),
					Deny:   sources.New(home),
					Ignore: cat.RepoFilter(nil),
				})
				if disc.Health != sources.Collected {
					t.Fatalf("expected Collected with 1 valid transcript, got health=%s reason=%q", disc.Health, disc.Reason)
				}
				var foundBad bool
				for _, c := range disc.Candidates {
					if c.RelPath == badRel {
						foundBad = true
						if _, err := c.Load(context.Background()); err == nil {
							t.Fatalf("%s: expected Load to refuse unsupported native transcript", tc.name)
						}
					}
				}
				if !foundBad {
					t.Fatalf("%s: bad candidate missing from discovery", tc.name)
				}
			})
		}

		// When every transcript is unsupported, discovery sniff condemns the source directly.
		home := t.TempDir()
		root := filepath.Join(home, ".gemini", "antigravity")
		writeAntigravityFixture(t, root, badConv, "transcript_full.jsonl", "\x1f\x8b\x08\x00opaque")
		createAntigravitySummaryDB(t, root,
			`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+badConv+`','[]')`)
		disc := discoverAntigravity(t, sources.Request{
			Source: antigravityResolved(t, root, 0),
			Deny:   sources.New(home),
			Ignore: cat.RepoFilter(nil),
		})
		if disc.Health != sources.MatchPresentUnreadable || disc.Sniff != sources.SniffUnexpectedShape || len(disc.Candidates) != 0 {
			t.Fatalf("all-bad store should fail sniff: health=%s sniff=%s candidates=%d", disc.Health, disc.Sniff, len(disc.Candidates))
		}
	})

	t.Run("accepts torn final JSONL line byte-exact and scrubs it", func(t *testing.T) {
		home := t.TempDir()
		root := filepath.Join(home, ".gemini", "antigravity")
		convID := "88888888-8888-4888-8888-888888888888"
		torn := `{"step_index":0,"type":"USER_INPUT","content":"ok"}` + "\n" +
			`{"step_index":1,"type":"PLANNER_RESPONSE","content":"AKIAIOSFODNN7EXAMPLE and tru`
		writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", torn)
		createAntigravitySummaryDB(t, root,
			`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+convID+`','[]')`)

		disc := discoverAntigravity(t, sources.Request{
			Source: antigravityResolved(t, root, 0),
			Deny:   sources.New(home),
			Ignore: cat.RepoFilter(nil),
		})
		if disc.Health != sources.Collected || len(disc.Candidates) != 1 {
			t.Fatalf("torn final line should collect, got health=%s candidates=%d reason=%q", disc.Health, len(disc.Candidates), disc.Reason)
		}
		payload, err := disc.Candidates[0].Load(context.Background())
		if err != nil {
			t.Fatalf("load torn final line: %v", err)
		}
		if strings.HasSuffix(string(payload.Bytes), "\n") {
			t.Fatalf("torn final line must keep its missing trailing newline, got %q", string(payload.Bytes))
		}
		if !strings.HasSuffix(string(payload.Bytes), torn) {
			t.Fatalf("native torn body was altered:\ngot:  %q\nwant suffix: %q", string(payload.Bytes), torn)
		}

		scrubber, err := transforms.New(transforms.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		res, err := scrubber.Scrub(payload.Bytes, transforms.Hint{Family: "antigravity", JSONL: true})
		if err != nil {
			t.Fatalf("scrub torn tail: %v", err)
		}
		out := string(res.Out.Bytes())
		if strings.Contains(out, "AKIAIOSFODNN7EXAMPLE") {
			t.Fatalf("secret in torn tail survived scrubbing: %s", out)
		}
		if res.ScanMode != transforms.ScanModeMixed || res.LinesRawScanned != 1 || res.LinesParsed != 2 {
			t.Fatalf("unexpected scrub ledger: mode=%s parsed=%d raw=%d", res.ScanMode, res.LinesParsed, res.LinesRawScanned)
		}
		if strings.HasSuffix(out, "\n") {
			t.Fatalf("scrubbed torn tail must preserve missing trailing newline: %q", out)
		}
	})
}

func TestAntigravityOversizeReported(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".gemini", "antigravity")
	repoIgnored := filepath.Join(home, "work", "secret")
	if err := os.MkdirAll(repoIgnored, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoIgnored, ".notrajectories"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	convID := "55555555-5555-4555-8555-555555555555"
	ignoredConv := "55555555-5555-4555-8555-555555555556"
	body := `{"step_index":0,"type":"USER_INPUT","content":"` + strings.Repeat("a", 500) + `"}` + "\n"
	writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", body)
	writeAntigravityFixture(t, root, ignoredConv, "transcript_full.jsonl", body)

	ignoredURIs, _ := json.Marshal([]string{fileURI(repoIgnored)})
	createAntigravitySummaryDB(t, root,
		`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+convID+`','[]')`,
		`INSERT INTO conversation_summaries(conversation_id,workspace_uris) VALUES ('`+ignoredConv+`','`+string(ignoredURIs)+`')`)

	cat, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	disc := discoverAntigravity(t, sources.Request{
		Source: antigravityResolved(t, root, 100),
		Deny:   sources.New(home),
		Ignore: cat.RepoFilter(nil),
	})
	if disc.Health != sources.MatchPresentUnreadable || len(disc.Candidates) != 0 || len(disc.Oversize) != 1 {
		t.Fatalf("expected 1 oversize report, got health=%s candidates=%d oversize=%+v", disc.Health, len(disc.Candidates), disc.Oversize)
	}
	wantRel := "brain/" + convID + "/.system_generated/logs/transcript_full.jsonl"
	got := disc.Oversize[0]
	if got.RelPath != wantRel || got.Size != int64(len(body)) || got.Limit != 100 {
		t.Fatalf("oversize entry = %+v, want RelPath=%q Size=%d Limit=100", got, wantRel, len(body))
	}
}
