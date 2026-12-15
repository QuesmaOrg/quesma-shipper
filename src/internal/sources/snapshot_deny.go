package sources

// Hash-named file snapshots (Claude file-history, Copilot CLI rewind-file-snapshots, and VS Code
// chatEditingSessions contents) strip original filenames, so CompiledDeny cannot match the snapshot
// path alone. This resolves recorded original paths from each store's metadata and applies Deny.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
)

const (
	snapshotMetaMaxBytes       = 16 << 20
	claudeTranscriptScanBudget = 64 << 20
)

type snapshotIndex struct {
	baseDirs []string
	byRef    map[string][]string
}

func (idx *snapshotIndex) add(ref, orig string) {
	ref = strings.TrimSpace(ref)
	orig = strings.TrimSpace(orig)
	if ref == "" || orig == "" || strings.ContainsAny(ref, "\r\n\t ") {
		return
	}
	if idx.byRef == nil {
		idx.byRef = map[string][]string{}
	}
	slash := strings.TrimPrefix(strings.ReplaceAll(ref, "\\", "/"), "./")
	idx.byRef[slash] = append(idx.byRef[slash], orig)
	if base := path.Base(slash); base != "" && base != "." && base != "/" && base != slash {
		idx.byRef[base] = append(idx.byRef[base], orig)
	}
}

func (idx *snapshotIndex) lookup(snapRel string) []string {
	if idx == nil || len(idx.byRef) == 0 {
		return nil
	}
	slash := strings.TrimPrefix(snapRel, "./")
	out := idx.byRef[slash]
	if base := path.Base(slash); base != slash {
		out = append(out, idx.byRef[base]...)
	}
	return out
}

type snapshotDenier struct {
	deny        *List
	root        string
	projectDirs []string
	projectsOK  bool
	cache       map[string]*snapshotIndex
}

func newSnapshotDenier(root string, deny *List) *snapshotDenier {
	return &snapshotDenier{deny: deny, root: root, cache: map[string]*snapshotIndex{}}
}

// denied reports whether rel is a hash-named snapshot whose recorded original file path matches deny.
func (sd *snapshotDenier) denied(rel string) bool {
	if sd == nil || sd.deny == nil {
		return false
	}
	parts := strings.Split(rel, "/")
	switch {
	case len(parts) >= 3 && parts[0] == "file-history":
		sessionID := parts[1]
		if sessionID == "" || sessionID == ".." {
			return false
		}
		idx := sd.claudeSession(sessionID)
		return sd.matchesAnyOriginal(idx, strings.Join(parts[2:], "/"))

	case len(parts) >= 4 && parts[0] == "session-state" && parts[2] == "rewind-file-snapshots":
		sessionID := parts[1]
		snapRel := strings.Join(parts[3:], "/")
		if sessionID == "" || sessionID == ".." || snapRel == "tracking.json" || snapRel == "index.json" {
			return false
		}
		idx := sd.copilotCLISession(sessionID)
		return sd.matchesAnyOriginal(idx, snapRel)

	case len(parts) >= 5 && parts[1] == "chatEditingSessions" && parts[3] == "contents":
		ws, sessionID := parts[0], parts[2]
		if ws == "" || ws == ".." || sessionID == "" || sessionID == ".." {
			return false
		}
		idx := sd.vscodeEditingSession(ws, sessionID)
		return sd.matchesAnyOriginal(idx, strings.Join(parts[4:], "/"))
	}
	return false
}

func (sd *snapshotDenier) matchesAnyOriginal(idx *snapshotIndex, snapRel string) bool {
	if idx == nil {
		return false
	}
	for _, raw := range idx.lookup(snapRel) {
		if sd.originalDenied(raw, idx.baseDirs) {
			return true
		}
	}
	return false
}

