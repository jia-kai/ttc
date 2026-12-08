package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gdamore/tcell/v3"
	"go.yaml.in/yaml/v3"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/session"
)

// notificationRetryProvider gates a failed request without using real deadlines
// or network calls. Requests after the failure use the successful offline script.
type notificationRetryProvider struct {
	llm.Script
	mu        sync.Mutex
	requests  []llm.Request
	failures  map[int]bool // One-based request indexes.
	shells    map[int]llm.ToolCall
	ready     chan struct{}
	release   chan struct{}
	interrupt bool
}

func (p *notificationRetryProvider) Stream(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	call := len(p.requests)
	fails := p.failures[call]
	shell, launch := p.shells[call]
	p.mu.Unlock()
	if fails {
		if call == 2 {
			close(p.ready)
			if p.interrupt {
				<-ctx.Done()
				return ctx.Err()
			}
			select {
			case <-p.release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return context.DeadlineExceeded
	}
	if launch {
		fixture := llm.Script{Responses: []llm.ScriptResponse{{Calls: []llm.ToolCall{shell}}}}
		return fixture.Stream(ctx, req, emit)
	}
	return p.Script.Stream(ctx, req, emit)
}

func (p *notificationRetryProvider) snapshot() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.Request(nil), p.requests...)
}

func newNotificationRetryUI(t *testing.T, oversized, interrupt bool, labels ...string) (*questionTestUI, *notificationRetryProvider, []gatedShellFixture) {
	t.Helper()
	p := &notificationRetryProvider{
		Script: llm.Script{Responses: []llm.ScriptResponse{
			{Text: "Seed completed."},
			{Text: "Research handoff completed."},
			{Text: "Pending notices delivered."},
			{Text: "Fresh notice automatically delivered."},
		}},
		failures: map[int]bool{2: true}, ready: make(chan struct{}), release: make(chan struct{}), interrupt: interrupt,
	}
	var fixtures []gatedShellFixture
	u := newQuestionTestUIWithSetup(t, p, nil, func(r *session.Runtime) {
		fixtures = seedGatedShellFixtures(t, r, labels...)
		seed := llm.Message{Type: llm.TypeUserInput, Content: "Seed research history"}
		if _, err := r.Run(&seed); err != nil {
			t.Fatal(err)
		}
		if oversized {
			for _, message := range []llm.Message{
				{Type: llm.TypeUserInput, Content: "Older research task"},
				{Type: llm.TypeAssistant, Content: compactionFixtureEvidence(t, p.snapshot()[0])},
			} {
				if _, err := r.Store.Append(r.Current(), "", "main", "message", message.Role(), true, message); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	return u, p, fixtures
}

func waitNotificationRetryRequest(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("failed provider request did not start")
	}
}

func assertNotificationRetryPaused(t *testing.T, u *questionTestUI, p *notificationRetryProvider, calls int) {
	t.Helper()
	u.wait(t, "Auto-wake paused")
	// Exercise multiple idle scheduler ticks, including fresh runtime events.
	deadline := time.NewTimer(550 * time.Millisecond)
	defer deadline.Stop()
	for {
		select {
		case <-u.screen.frames:
		case <-deadline.C:
			if got := len(p.snapshot()); got != calls {
				t.Fatalf("paused frontend retried provider: got %d calls, want %d", got, calls)
			}
			if !u.runtime.HasNotifications() {
				t.Fatal("failed foreground work consumed queued notifications")
			}
			return
		}
	}
}

func assertNotificationDelivered(t *testing.T, u *questionTestUI, req llm.Request, id string) {
	t.Helper()
	found := 0
	for _, message := range req.Messages {
		if message.Type.IsRuntime() && strings.Contains(message.Content, `"job_id":"`+id+`"`) && strings.Contains(message.Content, `"type":"job_exit"`) {
			found++
		}
	}
	if found != 1 || u.runtime.HasNotifications() {
		t.Fatal("pending notification lost, duplicated, or not consumed", found, u.runtime.HasNotifications())
	}
}

// latestRetainedInputText reads the known projected transport after a successful
// fixture compaction. It does not classify ordinary authored messages by text.
func latestRetainedInputText(t *testing.T, req llm.Request) string {
	t.Helper()
	message := latestHumanInput(req)
	const start, end = "<retained_inputs>\n", "\n</retained_inputs>"
	if message.Type != llm.TypeUserInput || !strings.HasPrefix(message.Content, start) || !strings.HasSuffix(message.Content, end) {
		t.Fatalf("expected retained-input transport after compaction: %+v", message)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(message.Content, start), end)
	var latest string
	count := 0
	for body != "" {
		header, rest, ok := strings.Cut(body, ":\n")
		if !ok || !strings.HasPrefix(header, "<<<") {
			t.Fatalf("invalid retained-input payload header: %q", body)
		}
		id := strings.TrimPrefix(header, "<<<")
		metadata, rest, ok := strings.Cut(rest, ">>>\n")
		if !ok {
			t.Fatalf("missing retained-input metadata terminator: %q", body)
		}
		var fields llm.PayloadMetadata
		decoder := yaml.NewDecoder(strings.NewReader(metadata))
		decoder.KnownFields(true)
		if err := decoder.Decode(&fields); err != nil {
			t.Fatalf("invalid retained-input metadata: %v\n%s", err, metadata)
		}
		if fields.Kind != "retained_input" {
			t.Fatalf("wrong retained-input payload kind: %+v", fields)
		}
		text, tail, ok := strings.Cut(rest, "\n<<</"+id+">>>")
		if !ok {
			t.Fatalf("missing retained-input closing marker: %q", body)
		}
		latest = text
		count++
		if tail != "" && !strings.HasPrefix(tail, "\n") {
			t.Fatalf("invalid retained-input separator: %q", tail)
		}
		body = strings.TrimPrefix(tail, "\n")
	}
	if count == 0 {
		t.Fatal("retained-input fixture contains no payloads")
	}
	return latest
}

func TestNotificationCompactionFailurePausesAutomaticRetryAndExplicitRecoveryResumes(t *testing.T) {
	for _, recovery := range []string{"compact", "force-compact", "prompt", "model", "load"} {
		t.Run(recovery, func(t *testing.T) {
			u, p, jobs := newNotificationRetryUI(t, true, false, "original completion", "fresh completion while paused")
			// /load retires the old shell manager. Start the last job in the
			// recovered turn so that its completion belongs to the new session.
			later := gatedShellFixture{label: "completion after recovery", gate: filepath.Join(u.runtime.Workspace.Root, ".ttc-test-release-after-recovery")}
			p.mu.Lock()
			p.shells = map[int]llm.ToolCall{4: later.call(t)}
			p.mu.Unlock()
			id := jobs[0].complete(t, u.runtime)
			waitNotificationRetryRequest(t, p.ready)
			if !p.snapshot()[1].NoTools {
				t.Fatal("fixture did not trigger automatic compaction")
			}
			close(p.release)
			assertNotificationRetryPaused(t, u, p, 2)
			fresh := jobs[1].complete(t, u.runtime)
			// Inspection is not permission to retry the failed request.
			u.typeText("/jobs")
			u.key(tcell.KeyEnter)
			u.wait(t, "jobs · Esc closes")
			u.key(tcell.KeyEscape)
			assertNotificationRetryPaused(t, u, p, 2)
			before := u.runtime.Current()
			switch recovery {
			case "compact", "force-compact":
				u.typeText("/" + recovery)
			case "prompt":
				u.typeText("Retry the research")
			case "model":
				u.typeText("/model scripted none")
			case "load":
				u.typeText("/load " + before)
			}
			u.key(tcell.KeyEnter)
			if recovery == "compact" || recovery == "force-compact" {
				u.wait(t, "Command result")
				u.key(tcell.KeyEscape)
			}
			u.wait(t, "Pending notices delivered.")
			u.wait(t, "Turn complete")
			requests := p.snapshot()
			if len(requests) != 5 || !requests[2].NoTools || requests[3].NoTools || requests[4].NoTools || u.runtime.Current() == before {
				t.Fatal("explicit recovery did not compact once and deliver", len(requests), u.runtime.Current())
			}
			assertNotificationDelivered(t, u, requests[3], id)
			assertNotificationDelivered(t, u, requests[3], fresh)
			if recovery == "prompt" && latestRetainedInputText(t, requests[3]) != "Retry the research" {
				t.Fatal("explicit retry prompt was not admitted")
			}
			// A successful explicit recovery must reopen later automatic wakeups.
			next := later.complete(t, u.runtime)
			u.wait(t, "Fresh notice automatically delivered.")
			u.wait(t, "Turn complete")
			assertNotificationDelivered(t, u, p.snapshot()[5], next)
		})
	}
}

func TestNotificationCompactionInterruptionDoesNotStarveQueuedPrompt(t *testing.T) {
	u, p, jobs := newNotificationRetryUI(t, true, true, "completion before interrupt")
	id := jobs[0].complete(t, u.runtime)
	waitNotificationRetryRequest(t, p.ready)
	u.typeText("Queued retry after interruption")
	u.screen.EventQ() <- tcell.NewEventKey(tcell.KeyEnter, "", tcell.ModAlt)
	u.wait(t, "Queued · Queued retry after interruption")
	u.key(tcell.KeyEscape)
	u.key(tcell.KeyEscape)
	u.wait(t, "Pending notices delivered.")
	u.wait(t, "Turn complete")
	requests := p.snapshot()
	if len(requests) != 4 || latestRetainedInputText(t, requests[3]) != "Queued retry after interruption" {
		t.Fatal("notifications starved queued retry input", len(requests))
	}
	assertNotificationDelivered(t, u, requests[3], id)
}

func TestFailedManualCompactionKeepsAutomaticNotificationsPaused(t *testing.T) {
	for _, command := range []string{"/compact", "/force-compact"} {
		t.Run(command, func(t *testing.T) {
			u, p, jobs := newNotificationRetryUI(t, true, false, "pending manual recovery")
			// Both automatic and first manual compaction fail; only the second manual
			// attempt succeeds. Failed recovery must not reopen notification-only turns.
			p.mu.Lock()
			p.failures[3] = true
			p.mu.Unlock()
			id := jobs[0].complete(t, u.runtime)
			waitNotificationRetryRequest(t, p.ready)
			close(p.release)
			assertNotificationRetryPaused(t, u, p, 2)
			u.typeText(command)
			u.key(tcell.KeyEnter)
			u.wait(t, "Error: context deadline exceeded")
			assertNotificationRetryPaused(t, u, p, 3)
			u.typeText(command)
			u.key(tcell.KeyEnter)
			u.wait(t, "Command result")
			u.key(tcell.KeyEscape)
			u.wait(t, "Pending notices delivered.")
			u.wait(t, "Turn complete")
			assertNotificationDelivered(t, u, p.snapshot()[4], id)
		})
	}
}

func TestForegroundFailurePausesFreshNotificationsUntilUserPrompt(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupt=%v", interrupt), func(t *testing.T) {
			u, p, jobs := newNotificationRetryUI(t, false, interrupt, "new completion after foreground failure")
			u.typeText("Foreground work")
			u.key(tcell.KeyEnter)
			waitNotificationRetryRequest(t, p.ready)
			if interrupt {
				u.wait(t, "Working") // Interrupt targets the execution actually rendered to the human.
				u.key(tcell.KeyEscape)
				u.key(tcell.KeyEscape)
			} else {
				close(p.release)
			}
			u.wait(t, "Auto-wake paused")
			id := jobs[0].complete(t, u.runtime)
			assertNotificationRetryPaused(t, u, p, 2)
			u.typeText("Explicit retry")
			u.key(tcell.KeyEnter)
			u.wait(t, "Research handoff completed.")
			u.wait(t, "Turn complete")
			requests := p.snapshot()
			if len(requests) != 3 || requests[2].NoTools || latestHumanInput(requests[2]).Content != "Explicit retry" {
				t.Fatal("explicit foreground retry did not run", len(requests))
			}
			assertNotificationDelivered(t, u, requests[2], id)
			notice, input, wakeup, count := -1, -1, -1, 0
			for i, message := range requests[2].Messages {
				if message.Type == llm.TypeRuntimeInstruction && message.Content == prompts.SessionUserInterrupted {
					notice, count = i, count+1
					if message.Role() != "developer" {
						t.Fatal("interruption notice has wrong role", message.Role())
					}
				}
				if message.Type == llm.TypeUserInput && message.Content == "Explicit retry" {
					input = i
				}
				if message.Type == llm.TypeRuntimeNotification && strings.Contains(message.Content, id) {
					wakeup = i
				}
			}
			if interrupt && (count != 1 || notice >= input || notice >= wakeup) {
				t.Fatal("interruption notice must precede retry input and wakeup", count, notice, input, wakeup)
			}
			if !interrupt && count != 0 {
				t.Fatal("provider failure claimed user interruption")
			}
		})
	}
}

