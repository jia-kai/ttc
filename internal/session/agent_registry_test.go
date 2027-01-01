package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ttc/internal/llm"
)

// Exercise through real tool batches: a load must see the entire committed
// exchange, not an artificial directory populated with test-only handles.
func TestAgentRegistryColdContinuation(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	var last llm.Request
	r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		last = req
		return emitFinish(emit, "reported")
	}}
	launch := func(id, action, assignment string) llm.Request {
		t.Helper()
		args := map[string]any{"id": id, "action": action, "assignment": assignment}
		if action == "new" {
			args["independent"] = true
			args["easy"] = true
		}
		encoded, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		calls := []llm.ToolCall{{ID: "launch", Name: "subagent", Arguments: encoded}}
		turn, ids := batchIntents(t, r, "main", calls)
		records, err := r.runToolBatch(t.Context(), turn, "main", r.Tools, calls, ids, nil)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(records[0].Result, &result); err != nil {
			t.Fatal(err)
		}
		if result["ok"] != true {
			t.Fatal(result)
		}
		job, err := r.jobs().Wait(t.Context(), "main", result["job_id"].(string), nil)
		if err != nil || job.Status != "completed" {
			t.Fatal(job, err)
		}
		if result["easy"] != true || result["independent"] != true {
			t.Fatal("lost agent metadata", result)
		}
		if err := r.Store.FinishTurn(turn, "completed"); err != nil {
			t.Fatal(err)
		}
		return last
	}
	const id = "sub:test:cold"
	first := launch(id, "new", "private-first-task")
	for i := range maxIdleContexts {
		launch(fmt.Sprintf("sub:worker-%d", i), "new", "fill cache")
	}
	c := r.coordinator
	c.childMu.Lock()
	evicted := c.children[id].messages == nil && len(c.idleCache) == maxIdleContexts && c.activeChildren == 0
	c.childMu.Unlock()
	if !evicted {
		t.Fatal("idle cache failed to evict oldest agent")
	}
	check := func(req llm.Request, identity, include, exclude string) {
		t.Helper()
		data, err := json.Marshal(req.Messages)
		if err != nil {
			t.Fatal(err)
		}
		if req.ConversationID != identity || !strings.Contains(string(data), include) || strings.Contains(string(data), exclude) || strings.Count(string(data), `\"your_id\"`) != 1 {
			t.Fatalf("incorrect restored conversation %s: %s", req.ConversationID, data)
		}
	}
	check(launch(id, "resume", "second-task"), first.ConversationID, "private-first-task", "fill cache")
	load := func() {
		t.Helper()
		if err := r.Load(r.Current()); err != nil {
			t.Fatal(err)
		}
	}
	load()
	check(launch(id, "resume", "third-task"), first.ConversationID, "second-task", "fill cache")
	fresh := launch(id, "clear", "replacement-task")
	if fresh.ConversationID == first.ConversationID {
		t.Fatal("clear retained provider identity")
	}
	load()
	check(launch(id, "resume", "fourth-task"), fresh.ConversationID, "replacement-task", "third-task")
}