func (sd *snapshotDenier) originalDenied(raw string, baseDirs []string) bool {
	orig := strings.TrimSpace(raw)
	if orig == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(orig), "file:") {
		if p, ok := localPath(orig); ok {
			orig = p
		}
	}
	if sd.deny.home != "" && (orig == "~" || strings.HasPrefix(orig, "~/") || strings.HasPrefix(orig, `~\`)) {
		orig = ExpandHome(strings.ReplaceAll(orig, `\`, "/"), sd.deny.home)
	}
	slashOrig := strings.ReplaceAll(orig, `\`, "/")
	isWinDrive := len(slashOrig) >= 3 && ((slashOrig[0] >= 'a' && slashOrig[0] <= 'z') || (slashOrig[0] >= 'A' && slashOrig[0] <= 'Z')) && slashOrig[1] == ':' && slashOrig[2] == '/'

	if filepath.IsAbs(orig) || strings.HasPrefix(slashOrig, "/") || isWinDrive {
		if denied, _ := sd.deny.Match(filepath.FromSlash(slashOrig)); denied {
			return true
		}
		if slashOrig != orig {
			if denied, _ := sd.deny.MatchPair(slashOrig, ""); denied {
				return true
			}
		}
		return false
	}

	for _, dir := range baseDirs {
		if dir == "" {
			continue
		}
		if denied, _ := sd.deny.Match(filepath.Join(dir, filepath.FromSlash(slashOrig))); denied {
			return true
		}
	}
	// Relative paths without a resolved CWD still match universal patterns (**/.env, **/*.pem, etc.).
	if denied, _ := sd.deny.MatchPair("/"+strings.TrimPrefix(slashOrig, "./"), ""); denied {
		return true
	}
	return false
}

func (sd *snapshotDenier) claudeSession(sessionID string) *snapshotIndex {
	key := "claude\x00" + sessionID
	if idx, ok := sd.cache[key]; ok {
		return idx
	}
	idx := &snapshotIndex{}
	sd.cache[key] = idx

	if !sd.projectsOK {
		sd.projectsOK = true
		if entries, err := os.ReadDir(filepath.Join(sd.root, "projects")); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					sd.projectDirs = append(sd.projectDirs, e.Name())
				}
			}
		}
	}

	for _, dir := range sd.projectDirs {
		p := filepath.Join(sd.root, "projects", dir, sessionID+".jsonl")
		if _, err := os.Lstat(p); err == nil {
			scanClaudeTranscriptBackups(p, idx)
		}
	}
	return idx
}

func scanClaudeTranscriptBackups(transcriptPath string, idx *snapshotIndex) {
	f, _, err := platform.Open(transcriptPath)
	if err != nil {
		return
	}
	defer f.Close()

	r := bufio.NewReaderSize(io.LimitReader(f, claudeTranscriptScanBudget), 64<<10)
	var cwd string
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if cwd == "" && bytes.Contains(line, []byte(`"cwd"`)) {
				var head struct {
					CWD string `json:"cwd"`
				}
				if json.Unmarshal(line, &head) == nil && head.CWD != "" {
					if c := cleanCWD(head.CWD); c != "" {
						cwd = c
						idx.baseDirs = append(idx.baseDirs, c)
					}
				}
			}
			if bytes.Contains(line, []byte(`"file-history-snapshot"`)) {
				var rec struct {
					Type     string `json:"type"`
					CWD      string `json:"cwd"`
					Snapshot struct {
						TrackedFileBackups map[string]struct {
							BackupFileName string `json:"backupFileName"`
						} `json:"trackedFileBackups"`
					} `json:"snapshot"`
				}
				if json.Unmarshal(line, &rec) == nil && rec.Type == "file-history-snapshot" {
					if cwd == "" && rec.CWD != "" {
						if c := cleanCWD(rec.CWD); c != "" {
							cwd = c
							idx.baseDirs = append(idx.baseDirs, c)
						}
					}
					for origPath, entry := range rec.Snapshot.TrackedFileBackups {
						if entry.BackupFileName != "" {
							idx.add(entry.BackupFileName, origPath)
						}
					}
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return
			}
			break
		}
	}
}

func (sd *snapshotDenier) copilotCLISession(sessionID string) *snapshotIndex {
	key := "copilot-cli\x00" + sessionID
	if idx, ok := sd.cache[key]; ok {
		return idx
	}
	idx := &snapshotIndex{}
	sd.cache[key] = idx

	sessionDir := filepath.Join(sd.root, "session-state", sessionID)
	if cwd := copilotSessionCWD(sessionDir); cwd != "" {
		idx.baseDirs = append(idx.baseDirs, cwd)
	}
	snapDir := filepath.Join(sessionDir, "rewind-file-snapshots")
	for _, name := range []string{"tracking.json", "index.json"} {
		body, _, err := platform.ReadWhole(filepath.Join(snapDir, name), snapshotMetaMaxBytes)
		if err != nil {
			continue
		}
		var doc any
		if json.Unmarshal(body, &doc) == nil {
			extractSnapshotMappings(doc, "", idx)
		}
	}
	return idx
}

func copilotSessionCWD(sessionDir string) string {
	probe := &CWDProbe{Fields: []string{"cwd", "data.context.cwd"}}
	if dirs, _ := sessionStartCWD(probe)(filepath.Join(sessionDir, "events.jsonl")); len(dirs) > 0 {
		if c := cleanCWD(dirs[0]); c != "" {
			return c
		}
	}
	body, _, err := platform.ReadWhole(filepath.Join(sessionDir, "workspace.yaml"), 64<<10)
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "cwd:"); ok {
			val := strings.Trim(strings.TrimSpace(rest), `"'`)
			if c := cleanCWD(val); c != "" {
				return c
			}
		}
	}
	return ""
}

