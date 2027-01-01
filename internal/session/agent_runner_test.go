package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"ttc/internal/historytest"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

func TestAgentRunnerFinishAssignment(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	step := 0
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		step++
		call := finishCall("not final")
		switch step {
		case 1:
			return emit(llm.StreamEvent{Kind: "text", Text: "bare answer"})
		case 2:
			partialRetryMessage(t, req, "assistant", "bare answer")
			partialRetryMessage(t, req, "developer", prompts.ChildFinishRequired)
			call.ID = "mixed"
			if err := emit(llm.StreamEvent{Kind: "call", Call: &call}); err != nil {
				return err
			}
			call = llm.ToolCall{ID: "read", Name: "read", Arguments: []byte(`{"path":"."}`)}
		case 3:
			partialRetryResult(t, req, "mixed", false, "invalid_batch")
			partialRetryResult(t, req, "read", true, "")
			call = finishCall(" \n")
			call.ID = "blank"
		case 4:
			partialRetryResult(t, req, "blank", false, "invalid_input")
			record := r.Tools.Invoke(ctx, tool.Execution{Actor: "main", SessionID: r.Current(), CallID: "send"}, "send_message", []byte(`{"to":["sub:runner"],"message":"check the result"}`))
			if !strings.Contains(string(record.Result), `"queued"`) {
				return fmt.Errorf("message not queued: %s", record.Result)
			}
			call.ID = "pending"
		case 5:
			partialRetryResult(t, req, "pending", false, "pending_messages")
			for _, m := range req.Messages {
				if m.Type == llm.TypeChildGuidance && strings.Contains(m.Content, "check the result") {
					return emitFinish(emit, "checked")
				}
			}
			return errors.New("message not delivered")
		default:
			return errors.New("unexpected request after finishing")
		}
		return emit(llm.StreamEvent{Kind: "call", Call: &call})
	}}
	const args = `{"id":"sub:runner","action":"new","assignment":"run checks"}`
	turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "assign", Name: "subagent", Arguments: []byte(args)}})
	completion := waitChild(t, r, childInvocation(t, r, ids[0], args))
	if completion["answer"] != "checked" || step != 5 {
		t.Fatalf("completion after %d requests: %v", step, completion)
	}
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
}

func TestAgentRunnerFinishAssignmentOwnedJobs(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "job checks")
	const actor = "sub:runner"
	assignment := &childAssignment{accepting: true}
	r.coordinator.children[actor] = &codingChild{id: actor, state: "running", job: "j-1", assignment: assignment}
	r.actorAssignments[actor] = assignment
	tools := r.codingChildTools(actor)
	finish := func() string {
		record := tools.Invoke(t.Context(), tool.Execution{Actor: actor}, "finish_assignment", finishCall("done").Arguments)
		return string(record.Result)
	}
	start := func(kind string) string {
		launch, err := r.jobs().StartTask(actor, jobs.TaskOptions{Kind: kind}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
			<-ctx.Done()
			return jobs.TaskResult{}, ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		return launch.ID()
	}
	defer r.jobs().StopOwned(actor)
	start("lsp")
	finite := start("watch")
	if result := finish(); !strings.Contains(result, "running_jobs") || !strings.Contains(result, finite) || !assignment.accepting {
		t.Fatal(result)
	}
	if _, err := r.jobs().Stop(actor, finite); err != nil {
		t.Fatal(err)
	}
	r.orderMu.Lock()
	err := r.queueActorNotificationLocked(actor, `{"type":"message_undelivered","to":"sub:peer"}`)
	r.orderMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if result := finish(); !strings.Contains(result, "pending_messages") || !assignment.accepting {
		t.Fatal(result)
	}
	r.orderMu.Lock()
	assignment.runtimeNotices.consume(assignment.runtimeNotices.len())
	err = r.queueActorNotificationLocked(actor, `{"type":"job_exit","job_id":"j-2"}`)
	r.orderMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if result := finish(); result != `{"ok":true}` || assignment.accepting {
		t.Fatal(result)
	}
	if result := finish(); !strings.Contains(result, "assignment_inactive") {
		t.Fatal(result)
	}
}

func runRunnerTask(t *testing.T, r *Runtime, actor, prompt string, stdout io.Writer) error {
	t.Helper()
	if !strings.HasPrefix(actor, "main/btw_") {
		return runDirectAssignment(t.Context(), r, directAssignment(t, r, actor, prompt), stdout)
	}
	turn, err := r.Store.BeginChildTurn(r.Current(), actor, r.CurrentSelection())
	if err != nil {
		t.Fatal(err)
	}
	task := childTask{actor: actor, turn: turn, prompt: prompt, input: childModelInput(actor, r.CurrentSelection(), r.Tools, nil, true), tools: r.Tools, aside: true}
	err = runDirectAssignment(t.Context(), r, task, stdout)
	status := "completed"
	if err != nil {
		status = "failed"
	}
	return errors.Join(err, r.Store.FinishTurn(turn, status))
}

