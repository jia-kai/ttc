package tool

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/llm"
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
	value = validProjectionUTF8(value)
	p := llm.ProjectOutput(selection, len(value), false)
	if p == nil {
		text.framedBlock(stream, value, "")
		return
	}
	if p.PreviewOmittedBytes > 0 || p.LostPrefixBytes > 0 || p.CleaningError != "" {
		text.section(stream + "_selection:")
		if p.PreviewOmittedBytes > 0 {
			fmt.Fprintf(text, "  preview_omitted_bytes: %d", p.PreviewOmittedBytes)
		}
		if p.HeadBytes > 0 {
			fmt.Fprintf(text, "  head_bytes: %d", p.HeadBytes)
		}
		if p.TailBytes > 0 {
			fmt.Fprintf(text, "  tail_bytes: %d", p.TailBytes)
		}
		if p.LostPrefixBytes > 0 {
			fmt.Fprintf(text, "  lost_prefix_bytes: %d", p.LostPrefixBytes)
		}
		text.rowString("cleaning_error", p.CleaningError)
	}
	format := prompts.BuiltinProjectionPreviewBytes
	if p.FilteredBytes != nil {
		format = prompts.BuiltinProjectionStreamBytes
	}
	text.framedBlock(stream, value, fmt.Sprintf(format, len(value), p.RawBytes))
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
			text.grepOrigin(job.Grep)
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

func (t *resultText) grepOrigin(g *jobs.GrepOrigin) {
	if g == nil {
		return
	}
	t.section("grep_origin:")
	fmt.Fprintf(t, "  source_job_id: %s  stream: %s  pattern: ", g.SourceJobID, g.Stream)
	t.quoted(g.Pattern)
	fmt.Fprintf(t, "  literal: %t  case_sensitive: %t\n  start_byte: %d  end_byte: %d  match_count: %d  truncated: %t",
		g.Literal, g.CaseSensitive, g.StartByte, g.EndByte, g.MatchCount, g.Truncated)
	t.rowString("record_error", g.RecordError)
}

func (t *resultText) jobPage(p Projection, running bool) {
	t.section(p.FieldsText("start_byte", "next_cursor", "total_bytes"))
	if more, ok := projectionField[bool](p, "has_more"); ok {
		if running && !more {
			t.section(prompts.BuiltinProjectionCaughtUp)
		} else {
			t.section(p.FieldsText("has_more"))
		}
	}
	t.section(p.FieldsText("truncated"))
	t.fieldBlock(p, "output")
}

func projectJobRead(p Projection) string {
	var text resultText
	text.section(p.FieldsText("job_id", "kind", "status", "exit_code", "cancellation_reason", "record_error", "stream"))
	origin, _ := projectionField[*jobs.GrepOrigin](p, "grep_origin")
	text.grepOrigin(origin)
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
	status, _ := projectionField[string](p, "status")
	if _, both := p.Fields["stdout"]; !both {
		text.jobPage(p, status == "running")
		return text.String()
	}
	for _, stream := range []string{"stdout", "stderr"} {
		if fields, ok := projectionField[map[string]json.RawMessage](p, stream); ok {
			page := Projection{Fields: fields}
			text.section(stream + ":")
			text.jobPage(page, status == "running")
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
