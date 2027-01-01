package session

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"ttc/internal/llm"
	"ttc/internal/tool"
)

func finishCall(answer string) llm.ToolCall {
	args, _ := json.Marshal(map[string]string{"answer": answer})
	return llm.ToolCall{ID: "finish", Name: "finish_assignment", Arguments: args}
}

func emitFinish(emit func(llm.StreamEvent) error, answer string) error {
	call := finishCall(answer)
	return emit(llm.StreamEvent{Kind: "call", Call: &call})
}

func launchAudit(t *testing.T, r *Runtime) map[string]any {
	t.Helper()
	const args = `{"id":"sub:audit","action":"new","assignment":"investigate"}`
	turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(args)}})
	launch := childInvocation(t, r, ids[0], args)
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	return launch
}

// waitChild joins a launched assignment and reads its pending completion without
// admitting it to a new root request.
func waitChild(t *testing.T, r *Runtime, launch map[string]any) map[string]any {
	t.Helper()
	id, ok := launch["job_id"].(string)
	if !ok || launch["ok"] != true {
		t.Fatal("child not launched", launch)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	job, err := r.jobs().Wait(ctx, "main", id, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	for _, notice := range pendingMainNotices(t, r) {
		var body map[string]any
		if err := json.Unmarshal([]byte(notice.Content), &body); err != nil {
			t.Fatal(err)
		}
		if body["type"] == "child_turn_finished" && body["job_id"] == id {
			if body["child_id"] != launch["child_id"] || body["child_turn_id"] != launch["child_turn_id"] {
				t.Fatal("completion changed assignment identity", launch, body)
			}
			return body
		}
	}
	t.Fatal("no pending child completion", job)
	return nil
}

// childModelInput builds the full model-facing request for an isolated task.
// task.tools remains the separately scoped execution registry.
func childModelInput(actor string, selection llm.Selection, tools *tool.Registry, messages []llm.Message, aside bool) llm.Request {
	system := childSystemTemplate
	conversation := "agent_fixture"
	if aside {
		system = systemTemplate
		conversation = actor
	}
	return llm.Request{
		ConversationID: conversation,
		Selection:      selection,
		System:         system,
		Tools:          tools.Definitions(),
		Messages:       append([]llm.Message{}, messages...),
		OutputTokens:   selection.Model.Budget.OutputAllowance,
	}
}
