package session

import (
	"encoding/json"

	"ttc/internal/capture"
	"ttc/internal/jobs"
)

// jobExitContent carries the immutable completion selection rather than forcing
// a second read for modest results. Labels support human-readable notification
// references; the exact job ID remains available for follow-up tools.
func jobExitContent(v jobs.Snapshot) string {
	var stderr *string
	if v.Kind == "subagent" {
		// Assignment completion is the authoritative child handoff. Even a
		// mistakenly routed generic completion must not expose diagnostics.
		v.StderrSelection = nil
		v.Truncated = v.StdoutTruncated
		if v.StdoutSelection != nil {
			v.Truncated = v.StdoutSelection.OmittedBytes > 0 || v.StdoutSelection.CleaningError != ""
		}
	} else {
		stderr = &v.Stderr
	}
	body := struct {
		Type               string             `json:"type"`
		ID                 string             `json:"job_id"`
		Kind               string             `json:"kind"`
		Label              string             `json:"label,omitempty"`
		Status             string             `json:"status"`
		RecordDir          string             `json:"record_dir,omitempty"`
		RecordError        string             `json:"record_error,omitempty"`
		Stdout             string             `json:"stdout"`
		Stderr             *string            `json:"stderr,omitempty"`
		ExitCode           *int               `json:"exit_code,omitempty"`
		Signal             string             `json:"signal,omitempty"`
		CancellationReason string             `json:"cancellation_reason,omitempty"`
		Truncated          bool               `json:"truncated"`
		StdoutSelection    *capture.Selection `json:"stdout_selection,omitempty"`
		StderrSelection    *capture.Selection `json:"stderr_selection,omitempty"`
	}{
		Type: "job_exit", ID: v.ID, Kind: v.Kind, Label: v.ReferenceLabel(), Status: v.Status,
		RecordDir: v.RecordDir, RecordError: v.RecordError, Stdout: v.Stdout, Stderr: stderr,
		ExitCode: v.ExitCode, Signal: v.Signal, CancellationReason: v.CancellationReason, Truncated: v.Truncated,
		StdoutSelection: v.StdoutSelection, StderrSelection: v.StderrSelection,
	}
	encoded, _ := json.Marshal(body) // Contains only strings, integers and fixed structs.
	return string(encoded)
}
