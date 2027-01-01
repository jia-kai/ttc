package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"ttc/internal/history"
	"ttc/internal/historytest"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

func assertChildFailureHandoff(t *testing.T, r *Runtime, result map[string]any, status, answer string) {
	t.Helper()
	requireChildLifecycle(t, result, status, "idle")
	if result["answer"] != answer || result["stdout"] != nil {
		t.Fatalf("wrong terminal handoff: %#v", result)
	}
	warning, _ := result["warning"].(string)
	if !strings.Contains(warning, "Partial work may have side effects") || !strings.Contains(warning, "not a completed result") {
		t.Fatal("missing explicit partial-work warning", result)
	}
	path, _ := result["transcript_path"].(string)
	exactPath, _ := result["transcript_jsonl_path"].(string)
	if path == "" || exactPath != path+".jsonl" || !strings.Contains(warning, path) || !strings.Contains(warning, exactPath) {
		t.Fatal("missing durable transcript references", result)
	}
	root := filepath.Join(r.Store.Root, "transcripts")
	if rel, err := filepath.Rel(root, path); err != nil || !filepath.IsLocal(rel) {
		t.Fatal("transcript is not a private export", path, err)
	}
	for _, name := range []string{path, exactPath} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("transcript missing or not private", name, info, err)
		}
	}
	views := r.ChildViews("main")
	if len(views) != 1 {
		t.Fatal("failure lost durable child", views)
	}
	requireChildLifecycle(t, views[0], status, "idle")
	var savedStatus string
	if err := historytest.DB(t, r.Store).QueryRow("SELECT status FROM turns WHERE id=?", result["child_turn_id"]).Scan(&savedStatus); err != nil {
		t.Fatal(err)
	}
	wantSaved := status
	if status == "cancelled" {
		wantSaved = "interrupted"
	}
	if savedStatus != wantSaved {
		t.Fatal("wrong persisted status", savedStatus)
	}
}

func TestChildFailureHandoffLastAssistantNotCapturedTranscript(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	requests := 0
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		requests++
		if requests == 1 {
			if err := emit(llm.StreamEvent{Kind: "text", Text: "Earlier tool commentary must not be returned."}); err != nil {
				return err
			}
			call := llm.ToolCall{ID: "effect", Name: "write", Arguments: []byte(`{"path":"partial.txt","content":"a side effect\n"}`)}
			return emit(llm.StreamEvent{Kind: "call", Call: &call})
		}
		if err := emit(llm.StreamEvent{Kind: "text", Text: "Last partial assistant evidence"}); err != nil {
			return err
		}
		return errors.New("upstream exhausted")
	}}
	result := waitChild(t, r, launchAudit(t, r))
	assertChildFailureHandoff(t, r, result, "failed", "Last partial assistant evidence")
	if result["error"] != "upstream exhausted" || result["tracked_file_count"] != float64(1) {
		t.Fatal("failure handoff lost cause or applied writes", result)
	}
	diff := r.Tools.Invoke(t.Context(), tool.Execution{SessionID: r.Current(), Actor: "main"}, "child_diff", []byte(`{"child_id":"sub:audit"}`))
	var tracked struct {
		OK    bool   `json:"ok"`
		Turn  string `json:"child_turn_id"`
		Count int    `json:"tracked_file_count"`
	}
	if err := json.Unmarshal(diff.Result, &tracked); err != nil || !tracked.OK || tracked.Count != 1 || tracked.Turn != result["child_turn_id"] {
		t.Fatal("cannot inspect failed assignment", string(diff.Result), err)
	}
	if raw, err := os.ReadFile(filepath.Join(r.Workspace.Root, "partial.txt")); err != nil || string(raw) != "a side effect\n" {
		t.Fatal("partial side effect missing", string(raw), err)
	}
	raw, err := os.ReadFile(result["transcript_jsonl_path"].(string))
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"Earlier tool commentary", "Last partial assistant evidence", "partial.txt", `"tool_record"`, `"instructions"`} {
		if !strings.Contains(string(raw), needle) {
			t.Fatal("complete transcript lost content", needle)
		}
	}
	entry, err := r.Store.Entry(int64(result["result_entry_id"].(float64)))
	if err != nil || !strings.Contains(string(entry.Content), "Last partial assistant evidence") {
		t.Fatal("wrong last assistant entry", entry, err)
	}
}

