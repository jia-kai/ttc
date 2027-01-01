package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	contextbuild "ttc/internal/context"
	"ttc/internal/historytest"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/render"
	"ttc/internal/resultdelivery"
	"ttc/internal/tool"
)

func deliveryRecord(content string) tool.Record {
	result, _ := json.Marshal(map[string]any{"ok": true, "content": content})
	args := json.RawMessage(`{}`)
	return tool.Record{Name: "read", Arguments: args, Result: result, Markdown: render.Tool("read", args, result)}
}

func testDelivery(t *testing.T, b *toolResultBudget, original tool.Record) (tool.Record, resultdelivery.Delivery) {
	t.Helper()
	record, delivery := b.deliver(original)
	if delivery.Overflow != nil {
		if delivery.Overflow.Path == "" {
			t.Fatalf("no scratch result: %s", delivery.Text)
		}
		t.Cleanup(func() { _ = os.Remove(delivery.Overflow.Path) })
	}
	return record, delivery
}

func TestToolResultDeliveryBudgetBoundaryAndRetention(t *testing.T) {
	original := deliveryRecord(strings.Repeat("source material", 100))
	projection := "status: complete\n\n" + strings.Repeat("source material\n", 100)
	original.ModelText = &projection
	tokens := contextbuild.Tokens([]llm.Message{{Type: llm.TypeToolResult, Content: projection}})
	budget := toolResultBudget{limit: tokens + 1}
	accepted, delivery := testDelivery(t, &budget, original)
	if delivery.Text != projection || delivery.Overflow != nil || string(accepted.Result) != string(original.Result) || budget.used != tokens {
		t.Fatal("strictly smaller projection should fit", budget)
	}
	budget = toolResultBudget{limit: tokens}
	withheld, delivery := testDelivery(t, &budget, original)
	var notice struct {
		OK    bool       `json:"ok"`
		Path  string     `json:"detail_path"`
		Error tool.Error `json:"error"`
	}
	if err := json.Unmarshal(withheld.Result, &notice); err != nil || notice.OK || notice.Error.Code != "result_too_large" || notice.Path == "" {
		t.Fatal(string(withheld.Result), err)
	}
	exact, err := os.ReadFile(notice.Path)
	if err != nil || string(exact) != projection || !delivery.Available() || filepath.Base(notice.Path) != fmt.Sprintf("res-%x", sha256.Sum256([]byte(projection))) {
		t.Fatal("retained model projection changed", err)
	}
	if budget.used != 0 || !strings.Contains(withheld.Markdown.Detail, "source material") {
		t.Fatal("withholding consumed original payload budget or lost inspection")
	}
	if err := os.Remove(notice.Path); err != nil {
		t.Fatal(err)
	}
	if delivery.Available() || !strings.Contains(delivery.Text, notice.Path) {
		t.Fatalf("missing file altered the saved delivery: %+v", delivery)
	}
}

func TestToolResultDeliveryBatchSharesFixedCapacityBudget(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	// An arbitrarily full preceding conversation must not lower this budget.
	seedCompactionHistory(t, r, strings.Repeat("old history", 10000))
	original := deliveryRecord(strings.Repeat("payload", 100))
	tokens := contextbuild.Tokens([]llm.Message{{Type: llm.TypeToolResult, Content: string(original.Result)}})
	budget := toolResultBudget{limit: tokens * 2}
	first, _ := testDelivery(t, &budget, original)
	if string(first.Result) != string(original.Result) {
		t.Fatal("remaining context incorrectly rejected fitting payload")
	}
	second, _ := testDelivery(t, &budget, original)
	if !strings.Contains(string(second.Result), "result_too_large") {
		t.Fatal("aggregate equality must withhold second payload")
	}
}

func TestToolResultDeliveryPreservesExecutionAndSuppressesNativeFiles(t *testing.T) {
	original := deliveryRecord("image metadata")
	original.Result = json.RawMessage(`{"ok":true,"job_id":"job_existing","status":"completed","exit_code":7}`)
	original.Files = []llm.BinaryFile{{Path: "/fixture/document.pdf", MIMEType: "application/pdf", Bytes: 10000}}
	budget := toolResultBudget{limit: 1000}
	withheld, delivery := testDelivery(t, &budget, original)
	if len(withheld.Files) != 0 || !strings.Contains(string(withheld.Result), `"job_id":"job_existing"`) || !strings.Contains(string(withheld.Result), `"exit_code":7`) {
		t.Fatal(string(withheld.Result))
	}
	if len(original.Files) != 1 || !strings.Contains(delivery.Text, "Native attachments withheld: 1") {
		t.Fatal("execution evidence or attachment count lost")
	}
}

