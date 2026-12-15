package sources_test

import (
	"encoding/json"
	"net/url"
	"path/filepath"
	"slices"
	"testing"

	"github.com/QuesmaOrg/quesma-shipper/internal/sources"
)

func toFileURI(p string) string {
	slash := filepath.ToSlash(p)
	if !filepath.IsAbs(p) || slash[0] != '/' {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

func TestClaudeFileHistoryDeniesSnapshotsOfDeniedOriginals(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".claude")
	sid := "11111111-2222-3333-4444-555555555555"

	awsCreds := filepath.Join(home, ".aws", "credentials")
	repoDir := filepath.Join(home, "work", "api")
	transcript := `{"type":"user","cwd":` + mustJSON(t, repoDir) + `}` + "\n" +
		`{"type":"file-history-snapshot","snapshot":{"trackedFileBackups":{` +
		mustJSON(t, filepath.Join(repoDir, ".env")) + `:{"backupFileName":"envhash@v1"},` +
		`".env.local":{"backupFileName":"envlocal@v1"},` +
		`"certs/prod.pem":{"backupFileName":"pemhash@v1"},` +
		`"credentials.json":{"backupFileName":"credhash@v1"},` +
		mustJSON(t, awsCreds) + `:{"backupFileName":"awshash@v1"},` +
		`"~/.ssh/id_ed25519":{"backupFileName":"sshhash@v1"},` +
		mustJSON(t, filepath.Join(repoDir, "main.go")) + `:{"backupFileName":"safehash@v1"}` +
		`}}}` + "\n"
	write(t, filepath.Join(root, "projects", "-work-api", sid+".jsonl"), transcript)

	for _, name := range []string{
		"envhash@v1", "envlocal@v1", "pemhash@v1", "credhash@v1",
		"awshash@v1", "sshhash@v1", "safehash@v1", "orphanhash@v1",
	} {
		write(t, filepath.Join(root, "file-history", sid, name), "snapshot content\n")
	}

	got := collected(t, "claude-code-context", root, sources.New(home))
	want := []string{
		"file-history/" + sid + "/orphanhash@v1",
		"file-history/" + sid + "/safehash@v1",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("claude-code-context collected %v, want %v", got, want)
	}
}

func TestCopilotCLIRewindSnapshotsDenyDeniedOriginals(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".copilot")
	repoDir := filepath.Join(home, "work", "api")
	sessionDir := filepath.Join(root, "session-state", "s1")

	write(t, filepath.Join(sessionDir, "events.jsonl"),
		`{"type":"session.start","data":{"context":{"cwd":`+mustJSON(t, repoDir)+`}}}`+"\n")
	tracking := `{
		"snapshots": [
			{"filePath": ` + mustJSON(t, filepath.Join(repoDir, ".env")) + `, "backupFile": "backups/snap_env"},
			{"filePath": "secrets/tls.key", "backupFileName": "snap_key"},
			{"filePath": "~/.aws/config", "snapshotFile": "snap_aws"},
			{"filePath": ` + mustJSON(t, filepath.Join(repoDir, "src", "index.ts")) + `, "backupFile": "backups/snap_safe"}
		],
		"files": {
			"id_rsa": {"backupFile": "snap_rsa"}
		}
	}`
	snapDir := filepath.Join(sessionDir, "rewind-file-snapshots")
	write(t, filepath.Join(snapDir, "tracking.json"), tracking)
	for _, rel := range []string{
		"backups/snap_env", "snap_key", "snap_aws", "snap_rsa", "backups/snap_safe",
	} {
		write(t, filepath.Join(snapDir, rel), "content\n")
	}

	got := collected(t, "copilot-cli-context", root, sources.New(home))
	want := []string{
		"session-state/s1/rewind-file-snapshots/backups/snap_safe",
		"session-state/s1/rewind-file-snapshots/tracking.json",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("copilot-cli-context collected %v, want %v", got, want)
	}
}

func TestVSCodeChatEditingContentsDenyDeniedOriginals(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "workspaceStorage")
	repoDir := filepath.Join(home, "work", "api")
	wsDir := filepath.Join(root, "ws1")
	editDir := filepath.Join(wsDir, "chatEditingSessions", "sess1")

	write(t, filepath.Join(wsDir, "workspace.json"), `{"folder":`+mustJSON(t, toFileURI(repoDir))+`}`)
	state := `{
		"version": 2,
		"initialFileContents": [
			[` + mustJSON(t, toFileURI(filepath.Join(repoDir, ".env"))) + `, "hash_env"],
			[` + mustJSON(t, toFileURI(filepath.Join(repoDir, "app.ts"))) + `, "hash_safe"]
		],
		"timeline": {
			"fileBaselines": [
				[` + mustJSON(t, toFileURI(filepath.Join(repoDir, "credentials.json"))) + `, {"contentHash": "hash_creds"}]
			]
		},
		"recentSnapshot": {
			"entries": [
				{"resource": {"fsPath": ` + mustJSON(t, filepath.Join(repoDir, "tls.pem")) + `}, "originalHash": "hash_pem_orig", "currentHash": "hash_pem_cur"},
				{"resource": ` + mustJSON(t, toFileURI(filepath.Join(home, ".ssh", "id_ed25519"))) + `, "currentHash": "hash_ssh"}
			]
		}
	}`
	write(t, filepath.Join(editDir, "state.json"), state)
	for _, name := range []string{
		"hash_env", "hash_creds", "hash_pem_orig", "hash_pem_cur", "hash_ssh", "hash_safe",
	} {
		write(t, filepath.Join(editDir, "contents", name), "content\n")
	}

	got := collected(t, "copilot-vscode-editing", root, sources.New(home))
	want := []string{
		"ws1/chatEditingSessions/sess1/contents/hash_safe",
		"ws1/chatEditingSessions/sess1/state.json",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("copilot-vscode-editing collected %v, want %v", got, want)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
