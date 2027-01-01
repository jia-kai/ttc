package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

func TestDeliveredRead(t *testing.T) {
	for _, options := range []string{`"limit_bytes":1`, `"tail_lines":0`, `"cursor":"eof:0:bytes"`, `"cursor":"1"`, `"stream":"stderr"`, `"grep":"x","limit_bytes":1`} {
		t.Run(options, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			launch, err := r.jobs().StartTask("main", jobs.TaskOptions{Kind: "fixture"}, func(_ context.Context, stdout, _ io.Writer) (jobs.TaskResult, error) {
				_, err := io.WriteString(stdout, "x\x1b[0m")
				return jobs.TaskResult{}, err
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := launch.Wait(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			args := fmt.Sprintf(`{"job_id":%q,%s}`, launch.ID(), options)
			record := r.Tools.Invoke(t.Context(), tool.Execution{Actor: "main"}, "job_read", []byte(args))
			var page jobs.ReadResult
			if json.Unmarshal(record.Result, &page) != nil || page.JobID == "" || page.JobID != launch.ID() && page.Kind != "grep" {
				t.Fatal(string(record.Result))
			}
			unread := func() int {
				t.Helper()
				rows, err := r.jobs().ListMetadata("main", jobs.ListOptions{State: "unread"})
				if err != nil {
					t.Fatal(err)
				}
				return len(rows)
			}
			want := 1
			if page.Kind == "grep" {
				want++
			}
			if got := unread(); got != want {
				t.Fatalf("before delivery: %d unread, want %d", got, want)
			}
			r.jobs().Acknowledge("main", record.JobReceipt)
			if got := unread(); got != 0 {
				t.Fatalf("after delivery: %d unread", got)
			}
		})
	}
}

func TestJobAcknowledgementBothContinuations(t *testing.T) {
	for _, order := range [][2]string{{"stdout", "stderr"}, {"stderr", "stdout"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			id, err := startTaskID(r.jobs(), "main", jobs.TaskOptions{Kind: "fixture"}, func(_ context.Context, stdout, stderr io.Writer) (jobs.TaskResult, error) {
				if _, err := io.WriteString(stdout, "abcd"); err != nil {
					return jobs.TaskResult{}, err
				}
				_, err := io.WriteString(stderr, "1234")
				return jobs.TaskResult{}, err
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.jobs().Wait(t.Context(), "main", id, nil); err != nil {
				t.Fatal(err)
			}
			ageFinishedJobs(t, r)
			read := func(options string) *jobs.ReadResult {
				t.Helper()
				args := fmt.Sprintf(`{"job_id":%q,%s}`, id, options)
				record := r.Tools.Invoke(t.Context(), tool.Execution{Actor: "main"}, "job_read", []byte(args))
				var page jobs.ReadResult
				if json.Unmarshal(record.Result, &page) != nil || page.JobID != id {
					t.Fatalf("read %s: %s", args, record.Result)
				}
				r.jobs().Acknowledge("main", record.JobReceipt)
				return &page
			}
			both := read(`"stream":"both","limit_bytes":4`)
			if both.Stdout.NextCursor == nil || both.Stderr.NextCursor == nil {
				t.Fatal("expected both streams to have continuations")
			}
			if _, err := r.jobs().View("main", id); err == nil {
				t.Fatal("first partial page did not release aged metadata")
			}
			// Both output cursors remain usable after the metadata expires.
			cursors := map[string]*int64{"stdout": both.Stdout.NextCursor, "stderr": both.Stderr.NextCursor}
			for _, stream := range order {
				page := read(fmt.Sprintf(`"stream":%q,"cursor":%d`, stream, *cursors[stream]))
				if page.NextCursor != nil || page.Output == "" {
					t.Fatalf("expected final %s page, got %+v", stream, page.ReadPage)
				}
			}
		})
	}
}

func ageFinishedJobs(t *testing.T, r *Runtime) {
	t.Helper()
	// Age every handle past the retention window without delivering notices.
	for range 64 {
		id, err := startTaskID(r.jobs(), "main", jobs.TaskOptions{Kind: "fixture"}, func(context.Context, io.Writer, io.Writer) (jobs.TaskResult, error) {
			return jobs.TaskResult{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.jobs().Wait(t.Context(), "main", id, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJobAcknowledgementDeliveryBoundaries(t *testing.T) {
	r, events := runtimeFixture(t, []llm.ScriptResponse{{Calls: []llm.ToolCall{finishCall("child answer")}}})
	calls := []llm.ToolCall{
		{ID: "foreground", Name: "shell", Arguments: []byte(`{"command":"printf visible"}`)},
		{ID: "background", Name: "shell", Arguments: []byte(`{"command":"printf pending","background":true}`)},
		{ID: "clipped", Name: "shell", Arguments: []byte(`{"command":"printf hidden","output_bytes":1}`)},
		{ID: "child", Name: "subagent", Arguments: []byte(`{"action":"new","id":"sub:helper","assignment":"report"}`)},
		{ID: "partial", Name: "shell", Arguments: []byte(`{"command":"printf partial","background":true,"output_bytes":1}`)},
	}
	turn, ids := batchIntents(t, r, "main", calls)
	records, err := r.runToolBatch(t.Context(), turn, "main", r.Tools, calls, ids, nil)
	if err != nil {
		t.Fatal(err)
	}
	results := make([]jobs.Snapshot, len(records))
	for i, record := range records {
		if err := json.Unmarshal(record.Result, &results[i]); err != nil || results[i].ID == "" {
			t.Fatal(string(record.Result), err)
		}
		if calls[i].Name == "shell" {
			text := record.ProjectedText()
			if strings.Contains(text, "already_marked_read") != (i == 0) || strings.Contains(text, ", stdout_truncated") != results[i].Truncated {
				t.Fatalf("%s: %s", calls[i].ID, text)
			}
		}
	}
	if got, want := records[0].ProjectedText(), "job_id: "+results[0].ID+"\nstatus: completed, already_marked_read\nexit_code: 0\nstdout (7 bytes):\nvisible"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, i := range []int{1, 3, 4} {
		job, err := r.jobs().Wait(t.Context(), "main", results[i].ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		if i == 3 && (job.Status != "completed" || job.Stdout != "child answer" || job.Stderr != "") {
			t.Fatalf("child job is not covered by its answer: %+v", job)
		}
	}
	for {
		r.orderMu.Lock()
		pending := len(pendingMainNotices(t, r))
		r.orderMu.Unlock()
		if pending >= 3 {
			break
		}
		receive(t, events)
	}
	ageFinishedJobs(t, r)
	check := func(index int, retained bool) {
		t.Helper()
		_, err := r.jobs().View("main", results[index].ID)
		if (err == nil) != retained {
			t.Fatalf("%s: want retained=%t, err=%v", calls[index].ID, retained, err)
		}
	}
	check(0, false)
	check(1, true)
	check(2, true)
	check(3, true)
	if len(pendingMainNotices(t, r)) != 3 {
		t.Fatal("missing queued completion")
	}
	check(1, true) // projection for inspection or compaction is not admission
	small := r.selection
	small.Model.Budget.ContextLimit = 1
	if _, _, err := r.admitMain(t.Context(), turn, small); !errors.Is(err, errNeedsCompaction) {
		t.Fatalf("oversized admission: %v", err)
	}
	check(1, true) // Previewing the reminder must not acknowledge the notice.
	request, err := (&mainAgentContext{runtime: r, turn: turn}).admit(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	check(1, false)
	check(3, false)
	check(2, true)
	check(4, true)
	checkJobReminderCount(t, request.Messages, 1, results[4].ID)
	seen := 0
	for _, m := range request.Messages {
		if n := decodeNoticeDelivery(m); n.Type == "job_exit" {
			seen++
			text, err := m.ModelContent()
			if err != nil || strings.Contains(text, "already_marked_read: true") != (n.JobID == results[1].ID) {
				t.Fatalf("completion marker: %s, %v", text, err)
			}
		}
		if m.Type == llm.TypeRuntimeInstruction && strings.Contains(m.Content, results[1].ID) {
			t.Fatalf("reminder includes job evicted by this admission: %s", m.Content)
		}
	}
	if seen != 2 {
		t.Fatalf("got %d completion notices, want 2", seen)
	}
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}

	// Both actors receive the full result, but only the owner releases the job.
	read := []llm.ToolCall{{ID: "page", Name: "job_read", Arguments: []byte(fmt.Sprintf(`{"job_id":%q}`, results[2].ID))}}
	const reader = "sub:reader"
	r.jobs().AddReadGrants(reader, []string{results[2].ID})
	for _, actor := range []string{reader, "main"} {
		turn, ids := batchIntents(t, r, actor, read)
		records, err := r.runToolBatch(t.Context(), turn, actor, r.Tools, read, ids, nil)
		if err != nil {
			t.Fatal(err)
		}
		var page jobs.ReadResult
		if json.Unmarshal(records[0].Result, &page) != nil || page.ReadPage == nil || page.Output != "hidden" || page.NextCursor != nil {
			t.Fatalf("%s: expected complete read, got %s", actor, records[0].Result)
		}
		check(2, actor == reader)
		if err := r.Store.FinishTurn(turn, "completed"); err != nil {
			t.Fatal(err)
		}
	}
}
