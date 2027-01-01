package session

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"ttc/internal/historytest"

	"ttc/internal/llm"
	"ttc/internal/prompts"
)

// Keep the fixed prefix small without constraining individual tools or wording.
// Exclude project instructions, runtime context and generation reserves.
func TestFixedPromptBudget(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	for role, req := range map[string]llm.Request{
		"main":  {System: systemTemplate, Tools: r.Tools.Definitions()},
		"child": {System: childSystemTemplate, Tools: childToolDefinitions(r.codingChildTools("sub:budget"))},
	} {
		estimate, err := llm.EstimateInput(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s fixed prompt: %d estimated tokens", role, estimate.Input)
		if estimate.Input > 8000 {
			t.Errorf("%s system prompt and tools exceed 8000 estimated tokens; review recurring guidance", role)
		}
	}
}

// Exercise the receiving boundary rather than only checking prompt constants:
// capability filtering, admission and the persisted inspector must all agree.
func TestReceivingRolePromptsAndPersistedSystems(t *testing.T) {
	for _, role := range []string{"main", "child", "aside"} {
		t.Run(role, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			requests := make(chan llm.Request, 1)
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				requests <- req
				if role == "child" {
					return emitFinish(emit, "Useful evidence; the input choice remains unresolved.")
				}
				return emit(llm.StreamEvent{Kind: "text", Text: "Useful evidence; the input choice remains unresolved."})
			}}
			switch role {
			case "main":
				message := llm.Message{Type: llm.TypeUserInput, Content: "Review the inputs"}
				if _, err := r.Run(&message); err != nil {
					t.Fatal(err)
				}
			case "child":
				args := `{"action":"new","id":"sub:audit","assignment":"Review the inputs"}`
				turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "assign", Name: "subagent", Arguments: []byte(args)}})
				if result := waitChild(t, r, childInvocation(t, r, ids[0], args)); result["assignment_status"] != "completed" {
					t.Fatal(result)
				}
				if err := r.Store.FinishTurn(turn, "completed"); err != nil {
					t.Fatal(err)
				}
			case "aside":
				seedRuntime(t, r, "Review the inputs")
				id, err := r.startBTW("What information is missing?")
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				job, err := r.jobs().Wait(ctx, "main", id, nil)
				if err != nil || job.Status != "completed" {
					t.Fatal(job, err)
				}
			}
			req := receive(t, requests)
			assertReceivingRolePrompt(t, r, role, req)
		})
	}
}

func assertReceivingRolePrompt(t *testing.T, r *Runtime, role string, req llm.Request) {
	t.Helper()
	assertPersistedReceivedSystem(t, r, req)
	var names []string
	var received strings.Builder
	received.WriteString(req.System)
	for _, definition := range req.Tools {
		names = append(names, definition.Name)
		received.WriteString("\n" + definition.Description)
		if strings.Contains(definition.Description, "{{role}}") {
			t.Errorf("%s received unresolved %s prompt", role, definition.Name)
		}
		if definition.Name == "await" {
			main := strings.Contains(definition.Description, "your children and asides")
			child := strings.Contains(definition.Description, "not your assignment")
			if main == child || child != (role == "child") {
				t.Errorf("%s received wrong wait scope: %s", role, definition.Description)
			}
		}
	}
	sort.Strings(names)
	switch role {
	case "main":
		if req.System != prompts.System+"\n"+prompts.Coding+"\n"+prompts.Main || !reflect.DeepEqual(req.Tools, r.Tools.Definitions()) {
			t.Error("main lost role guidance or capabilities")
		}
		want := []string{"await", "child_diff", "conversation_export", "edit", "glob", "grep", "job_list", "job_mark_read", "job_read", "job_stop", "lsp_query", "patch", "question", "read", "send_message", "shell", "skill", "subagent", "subscription_quota", "tmux_run", "tmux_run_reattach", "tmux_run_stop", "wakeup_cancel", "wakeup_list", "wakeup_schedule", "wakeup_update", "web_fetch", "web_search", "write"}
		if !reflect.DeepEqual(names, want) {
			t.Errorf("main advertised capabilities = %v, want %v", names, want)
		}
		for _, guidance := range []string{"use question", "Use subagent"} {
			if !strings.Contains(req.System, guidance) {
				t.Errorf("main missing %q guidance", guidance)
			}
		}
	case "child":
		assertChildCapabilities(t, r, req)
	case "aside":
		if req.System != prompts.System+"\n"+prompts.Coding+"\n"+prompts.Main || !reflect.DeepEqual(req.Tools, r.Tools.Definitions()) {
			t.Error("aside did not preserve the full main system and tool schemas")
		}
		foundScope := false
		for _, message := range req.Messages {
			foundScope = foundScope || message.Role() == "developer" && message.Type.IsRuntime() && message.Content == prompts.Btw
		}
		if !foundScope {
			t.Error("aside missing separate-question runtime scope")
		}
	}
	if role == "child" {
		for _, guidance := range []string{"use question", "Use subagent"} {
			if strings.Contains(received.String(), guidance) {
				t.Errorf("%s received main-only call guidance %q", role, guidance)
			}
		}
	}
}

