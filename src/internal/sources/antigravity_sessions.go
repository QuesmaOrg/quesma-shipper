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

	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
	"github.com/QuesmaOrg/quesma-shipper/internal/sources/sqliteread"
)

// antigravitySessions prefers transcript_full.jsonl per conversation and prepends routing metadata
// from conversation_summaries.db when present, keeping workspace ignore rules enforced before read.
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
	d.Unreadable, d.UnreadableExample, d.UnreadableReason = bad.count, bad.example, bad.reason()

	root, err := filepath.EvalSymlinks(src.Root)
	if err != nil {
		if d.Unreadable > 0 {
			d.Health, d.Reason = MatchPresentUnreadable, d.UnreadableReason
		}
		return d, nil
	}

	// Read optional conversation_summaries.db once; fail closed if present and unreadable because
	// workspace_uris carries .notrajectories ignore targets.
	summaryDB := sessionDatabase{
		Path:    filepath.Join(src.Root, "conversation_summaries.db"),
		RelPath: "conversation_summaries.db",
		root:    root,
	}
	summaries, hasSummaryDB, err := loadAntigravitySummaries(ctx, summaryDB, req.Deny)
	if err != nil {
		d.Unreadable++
		d.UnreadableExample = summaryDB.Path
		d.UnreadableReason = err.Error()
		d.Health, d.Reason = MatchPresentUnreadable, d.UnreadableReason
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
				d.Unreadable++
				d.UnreadableExample, d.UnreadableReason = item.file.Path, err.Error()
			}
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			d.Unreadable++
			d.UnreadableExample, d.UnreadableReason = item.file.Path, err.Error()
			continue
		}

		rel := fmt.Sprintf("brain/%x.jsonl", sha256.Sum256([]byte(item.convID)))
		summary := summaries[item.convID]
		dirs := antigravityWorkspaceDirs(summary.WorkspaceURIs)
		cwd := ""
		if len(dirs) == 1 {
			cwd = dirs[0]
		}
		if antigravityWorkspaceIgnored(req.Ignore, src, item.file.Path, rel, dirs) {
			d.Ignored = true
			continue
		}
		if info.Size() > src.MaxFileBytes {
			d.Oversize = append(d.Oversize, Oversize{RelPath: rel, Size: info.Size(), Limit: src.MaxFileBytes})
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
			tPath, err := file.checkedPath(req.Deny)
			if err != nil {
				return Payload{}, err
			}
			before, err := os.Lstat(tPath)
			if err != nil {
				return Payload{}, err
			}
			currentSummary := summary
			if hasSummaryDB {
				fresh, _, err := loadAntigravitySummaries(ctx, summaryDB, req.Deny)
				if err != nil {
					return Payload{}, err
				}
				currentSummary = fresh[convID]
				freshDirs := antigravityWorkspaceDirs(currentSummary.WorkspaceURIs)
				if !slices.Equal(freshDirs, expectedDirs) {
					return Payload{}, errors.New("session workspace changed since discovery")
				}
			}
			metaLine, err := marshalAntigravityMeta(convID, currentSummary, cwd)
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
			var buf bytes.Buffer
			buf.Grow(len(metaLine) + 1 + len(raw) + 1)
			buf.Write(metaLine)
			buf.WriteByte('\n')
			buf.Write(raw)
			if len(raw) > 0 && raw[len(raw)-1] != '\n' {
				buf.WriteByte('\n')
			}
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

	switch {
	case len(d.Candidates) > 0:
		d.Health = Collected
	case len(d.Oversize) > 0:
		d.Health = RootPresentNoMatch
		d.Reason = "all Antigravity transcripts exceeded max_file_bytes"
	case d.Unreadable > 0:
		d.Health = MatchPresentUnreadable
		d.Reason = d.UnreadableReason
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

func loadAntigravitySummaries(ctx context.Context, db sessionDatabase, deny *List) (map[string]sqliteread.AntigravitySummary, bool, error) {
	path, err := db.checkedPath(deny)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]sqliteread.AntigravitySummary{}, false, nil
		}
		return nil, false, err
	}
	summaries, err := sqliteread.ReadAntigravitySummaries(ctx, path)
	if err != nil {
		return nil, true, err
	}
	return summaries, true, nil
}

func antigravityWorkspaceDirs(uris []string) []string {
	var dirs []string
	for _, uri := range uris {
		if p, ok := localPath(uri); ok {
			if cleaned := cleanCWD(p); cleaned != "" {
				dirs = append(dirs, cleaned)
			}
		}
	}
	return dirs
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
