package tool

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/prompts"
)

// JobOutput is the in-process source mapping of a stream in a model projection.
type JobOutput struct {
	JobID, Stream, Text string
	Parts               []capture.Part
}

func (p Projection) track(job, stream, text string, parts []capture.Part) {
	if p.jobOutput != nil && len(parts) > 0 && text != "" && utf8.ValidString(text) {
		*p.jobOutput = append(*p.jobOutput, JobOutput{job, stream, text, parts})
	}
}

func projectShell(p Projection) string {
	var text resultText
	text.section(p.FieldsText("job_id", "kind", "status", "exit_code", "signal", "cancellation_reason", "background", "promoted", "timeout_seconds", "max_fg_wait_seconds", "record_dir", "record_error", "truncated"))
	appendSnapshotOutput(&text, p)
	return text.String()
}

func appendSnapshotOutput(text *resultText, p Projection) {
	if snapshot, ok := p.Value.(jobs.Snapshot); ok {
		appendStream := func(stream, value string, selection *capture.Selection) {
			appendCapturedStream(text, stream, value, selection)
			if snapshot.Background && selection != nil {
				p.track(snapshot.ID, stream, value, selection.Parts)
			}
		}
		appendStream("stdout", snapshot.Stdout, snapshot.StdoutSelection)
		appendStream("stderr", snapshot.Stderr, snapshot.StderrSelection)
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
		raw, _ := json.Marshal(selection)
		text.section(stream + "_selection: " + string(raw))
	}
	text.block(stream, value)
}

func projectJobList(p Projection) string {
	var text resultText
	if list, ok := projectionField[[]jobs.Metadata](p, "jobs"); ok {
		fmt.Fprintf(&text, "jobs: %d", len(list))
		text.section(p.FieldsText("omitted_count", "list_job_id"))
		for _, job := range list {
			fmt.Fprintf(&text, "\njob_id: %s  kind: %s  status: %s", job.ID, job.Kind, job.Status)
			text.rowString("label", job.Label)
			text.rowFlag("unread", job.Unread)
			if job.ExitCode != nil {
				fmt.Fprintf(&text, "  exit_code: %d", *job.ExitCode)
			}
			text.rowString("signal", job.Signal)
			text.rowString("cancellation_reason", job.CancellationReason)
			text.rowString("record_dir", job.RecordDir)
			text.rowString("record_error", job.RecordError)
			text.rowFlag("promoted", job.Promoted)
			text.rowFlag("read_only", job.ReadOnly)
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
			fmt.Fprintf(&text, "\nchild_id: %s  child_turn_id: %s  job_id: %s  child_state: %s  assignment_status: %s", child.ID, child.TurnID, child.JobID, child.ChildState, child.AssignmentStatus)
			text.rowString("label", child.Label)
			text.rowFlag("easy", child.Easy)
		}
	}
	return text.String()
}

func (t *resultText) rowFlag(key string, enabled bool) {
	if enabled {
		t.WriteString("  *" + key + "*")
	}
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
	if result, ok := p.Value.(*jobs.ReadResult); ok && result.Kind != "grep" {
		track := func(stream string, page *jobs.ReadPage) {
			if page != nil {
				p.track(result.JobID, stream, page.Output, page.Parts)
			}
		}
		track(result.Stream, result.ReadPage)
		track("stdout", result.Stdout)
		track("stderr", result.Stderr)
	}
	text.fieldBlock(p, "output")
	for _, stream := range []string{"stdout", "stderr"} {
		if fields, ok := projectionField[map[string]json.RawMessage](p, stream); ok {
			page := Projection{Fields: fields}
			text.section(stream + ":")
			text.section(page.FieldsText("start_byte", "next_cursor", "truncated"))
			text.fieldBlock(page, "output")
		}
	}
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
		w := Projection{Fields: watcherFields, jobOutput: p.jobOutput}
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
