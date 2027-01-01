package history

import (
	"context"
	"encoding/json"
	"errors"

	"ttc/internal/llm"
)

// conversationAncestry visits physical rows on the selected branch, including
// the immutable source cut behind each main handoff. Original and retained
// entries may both occur: use EventSeq to deduplicate actor events. A manual
// fork follows its frozen parent links, never its source's current tip.
const conversationAncestry = `WITH RECURSIVE ancestry(id) AS (
 SELECT id FROM entries WHERE id=?
 UNION ALL SELECT coalesce(e.parent_id,c.source_tip_id)
 FROM ancestry a CROSS JOIN entries e LEFT JOIN compactions c ON c.summary_entry_id=e.id
 WHERE e.id=a.id AND coalesce(e.parent_id,c.source_tip_id)<a.id
) `

// RestoreConversation reads an actor's canonical input at a consistent cut.
// For children, after is the exclusive original event ID of a generation reset
// (zero for initial history). The second result is the first message eligible
// to advance the context cursor: retained context predates the last handoff.
func (s *Store) RestoreConversation(ctx context.Context, session, actor string, after int64) ([]llm.Message, int, error) {
	if actor == "" || after < 0 || actor == "main" && after != 0 {
		return nil, 0, errors.New("invalid conversation selection")
	}
	q, closeSnapshot, err := s.readSnapshot(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer closeSnapshot()
	if actor == "main" {
		return mainConversation(q, session, 0)
	}
	var tip int64
	if err := q.QueryRow("SELECT coalesce(active_entry_id,0) FROM sessions WHERE id=?", session).Scan(&tip); err != nil {
		return nil, 0, err
	}
	prefix, entries, err := childConversation(q, tip, actor, after)
	if err != nil {
		return nil, 0, err
	}
	tail, err := decodeMessages(q, entries)
	if err != nil {
		return nil, 0, err
	}
	return append(prefix, completeExchanges(tail)...), len(prefix), ctx.Err()
}

func mainConversation(q historyReader, session string, tip int64) ([]llm.Message, int, error) {
	entries, err := branchWith(q, session, tip, true)
	if err != nil {
		return nil, 0, err
	}
	start := 0
	for i, e := range entries {
		if e.Source != 0 || e.Kind == "summary" {
			start = i + 1
		}
	}
	messages, err := decodeMessages(q, entries)
	return messages, start, err
}

// Acquire only the latest child replacement and its suffix. Resolving original
// events preserves task timestamps and provider state across main compaction.
func childConversation(q historyReader, tip int64, actor string, after int64) ([]llm.Message, []Entry, error) {
	rows, err := q.Query(conversationAncestry+`, selected(id) AS MATERIALIZED (
	 SELECT DISTINCT coalesce(e.source_id,e.id) FROM ancestry a CROSS JOIN entries e
	 WHERE e.id=a.id AND e.actor_id=? AND coalesce(e.source_id,e.id)>?
	 AND (e.kind IN ('message','tool_result') OR (e.kind='status'
	  AND json_extract(e.content_json,'$.type')='actor_compacted'
	  AND json_type(e.content_json,'$.replacement')='array'))
	), boundary(id) AS (SELECT coalesce(max(s.id),0) FROM selected s CROSS JOIN entries e WHERE e.id=s.id AND e.kind='status')
	SELECT e.id,e.kind,e.created_ms,e.content_json FROM selected s CROSS JOIN entries e
	WHERE e.id=s.id AND s.id >= (SELECT id FROM boundary) ORDER BY e.id`, tip, actor, after)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var prefix []llm.Message
	var entries []Entry
	for rows.Next() {
		e := Entry{Actor: actor}
		var content string
		if err := rows.Scan(&e.ID, &e.Kind, &e.CreatedMS, &content); err != nil {
			return nil, nil, err
		}
		if e.Kind == "status" {
			var boundary actorHandoff
			if err := json.Unmarshal([]byte(content), &boundary); err != nil {
				return nil, nil, err
			}
			prefix = boundary.Replacement
			continue
		}
		e.Content = json.RawMessage(content)
		entries = append(entries, e)
	}
	return prefix, entries, rows.Err()
}

// Interrupted child assignments can end mid-batch. Never replay an unmatched
// call or result, including on later restores after another assignment has run.
func completeExchanges(messages []llm.Message) []llm.Message {
	out := messages[:0]
	for i := 0; i < len(messages); {
		m := messages[i]
		i++
		if m.Type == llm.TypeToolResult {
			continue
		}
		if len(m.Calls) == 0 {
			out = append(out, m)
			continue
		}
		start := i
		for i < len(messages) && messages[i].Type == llm.TypeToolResult {
			i++
		}
		if i-start != len(m.Calls) {
			continue
		}
		valid := true
		for j, call := range m.Calls {
			valid = valid && call.ID != "" && messages[start+j].CallID == call.ID
		}
		if valid {
			out = append(out, messages[start-1:i]...)
		}
	}
	return out
}
