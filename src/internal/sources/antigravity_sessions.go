package sources

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources/sqliteread"
)

// antigravitySessions prefers transcript_full.jsonl per conversation and prepends routing metadata
// from conversation_summaries.db. Collection requires a positive workspace-policy decision from the
// summary database so .notrajectories opt-outs cannot be bypassed by missing or unreadable metadata.
type antigravitySessions struct{}

type antigravitySessionMeta struct {
	Type                 string   `json:"type"`
	FormatVersion        int      `json:"format_version"`
	ConversationID       string   `json:"conversation_id"`
	SessionKey           string   `json:"session_key"`
	ParentConversationID string   `json:"parent_conversation_id,omitempty"`
	ParentSessionKey     string   `json:"parent_session_key,omitempty"`
	NestingDepth         int64    `json:"nesting_depth,omitempty"`
	AgentName            string   `json:"agent_name,omitempty"`
	Title                string   `json:"title,omitempty"`
	CWD                  string   `json:"cwd,omitempty"`
	WorkspaceURIs        []string `json:"workspace_uris,omitempty"`
	Source               string   `json:"source,omitempty"`
	ProjectID            string   `json:"project_id,omitempty"`
}

func (antigravitySessions) Discover(req Request) (Discovery, error) {
	src := req.Source
	if src.MaxFileBytes <= 0 {
		src.MaxFileBytes = sqliteread.DefaultSessionMaxBytes
	}
	d := Discovery{Health: AgentAbsent, Sniff: SniffOK}
	if src.Root == "" {
		d.Reason = src.RootUnresolvedReason
		return d, nil
	}
	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return d, err
	}

	files, bad, err := sessionDatabases(src, req.Deny)
	if err != nil {
		return d, err
	}

	root, err := filepath.EvalSymlinks(src.Root)
	if err != nil {
		d.Unreadable, d.UnreadableExample, d.UnreadableReason = bad.count, bad.example, bad.reason()
		if d.Unreadable > 0 {
			d.Health, d.Reason = MatchPresentUnreadable, d.UnreadableReason
		}
		return d, nil
	}

	type chosen struct {
		convID string
		file   sessionDatabase
		full   bool
	}
	byConv := map[string]chosen{}
	for _, f := range files {
		convID, isFull, ok := parseAntigravityTranscriptRel(f.RelPath)
		if !ok {
			continue
		}
		prev, exists := byConv[convID]
		if !exists || (!prev.full && isFull) {
			byConv[convID] = chosen{convID: convID, file: f, full: isFull}
		}
	}

	ordered := make([]chosen, 0, len(byConv))
	for _, c := range byConv {
		ordered = append(ordered, c)
	}
	slices.SortFunc(ordered, func(a, b chosen) int { return cmp.Compare(a.convID, b.convID) })

	if len(ordered) == 0 {
		d.Unreadable, d.UnreadableExample, d.UnreadableReason = bad.count, bad.example, bad.reason()
		if d.Unreadable > 0 {
			d.Health, d.Reason = MatchPresentUnreadable, d.UnreadableReason
		} else {
			d.Health, d.Reason = RootPresentNoMatch, "no Antigravity transcripts found"
		}
		return d, nil
	}

	exclude := normalizeGlobs(src.Exclude)
	summaryDB := sessionDatabase{
		Path:    filepath.Join(src.Root, "conversation_summaries.db"),
		RelPath: "conversation_summaries.db",
		root:    root,
	}
	if matchesAny(summaryDB.RelPath, exclude) {
		bad.note(summaryDB.Path, errors.New("conversation_summaries.db is excluded; workspace attribution unavailable"))
		d.Unreadable, d.UnreadableExample, d.UnreadableReason = bad.count, bad.example, bad.reason()
		d.Health, d.Reason = MatchPresentUnreadable, d.UnreadableReason
		return d, nil
	}

	summaries, err := loadAntigravitySummaries(ctx, summaryDB, req.Deny)
	if err != nil {
		bad.note(summaryDB.Path, err)
		d.Unreadable, d.UnreadableExample, d.UnreadableReason = bad.count, bad.example, bad.reason()
		d.Health, d.Reason = MatchPresentUnreadable, d.UnreadableReason
		return d, nil
	}

	now := time.Now().UTC()
	if req.Now != nil {
		now = req.Now()
	}
	for _, item := range ordered {
		if err := ctx.Err(); err != nil {
			return d, err
		}
		path, err := item.file.checkedPath(req.Deny)
		if err != nil {
			if !errors.Is(err, errSessionPathRejected) && !os.IsNotExist(err) {
				bad.note(item.file.Path, err)
			}
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			bad.note(item.file.Path, err)
			continue
		}

		summary, found := summaries[item.convID]
		dirs, cwd, err := evaluateAntigravityWorkspace(summary, found)
		if err != nil {
			bad.note(item.file.Path, err)
			continue
		}

		rel := fmt.Sprintf("brain/%x.jsonl", sha256.Sum256([]byte(item.convID)))
		if antigravityWorkspaceIgnored(req.Ignore, src, item.file.Path, rel, dirs) {
			d.Ignored = true
			continue
		}
		if info.Size() > src.MaxFileBytes {
			d.Oversize = append(d.Oversize, Oversize{RelPath: item.file.RelPath, Size: info.Size(), Limit: src.MaxFileBytes})
			continue
		}

		convID, file, expectedDirs := item.convID, item.file, slices.Clone(dirs)
		cand := Candidate{
			Path:       file.Path,
			RelPath:    rel,
			CWD:        cwd,
			Size:       info.Size(),
			MTime:      info.ModTime().UTC(),
			AlwaysLoad: true,
		}
		cand.Load = func(ctx context.Context) (Payload, error) {
			if err := ctx.Err(); err != nil {
				return Payload{}, err
			}
			if matchesAny(summaryDB.RelPath, exclude) {
				return Payload{}, errors.New("conversation_summaries.db is excluded; workspace attribution unavailable")
			}
			tPath, err := file.checkedPath(req.Deny)
			if err != nil {
				return Payload{}, err
			}
			before, err := os.Lstat(tPath)
			if err != nil {
				return Payload{}, err
			}
			currentSummary, found, err := loadAntigravitySummary(ctx, summaryDB, req.Deny, convID)
			if err != nil {
				return Payload{}, err
			}
			freshDirs, freshCWD, err := evaluateAntigravityWorkspace(currentSummary, found)
			if err != nil {
				return Payload{}, err
			}
			if !slices.Equal(freshDirs, expectedDirs) {
				return Payload{}, errors.New("session workspace changed since discovery")
			}
			if antigravityWorkspaceIgnored(req.Ignore, src, file.Path, rel, freshDirs) {
				return Payload{}, errors.New("session workspace ignored since discovery")
			}
			metaLine, err := marshalAntigravityMeta(convID, currentSummary, freshCWD)
			if err != nil {
				return Payload{}, err
			}
			bodyBudget := src.MaxFileBytes - int64(len(metaLine)) - 1
			if bodyBudget < 0 {
				return Payload{}, fmt.Errorf("session exceeds %d-byte cap", src.MaxFileBytes)
			}
			raw, opened, err := platform.ReadWhole(tPath, bodyBudget)
			if err != nil {
				return Payload{}, err
			}
			if _, err := file.checkedPath(req.Deny); err != nil {
				return Payload{}, err
			}
			if !os.SameFile(before, opened) {
				return Payload{}, errors.New("transcript changed during open")
			}
			if err := validateAntigravityTranscript(raw); err != nil {
				return Payload{}, err
			}
			var buf bytes.Buffer
			buf.Grow(len(metaLine) + 1 + len(raw))
			buf.Write(metaLine)
			buf.WriteByte('\n')
			buf.Write(raw)
			if int64(buf.Len()) > src.MaxFileBytes {
				return Payload{}, fmt.Errorf("session exceeds %d-byte cap", src.MaxFileBytes)
			}
			mtime := opened.ModTime().UTC()
			if mtime.IsZero() {
				mtime = now
			}
			return Payload{Bytes: buf.Bytes(), MTime: mtime}, nil
		}
		d.Candidates = append(d.Candidates, cand)
	}

	d.Unreadable, d.UnreadableExample, d.UnreadableReason = bad.count, bad.example, bad.reason()

	if len(d.Candidates) > 0 {
		d.Health = Collected
		d.Sniff, d.AgentVersion, d.SniffFailures = sniffSample(d.Candidates, src.Sniff)
		if d.Sniff == SniffUnreadable || d.Sniff == SniffUnexpectedShape {
			d.Health = MatchPresentUnreadable
			d.Reason = fmt.Sprintf("shape sniff failed on every one of %d sampled files; last was %s",
				d.SniffFailures, d.Sniff)
			d.Candidates = nil
		}
		return d, nil
	}

	switch {
	case d.Unreadable > 0:
		d.Health = MatchPresentUnreadable
		d.Reason = d.UnreadableReason
	case len(d.Oversize) > 0:
		d.Health = MatchPresentUnreadable
		d.Reason = "all Antigravity transcripts exceeded max_file_bytes"
	case d.Ignored:
		d.Health = RootPresentNoMatch
		d.Reason = ignoredReason
	default:
		d.Health = RootPresentNoMatch
		d.Reason = "no Antigravity transcripts found"
	}
	return d, nil
}

