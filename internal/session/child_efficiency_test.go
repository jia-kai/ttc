package session

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"ttc/internal/history"
	"ttc/internal/jobs"
	"ttc/internal/llm"
)

func TestChildDeliversBoundedFinalAnswerWithoutCommentary(t *testing.T) {
	answer := "Final answer:\n" + strings.Repeat("界", history.MaxChildAnswerBytes/3+100)
	r, _ := runtimeFixture(t, []llm.ScriptResponse{
		{Text: "Intermediate commentary must not become the answer.", Calls: []llm.ToolCall{{ID: "list", Name: "job_list", Arguments: []byte(`{}`)}}},
		{Calls: []llm.ToolCall{finishCall(answer)}},
	})
	r.Emit = nil
	launch := launchAudit(t, r)
	result := waitChild(t, r, launch)
	requireChildLifecycle(t, result, "completed", "idle")
	delivered, ok := result["answer"].(string)
	if !ok || delivered == "" || len(delivered) > history.MaxChildAnswerBytes || !utf8.ValidString(delivered) || !strings.HasPrefix(answer, delivered) || result["answer_truncated"] != true {
		t.Fatal("invalid delivered answer", result)
	}
	if result["stdout"] != nil || launch["answer"] != nil || len(pendingMainNotices(t, r)) != 1 {
		t.Fatal("duplicated answer", launch, result)
	}
	entry, err := r.Store.Entry(int64(result["result_entry_id"].(float64)))
	if err != nil {
		t.Fatal(err)
	}
	var original llm.Message
	if err := json.Unmarshal(entry.Content, &original); err != nil || len(original.Calls) != 1 || original.Calls[0].Name != "finish_assignment" {
		t.Fatal("immutable terminal tool call lost", err)
	}
	var full struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal(original.Calls[0].Arguments, &full); err != nil || full.Answer != answer {
		t.Fatal("full immutable answer lost", err)
	}
}

func TestChildAnswerDeliveredOnceAcrossCompaction(t *testing.T) {
	for _, command := range []string{"/compact", "/force-compact"} {
		t.Run(command, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			r.selection.Model.Budget.RecentTokensMin = 0
			r.selection.Model.Budget.RecentTokensMax = 256
			seedCompactionHistory(t, r, strings.Repeat("Earlier research context. ", 100))
			started, release := make(chan struct{}), make(chan struct{})
			const answer = "The audit found one actionable issue."
			const summary = "An audit is running; consume its completion answer."
			mainCalls, delivered := 0, 0
			r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				text := "Parent is waiting for the child."
				if req.NoTools {
					text = summary
				} else if strings.HasPrefix(req.ConversationID, "agent_") {
					close(started)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					if err := emitFinish(emit, answer); err != nil {
						return err
					}
					text = ""
				} else {
					mainCalls++
					if mainCalls == 1 {
						call := llm.ToolCall{ID: "background", Name: "subagent", Arguments: []byte(`{"assignment":"audit","id":"sub:audit","action":"new"}`)}
						if err := emit(llm.StreamEvent{Kind: "call", Call: &call}); err != nil {
							return err
						}
						text = ""
					}
					for _, m := range req.Messages {
						if m.Role() != "user" || !m.Type.IsRuntime() {
							continue
						}
						var finish childNotification
						if json.Unmarshal([]byte(m.Content), &finish) == nil && finish.Type == "child_turn_finished" {
							if finish.Answer == nil || *finish.Answer != answer || finish.Truncated || m.EventSeq == 0 {
								t.Error("invalid child completion", finish, m.EventSeq)
							}
							delivered++
							text = "Parent consumed the child answer directly."
						}
					}
				}
				if text != "" {
					if err := emit(llm.StreamEvent{Kind: "text", Text: text}); err != nil {
						return err
					}
				}
				return emit(llm.StreamEvent{Kind: "completed", Usage: &llm.Usage{InputTokens: 100, OutputTokens: 10}})
			}}
			m := llm.Message{Type: llm.TypeUserInput, Content: "Launch an audit"}
			if _, err := r.Run(&m); err != nil {
				t.Fatal(err)
			}
			receive(t, started)
			views := r.ChildViews("main")
			if len(views) != 1 {
				t.Fatal(views)
			}
			if _, err := r.Command(command); err != nil {
				t.Fatal(err)
			}
			messages, err := r.Store.Messages(r.Current())
			if err != nil || len(messages) == 0 || !reflect.DeepEqual(messages[0], llm.NewCompactionContext(summary)) {
				t.Fatal("normal/forced handoff did not persist the exact typed context", messages, err)
			}
			close(release)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := r.jobs().Wait(ctx, "main", views[0].JobID, nil); err != nil {
				t.Fatal(err)
			}
			if !r.HasNotifications() {
				t.Fatal("missing completion")
			}
			if _, err := r.Run(nil); err != nil {
				t.Fatal(err)
			}
			if delivered != 1 || mainCalls != 3 || r.HasNotifications() || len(r.ChildViews("main")) != 1 {
				t.Fatal("completion duplicated or required retrieval", delivered, mainCalls)
			}
			if totals := r.UsageSnapshot().Totals; totals.Requests != 5 || totals.ReportedRequests != 5 || totals.Tokens.InputTokens != 500 {
				t.Fatal("usage lost across compaction/child delivery", totals)
			}
		})
	}
}

func TestChildResultUsesCommittedCompletionBeforeJobSnapshot(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	child := &codingChild{id: "sub:fixture", state: "running"} // A later assignment may already be running.
	assignment := &childAssignment{turn: "ct", completion: history.ChildFinish{Outcome: "completed", ContextState: "idle", ResultEntry: 2, Answer: "final answer"}}
	for _, status := range []string{"running", "completed"} {
		result := r.childResult(child, assignment, jobs.Snapshot{Status: status, Stdout: "Intermediate commentary or final answer", Stderr: "PRIVATE_STDERR_SENTINEL"})
		requireChildLifecycle(t, result, "completed", "idle")
		object := requireNoChildDiagnostics(t, result)
		if object["answer"] != nil || object["stdout"] != nil || object["finish_event_seq"] != nil {
			t.Fatal("launch duplicates completion", result)
		}
	}
}
