package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"ttc/internal/historytest"

	"ttc/internal/llm"
	"ttc/internal/tool"
	"ttc/internal/workspace"
)

// childProvider retains the fixture's catalog/login behavior and controls streams.
type childProvider struct {
	llm.Script
	stream   func(context.Context, llm.Request, func(llm.StreamEvent) error) error
	estimate func(context.Context, llm.Request) (llm.InputEstimate, error)
	restore  func(llm.TokenCheckpoint, llm.Usage) error
}

func (p *childProvider) EstimateInput(ctx context.Context, req llm.Request) (llm.InputEstimate, error) {
	if p.estimate != nil {
		return p.estimate(ctx, req)
	}
	return llm.EstimateInput(ctx, req)
}

func (p *childProvider) RestoreEstimate(checkpoint llm.TokenCheckpoint, usage llm.Usage) error {
	if p.restore != nil {
		return p.restore(checkpoint, usage)
	}
	return checkpoint.Validate()
}

func TestSubagentRequiresValidID(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	for _, id := range []string{"", "root", "main", "sub:", "Sub:name", "sub:界", "sub:two words", "sub:bad\n", "sub:path/name", "sub:" + strings.Repeat("a", 61)} {
		args, _ := json.Marshal(map[string]any{"action": "new", "assignment": "task", "id": id})
		record := r.Tools.Invoke(context.Background(), tool.Execution{SessionID: r.Current(), Actor: "main", CallID: "invalid"}, "subagent", args)
		if !strings.Contains(string(record.Result), "invalid_arguments") {
			t.Fatal(id, string(record.Result))
		}
	}
}

func (p *childProvider) Stream(ctx context.Context, request llm.Request, emit func(llm.StreamEvent) error) error {
	return p.stream(ctx, request, emit)
}

func TestInitialRequestDescribesSubagentCapacity(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seen := false
	r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		for _, definition := range req.Tools {
			if definition.Name != "subagent" {
				continue
			}
			seen = true
			for _, want := range []string{
				fmt.Sprint(maxChildSlots), "idle", "/btw", "resume", "clear",
			} {
				if !strings.Contains(definition.Description, want) {
					t.Errorf("subagent description missing %q: %s", want, definition.Description)
				}
			}
			if strings.Contains(definition.Description, "%") {
				t.Errorf("unresolved formatting in subagent description: %s", definition.Description)
			}
		}
		return emit(llm.StreamEvent{Kind: "text", Text: "done"})
	}}
	m := llm.Message{Type: llm.TypeUserInput, Content: "hello"}
	if _, err := r.Run(&m); err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Fatal("initial request omitted subagent tool")
	}
}

func TestChildSharedUndoAndInspectableTools(t *testing.T) {
	r, events := runtimeFixture(t, []llm.ScriptResponse{
		{Calls: []llm.ToolCall{{ID: "write", Name: "write", Arguments: []byte(`{"path":"child.txt","content":"result\n"}`)}}},
		{Calls: []llm.ToolCall{finishCall("Child finished.")}}, {Text: "Parent finished."},
	})
	const args = `{"id":"sub:writer","action":"new","assignment":"write the result"}`
	turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "child", Name: "subagent", Arguments: []byte(args)}})
	requireChildLifecycle(t, waitChild(t, r, childInvocation(t, r, ids[0], args)), "completed", "idle")
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(nil); err != nil {
		t.Fatal(err)
	}
	if totals := r.UsageSnapshot().Totals; totals.Requests != 3 || totals.ReportedRequests != 0 {
		t.Fatal("offline child responses missing from parent totals", totals)
	}
	var childTool bool
	for len(events) > 0 {
		e := <-events
		if e.Kind == "tool" && e.Actor == "sub:writer" {
			entry, err := r.Store.Entry(e.EntryID)
			if err != nil || entry.Kind != "tool_result" || entry.Visible || entry.Actor == "main" {
				t.Fatal(entry, err)
			}
			text, err := r.Store.ReadInspection(context.Background(), entry.ID)
			if err != nil {
				t.Fatal(text.Text, err)
			}
			childTool = childTool || strings.Contains(text.Text, "child.txt")
		}
	}
	if !childTool {
		t.Fatal("missing live child tool inspector")
	}
	messages, err := r.Store.Messages(r.Current())
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if strings.Contains(message.Content, "Child finished.") && message.Type == llm.TypeAssistant {
			t.Fatal("child transcript leaked into parent", message)
		}
	}
	if _, err := r.Command("/undo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Workspace.Root, "child.txt")); !os.IsNotExist(err) {
		t.Fatal("child write escaped parent undo", err)
	}
	if _, err := r.Command("/redo"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(r.Workspace.Root, "child.txt")); err != nil || string(data) != "result\n" {
		t.Fatal(string(data), err)
	}
}

