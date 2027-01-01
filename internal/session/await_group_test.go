package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	contextbuild "ttc/internal/context"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

// A task stays live until the test supplies a result or the manager stops it.
func awaitGroupTask(t *testing.T, r *Runtime, owner string, background bool) (string, chan<- error) {
	t.Helper()
	finish := make(chan error, 1)
	id, err := startTaskID(r.jobs(), owner, jobs.TaskOptions{Kind: "fixture", Background: background}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
		select {
		case err := <-finish:
			return jobs.TaskResult{}, err
		case <-ctx.Done():
			return jobs.TaskResult{}, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return id, finish
}

// Exercise registration and settlement together. When provided, interrupt runs
// on the test goroutine and can synchronize on the runtime's awaiting event.
func awaitGroupBatch(t *testing.T, r *Runtime, actor, args string, interrupt func()) string {
	t.Helper()
	calls := []llm.ToolCall{{ID: "park", Name: "await", Arguments: []byte(args)}}
	turn, ids := batchIntents(t, r, actor, calls)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	var records []tool.Record
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		records, err = r.runToolBatch(ctx, turn, actor, r.Tools, calls, ids, nil)
	}()
	defer func() { cancel(); <-done }()
	if interrupt != nil {
		interrupt()
	}
	<-done
	if err != nil {
		t.Fatal(err)
	}
	return string(records[0].Result)
}

func TestAwaitGroupDefaultAllLeavesCompletionNoticesPending(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "group wait")
	unrelated, _ := awaitGroupTask(t, r, "main", true)
	selected, _ := awaitGroupTask(t, r, "main", true)
	live, _ := awaitGroupTask(t, r, "main", true)
	// Stop joins publication, unlike Wait, so both notices are pending at
	// registration. A zero deadline distinguishes timeout from early wakeup.
	for _, id := range []string{unrelated, selected} {
		if _, err := r.jobs().Stop("main", id); err != nil {
			t.Fatal(err)
		}
	}
	args := fmt.Sprintf(`{"job_ids":[%q,%q],"deadline_seconds":0}`, selected, live)
	assertAwaitResult(t, awaitGroupBatch(t, r, "main", args, nil), true)
	notices := pendingMainNotices(t, r)
	if len(notices) != 3 || !strings.Contains(notices[0].Content, unrelated) || !strings.Contains(notices[1].Content, selected) || !strings.Contains(notices[2].Content, "await_deadline") {
		t.Fatal("expected both completions followed by deadline", notices)
	}
}

func TestAwaitGroupCountsAlreadyFailedAndCancelled(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "group wait")
	// Foreground tasks have no completion notices to wake an ordinary await.
	failed, finish := awaitGroupTask(t, r, "main", false)
	cancelled, _ := awaitGroupTask(t, r, "main", false)
	live, _ := awaitGroupTask(t, r, "main", false)
	finish <- errors.New("fixture failure")
	if v, err := r.jobs().Wait(t.Context(), "main", failed, nil); err != nil || v.Status != "failed" {
		t.Fatal(v, err)
	}
	// Join the rest of publication before testing an immediate deadline.
	if _, err := r.jobs().Stop("main", failed); err != nil {
		t.Fatal(err)
	}
	if v, err := r.jobs().Stop("main", cancelled); err != nil || v.Status != "cancelled" {
		t.Fatal(v, err)
	}
	args := fmt.Sprintf(`{"job_ids":[%q,%q,%q],"min_completed":2,"deadline_seconds":0}`, live, failed, cancelled)
	assertAwaitResult(t, awaitGroupBatch(t, r, "main", args, nil), true)
	if notices := pendingMainNotices(t, r); len(notices) != 0 {
		t.Fatal("satisfied threshold should win over deadline", notices)
	}
}

func TestAwaitGroupMainWakesOnDescendantCompletion(t *testing.T) {
	r, events := runtimeFixture(t, nil)
	seedRuntime(t, r, "group wait")
	id, finish := awaitGroupTask(t, r, "sub:worker", true)
	args := fmt.Sprintf(`{"job_ids":[%q]}`, id)
	result := awaitGroupBatch(t, r, "main", args, func() {
		waitForAwait(t, events, "main")
		finish <- nil
	})
	assertAwaitResult(t, result, true)
}