func assertPersistedReceivedSystem(t *testing.T, r *Runtime, req llm.Request) {
	t.Helper()
	var entryID int64
	actor := req.ConversationID
	if actor == r.Current() {
		actor = "main"
	} else if strings.HasPrefix(actor, "agent_") {
		var baseline struct {
			ID string `json:"your_id"`
		}
		for _, message := range req.Messages {
			if message.Type == llm.TypeRuntimeContext {
				if err := json.Unmarshal([]byte(message.Content), &baseline); err != nil {
					t.Fatal(err)
				}
			}
		}
		actor = baseline.ID
	}
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT id FROM entries WHERE actor_id=? AND json_extract(content_json,'$.type')='system_prompt' ORDER BY id DESC LIMIT 1`, actor).Scan(&entryID); err != nil {
		t.Fatal(err)
	}
	entry, err := r.Store.Entry(entryID)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := r.Store.ReadInspection(context.Background(), entry.ID)
	if err != nil || saved.Text != req.System {
		t.Fatal("persisted inspector differs from received system", err)
	}
}

func TestAsideAdmissionPreservesFullMainSystemDespiteLocalBudget(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Main task")
	actor := "main/btw_budget"
	turn, err := r.Store.BeginChildTurn(r.Current(), actor, r.selection)
	if err != nil {
		t.Fatal(err)
	}
	messages := []llm.Message{{Type: llm.TypeRuntimeInstruction, Content: btwInstruction}}
	question := llm.Message{Type: llm.TypeUserInput, Content: "Separate question", InputSource: "btw"}
	cm, _, err := r.runtimeContext(context.Background(), actor, r.selection, contextCursor{})
	if err != nil {
		t.Fatal(err)
	}
	input := append(append([]llm.Message(nil), messages...), *cm, question)
	sharedUsage := estimateUsage(r.selection, prompts.System, r.Tools.Definitions(), input)
	// A limit sized for shared-only instructions cannot fit the inherited main
	// prompt, but aside admission must still send that complete prompt upstream.
	r.selection.Model.Budget.ContextLimit = sharedUsage.Input + sharedUsage.Reserved + 1
	mainUsage := estimateUsage(r.selection, systemTemplate, r.Tools.Definitions(), input)
	if !codingInputFits(sharedUsage.Input, r.selection.Model.Budget, false) || codingInputFits(mainUsage.Input, r.selection.Model.Budget, false) {
		t.Fatal("fixture does not distinguish shared-only from main prompt budgeting")
	}
	task := childTask{
		actor: actor, turn: turn, tools: r.Tools, aside: true, prompt: question.Content,
		input: llm.Request{
			ConversationID: actor, Selection: r.selection, System: systemTemplate,
			Tools: r.Tools.Definitions(), Messages: messages, OutputTokens: r.selection.Model.Budget.OutputAllowance,
		},
	}
	admitted, _, err := r.admitChild(context.Background(), task, messages, contextCursor{}, llm.LivePrefix{})
	if err != nil {
		t.Fatal("aside admission rejected the locally oversized main prompt", err)
	}
	if admitted.input.System != systemTemplate || !reflect.DeepEqual(admitted.input.Tools, r.Tools.Definitions()) {
		t.Fatal("aside admission did not preserve full main system and schemas")
	}
}