func TestInterruptedForceCompactKeepsNotificationsUntilSuccessfulRecovery(t *testing.T) {
	u, p, jobs := newNotificationRetryUI(t, true, true, "completion during forced summary")
	u.typeText("/force-compact research focus")
	u.key(tcell.KeyEnter)
	waitNotificationRetryRequest(t, p.ready)
	if !p.snapshot()[1].NoTools {
		t.Fatal("manual force-compaction did not request a summary")
	}
	id := jobs[0].complete(t, u.runtime)
	// The forced-summary request is still gated. Wait for the actual delivery
	// decision rather than racing the shell exit with the interrupt.
	for deadline := time.Now().Add(3 * time.Second); !u.runtime.HasNotifications(); {
		if time.Now().After(deadline) {
			t.Fatal("shell completion was not queued during the forced summary")
		}
		time.Sleep(time.Millisecond)
	}
	u.key(tcell.KeyEscape)
	u.key(tcell.KeyEscape)
	assertNotificationRetryPaused(t, u, p, 2)
	u.typeText("/force-compact")
	u.key(tcell.KeyEnter)
	u.wait(t, "Command result")
	u.key(tcell.KeyEscape)
	u.wait(t, "Pending notices delivered.")
	u.wait(t, "Turn complete")
	requests := p.snapshot()
	if len(requests) != 4 || !requests[2].NoTools || requests[3].NoTools {
		t.Fatal("forced recovery failed to summarize once before delivering notifications", len(requests))
	}
	assertNotificationDelivered(t, u, requests[3], id)
}

func TestAutomaticNotificationsContinueNormallyAfterSuccessfulTurn(t *testing.T) {
	p := &notificationRetryProvider{Script: llm.Script{Responses: []llm.ScriptResponse{
		{Text: "User turn succeeded."}, {Text: "First notification succeeded."}, {Text: "Second notification succeeded."},
	}}}
	var jobs []gatedShellFixture
	u := newQuestionTestUIWithSetup(t, p, nil, func(r *session.Runtime) {
		jobs = seedGatedShellFixtures(t, r, "completion one", "completion two")
	})
	u.typeText("Start normally")
	u.key(tcell.KeyEnter)
	u.wait(t, "User turn succeeded.")
	u.wait(t, "Turn complete")
	for i, text := range []string{"First notification succeeded.", "Second notification succeeded."} {
		id := jobs[i].complete(t, u.runtime)
		u.wait(t, text)
		u.wait(t, "Turn complete")
		requests := p.snapshot()
		if len(requests) != i+2 {
			t.Fatal("unexpected automatic request count", len(requests))
		}
		assertNotificationDelivered(t, u, requests[i+1], id)
	}
}
