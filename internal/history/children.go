package history

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"
	"unicode/utf8"

	"ttc/internal/history/archive"
	"ttc/internal/prompts"
)

// MaxChildAnswerBytes bounds newly saved child-answer prefixes, in UTF-8 bytes.
// Full text stays in its committed assistant entry or failure transcript. Runtime
// notification framing shares a separate total delivery allowance of this size.
const MaxChildAnswerBytes = 6 << 10

// maxSavedChildAnswerBytes accepts the largest supported historical prefix at
// decoding boundaries without relaxing admission of new completions.
const maxSavedChildAnswerBytes = 8 << 10

// ChildSnapshot records a child's observed context and latest assignment state
// independently of the model-facing subagent API.
type ChildSnapshot struct {
	ChildID      string `json:"child_id"`
	Label        string `json:"label"`
	ContextState string `json:"context_state"`
	Outcome      string `json:"outcome"`
	TurnID       string `json:"child_turn_id"`
	JobID        string `json:"job_id"`
}

// RecordChildState appends an immutable observation owned by the child's turn.
func (s *Store) RecordChildState(session string, snapshot ChildSnapshot) (int64, error) {
	return s.Append(session, snapshot.TurnID, snapshot.ChildID, "status", "", false, struct {
		Type  string        `json:"type"`
		Child ChildSnapshot `json:"child"`
	}{Type: "child_state", Child: snapshot})
}

// ChildFinish is one immutable child-turn completion. ResultEntry references the
// full committed message, possibly from a prior assignment when no new text was
// produced. It is zero when no assistant entry was committed; failure transcripts
// explicitly preserve uncommitted output without fabricating an entry ID.
type ChildFinish struct {
	Type                  string `json:"type"`
	ChildID               string `json:"child_id"`
	Label                 string `json:"label,omitempty"` // Bounded saved display label; absent in older completions.
	Easy                  *bool  `json:"easy,omitempty"`  // Explicit creation-time routing; nil means historically unavailable.
	TurnID                string `json:"child_turn_id"`
	JobID                 string `json:"job_id"`
	Outcome               string `json:"outcome"`
	ContextState          string `json:"context_state"` // Observed completion state: idle or closed; migrated records may be unknown.
	Persistent            bool   `json:"persistent"`    // Retain the child context after a successful assignment.
	ResultEntry           int64  `json:"result_entry_id,omitempty"`
	TrackedFileCount      *int   `json:"tracked_file_count,omitempty"` // Nil in historical completions lacking a count.
	Answer                string `json:"answer,omitempty"`             // Bounded final/last nonempty assistant text, never tool chatter.
	Truncated             bool   `json:"answer_truncated,omitempty"`   // Answer is a prefix; inspect ResultEntry or the failure transcript for full text.
	Error                 string `json:"error,omitempty"`
	Warning               string `json:"warning,omitempty"`       // Failure/side-effect guidance, separate from the bounded answer.
	TranscriptID          string `json:"transcript_id,omitempty"` // Authoritative CAS objects, not part of the tool result.
	TranscriptJSONLID     string `json:"transcript_jsonl_id,omitempty"`
	TranscriptPath        string `json:"transcript_path,omitempty"`         // Published Markdown copy for tool callers.
	TranscriptJSONLPath   string `json:"transcript_jsonl_path,omitempty"`   // Exact companion records.
	TranscriptExportError string `json:"transcript_export_error,omitempty"` // Explicit export failure; paths are absent.
}

