package engine_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/engine"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

func TestAgentSessionPipeline(t *testing.T) {
	for _, family := range []string{"pi", "opencode", "opencode-v2", "opencode-channel", "hermes", "antigravity"} {
		t.Run(family, func(t *testing.T) {
			f := newFixture(t)
			root := filepath.Join(f.home, family)
			if err := os.MkdirAll(root, 0700); err != nil {
				t.Fatal(err)
			}
			catalog, err := sources.Load()
			if err != nil {
				t.Fatal(err)
			}
			agent, _, _ := strings.Cut(family, "-")
			spec, _ := catalog.Source(agent + "-sessions")
			var update func()
			if family == "pi" {
				path := filepath.Join(root, "test.jsonl")
				body := `{"type":"session","id":"custom-pi-session","cwd":"/work/test","version":3}` + "\n" + `{"type":"message","id":"1","message":{"role":"user","content":"test@example.com"}}` + "\n"
				writeFile(t, path, []byte(body))
				update = func() {
					writeFile(t, path, []byte(body+`{"type":"message","id":"2","message":{"role":"user","content":"next"}}`+"\n"))
				}
			} else if family == "antigravity" {
				convID := "ed461a89-6958-46fa-968e-63b5375fd1bb"
				path := filepath.Join(root, "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
				body := `{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-12-09T12:00:00Z","content":"test@example.com"}` + "\n"
				writeFile(t, path, []byte(body))
				db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(`PRAGMA journal_mode=WAL;
CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY,title TEXT,workspace_uris TEXT,agent_name TEXT,parent_conversation_id TEXT,nesting_depth INTEGER,source TEXT,project_id TEXT);
INSERT INTO conversation_summaries VALUES ('` + convID + `','test','[]','','',0,'','');`); err != nil {
					t.Fatal(err)
				}
				update = func() {
					writeFile(t, path, []byte(body+`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-12-09T12:00:05Z","model":"gemini-4-neon-high","input_tokens":10,"output_tokens":5,"cache_read_tokens":0,"content":"next"}`+"\n"))
				}
			} else {
				name := "opencode.db"
				switch family {
				case "hermes":
					name = "state.db"
				case "opencode-channel":
					// A channel-only install: no opencode.db at all.
					name = "opencode-stable.db"
				}
				db, err := sql.Open("sqlite", filepath.Join(root, name))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				schema := `PRAGMA journal_mode=WAL;
 CREATE TABLE session(id TEXT,parent_id TEXT,directory TEXT,title TEXT,version TEXT,time_created INTEGER,time_updated INTEGER);
 CREATE TABLE message(id TEXT,session_id TEXT,time_created INTEGER,time_updated INTEGER,data TEXT);
 CREATE TABLE part(id TEXT,message_id TEXT,session_id TEXT,time_created INTEGER,time_updated INTEGER,data TEXT);
 INSERT INTO session VALUES ('ses_f2a37fe70ffe5gsGOoFrPMZOtR',NULL,'/work/test','test','1.18.20',1000,1000);
 INSERT INTO message VALUES ('m','ses_f2a37fe70ffe5gsGOoFrPMZOtR',1000,1000,'{"role":"user","text":"test@example.com"}');`
				updateSQL := `UPDATE message SET data='{"role":"user","text":"next"}'`
				if family == "opencode-v2" {
					schema = `PRAGMA journal_mode=WAL;
 CREATE TABLE session_v2(id TEXT,parent_id TEXT,fork_session_id TEXT,fork_boundary TEXT,directory TEXT,title TEXT,version TEXT,time_created INTEGER,time_updated INTEGER,cost REAL,tokens_input INTEGER,tokens_output INTEGER,tokens_reasoning INTEGER,tokens_cache_read INTEGER,tokens_cache_write INTEGER);
 CREATE TABLE session_message(id TEXT,session_id TEXT,type TEXT,seq INTEGER,time_created INTEGER,time_updated INTEGER,data TEXT);
 INSERT INTO session_v2 VALUES ('ses_ef9972b77ffeoeqv6e7BpmRlq8',NULL,NULL,NULL,'/work/test',NULL,'2.0.22',1000,1000,0,0,0,0,0,0);
 INSERT INTO session_message VALUES ('msg_10668d48e001iI11nfwFD0XvGD','ses_ef9972b77ffeoeqv6e7BpmRlq8','user',1,1000,1000,'{"text":"test@example.com"}');`
					updateSQL = `UPDATE session_message SET data='{"text":"next"}'`
				}
				if family == "hermes" {
					schema = `PRAGMA journal_mode=WAL;
 CREATE TABLE sessions(id TEXT,parent_session_id TEXT,source TEXT,model TEXT,cwd TEXT,started_at REAL,ended_at REAL,title TEXT,input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,cache_write_tokens INTEGER);
 CREATE TABLE messages(id INTEGER,session_id TEXT,role TEXT,content TEXT,tool_call_id TEXT,tool_calls TEXT,tool_name TEXT,timestamp REAL,finish_reason TEXT);
 INSERT INTO sessions VALUES ('date_non_uuid',NULL,'cli','model','/work/test',1,NULL,'test',5,2,0,0);
 INSERT INTO messages VALUES (1,'date_non_uuid','user','test@example.com',NULL,NULL,NULL,1,NULL);`
					updateSQL = `UPDATE messages SET content='next'`
				}
				if _, err = db.Exec(schema); err != nil {
					t.Fatal(err)
				}
				update = func() {
					if _, err := db.Exec(updateSQL); err != nil {
						t.Fatal(err)
					}
				}
			}
			o := f.opts()
			o.Plan.Sources = []sources.Resolved{{Source: spec, Root: root, Enabled: true, SpecFingerprint: sources.SpecFingerprint(spec)}}
			now := o.Now()
			o.Now = func() time.Time { return now }
			run := func() engine.Report {
				t.Helper()
				rep, err := engine.Run(context.Background(), f.store, o)
				if err != nil {
					t.Fatal(err)
				}
				return rep
			}
			first := run()
			if first.Shipped != 1 {
				t.Fatalf("first run: %+v", first)
			}
			key := f.port.keys()[0]
			manifest, raw := f.open(key)
			if manifest.SourceID != spec.ID || manifest.Redaction == nil {
				t.Fatalf("missing source/redaction: %+v", manifest)
			}
			if strings.Contains(raw, "test@example.com") || !strings.Contains(raw, "__REDACTED:email__") {
				t.Fatalf("payload not scrubbed: %s", raw)
			}
			for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
				if !json.Valid([]byte(line)) {
					t.Fatalf("invalid JSON: %s", line)
				}
				if family != "pi" && family != "antigravity" {
					var row map[string]any
					if err := json.Unmarshal([]byte(line), &row); err != nil {
						t.Fatal(err)
					}
					for _, key := range []string{"session_key", "event_key"} {
						value, ok := row[key].(string)
						if !ok || len(value) != 36 || strings.Contains(value, "REDACTED") {
							t.Fatalf("join key %s corrupted: %s", key, line)
						}
					}
				}
			}
			now = now.Add(time.Minute)
			second := run()
			if second.Shipped != 0 || second.Unchanged != 1 {
				t.Fatalf("repeat run: %+v", second)
			}
			update()
			now = now.Add(time.Minute)
			third := run()
			if third.Shipped != 1 {
				t.Fatalf("changed session: %+v", third)
			}
			if got := f.port.keys(); len(got) != 1 || got[0] != key {
				t.Fatalf("session update changed logical key: %v", got)
			}
		})
	}
}

