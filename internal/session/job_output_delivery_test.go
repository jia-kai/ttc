package session

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

func launchID(launch jobs.Launch, err error) (string, error) {
	return launch.ID(), err
}

func TestJobReadBeforeNoticeAdmission(t *testing.T) {
	for _, stream := range []string{"stdout", "both"} {
		t.Run(stream, func(t *testing.T) {
			r, events := runtimeFixture(t, nil)
			seedRuntime(t, r, "monitor logs")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			out, diag := strings.Repeat("out", 100), strings.Repeat("err", 100)
			command := fmt.Sprintf("printf 'early\\n%s\\n'; printf '\\033[31m%s\\033[0m\\n' >&2; exit 7", out, diag)
			id, err := launchID(r.jobs().LaunchShell("main", jobs.ShellOptions{Command: command, Workdir: r.Workspace.Root, Timeout: time.Second, Strict: true, Background: true}))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.jobs().Wait(ctx, "main", id, nil); err != nil {
				t.Fatal(err)
			}
			// Wait joins the process; publication follows the exit.
			for receive(t, events).Kind != "job" {
			}
			// The exit is already queued; reading a tail must still affect its
			// projection, without mutating the durable source or tool result.
			full := pendingMainNotices(t, r)[0]
			args := fmt.Sprintf(`{"job_id":%q,"stream":%q,"tail_lines":1}`, id, stream)
			calls := []llm.ToolCall{{ID: "read", Name: "job_read", Arguments: []byte(args)}}
			turn, ids := batchIntents(t, r, "main", calls)
			records, err := r.runToolBatch(ctx, turn, "main", r.Tools, calls, ids, nil)
			if err != nil || !strings.Contains(records[0].ProjectedText(), out) {
				t.Fatal(records, err)
			}
			admitted, _, err := r.admitMain(ctx, turn, r.selection)
			if err != nil || len(admitted.NoticeEntries) != 1 {
				t.Fatal(err, admitted.NoticeEntries)
			}
			message := admitted.NoticeEntries[0].Message
			text, err := message.ModelContent()
			if err != nil || !strings.Contains(text, "early\n<<<ttc:\nkind: previously_delivered\nbytes: [6, 307]\n/>>>") || !strings.Contains(text, "exit_code: 7") || strings.Contains(text, out) || strings.Contains(text, diag) != (stream == "stdout") {
				t.Fatal(text, err)
			}
			if stream == "both" && !strings.Contains(text, "bytes: [0, 310]") {
				t.Fatal(text)
			}
			// Neither inline markers nor their byte ranges change the measured
			// stream sizes. Only stderr was filtered (nine ANSI bytes removed).
			if strings.Contains(text, "stdout_selection:") || !strings.Contains(text, "filtered_bytes: 301") || !strings.Contains(text, "raw_bytes: 310") {
				t.Fatal(text)
			}
			inspected, err := message.InspectionContent()
			if err != nil || strings.Contains(inspected, "previously_delivered") || !strings.Contains(inspected, out) || !strings.Contains(inspected, diag) {
				t.Fatal(inspected, err)
			}
			if raw, err := r.projectRuntimeNotice(full.EventSeq, 0); err != nil || raw.Content != full.Content || !strings.Contains(raw.Content, out) {
				t.Fatal(raw, err)
			}
			messages, err := r.Store.Messages(r.Current())
			if err != nil {
				t.Fatal(err)
			}
			for _, replay := range messages {
				if replay.Type == llm.TypeRuntimeNotification && replay.EventSeq == full.EventSeq {
					got, e := replay.ModelContent()
					if e != nil || got != text {
						t.Fatal(got, e)
					}
					return
				}
			}
			t.Fatal("missing replayed completion")
		})
	}
}