func parseAntigravityTranscriptRel(rel string) (convID string, isFull bool, ok bool) {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 5 || parts[0] != "brain" || parts[1] == "" || parts[2] != ".system_generated" || parts[3] != "logs" {
		return "", false, false
	}
	switch parts[4] {
	case "transcript_full.jsonl":
		return parts[1], true, true
	case "transcript.jsonl":
		return parts[1], false, true
	default:
		return "", false, false
	}
}

func loadAntigravitySummaries(ctx context.Context, db sessionDatabase, deny *List) (map[string]sqliteread.AntigravitySummary, error) {
	path, err := db.checkedPath(deny)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.New("conversation_summaries.db not found; workspace attribution unavailable")
		}
		return nil, err
	}
	return sqliteread.ReadAntigravitySummaries(ctx, path)
}

func loadAntigravitySummary(ctx context.Context, db sessionDatabase, deny *List, convID string) (sqliteread.AntigravitySummary, bool, error) {
	path, err := db.checkedPath(deny)
	if err != nil {
		if os.IsNotExist(err) {
			return sqliteread.AntigravitySummary{}, false, errors.New("conversation_summaries.db not found; workspace attribution unavailable")
		}
		return sqliteread.AntigravitySummary{}, false, err
	}
	return sqliteread.ReadAntigravitySummary(ctx, path, convID)
}