// Exercise all entry paths against the same failed/successful request sequence:
// the failed request's calls must settle before recovery and its usage must count.
func TestAgentRunnerSharedRecoveryAccountingAndPresentation(t *testing.T) {
	childReport := strings.Repeat("界", 3000) // Longer than the bounded root handoff.
	for _, role := range []string{"main", "child", "aside"} {
		t.Run(role, func(t *testing.T) {
			r, events := runtimeFixture(t, nil)
			step := 0
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				step++
				usage := &llm.Usage{InputTokens: 10 * step, OutputTokens: step}
				switch step {
				case 1, 2:
					if req.PriorAttempts != 0 {
						t.Errorf("successful cycle did not reset retry accounting: %d", req.PriorAttempts)
					}
					if step == 2 {
						partialRetryResult(t, req, "settled", true, "")
						if err := partialRetryText(emit, "Partial evidence"); err != nil {
							return err
						}
					}
					id := "settled"
					if step == 2 {
						id = "interrupted"
					}
					call := llm.ToolCall{ID: id, Name: "read", Arguments: []byte(`{"path":"."}`)}
					if err := emit(llm.StreamEvent{Kind: "call", Call: &call}); err != nil {
						return err
					}
					if err := emit(llm.StreamEvent{Kind: "completed", Usage: usage}); err != nil {
						return err
					}
					if step == 2 {
						return partialRetryFailure(req)
					}
					return nil
				case 3:
					if req.PriorAttempts != 1 {
						t.Errorf("partial continuation prior attempts = %d", req.PriorAttempts)
					}
					partialRetryResult(t, req, "settled", true, "")
					partialRetryResult(t, req, "interrupted", false, "interrupted")
					partialRetryWarning(t, req)
					if message := partialRetryMessage(t, req, "assistant", "Partial evidence"); message.State != nil {
						t.Error("failed native state was replayed")
					}
					if role == "child" {
						if err := emitFinish(emit, childReport); err != nil {
							return err
						}
					} else if err := emit(llm.StreamEvent{Kind: "text", Text: "Final answer"}); err != nil {
						return err
					}
					return emit(llm.StreamEvent{Kind: "completed", Usage: usage})
				default:
					return errors.New("unexpected extra model request")
				}
			}}
			var stdout bytes.Buffer
			if role == "main" {
				completion, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Run recovery cycle"})
				if err != nil || completion == nil || strings.Contains(completion.Text, "N/A") {
					t.Fatalf("main completion = %+v, error = %v", completion, err)
				}
			} else {
				seedRuntime(t, r, "Main context")
				actor := "sub:runner"
				if role == "aside" {
					actor = "main/btw_runner"
				}
				if err := runRunnerTask(t, r, actor, "Run recovery cycle", &stdout); err != nil {
					t.Fatal(err)
				}
				want := "Partial evidence" + childReport
				if role == "aside" {
					want = "Final answer"
				}
				if stdout.String() != want {
					t.Fatalf("%s output = %q, want %q", role, stdout.String(), want)
				}
			}
			totals := r.UsageSnapshot().Totals
			if step != 3 || totals.Requests != 3 || totals.ReportedRequests != 3 || totals.Tokens.InputTokens != 60 || totals.Tokens.OutputTokens != 6 {
				t.Fatalf("requests = %d, totals = %+v", step, totals)
			}
			var requests, failed, outcomes int
			if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*),sum(status='failed') FROM model_requests WHERE purpose='coding'`).Scan(&requests, &failed); err != nil {
				t.Fatal(err)
			}
			if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE kind='tool_result'`).Scan(&outcomes); err != nil {
				t.Fatal(err)
			}
			wantOutcomes := 2
			if role == "child" {
				wantOutcomes++ // finish_assignment
			}
			if requests != 3 || failed != 1 || outcomes != wantOutcomes {
				t.Fatalf("saved requests = %d, failed = %d, tool outcomes = %d", requests, failed, outcomes)
			}
			if role == "aside" {
				for len(events) != 0 {
					event := <-events
					if event.Kind == "delta" || event.Kind == "assistant" {
						t.Errorf("aside exposed private response event: %+v", event)
					}
				}
			}
		})
	}
}

func TestAgentRunnerAssignmentTextLimitsDoNotAuthorizeRecovery(t *testing.T) {
	for _, tc := range []struct {
		actor string
		limit int
		aside bool
	}{
		{actor: "sub:bounded", limit: 32 << 20},
		{actor: "main/btw_bounded", limit: 64 << 10, aside: true},
	} {
		t.Run(tc.actor, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			seedRuntime(t, r, "Main context")
			requests := 0
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				requests++
				if err := partialRetryText(emit, "Accepted prefix"); err != nil {
					return err
				}
				callbackErr := emit(llm.StreamEvent{Kind: "text", Text: strings.Repeat("x", tc.limit)})
				if callbackErr == nil {
					return errors.New("expected response limit error")
				}
				failure := partialRetryFailure(req)
				failure.Err = callbackErr // A provider wrapper cannot turn a local limit into recovery permission.
				return failure
			}}
			var stdout bytes.Buffer
			err := runRunnerTask(t, r, tc.actor, "Bound this response", &stdout)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf(prompts.ChildResponseTooLarge, tc.limit)) {
				t.Fatalf("limit error = %v", err)
			}
			if requests != 1 {
				t.Fatalf("local text-limit failure retried %d requests", requests)
			}
			want := "Accepted prefix"
			if tc.aside {
				want = ""
			}
			if stdout.String() != want {
				t.Fatalf("output = %q, want %q", stdout.String(), want)
			}
			entries, err := r.Store.Branch(r.Current(), 0)
			if err != nil {
				t.Fatal(err)
			}
			seenPartial := false
			for _, entry := range entries {
				if entry.Kind != "message" || entry.Actor != tc.actor {
					continue
				}
				view, err := r.Store.ReadView(context.Background(), entry)
				if err != nil {
					t.Fatal(err)
				}
				if view.Message == nil {
					continue
				}
				if view.Message.Content == prompts.Recovery {
					t.Error("local failure added a recovery warning")
				}
				if view.Message.Type == llm.TypeAssistant {
					seenPartial = true
					if view.Message.State != nil || view.Message.Content != "Accepted prefix" {
						t.Errorf("incorrect partial output: %+v", view.Message)
					}
				}
			}
			if !seenPartial {
				t.Error("local text-limit failure lost partial assistant evidence")
			}
		})
	}
}
