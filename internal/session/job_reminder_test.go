package session

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

func finishUnreadJob(t *testing.T, r *Runtime, owner, kind string) string {
	t.Helper()
	id, err := startTaskID(r.jobs(), owner, jobs.TaskOptions{Kind: kind}, func(context.Context, io.Writer, io.Writer) (jobs.TaskResult, error) {
		return jobs.TaskResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.jobs().Wait(t.Context(), owner, id, nil); err != nil {
		t.Fatal(err)
	}
	return id
}

func checkJobReminderCount(t *testing.T, messages []llm.Message, want int, id string) {
	t.Helper()
	count := 0
	for _, m := range messages {
		if m.Type == llm.TypeRuntimeInstruction && strings.Contains(m.Content, "job_mark_read") {
			for _, wantText := range []string{id, "ids=[", "job_list(job_ids=[...])", "job_mark_read(ids=[...])", `job_mark_read(ids="*")`} {
				if !strings.Contains(m.Content, wantText) {
					t.Fatalf("reminder missing %s: %s", wantText, m.Content)
				}
			}
			count++
		}
	}
	if count != want {
		t.Fatalf("got %d job reminders, want %d", count, want)
	}
}

func TestJobReminderMainAdmission(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Check results")
	turn := admissionTurn(t, r)
	oldest := finishUnreadJob(t, r, "main", "shell")
	for range 63 {
		finishUnreadJob(t, r, "main", "shell")
	}
	admit := func(want int) {
		t.Helper()
		a, _, err := r.admitMain(t.Context(), turn, r.selection)
		if err != nil {
			t.Fatal(err)
		}
		checkJobReminderCount(t, a.input.Messages, want, oldest)
		stored, err := r.Store.Messages(r.Current())
		if err != nil {
			t.Fatal(err)
		}
		checkJobReminderCount(t, stored, want, oldest)
	}
	admit(0) // Exactly 64 finished, all unread but none aged.
	finishUnreadJob(t, r, "main", "shell")
	small := r.selection
	small.Model.Budget.ContextLimit = 1
	if _, _, err := r.admitMain(t.Context(), turn, small); !errors.Is(err, errNeedsCompaction) {
		t.Fatalf("oversized admission: %v", err)
	}
	admit(1) // A refused request must not start the cooldown.
	admit(1) // The prior instruction remains in history on retry.
	r.orderMu.Lock()
	r.lastJobReminder["main"] = time.Now().Add(-5 * time.Minute)
	r.orderMu.Unlock()
	admit(2)
	if err := r.jobs().MarkRead("main", map[string]struct{}{oldest: {}}); err != nil {
		t.Fatal(err)
	}
	r.orderMu.Lock()
	r.lastJobReminder["main"] = time.Now().Add(-5 * time.Minute)
	r.orderMu.Unlock()
	admit(2) // Only the 64 recent jobs remain; prior reminders stay in history.
}

func TestJobReminderChildAdmission(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Check child results")
	const actor = "main/child_a"
	turn, err := r.Store.BeginChildTurn(r.Current(), actor, r.selection)
	if err != nil {
		t.Fatal(err)
	}
	task := childTask{actor: actor, turn: turn, input: childModelInput(actor, r.selection, r.Tools, nil, false), tools: r.Tools}
	r.orderMu.Lock()
	r.publishedChildren[actor] = tool.ChildView{ID: actor, ChildState: "running"}
	r.orderMu.Unlock()
	id := finishUnreadJob(t, r, actor, "shell")
	ageFinishedJobs(t, r)
	messages := []llm.Message{{Type: llm.TypeUserInput, Content: "Inspect results"}}
	first, cursor, err := r.admitChild(t.Context(), task, messages, contextCursor{}, llm.LivePrefix{})
	if err != nil {
		t.Fatal(err)
	}
	checkJobReminderCount(t, first.input.Messages, 1, id)
	retry, _, err := r.admitChild(t.Context(), task, first.Messages, cursor, first.prefix)
	if err != nil {
		t.Fatal(err)
	}
	checkJobReminderCount(t, retry.input.Messages, 1, id)
}

func TestJobReminderRoutingAndCooldown(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Route reminders")
	const active, idle = "main/child_active", "main/child_idle"
	// Closed children no longer appear in publishedChildren. Assignment and
	// aside results belong to main even though their jobs run under child IDs.
	recipients := map[string]string{
		finishUnreadJob(t, r, "main", "shell"):              "main",
		finishUnreadJob(t, r, active, "subagent"):           "main",
		finishUnreadJob(t, r, "main/btw_a", "btw"):          "main",
		finishUnreadJob(t, r, "main/child_closed", "shell"): "main",
		finishUnreadJob(t, r, active, "shell"):              active,
		finishUnreadJob(t, r, idle, "shell"):                idle,
	}
	ageFinishedJobs(t, r)
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	r.publishedChildren[active] = tool.ChildView{ID: active, ChildState: "running"}
	r.publishedChildren[idle] = tool.ChildView{ID: idle, ChildState: "idle"}
	now := time.Now()
	r.lastJobReminder["main"] = now
	if got := r.jobReminderLocked("main", now.Add(5*time.Minute-time.Nanosecond), nil); got != nil {
		t.Fatalf("reminder before cooldown expired: %v", got)
	}
	for _, actor := range []string{active, idle, "main"} {
		at := now
		if actor == "main" {
			at = now.Add(5 * time.Minute)
		}
		m := r.jobReminderLocked(actor, at, nil)
		if m == nil || m.Type != llm.TypeRuntimeInstruction || !strings.Contains(m.Content, "job_mark_read") {
			t.Fatalf("%s: invalid reminder: %v", actor, m)
		}
		for id, recipient := range recipients {
			if strings.Contains(m.Content, id) != (recipient == actor) {
				t.Errorf("%s belongs to %s; got reminder for %s: %s", id, recipient, actor, m.Content)
			}
		}
	}
}