func TestChildFailureHandoffNoText(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Provider = &childProvider{stream: func(context.Context, llm.Request, func(llm.StreamEvent) error) error {
		return errors.New("local provider failure")
	}}
	result := waitChild(t, r, launchAudit(t, r))
	assertChildFailureHandoff(t, r, result, "failed", "No assistant text was produced for this assignment.")
	if result["error"] == nil || result["result_entry_id"] != float64(0) {
		t.Fatal("fabricated a result", result)
	}
}

func TestChildFailureHandoffBoundedAnswerKeepsWarningAndPaths(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	text := "Last evidence: " + strings.Repeat("界", history.MaxChildAnswerBytes)
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		if err := emit(llm.StreamEvent{Kind: "text", Text: text}); err != nil {
			return err
		}
		return errors.New("upstream exhausted")
	}}
	result := waitChild(t, r, launchAudit(t, r))
	answer, ok := result["answer"].(string)
	if !ok || answer == "" || len(answer) > history.MaxChildAnswerBytes || !utf8.ValidString(answer) || !strings.HasPrefix(text, answer) || result["answer_truncated"] != true {
		t.Fatal("invalid bounded partial answer", result)
	}
	assertChildFailureHandoff(t, r, result, "failed", answer)
	raw, err := os.ReadFile(result["transcript_jsonl_path"].(string))
	if err != nil || !strings.Contains(string(raw), text) {
		t.Fatal("complete partial text missing from export", err)
	}
}

func TestChildFailureHandoffCancellation(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	started := make(chan struct{})
	wrote := false
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		if !wrote {
			wrote = true
			call := llm.ToolCall{ID: "effect", Name: "write", Arguments: []byte(`{"path":"background.txt","content":"saved\n"}`)}
			return emit(llm.StreamEvent{Kind: "call", Call: &call})
		}
		if err := emit(llm.StreamEvent{Kind: "text", Text: "Partial evidence"}); err != nil {
			return err
		}
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	launch := launchAudit(t, r)
	receive(t, started)
	if _, err := r.StopChild(t.Context(), "main", "sub:audit"); err != nil {
		t.Fatal(err)
	}
	finish := waitChild(t, r, launch)
	assertChildFailureHandoff(t, r, finish, "cancelled", "Partial evidence")
	if len(pendingMainNotices(t, r)) != 1 || finish["error"] == nil || finish["result_entry_id"] == nil || finish["tracked_file_count"] != float64(1) {
		t.Fatal("incomplete or duplicated failure", finish)
	}
}

func TestChildFailureHandoffExportFailureIsExplicit(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		// Block only transcript archive storage after persisting system instructions.
		if err := os.WriteFile(filepath.Join(r.Store.Root, "transcripts"), []byte("not a directory"), 0600); err != nil {
			return err
		}
		if err := emit(llm.StreamEvent{Kind: "text", Text: "Useful partial evidence"}); err != nil {
			return err
		}
		return errors.New("upstream exhausted")
	}}
	result := waitChild(t, r, launchAudit(t, r))
	warning, _ := result["warning"].(string)
	if result["assignment_status"] != "failed" || result["answer"] != "Useful partial evidence" || result["transcript_export_error"] == nil || result["transcript_path"] != nil || result["transcript_jsonl_path"] != nil || !strings.Contains(warning, "transcript export failed") || !strings.Contains(warning, "may have side effects") {
		t.Fatal("export failure was swallowed or invented a path", result)
	}
}

func TestChildFailureHandoffLocalStorageFailureExportsUncommittedFullText(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	if _, err := historytest.DB(t, r.Store).Exec(`CREATE TRIGGER reject_child_request_finish BEFORE UPDATE OF status ON model_requests
WHEN NEW.actor_id != 'main' AND NEW.status != 'running'
BEGIN SELECT RAISE(ABORT,'injected local request finish failure'); END`); err != nil {
		t.Fatal(err)
	}
	text := "Uncommitted partial evidence: " + strings.Repeat("界", history.MaxChildAnswerBytes)
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		return emit(llm.StreamEvent{Kind: "text", Text: text})
	}}
	result := waitChild(t, r, launchAudit(t, r))
	answer, _ := childAnswer(text)
	assertChildFailureHandoff(t, r, result, "failed", answer)
	if result["result_entry_id"] != float64(0) || result["answer_truncated"] != true || !strings.Contains(result["error"].(string), "injected local request finish failure") {
		t.Fatal("local storage failure invented an assistant entry", result)
	}
	exact, err := os.ReadFile(result["transcript_jsonl_path"].(string))
	if err != nil || !strings.Contains(string(exact), text) || !strings.Contains(string(exact), `"uncommitted":true`) {
		t.Fatal("uncommitted full output missing or mislabeled", err)
	}
	markdown, err := os.ReadFile(result["transcript_path"].(string))
	if err != nil || !strings.Contains(string(markdown), text) || !strings.Contains(string(markdown), "Uncommitted assistant output") {
		t.Fatal("uncommitted Markdown missing or mislabeled", err)
	}
}

