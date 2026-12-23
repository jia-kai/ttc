package history

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"ttc/internal/llm"
	"ttc/internal/prompts"
)

type historyReader interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// Admission contains one immutable committed coding request and its input.
// Cutoff bounds source events; ContextEntry is zero when no snapshot was added.
// NoticeEntries and SteerEntries are typed delivery receipts ready for runtime
// publication without refetching history or decoding persisted entry envelopes.
type Admission struct {
	RequestID, ContextEntry, Cutoff int64
	// EntryTip is the selected physical branch tip frozen at admission commit.
	EntryTip      int64
	NoticeEntries []CommittedMessage
	SteerEntries  []CommittedMessage
	AsideEntry    *CommittedMessage // First /btw question, committed after the aside baseline.
	Messages      []llm.Message
	// Notifications are committed parent delivery reports, ready for in-memory
	// publication after admission succeeds. Failure returns no committed reports.
	Notifications []llm.Message
}

// requestInputMetadata describes an admitted input without duplicating its
// messages. Exact records remain in history; retries own the frozen input in memory.
type requestInputMetadata struct {
	Version       int                  `json:"version"`
	MessageCount  int                  `json:"message_count"`
	InputEstimate *llm.TokenCheckpoint `json:"input_estimate,omitempty"`
}

// RequestAdmission describes the input to one coding request. The caller owns
// all pointers and slices; AdmitRequest reads them synchronously without mutation.
type RequestAdmission struct {
	SessionID string
	TurnID    string
	Actor     string
	Selection llm.Selection
	// EasySelection is the optional resolved easy model frozen for this request.
	EasySelection *llm.Selection
	// Checkpoint is optional main-only input accounting, committed atomically
	// with the request after validation.
	Checkpoint *llm.TokenCheckpoint
	// Context is an optional nonempty runtime-context message. Admission copies
	// it and assigns the committed request ID without changing the caller's value.
	Context *llm.Message
	// Instruction is an optional nonempty runtime instruction committed after
	// Context with the same request ID, even when no new context is needed.
	Instruction *llm.Message
	// Notices are undelivered source events acknowledged and persisted for Actor.
	Notices []llm.Message
	// ChildInput is the isolated child projection; main uses stored history instead.
	ChildInput []llm.Message
	// AsideQuestion is the initial /btw input, admitted after the fresh context.
	AsideQuestion *llm.Message
	// Steers are main-only human inputs persisted with independent undo ownership.
	Steers []llm.Message
}

