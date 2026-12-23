package history

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"ttc/internal/llm"
	"ttc/internal/messagestream"
)

// ReplaySource fixes a session's display name and selected entry tip together.
// A zero Tip means an empty transcript, even for an unsaved session.
type ReplaySource struct {
	SessionID, Name string
	Tip             int64
}

// ReplaySource snapshots the transcript selected by this session.
func (s Session) ReplaySource() ReplaySource {
	return ReplaySource{SessionID: s.ID, Name: s.Name, Tip: s.EntryTip}
}

// Replay is a selected conversation's presentation, ordered for display.
// Rows contain no storage ancestry or envelopes.
type Replay struct {
	Name string
	Rows []ReplayRow
}

// ReplayRow presents either a grouped stream or one saved conversation item.
// ID is the inspection/live-update identity. Stream, when nonnil, is the entire
// row. Message carries typed content; pre-handoff rows carry only display text.
// Label is empty for Message-bearing rows; the frontend formats their content.
// ToolCallID pairs pending tools with live updates; ToolComplete marks results.
// Execution offers execution inspection, including job completion notifications.
type ReplayRow struct {
	ID              int64
	Actor, Label    string
	System          bool
	Execution       bool
	ToolCallID      string
	ToolComplete    bool
	Message         *llm.Message
	ChildCompletion *ChildCompletionPresentation
	Stream          *messagestream.Item
	Brief           bool // Display Label on one line.
}

const replayPreviewLimit = 8

// Hide retained copies, but keep tool references to pair calls across the
// handoff. Manual forks can also preserve source identities.
const replayBranchQuery = selectedAncestry + `, handoff(seq) AS (
	SELECT coalesce(max(coalesce(root.source_id,root.id)),0) FROM ancestry a CROSS JOIN entries root
	WHERE a.parent_id IS NULL AND root.id=a.id AND root.kind='summary'
) SELECT e.id,e.session_id,e.actor_id,e.kind,coalesce(e.role,''),e.created_ms,coalesce(e.source_id,0),coalesce(e.source_id < handoff.seq,0),
	CASE WHEN e.kind IN ('tool_call','tool_result') THEN e.content_json
		WHEN e.source_id < handoff.seq THEN NULL
		WHEN e.kind='status' AND json_extract(e.content_json,'$.type') IN ('request_message','system_prompt','tool_stream') THEN NULL
		ELSE e.content_json END
	FROM handoff CROSS JOIN ancestry a CROSS JOIN entries e WHERE e.id=a.id ORDER BY e.id DESC`

// Walk backwards in bounded batches. At the last retained copy (or a bare
// summary), jump to the frozen predecessor instead of showing copies twice.
// Its final tip includes arrivals after the summary request. Undo through the
// copies skips the jump, so only the selected part of that handoff is shown.
const replayPreviewQuery = `WITH RECURSIVE recent(id,parent_id) AS (
	SELECT id,parent_id FROM entries WHERE id=?
	UNION ALL SELECT e.id,e.parent_id FROM recent r CROSS JOIN entries e
	WHERE e.id=r.parent_id AND e.id<r.id LIMIT 64
) SELECT e.id,coalesce(e.parent_id,0),coalesce(s.active_entry_id,0),
	CASE WHEN e.kind='message' THEN coalesce(json_extract(e.content_json,'$.type'),'') ELSE '' END,
	CASE WHEN e.actor_id='main' AND e.kind='message' THEN CASE json_extract(e.content_json,'$.type')
		WHEN 'user_input' THEN coalesce(json_extract(e.content_json,'$.user_text'),json_extract(e.content_json,'$.content'))
		WHEN 'assistant' THEN json_extract(e.content_json,'$.content') END END
	FROM recent r CROSS JOIN entries e
	LEFT JOIN compactions c ON c.continuation_id=e.session_id
		AND (e.id=c.summary_entry_id OR e.source_id<c.summary_entry_id)
		AND NOT EXISTS (SELECT 1 FROM entries later WHERE later.session_id=c.continuation_id
			AND later.source_id<c.summary_entry_id AND later.id>e.id)
	LEFT JOIN sessions s ON s.id=c.predecessor_id
	WHERE e.id=r.id ORDER BY e.id DESC`