func TestBackgroundChildFrozenSelectionAcrossCompaction(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.selection.Model.Budget.RecentTokensMin = 0
	r.selection.Model.Budget.RecentTokensMax = 256
	frozen := r.selection
	started, release := make(chan struct{}), make(chan struct{})
	childCycle := 0
	var childPrior llm.PreparedInput
	p := &childProvider{estimate: estimateAssignmentTestPrefix}
	p.stream = func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		if strings.HasPrefix(req.ConversationID, "agent_") {
			checkAssignmentTestPrefix(t, req, childPrior)
			childPrior = req.Prepared
			var latest runtimeContext
			for _, message := range req.Messages {
				if message.Role() == "developer" && message.Type.IsRuntime() {
					if err := json.Unmarshal([]byte(message.Content), &latest); err != nil {
						return err
					}
				}
			}
			if req.Selection.Model.ID != frozen.Model.ID || !strings.Contains(latest.Model, frozen.Model.ID+"/none") {
				t.Error("child selection changed", req.Selection, req.System)
			}
			if strings.Contains(req.Messages[0].Content, "Private parent") {
				t.Error("child inherited parent transcript")
			}
			childCycle++
			if childCycle == 1 {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				if err := emit(llm.StreamEvent{Kind: "retry", Retry: &llm.Retry{Attempt: 2, MaxAttempts: llm.DefaultMaxAttempts, DelayMilliseconds: 1000, Reason: "HTTP 503"}}); err != nil {
					return err
				}
				call := llm.ToolCall{ID: "write", Name: "write", Arguments: []byte(`{"path":"child-after-compact.txt","content":"safe\n"}`)}
				return emit(llm.StreamEvent{Kind: "call", Call: &call})
			}
			return emitFinish(emit, "Done after compaction.")
		}
		if req.NoTools {
			if err := emit(llm.StreamEvent{Kind: "retry", Retry: &llm.Retry{Attempt: 2, MaxAttempts: llm.DefaultMaxAttempts, Reason: "HTTP 429"}}); err != nil {
				return err
			}
			return emit(llm.StreamEvent{Kind: "text", Text: "Keep the child task and research state."})
		}
		last := req.Messages[len(req.Messages)-2]
		if last.Role() == "user" && strings.HasPrefix(last.Content, "Private parent") {
			call := llm.ToolCall{ID: "child", Name: "subagent", Arguments: []byte(`{"action":"new","assignment":"write after gate","id":"sub:writer"}`)}
			return emit(llm.StreamEvent{Kind: "call", Call: &call})
		}
		return emit(llm.StreamEvent{Kind: "text", Text: "Parent done."})
	}
	r.Provider = p
	// Keep compaction pressure independent of generated identifier lengths.
	m := llm.Message{Type: llm.TypeUserInput, Content: "Private parent starts a child\n" + strings.Repeat("research context ", 128)}
	if _, err := r.Run(&m); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("child not started")
	}
	changed := r.CurrentSelection()
	changed.Model.ID = "changed"
	if err := r.RequestModel(changed); err != nil {
		t.Fatal(err)
	}
	m.Content = "Next parent turn"
	if _, err := r.Run(&m); err != nil {
		t.Fatal(err)
	}
	before := r.Current()
	// Occupy the shared file queue during continuation. This models a child
	// Transform already in flight: the routing lock must cover its commit.
	gate, finish := make(chan struct{}), make(chan struct{})
	mutation := make(chan error, 1)
	var callID string
	if err := historytest.DB(t, r.Store).QueryRow("SELECT id FROM tool_calls WHERE name='subagent'").Scan(&callID); err != nil {
		t.Fatal(err)
	}
	go func() {
		r.routeMu.RLock()
		defer r.routeMu.RUnlock()
		_, err := r.Workspace.Apply(context.Background(), r.Current(), callID, []workspace.Mutation{{Path: "gate.txt", Transform: func([]byte) ([]byte, error) { close(gate); <-finish; return []byte("gate\n"), nil }}})
		mutation <- err
	}()
	<-gate
	compacted := make(chan error, 1)
	go func() { _, err := r.Command("/compact"); compacted <- err }()
	select {
	case err := <-compacted:
		close(finish)
		t.Fatal("continuation crossed active mutation", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	if err := <-mutation; err != nil {
		t.Fatal(err)
	}
	if err := <-compacted; err != nil {
		t.Fatal(err)
	}
	if r.Current() == before {
		t.Fatal("compaction did not continue")
	}
	close(release)
	list := r.JobMetadata()
	if len(list) != 1 {
		t.Fatal(list)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	v, err := r.jobs().Wait(ctx, "main", list[0].ID, nil)
	if err != nil || v.Status != "completed" {
		t.Fatal(v, err)
	}
	var routed string
	if err := historytest.DB(t, r.Store).QueryRow("SELECT session_id FROM entries WHERE json_extract(content_json,'$.type')='model_retry' AND actor_id != 'main'").Scan(&routed); err != nil || routed != r.Current() {
		t.Fatal("child retry did not follow continuation", routed, err)
	}
	var purpose string
	if err := historytest.DB(t, r.Store).QueryRow("SELECT q.purpose FROM entries e JOIN model_requests q ON q.id=json_extract(e.content_json,'$.request_id') WHERE json_extract(e.content_json,'$.type')='model_retry' AND e.actor_id='main' LIMIT 1").Scan(&purpose); err != nil || purpose != "compaction" {
		t.Fatal("compaction retry missing", purpose, err)
	}
	data, err := os.ReadFile(filepath.Join(r.Workspace.Root, "child-after-compact.txt"))
	if err != nil || string(data) != "safe\n" {
		t.Fatal(string(data), err)
	}
	var raw string
	if err := historytest.DB(t, r.Store).QueryRow("SELECT result_json FROM tool_calls WHERE name='write'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil || !result.OK {
		t.Fatal(raw, err)
	}
	if _, err := r.Command("/undo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Workspace.Root, "child-after-compact.txt")); !os.IsNotExist(err) {
		t.Fatal("undo after continuation", err)
	}
	if _, err := r.Command("/redo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Workspace.Root, "child-after-compact.txt")); err != nil {
		t.Fatal("redo after continuation", err)
	}
}
