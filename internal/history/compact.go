package history

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	ctxmgr "ttc/internal/context"
	"ttc/internal/llm"
	"ttc/internal/prompts"
)

// continueAt atomically freezes a predecessor and copies a retained visible suffix.
// expectedTip must be positive and match the entry/file snapshot and transaction.
// handoff is the exact checked compaction context, persisted without reframing.
// sourceTip is the original selected cut summarized before inference, not the
// predecessor tip at handoff; actor commits after that cut remain copied tails.
// Hidden main compaction request-message bodies stay in the predecessor; small
// lifecycle and instruction metadata remains in the copied tail.
// Callers pause main model work and serialize this handoff against child/file commits.
// inputIDs selects sorted, unique visible main human entries strictly before
// retainFrom: at most two prompts and two steers. Each copy
// carries its retention time frozen at compactedAt, with its file tip and undo
// checkpoint rebased to the tip immediately before retainFrom. retainFrom must
// identify an active-branch entry, or the final entry ID plus one for an empty suffix.
// pending preserves an already-persisted runtime recovery warning, with its
// original request/source identity, if it is not in the copied visible suffix.
func (s *Store) continueAt(session string, handoff llm.Message, sourceTip, retainFrom int64, inputIDs []int64, compactedAt time.Time, pending *llm.Message, expectedTip int64) (Session, error) {
	if expectedTip <= 0 {
		return Session{}, errors.New(prompts.HistoryContinuationBoundary)
	}
	if handoff.Type != llm.TypeCompactionContext || handoff.Content == "" {
		return Session{}, errors.New(prompts.HistoryContinuation)
	}
	if e := handoff.Validate(); e != nil {
		return Session{}, e
	}
	data, e := json.Marshal(handoff)
	if e != nil {
		return Session{}, e
	}
	old, e := s.Session(session)
	if e != nil {
		return Session{}, e
	}
	// Retention must use the fork's effective visibility/file checkpoints, not
	// the inherited rows' physical source-session metadata.
	entries, e := s.Branch(session, 0)
	if e != nil {
		return Session{}, e
	}
	if old.ReadOnly || len(entries) == 0 {
		return Session{}, errors.New(prompts.HistoryContinuation)
	}
	if old.EntryTip != expectedTip || entries[len(entries)-1].ID != expectedTip {
		return Session{}, ErrCompactionPlanChanged
	}
	if retainFrom <= 0 || compactedAt.IsZero() || len(inputIDs) > 4 {
		return Session{}, errors.New(prompts.HistoryContinuationBoundary)
	}
	// The summary cut is frozen before the model request; later actor commits
	// may extend the retained suffix but must not move historical ancestry.
	cutFound := false
	for _, entry := range entries {
		cutFound = cutFound || entry.ID == sourceTip
	}
	if !cutFound {
		return Session{}, errors.New(prompts.HistoryCompactionSourceTip)
	}
	var pendingEntry *Entry
	if pending != nil {
		if pending.Type != llm.TypeRuntimeInstruction || pending.RequestID <= 0 {
			return Session{}, errors.New(prompts.HistoryContinuationWarning)
		}
		for i := range entries {
			entry := &entries[i]
			if !entry.Visible || entry.Actor != "main" || entry.Kind != "message" || entry.Role != pending.Role() {
				continue
			}
			var message llm.Message
			if e := json.Unmarshal(entry.Content, &message); e != nil {
				return Session{}, e
			}
			if _, added := ctxmgr.AppendPendingMessage([]llm.Message{message}, pending); !added {
				pendingEntry = entry
				break
			}
		}
		if pendingEntry == nil {
			return Session{}, errors.New(prompts.HistoryContinuationWarningMissing)
		}
	}
	selected := make(map[int64]bool, len(inputIDs))
	for i, input := range inputIDs {
		if input <= 0 || input >= retainFrom || (i > 0 && input <= inputIDs[i-1]) {
			return Session{}, errors.New(prompts.HistoryContinuationInputIDs)
		}
		selected[input] = true
	}
	id := NewID("session")
	e = s.transact(func(tx *sql.Tx) error {
		var current int64
		if err := tx.QueryRow("SELECT coalesce(active_entry_id,0) FROM sessions WHERE id=?", session).Scan(&current); err != nil {
			return err
		}
		if current != expectedTip {
			return ErrCompactionPlanChanged
		}
		metadata, e := inputMetadataWith(tx, entries)
		if e != nil {
			return e
		}
		audit, e := continuationAudit(tx, entries, old, retainFrom, selected)
		if e != nil {
			return e
		}
		inputs := make(map[int64]llm.Message, len(inputIDs))
		boundaryFound := retainFrom == entries[len(entries)-1].ID+1
		normal, steers := 0, 0
		for _, entry := range entries {
			boundaryFound = boundaryFound || entry.ID == retainFrom
			if !selected[entry.ID] {
				continue
			}
			var message llm.Message
			if e := json.Unmarshal(entry.Content, &message); e != nil {
				return e
			}
			if !entry.Visible || entry.Kind != "message" || entry.Role != "user" || entry.Actor != "main" || message.Type != llm.TypeUserInput {
				return errors.New(prompts.HistoryContinuationInput)
			}
			message, e = enrichInput(metadata, entry, message)
			if e != nil {
				return e
			}
			if message.InputSource == "steer" {
				steers++
			} else {
				normal++
			}
			retained, e := ctxmgr.RetainedInputMessages([]llm.Message{message}, []int{0}, compactedAt)
			if e != nil {
				return e
			}
			inputs[entry.ID] = retained[0]
		}
		if !boundaryFound || len(inputs) != len(inputIDs) || normal > 2 || steers > 2 {
			return errors.New(prompts.HistoryContinuationSelection)
		}
		var ordinal int
		if e := tx.QueryRow("SELECT count(*) FROM compactions c JOIN sessions s ON s.id=c.continuation_id WHERE s.lineage_id=?", old.LineageID).Scan(&ordinal); e != nil {
			return e
		}
		var rootName string
		if e := tx.QueryRow("SELECT name FROM sessions WHERE id=?", old.LineageID).Scan(&rootName); e != nil {
			return e
		}
		if _, e := tx.Exec("UPDATE sessions SET read_only=1 WHERE id=? AND read_only=0", session); e != nil {
			return e
		}
		m, _ := json.Marshal(old.Model)
		_, e = tx.Exec(`INSERT INTO sessions(id,workspace_id,lineage_id,predecessor_id,name,name_source,model_json,last_activity_ms,metadata_json) SELECT ?,workspace_id,lineage_id,id,?,'continuation',?,last_activity_ms,json_remove(metadata_json,'$.job_sequence') FROM sessions WHERE id=?`, id, fmt.Sprintf("%s-cont-%d", rootName, ordinal), string(m), session)
		if e != nil {
			return e
		}
		baseline := int64(0)
		for _, entry := range entries {
			if entry.ID >= retainFrom {
				break
			}
			baseline = entry.FileTip
		}
		if _, e = tx.Exec("UPDATE sessions SET file_tip_id=? WHERE id=?", n(baseline), id); e != nil {
			return e
		}
		summaryID, e := appendTx(tx, id, "", "main", "summary", handoff.Role(), true, data, 0)
		if e != nil {
			return e
		}
		// Map each restore cut to its last retained row, even when only
		// non-visible turn metadata separates two retained inputs.
		mapping := map[int64]int64{0: summaryID}
		last := summaryID
		pendingCopied := false
		for _, entry := range entries {
			keep, checkpoint := audit.advance(entry, entry.ID >= retainFrom || selected[entry.ID])
			if !keep && !checkpoint {
				if audit.cuts[entry.ID] {
					mapping[entry.ID] = last
				}
				continue
			}
			fileTip := entry.FileTip
			if entry.ID < retainFrom {
				fileTip = baseline
			}
			if _, e = tx.Exec("UPDATE sessions SET file_tip_id=? WHERE id=?", n(fileTip), id); e != nil {
				return e
			}
			oldID := entry.ID
			if checkpoint {
				// A synthetic restore position has no source event of its own.
				entry = Entry{Actor: "main", Kind: "status", Content: json.RawMessage(`{"type":"request_audit_checkpoint"}`)}
			}
			content := entry.Content
			if entry.Visible && (entry.Kind == "message" || entry.Kind == "summary") {
				var m llm.Message
				if input, ok := inputs[entry.ID]; ok {
					m = input
				} else {
					if e = json.Unmarshal(content, &m); e != nil {
						return e
					}
					m, e = enrichInput(metadata, entry, m)
					if e != nil {
						return e
					}
				}
				m.State = nil
				if pending != nil && entry.Actor == "main" && entry.Role == pending.Role() {
					_, added := ctxmgr.AppendPendingMessage([]llm.Message{m}, pending)
					pendingCopied = pendingCopied || !added
				}
				content, e = json.Marshal(m)
				if e != nil {
					return e
				}
			}
			newid, e := appendTx(tx, id, entry.TurnID, entry.Actor, entry.Kind, entry.Role, entry.Visible, content, entry.EventSeq())
			if e != nil {
				return e
			}
			if e := audit.link(tx, newid); e != nil {
				return e
			}
			last = newid
			if audit.cuts[oldID] {
				mapping[oldID] = last
			}
			if entry.Kind == "tool_result" {
				_, e = tx.Exec("INSERT INTO tool_records(entry_id,call_id,version,record_json,markdown_json) SELECT ?,call_id,version,record_json,markdown_json FROM tool_records WHERE entry_id=?", newid, entry.ID)
				if e != nil {
					return e
				}
			}
		}
		if pending != nil && !pendingCopied {
			data, e := json.Marshal(pending)
			if e != nil {
				return e
			}
			if _, e = appendTx(tx, id, pendingEntry.TurnID, "main", "message", pending.Role(), true, data, pendingEntry.EventSeq()); e != nil {
				return e
			}
		}
		floor, ok := mapping[old.UndoFloor]
		if !ok {
			return errors.New(prompts.HistoryContinuationBoundary)
		}
		if _, e = tx.Exec("UPDATE sessions SET file_tip_id=?,undo_floor_id=? WHERE id=?", n(old.FileTip), floor, id); e != nil {
			return e
		}
		for turn, cursor := range audit.turns {
			start, tip := cursor.entry, cursor.file
			checkpoint, ok := mapping[start]
			if !ok {
				return errors.New(prompts.HistoryContinuationBoundary)
			}
			if start < retainFrom {
				tip = baseline
			}
			// Inherited entries retain source TurnIDs. Only turns actually owned
			// by this live predecessor may move; a source or sibling stays live.
			if _, e = tx.Exec("UPDATE turns SET session_id=?,start_entry_id=?,start_file_tip_id=? WHERE id=? AND session_id=?", id, checkpoint, n(tip), turn, session); e != nil {
				return e
			}
		}
		// In-flight actors can have their entire visible tail summarized. Their
		// active turn still routes to the writable continuation before finishing.
		if _, e = tx.Exec("UPDATE turns SET session_id=? WHERE session_id=? AND status='running'", id, session); e != nil {
			return e
		}
		_, e = tx.Exec("INSERT INTO compactions(continuation_id,predecessor_id,source_tip_id,ordinal,summary_entry_id) VALUES(?,?,?,?,?)", id, session, sourceTip, ordinal, summaryID)
		return e
	})
	if e != nil {
		return Session{}, e
	}
	return s.Session(id)
}
