package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ttc/internal/capture"
	"ttc/internal/jobs"
)

func TestShellDeliveryTracksOnlyBackgroundPreviews(t *testing.T) {
	pool := capture.NewPool(1024)
	out := pool.NewBuffer(512)
	out.Write([]byte("\x1b[31mred\x1b[0m"))
	s, _ := capture.SelectOutput(out, pool.NewBuffer(512), capture.OutputOptions{})
	job := jobs.Snapshot{ID: "job", Stdout: s.Output, StdoutSelection: &s}
	for _, state := range []string{"foreground", "background", "promoted"} {
		job.Background, job.Promoted = state != "foreground", state == "promoted"
		var views []JobOutput
		text := projectShell(Projection{Value: job, jobOutput: &views})
		if !strings.Contains(text, "red") || (!job.Background && len(views) != 0) {
			t.Fatal(state, text, views)
		}
		if job.Background && (len(views) != 1 || views[0].Text != "red" || len(views[0].Parts) != 3 || views[0].Parts[1].SourceStart != 5) {
			t.Fatal(state, views)
		}
	}
}

func TestJobReadBothToolAndInspector(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	started := invoke(t, r, w, x, req, "shell", `{"command":"printf 'old\\nalpha'; printf 'skip\\nbeta' >&2"}`)
	var job jobs.Snapshot
	if err := json.Unmarshal(started.Result, &job); err != nil || job.Status != "completed" {
		t.Fatal(string(started.Result), err)
	}
	read := func(options string) Record {
		return invoke(t, r, w, x, req, "job_read", `{"job_id":"`+job.ID+`",`+options+`}`)
	}
	record := read(`"stream":"both","tail_lines":1,"limit_bytes":7`)
	ok(t, record)
	filtered := read(`"grep":"alpha"`)
	ok(t, filtered)
	if len(filtered.JobOutput) != 0 {
		t.Fatal("grep results must not count as original stream bytes")
	}
	var result map[string]any
	if err := json.Unmarshal(record.Result, &result); err != nil {
		t.Fatal(err)
	}
	if _, flat := result["output"]; flat || result["stdout"].(map[string]any)["next_cursor"] != 8.0 || result["stderr"].(map[string]any)["next_cursor"] != 8.0 {
		t.Fatal(result)
	}
	if record.ModelText == nil || len(record.JobOutput) != 2 {
		t.Fatal("missing model projection")
	}
	for _, want := range []string{
		"stdout:\nstart_byte: 4  next_cursor: 8  total_bytes: 9  has_more: true\noutput (4 bytes):\nalph",
		"stderr:\nstart_byte: 5  next_cursor: 8  total_bytes: 9  has_more: true\noutput (3 bytes):\nbet",
	} {
		if !strings.Contains(*record.ModelText, want) {
			t.Fatalf("model text: %s", *record.ModelText)
		}
	}
	for _, want := range []string{"**Stdout:**", "**Stderr:**", "alph", "bet"} {
		if !strings.Contains(record.Markdown.Detail, want) {
			t.Fatal(record.Markdown.Detail)
		}
	}
	for _, bad := range []string{`"stream":"unknown"`, `"tail_lines":-1`, `"tail_lines":0,"grep":"a"`, `"tail_lines":1,"cursor":"0"`, `"stream":"both","grep":"a"`, `"stream":"both","cursor":"0"`} {
		if record := read(bad); !strings.Contains(string(record.Result), `"invalid_input"`) {
			t.Fatal(bad, string(record.Result))
		}
	}
}

func TestJobReadEOFOvershootDoesNotReportLoss(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	started := invoke(t, r, w, x, req, "shell", `{"command":"printf 'short\\n'"}`)
	var job jobs.Snapshot
	if err := json.Unmarshal(started.Result, &job); err != nil || job.Status != "completed" {
		t.Fatal(string(started.Result), err)
	}
	args, err := json.Marshal(map[string]any{"job_id": job.ID, "cursor": "eof:-100:bytes"})
	if err != nil {
		t.Fatal(err)
	}
	record := invoke(t, r, w, x, req, "job_read", string(args))
	var result struct {
		OK        bool   `json:"ok"`
		Output    string `json:"output"`
		Next      *int64 `json:"next_cursor"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(record.Result, &result); err != nil || !result.OK || result.Output != "short\n" || result.Next != nil || result.Truncated {
		t.Fatal(string(record.Result), err)
	}
}

func TestJobReadCursorInputs(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	started := invoke(t, r, w, x, req, "shell", `{"command":"printf 'abc🐟def'"}`)
	var job jobs.Snapshot
	if err := json.Unmarshal(started.Result, &job); err != nil || job.Status != "completed" {
		t.Fatal(string(started.Result), err)
	}
	read := func(cursor string) Record {
		return invoke(t, r, w, x, req, "job_read", `{"job_id":"`+job.ID+`","limit_bytes":4,"cursor":`+cursor+`}`)
	}
	for _, cursor := range []string{`3`, `"3"`, `"eof:-7:bytes"`} {
		record := read(cursor)
		ok(t, record)
		if !strings.Contains(record.ProjectedText(), "next_cursor: 7  total_bytes: 10  has_more: true") || !strings.Contains(record.ProjectedText(), "🐟") {
			t.Fatal(cursor, record.ProjectedText())
		}
	}
	for _, bad := range []string{`false`, `3.1`, `-1`, `[]`, `9223372036854775808`} {
		if got := read(bad).ProjectedText(); !strings.Contains(got, "invalid_input") || !strings.Contains(got, "cursor") || strings.Contains(got, "unmarshal") {
			t.Fatal(bad, got)
		}
	}
	var cursor jobCursor
	if err := json.Unmarshal([]byte(`9007199254740993`), &cursor); err != nil || cursor != "9007199254740993" {
		t.Fatal(cursor, err)
	}
}

func TestJobReadModelStates(t *testing.T) {
	for _, tc := range []struct{ result, want string }{
		{`{"status":"running","stdout":{"has_more":false},"stderr":{"has_more":true}}`, "stdout:\nhas_more: not_yet(job_running)\nstderr:\nhas_more: true"},
		{`{"status":"cancelled","cancellation_reason":"execution_deadline","has_more":false}`, "cancellation_reason: execution_deadline\nhas_more: false"},
		{`{"status":"completed","stdout":{"has_more":false,"truncated":true},"stderr":{"has_more":true,"truncated":true}}`, "stdout:\nhas_more: false  *stdout_truncated*\nstderr:\nhas_more: true  *stderr_truncated*"},
	} {
		var p Projection
		if err := json.Unmarshal([]byte(tc.result), &p.Fields); err != nil {
			t.Fatal(err)
		}
		if got := projectJobRead(p); !strings.Contains(got, tc.want) {
			t.Fatal(got)
		}
	}
}

func TestGrepSourceAndPageLoss(t *testing.T) {
	p := projectionFixture(t, `{"kind":"grep","stream":"stdout","grep_origin":{"stream":"stderr","truncated":true},"truncated":true,"has_more":false}`)
	result := &jobs.ReadResult{Kind: "grep"}
	p.Value = result
	assertProjection(t, projectJobRead(p), []string{"*stderr_truncated*"}, []string{"*stdout_truncated*"})
	result.GrepPageTruncated = true
	assertProjection(t, projectJobRead(p), []string{"*stderr_truncated*", "has_more: false  *stdout_truncated*"}, nil)
}
