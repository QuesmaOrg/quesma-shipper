package sqliteread

import (
	"context"
	"encoding/json"
	"fmt"
)

// AntigravitySummary holds declared routing and hierarchy columns from conversation_summaries.db.
// Preview text and raw protobuf blobs are never queried.
type AntigravitySummary struct {
	ConversationID       string
	ParentConversationID string
	NestingDepth         int64
	AgentName            string
	Title                string
	WorkspaceURIs        []string
	// WorkspaceURIsValid is true only when workspace_uris was a valid JSON array of strings
	// (including an explicit empty array "[]"). NULL, empty strings, JSON null and malformed
	// values leave this false so callers can fail closed on invalid attribution.
	WorkspaceURIsValid bool
	Source             string
	ProjectID          string
}

// SessionKey returns a UUID-shaped deterministic key that survives entropy scrubbing.
func SessionKey(namespace, value string) string {
	return sessionKey(namespace, value)
}

const antigravitySummaryColumns = `SELECT conversation_id,
	coalesce(parent_conversation_id, '') AS parent_conversation_id,
	coalesce(nesting_depth, 0) AS nesting_depth,
	coalesce(agent_name, '') AS agent_name,
	coalesce(title, '') AS title,
	coalesce(workspace_uris, '') AS workspace_uris,
	coalesce(source, '') AS source,
	coalesce(project_id, '') AS project_id
FROM conversation_summaries`

func hasAntigravitySummaryTable(ctx context.Context, db *sessionConnection) (bool, error) {
	var hasTable bool
	err := db.query(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='conversation_summaries'`, nil, func(map[string]any) error {
		hasTable = true
		return nil
	})
	return hasTable, err
}

func scanAntigravitySummaryRow(row map[string]any) (AntigravitySummary, bool) {
	id, ok := row["conversation_id"].(string)
	if !ok || id == "" {
		return AntigravitySummary{}, false
	}
	s := AntigravitySummary{
		ConversationID:       id,
		ParentConversationID: asString(row["parent_conversation_id"]),
		NestingDepth:         asInt64(row["nesting_depth"]),
		AgentName:            asString(row["agent_name"]),
		Title:                asString(row["title"]),
		Source:               asString(row["source"]),
		ProjectID:            asString(row["project_id"]),
	}
	if rawURIs := asString(row["workspace_uris"]); rawURIs != "" {
		var uris []string
		if json.Unmarshal([]byte(rawURIs), &uris) == nil && uris != nil {
			s.WorkspaceURIs = uris
			s.WorkspaceURIsValid = true
		}
	}
	return s, true
}

// ReadAntigravitySummaries reads conversation routing metadata from conversation_summaries.db in one read transaction.
func ReadAntigravitySummaries(ctx context.Context, path string) (map[string]AntigravitySummary, error) {
	db, err := openSessions(ctx, path)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	hasTable, err := hasAntigravitySummaryTable(ctx, db)
	if err != nil {
		return nil, err
	}
	if !hasTable {
		return map[string]AntigravitySummary{}, nil
	}

	out := map[string]AntigravitySummary{}
	const query = antigravitySummaryColumns + `
	ORDER BY conversation_id
	LIMIT 100001`
	err = db.query(ctx, query, nil, func(row map[string]any) error {
		s, ok := scanAntigravitySummaryRow(row)
		if !ok {
			return nil
		}
		if len(out) >= 100000 {
			return fmt.Errorf("antigravity summary discovery exceeds 100000 conversations")
		}
		out[s.ConversationID] = s
		return nil
	})
	return out, err
}

// ReadAntigravitySummary reads routing metadata for a single conversation by primary key.
func ReadAntigravitySummary(ctx context.Context, path, convID string) (AntigravitySummary, bool, error) {
	db, err := openSessions(ctx, path)
	if err != nil {
		return AntigravitySummary{}, false, err
	}
	defer db.Close()

	hasTable, err := hasAntigravitySummaryTable(ctx, db)
	if err != nil {
		return AntigravitySummary{}, false, err
	}
	if !hasTable {
		return AntigravitySummary{}, false, nil
	}

	const query = antigravitySummaryColumns + `
	WHERE conversation_id = ?
	LIMIT 1`
	var found bool
	var out AntigravitySummary
	err = db.query(ctx, query, []string{convID}, func(row map[string]any) error {
		if s, ok := scanAntigravitySummaryRow(row); ok {
			out = s
			found = true
		}
		return nil
	})
	return out, found, err
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	default:
		return 0
	}
}
