package session

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

func TestJobExitCancellationReason(t *testing.T) {
	for _, reason := range []string{"execution_deadline", "explicit_stop", ""} {
		content := jobExitContent(jobs.Snapshot{ID: "j", Kind: "shell", Status: "cancelled", Signal: "killed", CancellationReason: reason})
		message := llm.Message{Type: llm.TypeRuntimeNotification, Content: content}
		text, err := message.ModelContent()
		if err != nil || !strings.Contains(text, "signal: killed") || strings.Contains(text, "cancellation_reason: "+reason) != (reason != "") {
			t.Fatal(content, text, err)
		}
	}
}

func TestGenericChildJobExitCannotExposeDiagnostics(t *testing.T) {
	var value map[string]any
	err := json.Unmarshal([]byte(jobExitContent(jobs.Snapshot{
		ID: "child-job", Kind: "subagent", Status: "failed", Stdout: "partial evidence",
		Stderr: "PRIVATE_STDERR_SENTINEL", Truncated: true,
		StderrSelection: &capture.Selection{OmittedBytes: 12, CleaningError: "PRIVATE_STDERR_SENTINEL"},
	})), &value)
	if err != nil {
		t.Fatal(err)
	}
	object := requireNoChildDiagnostics(t, value)
	if string(object["truncated"]) != "false" || string(object["status"]) != `"failed"` || string(object["stdout"]) != `"partial evidence"` {
		t.Fatal("suppression lost delivered evidence or retained stderr truncation", object)
	}
}

func TestBackgroundCompletionDeliversSelectedOutputAndExitCode(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Observe the background command")
	record := r.Tools.Invoke(context.Background(), tool.Execution{Actor: "main"}, "shell", []byte(`{"command":"printf 'begin-middle-end'; printf 'error' >&2; exit 7","record_dir":"run","background":true,"output_mode":"head_tail","output_bytes":10}`))
	var launch struct {
		OK bool   `json:"ok"`
		ID string `json:"job_id"`
	}
	if err := json.Unmarshal(record.Result, &launch); err != nil || !launch.OK {
		t.Fatal(string(record.Result), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	final, err := r.jobs().Wait(ctx, "main", launch.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	var content string
	for content == "" {
		r.orderMu.Lock()
		for _, notice := range pendingMainNotices(t, r) {
			var body struct {
				ID string `json:"job_id"`
			}
			if json.Unmarshal([]byte(notice.Content), &body) == nil && body.ID == launch.ID {
				content = notice.Content
			}
		}
		r.orderMu.Unlock()
		if content != "" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("completion notification missing")
		case <-time.After(time.Millisecond):
		}
	}
	var body struct {
		Type            string `json:"type"`
		RecordDir       string `json:"record_dir"`
		Stdout          string `json:"stdout"`
		Stderr          string `json:"stderr"`
		ExitCode        int    `json:"exit_code"`
		Truncated       bool   `json:"truncated"`
		StdoutSelection struct {
			Omitted int `json:"omitted_bytes"`
		} `json:"stdout_selection"`
	}
	if err := json.Unmarshal([]byte(content), &body); err != nil {
		t.Fatal(err)
	}
	if body.Type != "job_exit" || body.RecordDir != filepath.Join(r.Workspace.Root, "run") || body.Stdout != final.Stdout || body.Stderr != final.Stderr || body.ExitCode != 7 || !body.Truncated || body.StdoutSelection.Omitted == 0 {
		t.Fatalf("completion did not deliver exact selected outcome: %s", content)
	}
}