// AdmitRequest atomically snapshots main input, records runtime messages and
// notification acknowledgments, and admits a request before network I/O.
// Notices are persisted for the receiving actor; isolated child deliveries do not
// enter the main projection or change human undo ownership. Messages contains the
// admitted main projection or the caller's isolated child input plus notices, with
// optional context, instruction and aside question appended in that order. Only main requests
// accept a checkpoint, validated before writes and persisted with admission.
func (s *Store) AdmitRequest(input RequestAdmission) (v Admission, err error) {
	session, turn, actor := input.SessionID, input.TurnID, input.Actor
	model, checkpoint, contextMessage := input.Selection, input.Checkpoint, input.Context
	notices, childInput, steers := input.Notices, input.ChildInput, input.Steers
	if checkpoint != nil {
		if actor != "main" {
			return v, errors.New(prompts.HistoryInputCheckpointActor)
		}
		if err := checkpoint.Validate(); err != nil {
			return v, fmt.Errorf(prompts.HistoryInputCheckpointInvalid, err)
		}
	}
	if contextMessage != nil && (contextMessage.Type != llm.TypeRuntimeContext || contextMessage.Content == "") {
		return v, errors.New(prompts.HistoryRuntimeContext)
	}
	if m := input.Instruction; m != nil && (m.Type != llm.TypeRuntimeInstruction || m.Content == "") {
		return v, errors.New(prompts.HistoryRuntimeInstruction)
	}
	if q := input.AsideQuestion; q != nil && (actor == "main" || contextMessage == nil || q.Type != llm.TypeUserInput || q.InputSource != "btw" || q.Content == "") {
		return v, errors.New(prompts.HistoryAsideQuestion)
	}
	data, err := json.Marshal(model)
	if err != nil {
		return v, err
	}
	requestModel, err := json.Marshal(requestModelSnapshot{Selection: model, EasySelection: input.EasySelection})
	if err != nil {
		return v, err
	}
	err = s.transact(func(tx *sql.Tx) error {
		// Only compaction continues live event ownership. Manual loads have no
		// predecessor and must never acknowledge their source runtime's events.
		const ancestors = `WITH RECURSIVE ancestors(id,predecessor_id) AS (
			SELECT id,predecessor_id FROM sessions WHERE id=? UNION ALL
			SELECT s.id,s.predecessor_id FROM sessions s JOIN ancestors a ON s.id=a.predecessor_id
		) `
		var invalid string
		if err := tx.QueryRow("SELECT coalesce(json_extract(metadata_json,'$.compaction_error'),'') FROM sessions WHERE id=?", session).Scan(&invalid); err != nil {
			return err
		}
		if invalid != "" {
			return fmt.Errorf(prompts.HistoryCompactionContextUnusable, invalid)
		}
		if err := tx.QueryRow("SELECT coalesce(max(id),0) FROM entries").Scan(&v.Cutoff); err != nil {
			return err
		}
		delivered := make([]int64, 0, len(notices))
		for _, m := range notices {
			if m.EventSeq <= 0 || m.EventSeq > v.Cutoff {
				return errors.New(prompts.HistoryNotificationCutoff)
			}
			var source, deliveredRequest sql.NullInt64
			if err := tx.QueryRow(ancestors+"SELECT source_id,delivered_request_id FROM entries WHERE id=? AND session_id IN (SELECT id FROM ancestors)", session, m.EventSeq).Scan(&source, &deliveredRequest); err != nil {
				return fmt.Errorf(prompts.HistoryNotificationSource, err)
			}
			if source.Valid || deliveredRequest.Valid {
				return errors.New(prompts.HistoryNotificationDelivered)
			}
			delivered = append(delivered, m.EventSeq)
			if m.Type != llm.TypeRuntimeNotification && m.Type != llm.TypeChildGuidance {
				return fmt.Errorf(prompts.HistoryNotificationMessageType, m.Type)
			}
			committed, err := appendMessageTx(tx, session, turn, actor, m)
			if err != nil {
				return err
			}
			v.NoticeEntries = append(v.NoticeEntries, committed)
		}
		if actor != "main" && len(steers) > 0 {
			return errors.New(prompts.HistorySteeringActor)
		}
		for _, m := range steers {
			if m.Type != llm.TypeUserInput {
				return errors.New("steering must be a human user message")
			}
			m.InputSource = "steer"
			checkpoint := NewID("steer")
			now := time.Now().UnixMilli()
			_, err := tx.Exec(`INSERT INTO turns(id,session_id,actor_id,trigger,start_entry_id,start_file_tip_id,status,model_json,started_ms,finished_ms) SELECT ?,id,'main','steer',active_entry_id,file_tip_id,'completed',?,?,? FROM sessions WHERE id=?`, checkpoint, string(data), now, now, session)
			if err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE sessions SET metadata_json=json_set(metadata_json,'$.undo_owner_turn_id',?) WHERE id=?", checkpoint, session); err != nil {
				return err
			}
			committed, err := appendMessageTx(tx, session, checkpoint, "main", m)
			if err != nil {
				return err
			}
			v.SteerEntries = append(v.SteerEntries, committed)
		}
		ack, err := json.Marshal(delivered)
		if err != nil {
			return err
		}
		r, err := tx.Exec(`INSERT INTO model_requests(session_id,turn_id,actor_id,purpose,model_json,status,event_cutoff,delivered_events_json,created_ms) VALUES(?,?,?,'coding',?,'running',?,?,?)`, session, textOrNil(turn), actor, string(requestModel), v.Cutoff, string(ack), time.Now().UnixMilli())
		if err != nil {
			return err
		}
		v.RequestID, err = r.LastInsertId()
		if err != nil {
			return err
		}
		if actor != "main" {
			v.Messages = append([]llm.Message(nil), childInput...)
			v.Messages = append(v.Messages, notices...)
		}
		for _, runtime := range []*llm.Message{contextMessage, input.Instruction} {
			if runtime == nil {
				continue
			}
			message := *runtime
			message.RequestID = v.RequestID
			b, err := json.Marshal(message)
			if err != nil {
				return err
			}
			id, err := appendTx(tx, session, turn, actor, "message", message.Role(), actor == "main", b, 0)
			if err != nil {
				return err
			}
			if message.Type == llm.TypeRuntimeContext {
				v.ContextEntry = id
			}
			if actor != "main" {
				v.Messages = append(v.Messages, message)
			}
		}
		if q := input.AsideQuestion; q != nil {
			committed, err := appendMessageTx(tx, session, turn, actor, *q)
			if err != nil {
				return err
			}
			v.AsideEntry = &committed
			question := committed.Message
			question.InputTimeMS = committed.CreatedMS
			v.Messages = append(v.Messages, question)
		}
		v.EntryTip, err = appendTx(tx, session, turn, actor, "status", "", false, json.RawMessage(fmt.Sprintf(`{"type":"request_admitted","request_id":%d,"event_cutoff":%d}`, v.RequestID, v.Cutoff)), 0)
		if err != nil {
			return err
		}
		if actor == "main" {
			v.Messages, err = messagesWith(tx, session, 0)
			if err != nil {
				return err
			}
		}
		v.Messages = llm.ContextFor(model, v.Messages)
		// Foreground children carry their finish event in an immutable tool
		// result rather than producing an extra notification message.
		for _, m := range v.Messages {
			if m.Type != llm.TypeToolResult || m.ToolFinishEventSeq <= 0 {
				continue
			}
			if m.ToolFinishEventSeq > v.Cutoff {
				return errors.New(prompts.HistoryChildFinishCutoff)
			}
			// Only main can launch subagents. An aside may inherit the result
			// before main's next request, but it doesn't own the delivery.
			if actor == "main" {
				delivered = append(delivered, m.ToolFinishEventSeq)
			}
		}
		// A source event is delivered once within its runtime's compaction chain,
		// including foreground results still present in later request history.
		first := make([]int64, 0, len(delivered))
		seen := map[int64]bool{}
		for _, event := range delivered {
			if seen[event] {
				continue
			}
			seen[event] = true
			result, err := tx.Exec(ancestors+"UPDATE entries SET delivered_request_id=? WHERE id=? AND source_id IS NULL AND delivered_request_id IS NULL AND session_id IN (SELECT id FROM ancestors)", session, v.RequestID, event)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count == 1 {
				first = append(first, event)
			}
		}
		ack, err = json.Marshal(first)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE model_requests SET delivered_events_json=? WHERE id=?", string(ack), v.RequestID); err != nil {
			return err
		}
		input, err := json.Marshal(requestInputMetadata{Version: 1, MessageCount: len(v.Messages), InputEstimate: checkpoint})
		if err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE model_requests SET input_json=?,admission_entry_id=? WHERE id=?", string(input), v.EntryTip, v.RequestID); err != nil {
			return err
		}
		if actor != "main" {
			for _, notice := range notices {
				var source struct {
					Type    string `json:"type"`
					ChildID string `json:"child_id"`
					TurnID  string `json:"child_turn_id"`
					JobID   string `json:"job_id"`
				}
				if json.Unmarshal([]byte(notice.Content), &source) != nil || source.Type != "child_message" {
					continue
				}
				if source.ChildID != actor || source.TurnID != turn || source.JobID == "" {
					return errors.New(prompts.ChildMessageEvidenceTarget)
				}
				body := map[string]any{"type": "child_steer_delivered", "child_id": actor, "child_turn_id": turn, "job_id": source.JobID, "message_event_seq": notice.EventSeq, "request_id": v.RequestID}
				content, err := json.Marshal(body)
				if err != nil {
					return err
				}
				record, err := json.Marshal(map[string]any{"type": "runtime_event", "body": json.RawMessage(content)})
				if err != nil {
					return err
				}
				id, err := appendTx(tx, session, "", "main", "status", "", false, record, 0)
				if err != nil {
					return err
				}
				body["event_seq"] = id
				content, err = json.Marshal(body)
				if err != nil {
					return err
				}
				v.Notifications = append(v.Notifications, llm.Message{Type: llm.TypeRuntimeNotification, EventSeq: id, Content: string(content)})
			}
		}
		return tx.QueryRow("SELECT coalesce(active_entry_id,0) FROM sessions WHERE id=?", session).Scan(&v.EntryTip)
	})
	if err != nil {
		v = Admission{} // Rolled-back identities must never escape for publication.
	}
	return v, err
}