// evaluateAntigravityWorkspace requires a positive workspace-policy decision before collection.
// An explicit empty JSON array ("[]") represents a workspace-free conversation; a missing row,
// missing/malformed workspace_uris column, or any unresolvable URI defers collection.
func evaluateAntigravityWorkspace(s sqliteread.AntigravitySummary, found bool) (dirs []string, cwd string, err error) {
	if !found {
		return nil, "", errors.New("workspace attribution unavailable: no summary row for conversation")
	}
	if !s.WorkspaceURIsValid {
		return nil, "", errors.New("workspace attribution invalid: missing or malformed workspace_uris")
	}
	if len(s.WorkspaceURIs) == 0 {
		return nil, "", nil
	}
	dirs = make([]string, 0, len(s.WorkspaceURIs))
	for _, uri := range s.WorkspaceURIs {
		p, ok := localPath(uri)
		if !ok {
			return nil, "", fmt.Errorf("workspace attribution invalid: unsupported workspace URI %q", uri)
		}
		cleaned := cleanCWD(p)
		if cleaned == "" {
			return nil, "", fmt.Errorf("workspace attribution invalid: empty workspace path for URI %q", uri)
		}
		dirs = append(dirs, cleaned)
	}
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	if len(dirs) == 1 {
		cwd = dirs[0]
	}
	return dirs, cwd, nil
}

// validateAntigravityTranscript preserves the scrubber's format guarantees for the native body
// before prepending session_meta (which starts with '{' and would otherwise mask byte-0 magic
// headers). A torn final JSONL line after a valid record is accepted and kept byte-exact.
func validateAntigravityTranscript(raw []byte) error {
	if kind := formats.OpaqueKind(raw); kind != "" {
		return fmt.Errorf("scrub refused: %s payload", kind)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return errors.New("unsupported native transcript: binary NUL byte")
	}
	rest := bytes.TrimLeft(raw, " \t\r\n")
	if len(rest) == 0 {
		return nil
	}
	line, _, _ := bytes.Cut(rest, []byte{'\n'})
	line = bytes.TrimRight(line, "\r")
	var rec map[string]json.RawMessage
	if err := json.Unmarshal(line, &rec); err != nil || rec == nil {
		return errors.New("unsupported native transcript: first record is not a JSON object")
	}
	return nil
}

func antigravityWorkspaceIgnored(ignore *RepoFilter, src Resolved, path, rel string, dirs []string) bool {
	if ignore == nil {
		return false
	}
	for _, dir := range dirs {
		if ignore.Match(src, Candidate{Path: path, RelPath: rel, CWD: dir}) {
			return true
		}
	}
	return false
}

func marshalAntigravityMeta(convID string, s sqliteread.AntigravitySummary, cwd string) ([]byte, error) {
	meta := antigravitySessionMeta{
		Type:                 "session_meta",
		FormatVersion:        1,
		ConversationID:       convID,
		SessionKey:           sqliteread.SessionKey("antigravity", convID),
		ParentConversationID: s.ParentConversationID,
		NestingDepth:         s.NestingDepth,
		AgentName:            s.AgentName,
		Title:                s.Title,
		CWD:                  cwd,
		WorkspaceURIs:        s.WorkspaceURIs,
		Source:               s.Source,
		ProjectID:            s.ProjectID,
	}
	if s.ParentConversationID != "" {
		meta.ParentSessionKey = sqliteread.SessionKey("antigravity", s.ParentConversationID)
	}
	return json.Marshal(meta)
}