func TestWithheldJobResultPreservesHandleNotReceipt(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	original := r.Tools.Invoke(t.Context(), tool.Execution{Actor: "main"}, "shell", []byte(`{"command":"printf complete"}`))
	if original.JobReceipt == nil {
		t.Fatal(string(original.Result))
	}
	withheld, delivery := testDelivery(t, &toolResultBudget{limit: 1}, original)
	if withheld.JobReceipt != nil || !strings.Contains(delivery.Text, "job_id:") {
		t.Fatalf("withheld output must keep only the handle: %s", delivery.Text)
	}
	saved, err := os.ReadFile(delivery.Overflow.Path)
	if err != nil || strings.Contains(string(saved)+delivery.Text, "already_marked_read") || !strings.Contains(string(saved), "stdout (8 bytes):\ncomplete") {
		t.Fatalf("scratch: %q, %v", saved, err)
	}
	visible, full := testDelivery(t, &toolResultBudget{limit: 4096}, original)
	if !strings.Contains(full.Text, "status: completed, already_marked_read\nexit_code: 0") {
		t.Fatal(full.Text)
	}
	if visible.JobReceipt != original.JobReceipt {
		t.Fatal("lost receipt for complete delivery")
	}
}

func TestToolResultDeliveryKeepsJobListSnapshot(t *testing.T) {
	original := tool.Record{
		Name:      "job_list",
		Arguments: json.RawMessage(`{}`),
		Result:    json.RawMessage(`{"ok":true,"jobs":[{"job_id":"job_inline"}],"omitted_count":17,"list_job_id":"job_snapshot"}`),
	}
	withheld, delivery := testDelivery(t, &toolResultBudget{limit: 1}, original)
	var notice struct {
		ID      string `json:"list_job_id"`
		Omitted int    `json:"omitted_count"`
	}
	if err := json.Unmarshal(withheld.Result, &notice); err != nil || notice.ID != "job_snapshot" || notice.Omitted != 17 {
		t.Fatal(string(withheld.Result), err)
	}
	if delivery.Overflow == nil || !strings.Contains(delivery.Text, "list_job_id: job_snapshot") || !strings.Contains(delivery.Text, "omitted_count: 17") {
		t.Fatal(delivery.Text)
	}
}

func TestToolResultDeliveryKeepsChildAssignmentAndTrackedCount(t *testing.T) {
	for _, name := range []string{"subagent", "child_diff"} {
		original := tool.Record{Name: name, Arguments: json.RawMessage(`{}`), Result: json.RawMessage(`{"ok":true,"child_id":"sub:test","child_turn_id":"ct_closed","tracked_file_count":0}`)}
		budget := toolResultBudget{limit: 1}
		withheld, _ := testDelivery(t, &budget, original)
		if !strings.Contains(string(withheld.Result), `"result_too_large"`) ||
			!strings.Contains(string(withheld.Result), `"child_turn_id":"ct_closed"`) || !strings.Contains(string(withheld.Result), `"tracked_file_count":0`) {
			t.Fatal(string(withheld.Result))
		}
	}
}

func TestToolResultByteLimitRetainsOriginalFilesAndWarnings(t *testing.T) {
	original := deliveryRecord(strings.Repeat("large payload", 6000))
	var value map[string]any
	if err := json.Unmarshal(original.Result, &value); err != nil {
		t.Fatal(err)
	}
	value["warnings"] = []map[string]any{{"code": "input_clipped", "parameter": "limit", "effective": 2000}}
	original.Result, _ = json.Marshal(value)
	original.Files = []llm.BinaryFile{{Path: "/fixture/original.pdf", MIMEType: "application/pdf", Bytes: 100}}
	budget := toolResultBudget{limit: 1000000}
	withheld, _ := testDelivery(t, &budget, original)
	if len(withheld.Result) > 64<<10 || len(withheld.Files) != 0 || len(original.Files) != 1 || !strings.Contains(string(withheld.Result), "64-KiB") || !strings.Contains(string(withheld.Result), "input_clipped") {
		t.Fatal("byte cap discarded execution evidence or corrections", string(withheld.Result))
	}
}

func TestToolResultByteLimitIgnoresUnprojectedFields(t *testing.T) {
	original := deliveryRecord(strings.Repeat("audit only", 9000))
	text := "ok: true"
	original.ModelText = &text
	budget := toolResultBudget{limit: 1000}
	_, delivery := testDelivery(t, &budget, original)
	if delivery.Overflow != nil || delivery.Text != text {
		t.Fatalf("audit bytes affected delivery: %+v", delivery)
	}
}

