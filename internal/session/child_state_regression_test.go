package session

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"ttc/internal/historytest"
	"ttc/internal/jobs"
	"ttc/internal/llm"
)

func TestRetainedChildAdmissionFailurePreservesIdleState(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	var conversations []string
	r.Provider = &childProvider{stream: func(ctx context.Context, request llm.Request, emit func(llm.StreamEvent) error) error {
		conversations = append(conversations, request.ConversationID)
		if len(conversations) == 2 {
			found := false
			for _, message := range request.Messages {
				found = found || message.Content == "original assignment"
			}
			if !found {
				t.Error("resumed child lost retained conversation")
			}
		}
		return emitFinish(emit, "Retained answer")
	}}
	const id = "sub:retained"
	const args = `{"id":"sub:retained","action":"new","assignment":"original assignment"}`
	turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(args)}})
	first := childInvocation(t, r, ids[0], args)
	requireChildLifecycle(t, waitChild(t, r, first), "completed", "idle")
	_, err := startTaskID(r.jobs(), id, jobs.TaskOptions{Kind: "fixture", Background: true}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
		<-ctx.Done()
		return jobs.TaskResult{}, ctx.Err()
	})
	if err == nil {
		t.Fatal("idle child accepted work outside an assignment")
	}
	r.coordinator.childMu.Lock()
	child := r.coordinator.children[id]
	beforeView, beforeSelection := child.view(), child.selection
	beforeKey := child.cacheKey
	r.coordinator.childMu.Unlock()

	// Fail only the retained actor's next turn, leaving parent persistence intact.
	if _, err := historytest.DB(t, r.Store).Exec(`CREATE TRIGGER reject_retained_turn BEFORE INSERT ON turns WHEN NEW.actor_id='sub:retained' BEGIN SELECT RAISE(ABORT,'synthetic retained admission failure'); END`); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"resume", "clear"} {
		failed := childInvocation(t, r, ids[0], fmt.Sprintf(`{"action":%q,"id":"sub:retained","assignment":"rejected followup"}`, action))
		if failed["ok"] == true || !strings.Contains(fmt.Sprint(failed), "synthetic retained admission failure") {
			t.Fatalf("expected injected admission error: %v", failed)
		}
		if len(conversations) != 1 {
			t.Fatal("failed admission ran provider", conversations)
		}
		if live := r.ChildViews("main"); len(live) != 1 || live[0] != beforeView {
			t.Fatal("failed admission changed live idle view", live, beforeView)
		}
		r.coordinator.childMu.Lock()
		retained := r.coordinator.children[id]
		unchanged := retained != nil && retained.assignment == nil && reflect.DeepEqual(retained.selection, beforeSelection) && retained.cacheKey == beforeKey
		r.coordinator.childMu.Unlock()
		if !unchanged {
			t.Fatal("failed admission mutated retained context")
		}
	}
	if _, err := historytest.DB(t, r.Store).Exec(`DROP TRIGGER reject_retained_turn`); err != nil {
		t.Fatal(err)
	}
	resumed := childInvocation(t, r, ids[0], `{"action":"resume","id":"sub:retained","assignment":"continue"}`)
	requireChildLifecycle(t, waitChild(t, r, resumed), "completed", "idle")
	if resumed["child_id"] != id || resumed["job_id"] == first["job_id"] || len(conversations) != 2 || conversations[0] != conversations[1] {
		t.Fatal("retained child could not resume", resumed, conversations)
	}
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
}

func TestStopChildJoinsOwnedJobsBeforeReuse(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	ready := make(chan string, 1)
	const id = "sub:worker"
	r.Provider = &childProvider{stream: func(ctx context.Context, _ llm.Request, emit func(llm.StreamEvent) error) error {
		owned, err := startTaskID(r.jobs(), id, jobs.TaskOptions{Kind: "fixture", Background: true}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
			<-ctx.Done()
			return jobs.TaskResult{}, ctx.Err()
		})
		if err != nil {
			return err
		}
		ready <- owned
		<-ctx.Done()
		return ctx.Err()
	}}
	const args = `{"id":"sub:worker","action":"new","assignment":"start work"}`
	_, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(args)}})
	launch := childInvocation(t, r, ids[0], args)
	owned := receive(t, ready)
	stopped, err := r.StopChild(t.Context(), "main", id)
	if err != nil {
		t.Fatal(err)
	}
	requireChildLifecycle(t, stopped, "cancelled", "idle")
	if view, err := r.jobs().View("main", owned); err != nil || view.Status != "cancelled" {
		t.Fatal("StopChild returned without stopping and joining owned job", view, err)
	}
	requireChildLifecycle(t, waitChild(t, r, launch), "cancelled", "idle")
}