func TestAwaitGroupLiveThresholdAndDeferredChild(t *testing.T) {
	r, events := runtimeFixture(t, nil)
	release := make(chan struct{})
	r.Provider = &childProvider{stream: func(ctx context.Context, _ llm.Request, emit func(llm.StreamEvent) error) error {
		select {
		case <-release:
			return emitFinish(emit, "child answer")
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	const spawn = `{"action":"new","id":"sub:probe","assignment":"report"}`
	turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "child", Name: "subagent", Arguments: []byte(spawn)}})
	child := childInvocation(t, r, ids[0], spawn)["job_id"].(string)
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	unrelated, _ := awaitGroupTask(t, r, "main", true)
	second, finish := awaitGroupTask(t, r, "main", true)
	third, _ := awaitGroupTask(t, r, "main", true)
	args := fmt.Sprintf(`{"job_ids":[%q,%q,%q],"min_completed":2}`, child, second, third)
	result := awaitGroupBatch(t, r, "main", args, func() {
		waitForAwait(t, events, "main")
		if _, err := r.jobs().Stop("main", unrelated); err != nil {
			t.Fatal(err)
		}
		close(release)
		if _, err := r.jobs().Wait(t.Context(), "main", child, nil); err != nil {
			t.Fatal(err)
		}
		r.orderMu.Lock()
		early := !r.awaiting["main"] || r.awaitPendingLocked("main")
		r.orderMu.Unlock()
		if early {
			t.Fatal("unrelated or subthreshold completion resumed group wait")
		}
		finish <- nil
	})
	assertAwaitResult(t, result, true)
	notices := pendingMainNotices(t, r)
	if len(notices) != 3 || !strings.Contains(notices[0].Content, unrelated) || !strings.Contains(notices[1].Content, "child answer") || !strings.Contains(notices[2].Content, second) {
		t.Fatal("missing or reordered completion notices", notices)
	}
}

func TestAwaitGroupInterrupts(t *testing.T) {
	for _, source := range []string{"timer", "steering", "send_message"} {
		t.Run(source, func(t *testing.T) {
			r, events := runtimeFixture(t, nil)
			seedRuntime(t, r, "Interrupt group wait")
			child := messageFixtureChild(r, "sub:probe")
			r.openMainAdmission(t.Context())
			id, _ := awaitGroupTask(t, r, "main", true)
			args := fmt.Sprintf(`{"job_ids":[%q]}`, id)
			result := awaitGroupBatch(t, r, "main", args, func() {
				waitForAwait(t, events, "main")
				switch source {
				case "timer":
					r.publishTimer(wakeup{actor: "main", ID: "wake_fixture", Fired: 1, Message: "review"})
				case "steering":
					if err := r.Steer(contextbuild.Input{Text: "review"}); err != nil {
						t.Fatal(err)
					}
				case "send_message":
					if got := r.sendToRoot(t.Context(), child, child.id, "review"); got["state"] != "queued" {
						t.Fatal(got)
					}
				}
			})
			assertAwaitResult(t, result, true)
		})
	}
}

func TestAwaitGroupRejectsInvalidSelection(t *testing.T) {
	for name, fields := range map[string]string{
		"empty":      `"job_ids":[]`,
		"blank":      `"job_ids":[" "]`,
		"wrong_type": `"job_ids":"ID"`,
		"duplicate":  `"job_ids":["ID","ID"]`,
		"unknown":    `"job_ids":["ID","job_missing"]`,
		"no_list":    `"min_completed":1`,
		"zero":       `"job_ids":["ID"],"min_completed":0`,
		"negative":   `"job_ids":["ID"],"min_completed":-1`,
		"too_many":   `"job_ids":["ID"],"min_completed":2`,
		"fractional": `"job_ids":["ID"],"min_completed":0.5`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			seedRuntime(t, r, "group wait")
			id, _ := awaitGroupTask(t, r, "main", true)
			args := `{"deadline_seconds":0,` + strings.ReplaceAll(fields, "ID", id) + `}`
			assertGroupRejected(t, awaitGroupBatch(t, r, "main", args, nil))
		})
	}
}

func TestAwaitGroupChildAccess(t *testing.T) {
	for _, access := range []string{"owned", "inaccessible", "read_grant", "self"} {
		t.Run(access, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			seedRuntime(t, r, "Child group access")
			child := messageFixtureChild(r, "sub:probe")
			owner := "sub:sibling"
			if access == "owned" || access == "self" {
				owner = child.id
			}
			id, _ := awaitGroupTask(t, r, owner, true)
			switch access {
			case "read_grant":
				r.jobs().AddReadGrants(child.id, []string{id})
			case "self":
				child.job, child.assignment.job = id, id
			}
			args := fmt.Sprintf(`{"job_ids":[%q],"deadline_seconds":0}`, id)
			result := awaitGroupBatch(t, r, child.id, args, nil)
			if access == "owned" {
				assertAwaitResult(t, result, true)
				return
			}
			assertGroupRejected(t, result)
			var reply struct {
				Error tool.Error `json:"error"`
			}
			if err := json.Unmarshal([]byte(result), &reply); err != nil {
				t.Fatal(err)
			}
			code, message := "not_found", fmt.Sprintf(prompts.JobIDsNotFound, []string{id})
			switch access {
			case "read_grant":
				code, message = "permission_denied", prompts.AwaitReadOnly
			case "self":
				code, message = "invalid_arguments", fmt.Sprintf(prompts.AwaitSelf, id)
			}
			if reply.Error.Code != code || reply.Error.Message != message {
				t.Fatalf("want %s: %s, got %s", code, message, result)
			}
		})
	}
}

func assertGroupRejected(t *testing.T, result string) {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(result), &value); err != nil || value["ok"] != false || value["error"] == nil || value["wait_time_seconds"] != nil {
		t.Fatalf("expected rejection before registration, got %s", result)
	}
}