func TestToolBatchStoresOriginalSeparatelyFromDelivery(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	r.selection.Model.Budget.ContextLimit = 1000
	r.Tools = tool.NewRegistry()
	const full = "full execution output retained only in the original record"
	tool.Register(r.Tools, "read", "large fixture result", nil, nil,
		func(struct{}) error { return nil },
		func(context.Context, tool.Execution, struct{}) (any, error) {
			return map[string]any{"content": strings.Repeat(full, 100)}, nil
		})
	calls := []llm.ToolCall{{ID: "large", Name: "read", Arguments: json.RawMessage(`{}`)}}
	turn, ids := batchIntents(t, r, "main", calls)
	records, err := r.runToolBatch(context.Background(), turn, "main", r.Tools, calls, ids, nil)
	if err != nil || len(records) != 1 || !strings.Contains(string(records[0].Result), "result_too_large") {
		t.Fatal(records, err)
	}
	var delivered, saved string
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT c.result_json,r.record_json FROM tool_calls c JOIN tool_records r ON r.call_id=c.id WHERE c.id=?`, ids[0]).Scan(&delivered, &saved); err != nil {
		t.Fatal(err)
	}
	var exact tool.Record
	if err := json.Unmarshal([]byte(saved), &exact); err != nil || !strings.Contains(string(exact.Result), full) || delivered != string(records[0].Result) {
		t.Fatal("exact execution and projected delivery were conflated", err)
	}
	var path struct {
		Detail string `json:"detail_path"`
	}
	if err := json.Unmarshal([]byte(delivered), &path); err != nil || path.Detail == "" {
		t.Fatalf("missing scratch path: %s (%v)", delivered, err)
	}
	t.Cleanup(func() { _ = os.Remove(path.Detail) })
	messages, err := r.Store.Messages(r.Current())
	if err != nil || messages[len(messages)-1].Content != records[0].ProjectedText() || !strings.Contains(messages[len(messages)-1].Content, "result_too_large") || strings.Contains(messages[len(messages)-1].Content, full) {
		t.Fatal("history reload resurrected withheld content", messages, err)
	}
	if err := os.Remove(path.Detail); err != nil {
		t.Fatal(err)
	}
	messages, err = r.Store.Messages(r.Current())
	if err != nil {
		t.Fatal(err)
	}
	last := messages[len(messages)-1]
	if last.CallID != calls[0].ID || last.Content != records[0].ProjectedText() || !strings.Contains(last.Content, path.Detail) {
		t.Fatalf("deleting scratch changed replay text or pairing: %+v", last)
	}
}

func TestToolNoticeReplayIgnoresMissingScratchForEveryActor(t *testing.T) {
	for _, role := range []string{"main", "child", "aside"} {
		t.Run(role, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			text := strings.Repeat("Evidence from the local fixture.\n", 1200)
			if err := os.WriteFile(filepath.Join(r.Workspace.Root, "fixture.txt"), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			var original string
			var rounds int
			spawned, replayed := false, false
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				call := func(id, name, args string) error {
					return emit(llm.StreamEvent{Kind: "call", Call: &llm.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(args)}})
				}
				if role == "child" && !strings.HasPrefix(req.ConversationID, "agent_") {
					if !spawned {
						spawned = true
						if err := call("spawn", "subagent", `{"action":"new","id":"sub:read","assignment":"Review fixture"}`); err != nil {
							return err
						}
						return call("wait", "await", `{"deadline_seconds":10}`)
					}
					return emit(llm.StreamEvent{Kind: "text", Text: "Child returned."})
				}
				if !strings.Contains(req.System, "scratch files are disposable and may be missing") {
					return fmt.Errorf("%s did not receive overflow recovery guidance", role)
				}
				rounds++
				if rounds == 1 {
					return call("oversized", "read", `{"path":"fixture.txt","limit":2000}`)
				}
				var notice string
				for _, m := range req.Messages {
					if m.Type == llm.TypeToolResult && m.CallID == "oversized" {
						notice = m.Content
					}
				}
				if rounds == 2 {
					_, tail, ok := strings.Cut(notice, "\nScratch text: ")
					path, _, _ := strings.Cut(tail, "\n")
					if !ok || !strings.HasPrefix(notice, "result_too_large:") {
						return fmt.Errorf("expected overflow notice, got %.160q", notice)
					}
					if err := os.Remove(path); err != nil {
						return fmt.Errorf("delete overflow scratch: %w", err)
					}
					original = notice
					return call("bounded", "read", `{"path":"fixture.txt","limit":1}`)
				}
				if rounds != 3 || notice != original {
					return fmt.Errorf("%s replay changed after deleting overflow scratch: %.160q", role, notice)
				}
				replayed = true
				if role == "child" {
					return emitFinish(emit, "Reviewed fixture.")
				}
				return emit(llm.StreamEvent{Kind: "text", Text: "Reviewed fixture."})
			}}
			if role == "aside" {
				seedRuntime(t, r, "Initial context.")
				id, err := r.startBTW("Review fixture.")
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				job, err := r.jobs().Wait(ctx, "main", id, nil)
				if err != nil || job.Status != "completed" {
					t.Fatal(job, err)
				}
			} else if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Review fixture."}); err != nil {
				t.Fatal(err)
			}
			if rounds != 3 || !replayed {
				t.Fatalf("%s did not reach the replay check: %d rounds", role, rounds)
			}
		})
	}
}

func TestToolDeliveryCompactsEarlierHistoryBeforeFreshBatch(t *testing.T) {
	for _, reads := range []int{5, 8} {
		t.Run(fmt.Sprintf("reads-%d", reads), func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			b := &r.selection.Model.Budget
			b.ContextLimit = 400000
			b.RecentTokensMin, b.RecentTokensMax = 4096, 16000
			b.NextTurnInputReserve = 4096
			seedCompactionHistory(t, r, "Older checkpoint. "+strings.Repeat("x", 1020000))
			before := r.Current()
			paths := make([]string, reads)
			for i := range paths {
				paths[i] = filepath.Join(t.TempDir(), fmt.Sprintf("source-%d.txt", i))
				content := fmt.Sprintf("fresh evidence %d\n", i) + strings.Repeat("a line of source data\n", 1700)
				if err := os.WriteFile(paths[i], []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			job, err := launchID(r.jobs().LaunchShell("main", jobs.ShellOptions{Command: "sleep 30", Workdir: r.Workspace.Root, Strict: true, Background: true, Label: "unrelated work"}))
			if err != nil {
				t.Fatal(err)
			}
			coding, summaries := 0, 0
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				if req.NoTools {
					summaries++
					if !compactionMessagesContain(req.Messages, "Older checkpoint") || compactionMessagesContain(req.Messages, "fresh evidence") {
						t.Fatal("summarizer did not isolate preceding history")
					}
					return emit(llm.StreamEvent{Kind: "text", Text: "Older checkpoint summarized; compare the fresh results."})
				}
				coding++
				if coding == 1 {
					for i, path := range paths {
						args, _ := json.Marshal(map[string]any{"path": path, "limit": 2000})
						if err := emit(llm.StreamEvent{Kind: "call", Call: &llm.ToolCall{ID: fmt.Sprintf("read-%d", i), Name: "read", Arguments: args}}); err != nil {
							return err
						}
					}
					return emit(llm.StreamEvent{Kind: "completed"})
				}
				if coding != 2 || summaries != 1 || r.Current() == before || !contextbuild.Fits(req.Selection, req.System, req.Tools, req.Messages, false) {
					t.Fatal("fresh delivery did not follow a fitting handoff", coding, summaries)
				}
				calls, results, rejected, fresh := map[string]bool{}, 0, 0, 0
				for _, message := range req.Messages {
					for _, call := range message.Calls {
						calls[call.ID] = true
					}
					if message.Type != llm.TypeToolResult {
						continue
					}
					if !calls[message.CallID] {
						t.Fatal("result lost its call", message.CallID)
					}
					results++
					if strings.Contains(message.Content, "result_too_large") {
						rejected++
					}
					if strings.Contains(message.Content, "fresh evidence") {
						fresh++
					}
				}
				if results != reads || fresh == 0 || (reads == 5 && rejected != 0) || (reads == 8 && rejected == 0) {
					t.Fatal("low capacity changed fixed-budget policy or lost fresh output", results, rejected, fresh)
				}
				return emit(llm.StreamEvent{Kind: "text", Text: "Comparison complete."})
			}}
			if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Compare source files."}); err != nil {
				t.Fatal(err)
			}
			if coding != 2 || summaries != 1 || r.checkContext(false) != nil {
				t.Fatal("continuation failed", coding, summaries)
			}
			view, err := r.jobs().View("main", job)
			if err != nil || view.Status != "running" {
				t.Fatal("compaction terminated unrelated work", view, err)
			}
		})
	}
}
