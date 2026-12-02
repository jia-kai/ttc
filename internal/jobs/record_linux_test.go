package jobs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ttc/internal/capture"
	"ttc/internal/runlog"
)

func TestRecordedShellReadsBeyondCaptureAndRetainsExitStatus(t *testing.T) {
	m := New(context.Background(), nil)
	defer m.Close()
	root := t.TempDir()
	dir := filepath.Join(root, "run")
	// Force stdout to exceed the per-stream ring. The first line must still
	// be readable through the job, not just by opening the file independently.
	cmd := `printf 'start\n'; head -c 34603008 /dev/zero; printf 'end\n'; printf 'diagnostic\n' >&2; exit 7`
	id, err := m.StartRecorded("main", cmd, root, dir, 15*time.Second, true, false, capture.OutputOptions{Mode: "head_tail", Bytes: 64}, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	result, err := m.Wait(ctx, "main", id, nil)
	if err != nil || result.RecordDir != dir || result.RecordError != "" || result.ExitCode == nil || *result.ExitCode != 7 || !result.Truncated {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if !strings.HasPrefix(result.Stdout, "start\n") || !strings.HasSuffix(result.Stdout, "end\n") || result.StdoutSelection == nil || result.StdoutSelection.LostPrefixBytes != 0 {
		t.Fatalf("preview did not select from the full record: %+v", result)
	}
	for _, tc := range []struct{ stream, cursor, want string }{
		{runlog.Stdout, "", "start\n"}, {runlog.Stdout, "eof:-4:bytes", "end\n"},
		{runlog.Stderr, "", "diagno"},
	} {
		raw := false
		page, err := m.Read(ctx, "main", id, ReadOptions{Stream: tc.stream, Cursor: tc.cursor, Limit: 6, StripANSI: &raw})
		if err != nil || page["output"] != tc.want || page["truncated"] != false {
			t.Fatalf("read %s at %q = %+v, %v", tc.stream, tc.cursor, page, err)
		}
	}
	var done struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		ExitCode int    `json:"exit_code"`
	}
	readShellCompletion(t, dir, &done)
	if done.ID != id || done.Status != "completed" || done.ExitCode != 7 {
		t.Fatalf("record = %+v", done)
	}
}

func TestRecordedShellStopFinishesRecord(t *testing.T) {
	m := New(context.Background(), nil)
	defer m.Close()
	root := t.TempDir()
	dir := filepath.Join(root, "run")
	id, err := m.StartRecorded("main", "sleep 30", root, dir, time.Minute, true, true, capture.OutputOptions{}, "")
	if err != nil {
		t.Fatal(err)
	}
	final, err := m.Stop("main", id)
	if err != nil || final.Status != "cancelled" || final.CancellationReason != "explicit_stop" || final.RecordError != "" {
		t.Fatalf("stop = %+v, %v", final, err)
	}
	var done struct {
		Status string `json:"status"`
		Reason string `json:"cancellation_reason"`
	}
	readShellCompletion(t, dir, &done)
	if done.Status != final.Status || done.Reason != final.CancellationReason {
		t.Fatalf("record did not preserve cancellation: %+v", done)
	}
}

func TestRecordedShellReportsMissingLogWithoutReplacingExitCode(t *testing.T) {
	m := New(context.Background(), nil)
	defer m.Close()
	root := t.TempDir()
	dir := filepath.Join(root, "run")
	id, err := m.StartRecorded("main", `rm run/stdout; printf 'not in the saved log'; exit 3`, root, dir, time.Second, true, false, capture.OutputOptions{}, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Wait(context.Background(), "main", id, nil)
	if err != nil || result.Status != "completed" || result.RecordError == "" || result.ExitCode == nil || *result.ExitCode != 3 {
		t.Fatalf("result = %+v, %v", result, err)
	}
	var done struct {
		Error string `json:"error"`
	}
	readShellCompletion(t, dir, &done)
	if done.Error == "" {
		t.Fatal("missing error in completion record")
	}
	if _, err := m.Read(context.Background(), "main", id, ReadOptions{Limit: 100}); err == nil {
		t.Fatal("read silently fell back to the ring after losing a log file")
	}
}

func readShellCompletion(t *testing.T, dir string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, runlog.CompletionFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}
