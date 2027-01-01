package history

import (
	"context"
	"encoding/json"
	"fmt"

	"ttc/internal/agentid"
	"ttc/internal/llm"
)

// AgentRecord is the latest assignment and immutable conversation configuration
// on one history branch. Messages are loaded separately, only on demand.
type AgentRecord struct {
	ChildSnapshot
	Selection llm.Selection
}

// AgentRecords follows selected history (including compaction sources), not the
// latest state of some other writable fork. No live execution is reconstructed.
func (s *Store) AgentRecords(ctx context.Context, tip int64) ([]AgentRecord, error) {
	rows, err := s.db.QueryContext(ctx, conversationAncestry+`, latest AS (
 SELECT e.actor_id,
 max(coalesce(e.source_id,e.id)) FILTER(WHERE json_extract(e.content_json,'$.type')='child_state') AS id,
 max(coalesce(e.source_id,e.id)) FILTER(WHERE json_extract(e.content_json,'$.type')='child_turn_finished') AS finish
 FROM ancestry a CROSS JOIN entries e
 WHERE e.id=a.id AND e.kind='status' AND e.actor_id GLOB 'sub:*'
 GROUP BY e.actor_id)
 SELECT l.actor_id,json_extract(e.content_json,'$.child'),t.model_json,
 coalesce(json_extract(f.content_json,'$.outcome'),'interrupted') FROM latest l
 JOIN entries e ON e.id=l.id JOIN turns t ON t.id=e.turn_id
 LEFT JOIN entries f ON f.id=l.finish AND f.turn_id=e.turn_id`, tip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []AgentRecord
	for rows.Next() {
		var id string
		var state, model []byte
		var outcome string
		if err := rows.Scan(&id, &state, &model, &outcome); err != nil {
			return nil, err
		}
		var a AgentRecord
		if err := json.Unmarshal(state, &a.ChildSnapshot); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(model, &a.Selection); err != nil {
			return nil, err
		}
		if !agentid.Valid(id) || a.ChildID != id || a.CacheKey == "" || a.After < 0 {
			return nil, fmt.Errorf("invalid agent snapshot for %q", id)
		}
		a.Outcome = outcome
		a.ContextState = "idle"
		records = append(records, a)
	}
	return records, rows.Err()
}