// BeginChildTurn records an isolated assignment without changing main turn or
// human undo ownership. The caller serializes follow-up admission per child.
func (s *Store) BeginChildTurn(session, actor string, model llm.Selection) (string, error) {
	id := NewID("ct")
	b, err := json.Marshal(model)
	if err != nil {
		return "", err
	}
	err = s.transact(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO turns(id,session_id,actor_id,trigger,status,model_json,started_ms) VALUES(?,?,?,'child','running',?,?)`, id, session, actor, string(b), time.Now().UnixMilli())
		return err
	})
	return id, err
}

// InvalidateContext permanently disables inference in a main context without
// deleting its inspectable history. Reloading does not clear the failure.
func (s *Store) InvalidateContext(session, reason string) error {
	if reason == "" {
		return errors.New("missing compaction failure reason")
	}
	return s.transact(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE sessions SET metadata_json=json_set(metadata_json,'$.compaction_error',?) WHERE id=?", reason, session)
		if err != nil {
			return err
		}
		b, err := json.Marshal(map[string]string{"type": "compaction_failed", "error": reason, "text": fmt.Sprintf("Context unusable after compaction: %s", reason)})
		if err != nil {
			return err
		}
		_, err = appendTx(tx, session, "", "main", "status", "", false, b, 0)
		return err
	})
}