func replayPreviews(q historyReader, tip int64) ([]ReplayRow, error) {
	var previews []ReplayRow
	for tip > 0 && len(previews) < replayPreviewLimit {
		start := tip
		rows, err := q.Query(replayPreviewQuery, tip)
		if err != nil {
			return nil, err
		}
		tip = 0
		for len(previews) < replayPreviewLimit && rows.Next() {
			var id, predecessor int64
			var message llm.Message
			var text *string
			if err := rows.Scan(&id, &tip, &predecessor, &message.Type, &text); err != nil {
				rows.Close()
				return nil, err
			}
			if predecessor > 0 {
				tip = predecessor
				break
			}
			if text != nil && strings.TrimSpace(*text) != "" {
				message.Content = *text
				previews = append(previews, ReplayRow{ID: id, Actor: "main", Message: &message})
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if tip >= start {
			return nil, fmt.Errorf("invalid replay ancestry from entry %d to %d", start, tip)
		}
	}
	slices.Reverse(previews)
	return previews, nil
}

type replayEntry struct {
	Entry
	callID string
}

// Scan newest first so only the latest selected result supersedes a tool intent.
func selectReplay(q historyReader, session string, tip int64) ([]ReplayRow, []replayEntry, error) {
	if err := validateHistoryTip(q, session, tip); err != nil {
		return nil, nil, err
	}
	rows, err := q.Query(replayBranchQuery, tip)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var retainedTip int64
	var entries []replayEntry
	completed := make(map[string]bool)
	for rows.Next() {
		var e replayEntry
		var retained bool
		var content []byte
		if err := rows.Scan(&e.ID, &e.SessionID, &e.Actor, &e.Kind, &e.Role, &e.CreatedMS, &e.Source, &retained, &content); err != nil {
			return nil, nil, err
		}
		if retained && retainedTip == 0 {
			retainedTip = e.ID
		}
		if content == nil {
			continue
		}
		e.Content = content
		if e.Kind == "tool_call" || e.Kind == "tool_result" {
			var ref struct {
				CallID string `json:"call_id"`
			}
			if err := json.Unmarshal(content, &ref); err != nil || ref.CallID == "" {
				return nil, nil, fmt.Errorf("invalid tool reference in entry %d", e.ID)
			}
			e.callID = ref.CallID
			if completed[e.callID] {
				continue
			}
			if e.Kind == "tool_result" {
				completed[e.callID] = true
				if retained {
					continue // Retained results close calls but don't replay them.
				}
			}
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	slices.Reverse(entries)
	var previews []ReplayRow
	if len(entries) > 0 && entries[0].Kind == "summary" {
		previews, err = replayPreviews(q, max(entries[0].ID, retainedTip))
	}
	return previews, entries, err
}

// ReplayAt projects one immutable cut, excluding later tool results and stream
// revisions. A zero tip returns an empty replay without accessing storage.
// Tool details, instruction files, and native request payloads are not loaded.
func (s *Store) ReplayAt(ctx context.Context, source ReplaySource) (replay Replay, err error) {
	defer func() { err = intentError(fmt.Sprintf("read session %s replay", source.SessionID), err) }()
	replay.Name = source.Name
	if source.Tip == 0 {
		return replay, ctx.Err()
	}
	q := contextHistoryReader{ctx, s.db}
	previews, entries, err := selectReplay(q, source.SessionID, source.Tip)
	if err != nil {
		return Replay{}, err
	}
	replay.Rows = previews
	streams := streamGroups{}
	for _, selected := range entries {
		entry := selected.Entry
		data, completion, err := loadViewPresentation(ctx, q, entry)
		if err != nil {
			return Replay{}, err
		}
		if data.Status.Type == "presentation_stream" {
			item, fresh, err := streams.add(entry.ID, entry.Actor, entry.Content)
			if err != nil {
				return Replay{}, err
			}
			if fresh {
				replay.Rows = append(replay.Rows, ReplayRow{ID: item.ID, Actor: item.Actor, Stream: item})
			}
			continue
		}
		if internalStatus(data.Status.Type) {
			continue
		}
		execution := selected.callID != "" || data.Status.Type == "job_completion"
		row := ReplayRow{
			ID: entry.ID, Actor: entry.Actor,
			System:    !execution && (entry.Kind == "status" || entry.Role == "system"),
			Execution: execution, Brief: execution,
			ToolCallID: selected.callID, ToolComplete: entry.Kind == "tool_result",
		}
		if (entry.Kind == "message" || entry.Kind == "summary") && data.Message != nil {
			message := *data.Message
			if entry.Kind == "message" && message.Type.IsContextSnapshot() {
				continue
			}
			if entry.Kind == "message" && message.Type == llm.TypeUserInput {
				message.InputTimeMS = entry.CreatedMS
			}
			row.Message, row.ChildCompletion = &message, completion
		} else if entry.Kind == "tool_call" {
			row.Label, err = s.exportTextWith(ctx, q, entry)
			if err != nil {
				return Replay{}, err
			}
		} else {
			row.Label = projectLabel(data)
		}
		replay.Rows = append(replay.Rows, row)
	}
	return replay, ctx.Err()
}