func TestDeliveredOutputOverlaps(t *testing.T) {
	text := strings.Repeat("x", 1000)
	page := func(job, stream string, start int64, text string) tool.JobOutput {
		return tool.JobOutput{JobID: job, Stream: stream, Text: text, Parts: []capture.Part{{Kind: capture.TextPart, SourceStart: start, SourceEnd: start + int64(len(text)), End: len(text)}}}
	}
	var seen deliveredOutput
	seen.remember(page("job", "stdout", 400, text[:250]))
	seen.remember(page("job", "stdout", 300, text[:200]))
	seen.remember(page("job", "stdout", 650, text[:50]))
	seen.remember(page("job", "stdout", 790, text[:500]))
	seen.remember(page("job", "stdout", 800, text[:200]))
	seen.remember(page("job", "stderr", 700, text))
	seen.remember(page("other", "stdout", 0, text))
	seen.remember(page("job", "stdout", 100, "different"+text[:150]))
	seen.remember(page("job", "stdout", 150, text[:30]))
	got := seen.overlaps(page("job", "stdout", 100, text))
	want := []llm.PayloadOmission{{Start: 200, End: 600, Bytes: [2]int64{300, 700}}, {Start: 690, End: 1000, Bytes: [2]int64{790, 1100}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestJobOutputPreviewProjection(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "run")
	pool := capture.NewPool(40000)
	stdout := pool.NewBuffer(19988)
	stdout.Write([]byte(strings.Repeat("a", 15904) + strings.Repeat("z", 4096)))
	selection, _ := capture.SelectOutput(stdout, pool.NewBuffer(1), capture.OutputOptions{})
	job := jobs.Snapshot{ID: "job", Kind: "shell", Background: true, Promoted: true, Status: "completed", Stdout: selection.Output, StdoutSelection: &selection}
	if err := r.queueNotification(jobExitContent(job)); err != nil {
		t.Fatal(err)
	}
	seq := pendingMainNotices(t, r)[0].EventSeq
	original, err := r.projectRuntimeNotice(seq, maxRuntimeNoticeBytes)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct{ Stdout string }
	if json.Unmarshal([]byte(original.Content), &payload) != nil || len(payload.Stdout) <= 4096 || len(payload.Stdout) >= 8192 {
		t.Fatal(original)
	}
	child := &childAssignment{queueTokenLimit: 2048, accepting: true}
	r.actorAssignments["main/child"] = child
	seen := r.actorOutputLocked("main/child")
	seen.remember(tool.JobOutput{JobID: job.ID, Stream: "stdout", Text: job.Stdout, Parts: selection.Parts})
	seen.rememberExit(job)
	if len(r.mainOutput.views) != 0 || len(child.output.views) != 2 {
		t.Fatal("actor isolation")
	}
	if err := child.runtimeNotices.enqueue(seq, noticeKind{}); err != nil {
		t.Fatal(err)
	}
	messages, _, err := r.childNoticeBatchLocked(child, false)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := messages[0].ModelContent()
	if err != nil || !strings.Contains(projected, "bytes: [12, 4108]") || !strings.Contains(projected, fmt.Sprintf("bytes: [15904, %d]", 15904+len(payload.Stdout)-4096)) || !strings.Contains(projected, "delivery_truncated: true") || strings.Contains(projected, "aaaaa") {
		t.Fatal(projected, err)
	}
	after, _, err := r.childNoticeBatchLocked(child, true)
	if err != nil || after[0].Content != original.Content {
		t.Fatal(after, err)
	}
}

func TestOutputEvidenceBoundsAndWithholding(t *testing.T) {
	var seen deliveredOutput
	view := tool.JobOutput{JobID: "job", Stream: "stdout", Text: strings.Repeat("界", 4000), Parts: []capture.Part{{Kind: capture.TextPart, SourceEnd: 12000, End: 12000}}}
	for range maxOutputViews + 5 {
		seen.remember(view)
	}
	if len(seen.views) == 0 || len(seen.views) > maxOutputViews || seen.bytes > maxDeliveredBytes {
		t.Fatal(len(seen.views), seen.bytes)
	}
	record := deliveryRecord(view.Text)
	record.JobOutput = []tool.JobOutput{view}
	withheld, delivery := testDelivery(t, &toolResultBudget{limit: 1}, record)
	if delivery.Overflow == nil || len(withheld.JobOutput) != 0 {
		t.Fatal("withheld output must not count as delivered")
	}
}

func TestEqualLengthCleanupDoesNotShiftOmission(t *testing.T) {
	// The escape disappears and four C1 bytes each expand by a byte.
	pool := capture.NewPool(4096)
	b := pool.NewBuffer(1024)
	b.Write([]byte("\x1b[0m" + strings.Repeat("A", 132) + strings.Repeat("\x80", 4)))
	page, err := b.ReadView("4", 128, true)
	if err != nil {
		t.Fatal(err)
	}
	exit, _ := capture.SelectOutput(b, pool.NewBuffer(1), capture.OutputOptions{})
	var seen deliveredOutput
	seen.remember(tool.JobOutput{JobID: "j", Stream: "stdout", Text: page.Output, Parts: page.Parts})
	got := seen.overlaps(tool.JobOutput{JobID: "j", Stream: "stdout", Text: exit.Output, Parts: exit.Parts})
	want := []llm.PayloadOmission{{Start: 0, End: 128, Bytes: [2]int64{4, 132}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got, exit.Parts)
	}
}