// FinishChildTurn commits the terminal turn state and its single semantic event
// together. It populates the durable tracked-file count on successful commit.
// Repeating completion is rejected rather than emitting another event.
func (s *Store) FinishChildTurn(session string, completion *ChildFinish) (int64, error) {
	finish := *completion
	if err := validateChildFinish(finish); err != nil {
		return 0, err
	}
	if finish.TranscriptPath != "" && filepath.Dir(finish.TranscriptPath) != filepath.Join(s.Root, "transcripts") {
		return 0, errors.New(prompts.HistoryChildTranscript)
	}
	finish.Type = "child_turn_finished"
	var entry int64
	err := s.transact(func(tx *sql.Tx) error {
		status := finish.Outcome
		if status == "cancelled" {
			status = "interrupted"
		}
		result, err := tx.Exec("UPDATE turns SET status=?,finished_ms=? WHERE id=? AND session_id=? AND actor_id=? AND status='running'", status, time.Now().UnixMilli(), finish.TurnID, session, finish.ChildID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf(prompts.HistoryChildTurnTerminal, finish.TurnID)
		}
		tracked, err := countChildTrackedFiles(tx, finish.ChildID, finish.TurnID)
		if err != nil {
			return err
		}
		finish.TrackedFileCount = &tracked
		b, err := json.Marshal(finish)
		if err != nil {
			return err
		}
		entry, err = appendTx(tx, session, finish.TurnID, finish.ChildID, "status", "", false, b, 0)
		return err
	})
	if err == nil {
		*completion = finish
	}
	return entry, err
}

// validateChildFinish requires the complete current write contract.
func validateChildFinish(finish ChildFinish) error {
	if err := validateChildFinishFields(finish, MaxChildAnswerBytes); err != nil {
		return err
	}
	return validateChildFinishState(finish)
}

func validateChildFinishState(finish ChildFinish) error {
	// A successful retained child can already be closed by an explicit-close
	// race. Every other completion closes the child.
	if finish.ContextState == "closed" || finish.ContextState == "idle" && finish.Persistent && finish.Outcome == "completed" {
		return nil
	}
	return errors.New(prompts.HistoryChildCompletionState)
}

func validateChildFinishFields(finish ChildFinish, answerLimit int) error {
	if finish.ChildID == "" || finish.TurnID == "" || finish.JobID == "" && finish.Outcome == "completed" {
		return errors.New(prompts.HistoryChildCompletionIDs)
	}
	if finish.Outcome != "completed" && finish.Outcome != "failed" && finish.Outcome != "cancelled" {
		return errors.New(prompts.HistoryChildCompletionOutcome)
	}
	if finish.ResultEntry < 0 {
		return errors.New(prompts.HistoryChildResultEntry)
	}
	if len(finish.Answer) > answerLimit || !utf8.ValidString(finish.Answer) {
		if answerLimit == MaxChildAnswerBytes {
			return errors.New(prompts.HistoryChildAnswer)
		}
		return errors.New(prompts.HistorySavedChildAnswer)
	}
	if len(finish.Label) > 1024 || !utf8.ValidString(finish.Label) {
		return errors.New(prompts.HistoryChildLabel)
	}
	if finish.TranscriptPath != "" || finish.TranscriptJSONLPath != "" || finish.TranscriptID != "" || finish.TranscriptJSONLID != "" {
		name, err := archive.Name(finish.TranscriptID, finish.TranscriptJSONLID)
		if err != nil || finish.TranscriptExportError != "" || filepath.Base(finish.TranscriptPath) != name || finish.TranscriptJSONLPath != finish.TranscriptPath+".jsonl" {
			return errors.New(prompts.HistoryChildTranscript)
		}
	}
	if finish.Outcome != "completed" && (finish.Answer != "" || finish.Truncated) && (finish.Warning == "" || finish.TranscriptPath == "" && finish.TranscriptExportError == "") {
		return errors.New(prompts.HistoryChildPartialAnswer)
	}
	return nil
}

// readChildFinish validates the supported saved format, including historical
// answer prefixes larger than today's write cap. Unknown fields and provenance
// belong to the raw record, not this typed inspection view.
func readChildFinish(body json.RawMessage) (ChildFinish, error) {
	var finish ChildFinish
	if err := json.Unmarshal(body, &finish); err != nil {
		return ChildFinish{}, err
	}
	if finish.Type != "child_turn_finished" {
		return ChildFinish{}, errors.New(prompts.HistoryChildCompletionType)
	}
	if err := validateChildFinishFields(finish, maxSavedChildAnswerBytes); err != nil {
		return ChildFinish{}, err
	}
	if finish.ContextState != "unknown" {
		if err := validateChildFinishState(finish); err != nil {
			return ChildFinish{}, err
		}
	}
	return finish, nil
}
