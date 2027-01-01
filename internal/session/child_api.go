package session

import (
	"encoding/json"
	"fmt"

	"ttc/internal/history"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/prompts"
)

// childCompletionFields is the model-facing assignment contract. It deliberately
// does not embed history.ChildFinish: storage JSON is not an API definition.
type childCompletionFields struct {
	ChildID               string  `json:"child_id"`
	TurnID                string  `json:"child_turn_id"`
	JobID                 string  `json:"job_id"`
	AssignmentStatus      string  `json:"assignment_status"`
	ChildState            string  `json:"child_state,omitempty"` // Unknown migrated state is omitted, not inferred.
	ResultEntry           *int64  `json:"result_entry_id,omitempty"`
	TrackedFileCount      *int    `json:"tracked_file_count,omitempty"`
	Answer                *string `json:"answer,omitempty"` // Nil on launch; non-nil preserves an observed empty answer.
	Truncated             bool    `json:"answer_truncated,omitempty"`
	Error                 string  `json:"error,omitempty"`
	Warning               string  `json:"warning,omitempty"`
	TranscriptPath        string  `json:"transcript_path,omitempty"`
	TranscriptJSONLPath   string  `json:"transcript_jsonl_path,omitempty"`
	TranscriptExportError string  `json:"transcript_export_error,omitempty"`
}

// childNotification is the API envelope used for both live and recovered
// completions. Its fields are projected explicitly from the canonical record.
type childNotification struct {
	Type string `json:"type"`
	childCompletionFields
}

// childToolResult adds an explicit allowlist of execution metadata to the child
// API. New jobs.Snapshot fields cannot leak into this response automatically.
// Captured stderr remains inspector/job_read data, never an automatic handoff.
type childToolResult struct {
	ChildID          string `json:"child_id"`
	TurnID           string `json:"child_turn_id"`
	JobID            string `json:"job_id"`
	AssignmentStatus string `json:"assignment_status"`
	ChildState       string `json:"child_state"`
	Kind             string `json:"kind"`
	Owner            string `json:"owner_actor_id"`
	Independent      bool   `json:"independent"`
	Easy             bool   `json:"easy"`
	StartedAt        string `json:"started_at"`
	FinishedAt       string `json:"finished_at,omitempty"`
	ExitCode         *int   `json:"exit_code,omitempty"`
	Signal           string `json:"signal,omitempty"`
}

func childCompletionAPI(record history.ChildFinish) childCompletionFields {
	state := record.ContextState
	if state == "unknown" {
		state = ""
	}
	return childCompletionFields{
		ChildID: record.ChildID, TurnID: record.TurnID, JobID: record.JobID,
		AssignmentStatus: record.Outcome, ChildState: state,
		ResultEntry: &record.ResultEntry, TrackedFileCount: record.TrackedFileCount, Answer: &record.Answer, Truncated: record.Truncated,
		Error: record.Error, Warning: record.Warning,
		TranscriptPath: record.TranscriptPath, TranscriptJSONLPath: record.TranscriptJSONLPath,
		TranscriptExportError: record.TranscriptExportError,
	}
}

func childCompletionNotification(record history.ChildFinish) childNotification {
	return childNotification{Type: "child_turn_finished", childCompletionFields: childCompletionAPI(record)}
}

func (r *Runtime) childResult(child *codingChild, assignment *childAssignment, view jobs.Snapshot) childToolResult {
	r.coordinator.childMu.Lock()
	defer r.coordinator.childMu.Unlock()
	result := childToolResult{
		ChildID: child.id, TurnID: assignment.turn, JobID: view.ID,
		AssignmentStatus: view.Status, ChildState: child.state,
		Kind: view.Kind, Owner: view.Owner, Independent: child.independent, Easy: child.easy,
		StartedAt: view.StartedAt, FinishedAt: view.FinishedAt, Signal: view.Signal,
	}
	if view.ExitCode != nil {
		code := *view.ExitCode
		result.ExitCode = &code
	}
	if finish := assignment.completion; finish.Outcome != "" {
		// Completion belongs to this assignment even if the context was resumed.
		result.AssignmentStatus, result.ChildState = finish.Outcome, finish.ContextState
	}
	return result
}

// notificationDeliveryMessage is the history-to-model boundary. History owns
// source identity and canonical data; session owns the delivery API schema.
func notificationDeliveryMessage(delivery history.NotificationDelivery) (llm.Message, error) {
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(delivery.Body, &header); err != nil {
		return llm.Message{}, fmt.Errorf(prompts.SessionRecoveredNotificationProjection, delivery.Source.EventSeq, err)
	}
	body := delivery.Body
	if header.Type == "child_turn_finished" {
		var record history.ChildFinish
		if err := json.Unmarshal(body, &record); err != nil {
			return llm.Message{}, fmt.Errorf(prompts.SessionRecoveredNotificationProjection, delivery.Source.EventSeq, err)
		}
		var err error
		body, err = json.Marshal(childCompletionNotification(record))
		if err != nil {
			return llm.Message{}, fmt.Errorf(prompts.SessionRecoveredNotificationProjection, delivery.Source.EventSeq, err)
		}
	}
	return llm.Message{Type: llm.TypeRuntimeNotification, EventSeq: delivery.Source.EventSeq, Content: eventContent(string(body), delivery.Source.EventSeq, delivery.Source.RecoveredFrom)}, nil
}
