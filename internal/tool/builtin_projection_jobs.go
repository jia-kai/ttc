package tool

import (
	"encoding/json"
	"fmt"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/prompts"
)

func projectShell(p Projection) string {
	var text resultText
	text.section(p.FieldsText("job_id", "kind", "status", "exit_code", "signal", "cancellation_reason", "background", "promoted", "timeout_seconds", "max_fg_wait_seconds", "record_dir", "record_error", "truncated"))
	appendSnapshotOutput(&text, p)
	return text.String()
}

func appendSnapshotOutput(text *resultText, p Projection) {
	if snapshot, ok := p.Value.(jobs.Snapshot); ok {
		appendCapturedStream(text, "stdout", snapshot.Stdout, snapshot.StdoutSelection)
		appendCapturedStream(text, "stderr", snapshot.Stderr, snapshot.StderrSelection)
		return
	}
	for _, stream := range []string{"stdout", "stderr"} {
		if value, ok := projectionField[string](p, stream); ok {
			selection, _ := projectionField[*capture.Selection](p, stream+"_selection")
			appendCapturedStream(text, stream, value, selection)
		}
	}
}

func appendCapturedStream(text *resultText, stream, value string, selection *capture.Selection) {
	// The ordinary complete, unchanged capture needs no redundant counters.
	// Keep source-byte accounting for gaps, retention loss, or cleaned output.
	if selection != nil && (selection.OmittedBytes != 0 || selection.CleaningError != "" || selection.TotalBytes != int64(len(validProjectionUTF8(value)))) {
		raw, _ := json.Marshal(selection) // This type contains only strings and integers.
		text.section(stream + "_selection: " + string(raw))
	}
	text.block(stream, value)
}

func projectJobList(p Projection) string {
	var text resultText
	if list, ok := projectionField[[]jobs.Metadata](p, "jobs"); ok {
		fmt.Fprintf(&text, "jobs: %d", len(list))
		for _, job := range list {
			fmt.Fprintf(&text, "\njob_id: %s  kind: %s  status: %s  label: ", job.ID, job.Kind, job.Status)
			text.quoted(job.Label)
			if job.ExitCode != nil {
				fmt.Fprintf(&text, "  exit_code: %d", *job.ExitCode)
			}
			text.rowString("signal", job.Signal)
			text.rowString("cancellation_reason", job.CancellationReason)
			text.rowString("record_dir", job.RecordDir)
			text.rowString("record_error", job.RecordError)
			if job.Promoted {
				text.WriteString("  promoted: true")
			}
			if job.ReadOnly {
				text.WriteString("  read_only: true")
			}
			if job.Grep != nil {
				raw, _ := json.Marshal(job.Grep) // This type contains only strings, integers, and booleans.
				text.section("grep_origin: " + string(raw))
			}
			if job.Command != "" {
				text.block("command", job.Command)
			}
		}
	}
	if children, ok := projectionField[[]ChildView](p, "children"); ok {
		text.section(fmt.Sprintf("children: %d", len(children)))
		for _, child := range children {
			fmt.Fprintf(&text, "\nchild_id: %s  child_turn_id: %s  job_id: %s  child_state: %s  assignment_status: %s  label: ", child.ID, child.TurnID, child.JobID, child.ChildState, child.AssignmentStatus)
			text.quoted(child.Label)
			if child.Easy {
				text.WriteString("  easy: true")
			}
		}
	}
	return text.String()
}

func (t *resultText) rowString(key, value string) {
	if value != "" {
		fmt.Fprintf(t, "  %s: ", key)
		t.quoted(value)
	}
}

func projectJobRead(p Projection) string {
	var text resultText
	text.section(p.FieldsText("job_id", "kind", "status", "exit_code", "stream", "start_byte", "next_cursor", "truncated", "record_error", "grep_origin"))
	text.fieldBlock(p, "output")
	return text.String()
}

func projectJobStop(p Projection) string {
	var text resultText
	text.section(p.FieldsText("job_id", "kind", "label", "status", "child_id", "child_turn_id", "child_state", "assignment_status", "easy"))
	if kind, _ := projectionField[string](p, "kind"); kind == "watch" {
		text.section(prompts.BuiltinProjectionWatchStop)
	}
	return text.String()
}

func projectTmuxRun(p Projection) string {
	var text resultText
	text.section(p.FieldsText("record_dir", "status", "job_id", "error"))
	switch status, _ := projectionField[string](p, "status"); status {
	case "launch_unknown", "launched_unobserved":
		text.section(prompts.BuiltinProjectionTmuxCheckRecords)
	}
	if watcherFields, ok := projectionField[map[string]json.RawMessage](p, "watcher"); ok {
		w := Projection{Fields: watcherFields}
		if values, ok := p.Value.(map[string]any); ok {
			w.Value = values["watcher"]
		}
		text.section("watcher:")
		text.section(w.FieldsText("kind", "status", "exit_code", "signal", "cancellation_reason", "record_error", "truncated"))
		appendSnapshotOutput(&text, w)
	}
	return text.String()
}

func projectTmuxRunStop(p Projection) string {
	var text resultText
	text.section(p.FieldsText("record_dir", "status"))
	if status, _ := projectionField[string](p, "status"); status == "signal_sent" {
		text.section(prompts.BuiltinProjectionTmuxSignalSent)
	}
	return text.String()
}
