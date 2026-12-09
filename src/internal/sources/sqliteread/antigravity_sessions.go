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
	Source               string
	ProjectID            string
}

// SessionKey returns a UUID-shaped deterministic key that survives entropy scrubbing.
func SessionKey(namespace, value string) string {
	return sessionKey(namespace, value)
}

// ReadAntigravitySummaries reads conversation routing metadata from conversation_summaries.db in one read transaction.
func ReadAntigravitySummaries(ctx context.Context, path string) (map[string]AntigravitySummary, error) {
	db, err := openSessions(ctx, path)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var hasTable bool
	err = db.query(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='conversation_summaries'`, nil, func(map[string]any) error {
		hasTable = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !hasTable {
		return map[string]AntigravitySummary{}, nil
	}

	out := map[string]AntigravitySummary{}
	const query = `SELECT conversation_id,
		coalesce(parent_conversation_id, '') AS parent_conversation_id,
		coalesce(nesting_depth, 0) AS nesting_depth,
		coalesce(agent_name, '') AS agent_name,
		coalesce(title, '') AS title,
		coalesce(workspace_uris, '') AS workspace_uris,
		coalesce(source, '') AS source,
		coalesce(project_id, '') AS project_id
	FROM conversation_summaries
	ORDER BY conversation_id
	LIMIT 100001`
	err = db.query(ctx, query, nil, func(row map[string]any) error {
		id, ok := row["conversation_id"].(string)
		if !ok || id == "" {
			return nil
		}
		if len(out) >= 100000 {
			return fmt.Errorf("antigravity summary discovery exceeds 100000 conversations")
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
			if json.Unmarshal([]byte(rawURIs), &uris) == nil {
				s.WorkspaceURIs = uris
			}
		}
		out[id] = s
		return nil
	})
	return out, err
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