func TestAntigravityInvalidWorkspaceDiagnosticOmitsRawMetadataInHeartbeat(t *testing.T) {
	f := newFixture(t)
	root := filepath.Join(f.home, "antigravity")
	convID := "99999999-9999-4999-8999-999999999999"
	const sentinel = "secret-remote-host-do-not-leak"
	path := filepath.Join(root, "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	writeFile(t, path, []byte(`{"step_index":0,"type":"USER_INPUT","content":"hi"}`+"\n"))

	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;
CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY,title TEXT,workspace_uris TEXT,agent_name TEXT,parent_conversation_id TEXT,nesting_depth INTEGER,source TEXT,project_id TEXT);
INSERT INTO conversation_summaries VALUES ('` + convID + `','title','["vscode-remote://ssh-remote+` + sentinel + `/private"]','','',0,'','');`); err != nil {
		t.Fatal(err)
	}

	catalog, err := sources.Load()
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := catalog.Source("antigravity-sessions")
	o := f.opts()
	o.Plan.Sources = []sources.Resolved{{Source: spec, Root: root, Enabled: true, SpecFingerprint: sources.SpecFingerprint(spec)}}
	var hbBytes []byte
	o.Heartbeat = func(_ context.Context, rep engine.Report) error {
		hb := engine.Build(engine.Input{
			OrganizationID: "acme",
			InstallID:      o.Identity.InstallID.String(),
			ClientVersion:  o.Client.Version,
			ConfigVersion:  o.Plan.ConfigVersion,
			Report:         rep,
			Now:            o.Now(),
		})
		b, err := json.Marshal(hb)
		if err != nil {
			return err
		}
		hbBytes = b
		return nil
	}
	rep, err := engine.Run(context.Background(), f.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Shipped != 0 || len(rep.Sources) != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	src := rep.Sources[0]
	if src.Health != sources.MatchPresentUnreadable || src.Unreadable != 1 {
		t.Fatalf("expected unreadable health for invalid workspace URI, got %+v", src)
	}
	if !strings.Contains(src.Reason, "unsupported workspace URI") {
		t.Fatalf("expected fixed diagnostic category, got %q", src.Reason)
	}
	if strings.Contains(src.Reason, sentinel) || strings.Contains(string(hbBytes), sentinel) {
		t.Fatalf("raw workspace URI leaked into diagnostic or heartbeat: reason=%q hb=%s", src.Reason, string(hbBytes))
	}
}

// Opt-in: only explicit isolated smoke-test stores, never a developer's default history.
func TestLiveAgentSessionStores(t *testing.T) {
	base := os.Getenv("SHIPPER_AGENT_TEST_STORES")
	if base == "" {
		t.Skip("set SHIPPER_AGENT_TEST_STORES to isolated test stores")
	}
	out := os.Getenv("SHIPPER_AGENT_TEST_EXPORT")
	for _, item := range []struct{ family, dir string }{{"pi", "pi/sessions"}, {"opencode", "opencode/data/opencode"}, {"hermes", "hermes"}} {
		t.Run(item.family, func(t *testing.T) {
			f := newFixture(t)
			catalog, err := sources.Load()
			if err != nil {
				t.Fatal(err)
			}
			spec, _ := catalog.Source(item.family + "-sessions")
			o := f.opts()
			o.Plan.Sources = []sources.Resolved{{Source: spec, Root: filepath.Join(base, item.dir), Enabled: true, SpecFingerprint: sources.SpecFingerprint(spec)}}
			rep, err := engine.Run(context.Background(), f.store, o)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Shipped == 0 || rep.Failed != 0 {
				t.Fatalf("live collection: %+v", rep)
			}
			t.Logf("%s: %d sessions shipped", item.family, rep.Shipped)
			for i, key := range f.port.keys() {
				manifest, raw := f.open(key)
				if out != "" {
					dir := filepath.Join(out, item.family)
					name := filepath.Join(dir, fmt.Sprintf("%03d", i))
					writeFile(t, name+".jsonl", []byte(raw))
					b, _ := json.Marshal(manifest)
					writeFile(t, name+".manifest.json", b)
				}
			}
		})
	}
}
