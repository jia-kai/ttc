package tool

import (
	"encoding/json"
	"fmt"
	"strings"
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
	snapshot, typed := p.Value.(jobs.Snapshot)
	if !typed {
		snapshot.Stdout, _ = projectionField[string](p, "stdout")
		snapshot.Stderr, _ = projectionField[string](p, "stderr")
		snapshot.StdoutSelection, _ = projectionField[*capture.Selection](p, "stdout_selection")
		snapshot.StderrSelection, _ = projectionField[*capture.Selection](p, "stderr_selection")
	}
	var text resultText
	text.section(p.FieldsText("job_id"))
	if kind, _ := projectionField[string](p, "kind"); kind != "shell" {
		text.section(p.FieldsText("kind"))
	}
	text.section(p.FieldsText("status"))
	if out, errOut := snapshot.StdoutSelection.Truncated(), snapshot.StderrSelection.Truncated(); out || errOut {
		if out {
			text.WriteString(prompts.BuiltinProjectionStdoutTruncated)
		}
		if errOut {
			text.WriteString(prompts.BuiltinProjectionStderrTruncated)
		}
	} else if truncated, _ := projectionField[bool](p, "truncated"); truncated {
		text.WriteString(prompts.BuiltinProjectionTruncated) // No stream provenance.
	} else if p.hasReceipt && len(p.Fields["record_error"]) == 0 {
		text.WriteString(prompts.BuiltinProjectionMarkedRead)
	}
	if promoted, _ := projectionField[bool](p, "promoted"); promoted {
		text.rowFlag(prompts.BuiltinProjectionPromoted, true)
	} else if background, _ := projectionField[bool](p, "background"); background {
		text.rowFlag("background", true)
	}
	text.section(p.FieldsText("exit_code", "signal", "cancellation_reason", "record_dir", "record_error"))
	appendStream := func(stream, value string, selection *capture.Selection) {
		appendCapturedStream(&text, stream, value, selection)
		if snapshot.Background && selection != nil {
			p.track(snapshot.ID, stream, value, selection.Parts)
		}
	}
	appendStream("stdout", snapshot.Stdout, snapshot.StdoutSelection)
	appendStream("stderr", snapshot.Stderr, snapshot.StderrSelection)
	return text.String()
}

func appendCapturedStream(text *resultText, stream, value string, selection *capture.Selection) {
	value = validProjectionUTF8(value)
	p := llm.ProjectOutput(selection, len(value), false)
	if p == nil {
		if value != "" {
			text.framedBlock(stream, value, "")
		}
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
			if job.Kind == "subagent" {
				text.rowString("child_id", job.Owner)
			} else if !(job.Kind == "shell" && job.Label == prompts.JobLabelShell || job.Kind == "lsp" && job.Label == prompts.JobLabelLSP) {
				text.rowString("label", job.Label)
			}
			text.rowFlag("unread", job.Unread)
			if job.ExitCode != nil {
				fmt.Fprintf(&text, "  exit_code: %d", *job.ExitCode)
			}
			text.rowString("signal", job.Signal)
			text.rowString("cancellation_reason", job.CancellationReason)
			text.rowString("record_dir", job.RecordDir)
			text.rowString("record_error", job.RecordError)
			text.rowFlag(prompts.BuiltinProjectionPromoted, job.Promoted)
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
			text.rowFlag("independent", child.Independent)
			text.rowFlag("easy", child.Easy)
		}
	}
	if siblings, ok := projectionField[[]string](p, "siblings"); ok {
		text.section(fmt.Sprintf("siblings: %d", len(siblings)))
		if len(siblings) > 0 {
			text.WriteString("  " + strings.Join(siblings, ", "))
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
	fmt.Fprintf(t, "  literal: %t  case_sensitive: %t\n  start_byte: %d  end_byte: %d  match_count: %d",
		g.Literal, g.CaseSensitive, g.StartByte, g.EndByte, g.MatchCount)
	t.rowFlag(g.Stream+"_truncated", g.Truncated)
	t.rowString("record_error", g.RecordError)
}

func (t *resultText) jobPage(p Projection, stream string, running, sourceOnly bool) {
	page := p.joinFields("  ", "start_byte", "next_cursor", "total_bytes")
	more := p.FieldsText("has_more")
	if running && string(p.Fields["has_more"]) == "false" {
		more = prompts.BuiltinProjectionCaughtUp
	}
	if page != "" && more != "" {
		page += "  "
	}
	t.section(page + more)
	truncated, _ := projectionField[bool](p, "truncated")
	t.rowFlag(stream+"_truncated", truncated && !sourceOnly)
	if value, _ := projectionField[string](p, "output"); value != "" {
		t.block("output", value)
	}
}

func projectJobRead(p Projection) string {
	var text resultText
	text.section(p.FieldsText("job_id", "kind", "status", "exit_code", "cancellation_reason", "record_error", "stream"))
	origin, _ := projectionField[*jobs.GrepOrigin](p, "grep_origin")
	text.grepOrigin(origin)
	result, _ := p.Value.(*jobs.ReadResult)
	if result != nil && result.Kind != "grep" {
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
	// The first page inherits grep source loss already shown on grep_origin.
	sourceOnly := origin != nil && origin.Truncated && (result == nil || !result.GrepPageTruncated)
	if _, both := p.Fields["stdout"]; !both {
		stream, _ := projectionField[string](p, "stream")
		text.jobPage(p, stream, status == "running", sourceOnly)
		return text.String()
	}
	for _, stream := range []string{"stdout", "stderr"} {
		if fields, ok := projectionField[map[string]json.RawMessage](p, stream); ok {
			page := Projection{Fields: fields}
			text.section(stream + ":")
			text.jobPage(page, stream, status == "running", sourceOnly && stream == "stdout")
		}
	}
	return text.String()
}

func projectJobStop(p Projection) string {
	var text resultText
	text.section(p.FieldsText("job_id", "kind", "label", "status", "child_id", "child_turn_id", "child_state", "assignment_status", "easy", "independent"))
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
		delete(watcherFields, "job_id") // Already shown with the launch status.
		delete(watcherFields, "record_dir")
		text.section("watcher:")
		text.section(projectShell(w))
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
