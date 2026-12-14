package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"ttc/internal/historytest"

	"github.com/gdamore/tcell/v3"
	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/session"
)

// inputCompactionProvider gates the real summarizer and first continuation
// request independently, so input can be inspected before and after handoff.
type inputCompactionProvider struct {
	llm.Script
	mu                            sync.Mutex
	selection                     llm.Selection
	requests                      []llm.Request
	summaries                     int
	summarizing, finishSummary    chan struct{}
	continued, finishContinuation chan struct{}
}

func (p *inputCompactionProvider) Stream(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
	p.mu.Lock()
	if req.NoTools {
		p.summaries++
		count := p.summaries
		p.mu.Unlock()
		if count != 1 {
			return fmt.Errorf("unexpected repeated automatic compaction")
		}
		close(p.summarizing)
		select {
		case <-p.finishSummary:
		case <-ctx.Done():
			return ctx.Err()
		}
		return emit(llm.StreamEvent{Kind: "text", Text: "Research handoff completed."})
	}
	p.requests = append(p.requests, req)
	step := len(p.requests) - 1 // The initial request seeds old history before the UI starts.
	if step == 0 {
		selection := req.Selection
		selection.Model.ID = "input-compaction-small-context"
		selection.Model.Budget.RecentTokensMin = 0
		selection.Model.Budget.RecentTokensMax = 700
		selection.Model.Budget.NextTurnInputReserve = 512
		selection.Model.Budget.SummaryOutputAllowance = 512
		base := contextbuild.EstimateInput(contextbuild.InputSnapshot{Selection: selection, System: req.System, Tools: req.Tools, Messages: req.Messages}).Input
		oldOutput := contextbuild.Tokens([]llm.Message{{Type: llm.TypeAssistant, Content: strings.Repeat("Earlier research notes. ", 700)}})
		directive := contextbuild.Tokens([]llm.Message{{Type: llm.TypeRuntimeInstruction, Content: prompts.Compaction}})
		// Cross the coding trigger with the seeded output, but keep room for
		// the structured summary request's original system/tools and directive.
		b := &selection.Model.Budget
		b.ContextLimit = base + oldOutput + directive + b.SummaryOutputAllowance + b.EstimationMargin + b.OutputAllowance/2
		p.selection = selection
	}
	p.mu.Unlock()
	if step == 1 {
		close(p.continued)
		select {
		case <-p.finishContinuation:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// The frozen-replay fixture seeds a second prompt before its handoff.
	if step > 3 {
		return fmt.Errorf("unexpected extra coding request %d", step)
	}
	if step == 0 {
		return emit(llm.StreamEvent{Kind: "text", Text: strings.Repeat("Earlier research notes. ", 700)})
	}
	return emit(llm.StreamEvent{Kind: "text", Text: fmt.Sprintf("Input compaction response %d.", step)})
}

func TestAutomaticCompactionRetainsSteeredAttachmentSnapshots(t *testing.T) {
	p := &inputCompactionProvider{
		summarizing: make(chan struct{}), finishSummary: make(chan struct{}),
		continued: make(chan struct{}), finishContinuation: make(chan struct{}),
	}
	u := newQuestionTestUIWithSetup(t, p, nil, func(r *session.Runtime) {
		// Completed model output fills context. Both earlier human prompts and
		// their small snapshots must now survive independently of the cycle cap.
		seed := (contextbuild.Input{Text: "Earlier task", Attachments: []contextbuild.Attachment{{Path: "prior-notes.txt", Kind: "text", Text: "Earlier snapshot."}}}).Message()
		if _, err := r.Run(&seed); err != nil {
			t.Fatal(err)
		}
		if err := r.RequestModel(p.selection); err != nil {
			t.Fatal(err)
		}
	})
	before, generation := u.runtime.Current(), u.runtime.Generation()
	path := filepath.Join(u.runtime.Workspace.Root, "pending.txt")
	const original = "ORIGINAL PENDING INPUT SNAPSHOT"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := contextbuild.Snapshot(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	texts := []string{"Steered first", "Steered second", "Steered after handoff"}
	u.typeText("Continue current work")
	u.key(tcell.KeyEnter)
	waitInputCompaction(t, p.summarizing, "automatic summarization")
	steer := func(text string) {
		t.Helper()
		u.typeText("/attach " + path)
		u.key(tcell.KeyEnter)
		u.wait(t, "Attached")
		u.typeText(text)
		u.key(tcell.KeyEnter)
		u.wait(t, "Steer · "+text)
	}
	steer(texts[0])
	steer(texts[1])
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	close(p.finishSummary)
	waitInputCompaction(t, p.continued, "coding after automatic handoff")
	if u.runtime.Current() == before || u.runtime.Generation() != generation {
		t.Fatal("automatic handoff did not preserve live ownership", u.runtime.Current(), u.runtime.Generation())
	}
	// Cancel and resubmit a new steer on the continuation without rereading its file.
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	steer(texts[2])
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	recallSteerKey(u)
	if frame := u.wait(t, "> "+texts[2]); !strings.Contains(frame, "1 attachments") {
		t.Fatal("post-handoff cancellation did not restore the attachment", frame)
	}
	u.screen.EventQ() <- tcell.NewEventKey(tcell.KeyEnter, "", tcell.ModAlt)
	u.wait(t, "Steer · "+texts[2])
	close(p.finishContinuation)
	u.wait(t, "Input compaction response 2.")
	u.wait(t, "Turn complete")
	p.mu.Lock()
	requests := append([]llm.Request(nil), p.requests...)
	summaries := p.summaries
	p.mu.Unlock()
	if len(requests) != 3 || summaries != 1 {
		t.Fatal("pending inputs lost or replayed", len(requests), summaries)
	}
	committedTimes := make(map[string]int64)
	checkSteers := func(messages []llm.Message, expectedTexts []string) {
		t.Helper()
		var found []llm.Message
		for _, message := range messages {
			if message.Type == llm.TypeUserInput && strings.HasPrefix(message.Content, "Steered ") {
				found = append(found, message)
			}
		}
		if len(found) != len(expectedTexts) {
			t.Fatalf("got %d steers, want %d", len(found), len(expectedTexts))
		}
		for i, text := range expectedTexts {
			got := found[i]
			if at, ok := committedTimes[text]; ok && at != got.InputTimeMS {
				t.Fatalf("commit time changed for %q: %d -> %d", text, at, got.InputTimeMS)
			}
			committedTimes[text] = got.InputTimeMS
			want := (contextbuild.Input{Text: text, Source: "steer", Attachments: []contextbuild.Attachment{snapshot}}).Message()
			want.InputTimeMS = got.InputTimeMS
			if got.InputTimeMS <= 0 || !reflect.DeepEqual(got, want) {
				t.Fatalf("steer %d: got %#v, want %#v", i, got, want)
			}
		}
	}
	checkSteers(requests[1].Messages, texts[:2])
	checkSteers(requests[2].Messages, texts)
	messages, err := u.runtime.Store.Messages(u.runtime.Current())
	if err != nil {
		t.Fatal(err)
	}
	checkSteers(messages, texts)
	var steerCheckpoints, userTurns int
	if err := historytest.DB(t, u.runtime.Store).QueryRow("SELECT count(*) FROM turns WHERE trigger='steer'").Scan(&steerCheckpoints); err != nil || steerCheckpoints != 3 {
		t.Fatal("wrong steering checkpoint count", steerCheckpoints, err)
	}
	if err := historytest.DB(t, u.runtime.Store).QueryRow("SELECT count(*) FROM turns WHERE trigger='user'").Scan(&userTurns); err != nil || userTurns != 2 {
		t.Fatal("steering or cancellation created a user turn", userTurns, err)
	}
}

func waitInputCompaction(t *testing.T, signal <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}