func TestChildFailureHandoffResumeDoesNotMisattributePriorAnswer(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	requests := 0
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		requests++
		if requests == 1 {
			return emitFinish(emit, "Previous assignment's actual answer")
		}
		return errors.New("upstream failed before any new text")
	}}
	first := waitChild(t, r, launchAudit(t, r))
	requireChildLifecycle(t, first, "completed", "idle")
	const args = `{"id":"sub:audit","action":"resume","assignment":"second assignment"}`
	_, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "follow", Name: "subagent", Arguments: []byte(args)}})
	result := waitChild(t, r, childInvocation(t, r, ids[0], args))
	assertChildFailureHandoff(t, r, result, "failed", "No assistant text was produced for this assignment.")
	if result["result_entry_id"] != float64(0) {
		t.Fatal("prior result presented as new work", result)
	}
	exact, err := os.ReadFile(result["transcript_jsonl_path"].(string))
	if err != nil || !strings.Contains(string(exact), "investigate") || !strings.Contains(string(exact), "second assignment") || !strings.Contains(string(exact), "Previous assignment's actual answer") {
		t.Fatal("conversation missing from export", err)
	}
}

func TestChildFailureHandoffLocalLaunchFailure(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	r.jobs().Close()
	result := launchAudit(t, r)
	if result["ok"] == true || result["job_id"] != nil || result["answer"] != nil {
		t.Fatal("local launch failure fabricated a running job or answer", result)
	}
	notices := pendingMainNotices(t, r)
	if len(notices) != 1 {
		t.Fatal("local launch failure did not notify once", notices)
	}
	var finish map[string]any
	if err := json.Unmarshal([]byte(notices[0].Content), &finish); err != nil {
		t.Fatal(err)
	}
	assertChildFailureHandoff(t, r, finish, "failed", "No assistant text was produced for this assignment.")
	if finish["error"] == nil || finish["job_id"] != "" {
		t.Fatal("launch failure omitted cause or fabricated a job", finish)
	}
}

func TestChildFailureHandoffCompletionStorageFailureStillWarnsAndExports(t *testing.T) {
	r, _ := runtimeFixture(t, []llm.ScriptResponse{{Calls: []llm.ToolCall{finishCall("Last assistant evidence before local completion failure")}}})
	r.Emit = nil
	if _, err := historytest.DB(t, r.Store).Exec(`CREATE TRIGGER reject_child_completion BEFORE INSERT ON entries
WHEN json_extract(NEW.content_json,'$.type')='child_turn_finished'
BEGIN SELECT RAISE(ABORT,'injected child completion failure'); END`); err != nil {
		t.Fatal(err)
	}
	launch := launchAudit(t, r)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	job, err := r.jobs().Wait(ctx, "main", launch["job_id"].(string), nil)
	if err != nil || job.Status != "failed" || len(r.jobs().Live()) != 0 || len(r.ChildViews("main")) != 0 || r.HasNotifications() {
		t.Fatal("failed commit leaked child work or fabricated a completion", job, err)
	}
	r.orderMu.Lock()
	orderError := r.orderError
	r.orderMu.Unlock()
	if orderError == nil {
		t.Fatal("missing fatal error")
	}
	for _, want := range []string{"injected child completion failure", "may have side effects", "runtime cannot continue"} {
		if !strings.Contains(orderError.Error(), want) {
			t.Fatal("fatal storage error omitted investigation details", orderError)
		}
	}
	paths, err := filepath.Glob(filepath.Join(r.Store.Root, "transcripts", "*.md"))
	if err != nil || len(paths) != 1 || !strings.Contains(orderError.Error(), paths[0]) {
		t.Fatal("missing transcript reference", paths, err, orderError)
	}
}