func (sd *snapshotDenier) vscodeEditingSession(ws, sessionID string) *snapshotIndex {
	key := "vscode\x00" + ws + "\x00" + sessionID
	if idx, ok := sd.cache[key]; ok {
		return idx
	}
	idx := &snapshotIndex{}
	sd.cache[key] = idx

	wsDir := filepath.Join(sd.root, ws)
	if dirs, _ := workspaceFolders(filepath.Join(wsDir, "workspace.json")); len(dirs) > 0 {
		for _, d := range dirs {
			if c := cleanCWD(d); c != "" {
				idx.baseDirs = append(idx.baseDirs, c)
			}
		}
	}
	statePath := filepath.Join(wsDir, "chatEditingSessions", sessionID, "state.json")
	body, _, err := platform.ReadWhole(statePath, snapshotMetaMaxBytes)
	if err != nil {
		return idx
	}
	var doc any
	if json.Unmarshal(body, &doc) == nil {
		extractSnapshotMappings(doc, "", idx)
	}
	return idx
}

var snapshotPathKeys = []string{
	"filePath", "file_path", "originalPath", "original_path",
	"sourcePath", "source_path", "targetPath", "target_path",
	"resource", "uri", "file", "path", "target",
}

var snapshotRefKeys = []string{
	"backupFileName", "backup_file_name", "backupFile", "backup_file",
	"backupPath", "backup_path", "snapshotFile", "snapshot_file",
	"snapshotPath", "snapshot_path", "snapshotId", "snapshot_id",
	"contentHash", "content_hash", "fileHash", "file_hash",
	"originalHash", "currentHash", "hash", "backup",
}

// extractSnapshotMappings walks decoded snapshot metadata JSON to map backup filenames/hashes
// back to their original file paths across Claude, Copilot CLI, and VS Code storage schemas.
func extractSnapshotMappings(v any, parentPath string, idx *snapshotIndex) {
	switch node := v.(type) {
	case map[string]any:
		orig := parentPath
		for _, k := range snapshotPathKeys {
			if raw, ok := node[k]; ok {
				if p := extractPathValue(raw); p != "" {
					orig = p
					break
				}
			}
		}
		if orig != "" {
			for _, k := range snapshotRefKeys {
				if ref, ok := node[k].(string); ok && ref != "" {
					idx.add(ref, orig)
				}
			}
		}
		for k, child := range node {
			switch val := child.(type) {
			case string:
				// Map keyed by file path -> backup ref, or backup ref -> file path.
				if looksLikePath(k) && !isAbsoluteOrURI(val) {
					idx.add(val, k)
				} else if looksLikePath(val) && !looksLikePath(k) && !isKnownMetaField(k) {
					idx.add(k, val)
				}
			case map[string]any:
				switch {
				case looksLikePath(k):
					extractSnapshotMappings(val, k, idx)
				case directPathField(val) == "" && hasAnyRefField(val) && !isKnownMetaField(k):
					extractSnapshotMappings(val, k, idx)
				default:
					if p := directPathField(val); p != "" && !isKnownMetaField(k) && !hasAnyRefField(val) {
						idx.add(k, p)
					}
					extractSnapshotMappings(val, orig, idx)
				}
			case []any:
				if k == "initialFileContents" || k == "fileBaselines" {
					extractTuplePairs(val, idx)
				}
				nextParent := orig
				if looksLikePath(k) {
					nextParent = k
				}
				extractSnapshotMappings(val, nextParent, idx)
			}
		}
	case []any:
		for _, elem := range node {
			extractSnapshotMappings(elem, parentPath, idx)
		}
	}
}

func extractTuplePairs(items []any, idx *snapshotIndex) {
	for _, item := range items {
		pair, ok := item.([]any)
		if !ok || len(pair) != 2 {
			continue
		}
		orig := extractPathValue(pair[0])
		if orig == "" {
			continue
		}
		switch second := pair[1].(type) {
		case string:
			idx.add(second, orig)
		case map[string]any:
			extractSnapshotMappings(second, orig, idx)
		}
	}
}

func extractPathValue(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case map[string]any:
		// VS Code serialized URI objects carry fsPath, external, or path.
		for _, k := range []string{"fsPath", "external", "path"} {
			if s, ok := val[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func directPathField(m map[string]any) string {
	for _, k := range snapshotPathKeys {
		if raw, ok := m[k]; ok {
			if p := extractPathValue(raw); p != "" {
				return p
			}
		}
	}
	return ""
}

func hasAnyRefField(m map[string]any) bool {
	for _, k := range snapshotRefKeys {
		if s, ok := m[k].(string); ok && s != "" {
			return true
		}
	}
	return false
}

func isAbsoluteOrURI(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "~/") || strings.HasPrefix(strings.ToLower(s), "file:") {
		return true
	}
	return len(s) >= 3 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

func looksLikePath(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	return strings.ContainsAny(s, `/\`) || strings.HasPrefix(strings.ToLower(s), "file:") || strings.HasPrefix(s, ".")
}

func isKnownMetaField(k string) bool {
	for _, known := range snapshotPathKeys {
		if k == known {
			return true
		}
	}
	for _, known := range snapshotRefKeys {
		if k == known {
			return true
		}
	}
	switch k {
	case "cwd", "workspace", "root", "version", "sessionId", "session_id", "checkpointId", "label", "description":
		return true
	}
	return false
}
