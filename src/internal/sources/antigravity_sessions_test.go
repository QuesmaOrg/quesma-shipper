package sources_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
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
	workspace_uris TEXT NOT NULL DEFAULT "[]",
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
		`INSERT INTO conversation_summaries(conversation_id,title,preview,workspace_uris,agent_name,parent_conversation_id,nesting_depth,raw_summary) VALUES ('`+convFull+`','Fix auth','NEVER-SHIP-PREVIEW','`+string(urisJSON)+`','research','`+convFallback+`',1,X'deadbeef')`)

	cat, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	disc := discoverAntigravity(t, sources.Request{
		Source: antigravityResolved(t, root, 0),
		Deny:   sources.New(home),
		Ignore: cat.RepoFilter(),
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
		Ignore: cat.RepoFilter(),
	})
	if len(disc.Candidates) != 0 || !disc.Ignored {
		t.Fatalf("expected multi-root .notrajectories veto, got candidates=%d ignored=%v", len(disc.Candidates), disc.Ignored)
	}
}

func TestAntigravityWorksWithoutSummaryDBAndFailsClosedOnCorruptDB(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".gemini", "antigravity")
	convID := "44444444-4444-4444-8444-444444444444"
	writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"no db"}`+"\n")

	disc := discoverAntigravity(t, sources.Request{
		Source: antigravityResolved(t, root, 0),
		Deny:   sources.New(home),
	})
	if disc.Health != sources.Collected || len(disc.Candidates) != 1 {
		t.Fatalf("without summary db: health=%s candidates=%d", disc.Health, len(disc.Candidates))
	}

	// Corrupt conversation_summaries.db must fail closed so workspace ignore rules cannot be bypassed.
	if err := os.WriteFile(filepath.Join(root, "conversation_summaries.db"), []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	disc = discoverAntigravity(t, sources.Request{
		Source: antigravityResolved(t, root, 0),
		Deny:   sources.New(home),
	})
	if disc.Health != sources.MatchPresentUnreadable || len(disc.Candidates) != 0 {
		t.Fatalf("corrupt summary db should fail closed, got health=%s candidates=%d", disc.Health, len(disc.Candidates))
	}
}

func TestAntigravityOversizeReported(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".gemini", "antigravity")
	convID := "55555555-5555-4555-8555-555555555555"
	writeAntigravityFixture(t, root, convID, "transcript_full.jsonl", `{"step_index":0,"type":"USER_INPUT","content":"`+strings.Repeat("a", 500)+`"}`+"\n")

	disc := discoverAntigravity(t, sources.Request{
		Source: antigravityResolved(t, root, 100),
		Deny:   sources.New(home),
	})
	if len(disc.Candidates) != 0 || len(disc.Oversize) != 1 {
		t.Fatalf("expected 1 oversize report, got candidates=%d oversize=%d", len(disc.Candidates), len(disc.Oversize))
	}
}
