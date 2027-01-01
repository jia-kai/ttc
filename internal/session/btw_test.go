package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"ttc/internal/historytest"

	"ttc/internal/llm"
)

func TestBTWAdmissionNeverBlocksFrontendBehindHandoff(t *testing.T) {
	r, _ := runtimeFixture(t, []llm.ScriptResponse{{Text: "Aside reply"}})
	seedRuntime(t, r, "Seed aside context")
	c := startCoordinator(t, r, ControlEffects{})
	r.routeMu.Lock()
	aside := coordinatorSubmit(t, c, Request{Kind: RequestBTW, Command: "An aside during handoff"})
	eof := coordinatorSubmit(t, c, Request{Kind: RequestEOF})
	// A different control result is delivered while the admission effect waits.
	coordinatorResult(t, c, eof)
	r.routeMu.Unlock()
	if result := coordinatorResult(t, c, aside); result.Err != nil {
		t.Fatal("asynchronous aside failed after handoff released", result.Err)
	}
}

func TestBTWAdmissionNeverBlocksFrontendOnChildRegistry(t *testing.T) {
	r, _ := runtimeFixture(t, []llm.ScriptResponse{{Text: "Aside reply"}})
	seedRuntime(t, r, "Seed aside context")
	c := startCoordinator(t, r, ControlEffects{})
	r.coordinator.childMu.Lock()
	aside := coordinatorSubmit(t, c, Request{Kind: RequestBTW, Command: "An aside during child admission"})
	eof := coordinatorSubmit(t, c, Request{Kind: RequestEOF})
	coordinatorResult(t, c, eof)
	r.coordinator.childMu.Unlock()
	if result := coordinatorResult(t, c, aside); result.Err != nil {
		t.Fatal("asynchronous aside failed after registry released", result.Err)
	}
}

func TestBTWUsesCapturedModelInputWithoutRebuildingHeader(t *testing.T) {
	r, _ := runtimeFixture(t, []llm.ScriptResponse{{Text: "Main answer"}})
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Main question"}); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	// A header distinct from the default catches reconstruction in admission,
	// rather than only comparing two independently assembled default headers.
	r.mainInput.System += "\nCaptured header sentinel."
	r.mainInput.Tools = append(append([]llm.ToolDefinition(nil), r.mainInput.Tools...), llm.ToolDefinition{
		Name: "captured_tool", Description: "Captured schema sentinel.", Parameters: json.RawMessage(`{"type":"object"}`),
	})
	captured := r.mainInput
	r.mu.Unlock()
	history, err := r.Store.Messages(r.Current())
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan llm.Request, 1)
	r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		requests <- req
		return emit(llm.StreamEvent{Kind: "text", Text: "Aside answer"})
	}}
	id, err := r.startBTW("Separate question")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	job, err := r.jobs().Wait(ctx, "main", id, nil)
	if err != nil || job.Status != "completed" {
		t.Fatal(job, err)
	}
	req := receive(t, requests)
	if req.System != captured.System || !reflect.DeepEqual(req.Tools, captured.Tools) || !reflect.DeepEqual(req.Selection, captured.Selection) || req.OutputTokens != captured.OutputTokens {
		t.Fatal("aside rebuilt the captured input header")
	}
	if !reflect.DeepEqual(req.Messages[:len(history)], history) {
		t.Fatal("idle aside did not copy the complete selected main history")
	}
}

func TestBTWAfterManualCompactionUsesContinuationKey(t *testing.T) {
	r, _ := runtimeFixture(t, []llm.ScriptResponse{{Text: strings.Repeat("Old research. ", 700)}, {Text: "Concise summary."}})
	r.selection.Model.Budget.RecentTokensMin = 0
	r.selection.Model.Budget.RecentTokensMax = 200
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Research"}); err != nil {
		t.Fatal(err)
	}
	before := r.Current()
	if _, err := r.Command("/compact"); err != nil || before == r.Current() {
		t.Fatal("compaction failed", err)
	}
	requests := make(chan llm.Request, 1)
	r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		requests <- req
		return emit(llm.StreamEvent{Kind: "text", Text: "Answer"})
	}}
	id, err := r.startBTW("What changed?")
	if err != nil {
		t.Fatal(err)
	}
	job, err := r.jobs().Wait(t.Context(), "main", id, nil)
	if err != nil || job.Status != "completed" {
		t.Fatal(job, err)
	}
	if req := receive(t, requests); req.ProviderCacheKey() != r.Current() || req.ConversationID != job.Owner {
		t.Fatalf("aside identity %q, key %q, want %q and %q", req.ConversationID, req.ProviderCacheKey(), job.Owner, r.Current())
	}
}

func TestBTWFailedPreparationKeepsQuestion(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Main")
	r.Provider = &childProvider{estimate: func(context.Context, llm.Request) (llm.InputEstimate, error) {
		return llm.InputEstimate{Input: -1}, errors.New("preparation failed")
	}}
	const question = "Unadmitted question"
	id, err := r.startBTW(question)
	if err != nil {
		t.Fatal(err)
	}
	job, err := r.jobs().Wait(t.Context(), "main", id, nil)
	if err != nil || job.Status != "failed" {
		t.Fatal(job, err)
	}
	var count int
	err = historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE actor_id=? AND role='user' AND json_extract(content_json,'$.content')=?`, job.Owner, question).Scan(&count)
	if err != nil || count != 1 {
		t.Fatal("lost or duplicated aside question", count, err)
	}
}

func TestBTWParallelFrozenPrefixReadOnlyAndCounters(t *testing.T) {
	r, events := runtimeFixture(t, nil)
	if err := os.WriteFile(filepath.Join(r.Workspace.Root, "fixture.txt"), []byte("evidence\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mainReady, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var parentCalls, asideCalls atomic.Int32
	var parent llm.Request
	var asidePrior llm.PreparedInput
	r.Provider = &childProvider{estimate: func(ctx context.Context, req llm.Request) (llm.InputEstimate, error) {
		if strings.Contains(req.ConversationID, "/btw_") && asidePrior == nil {
			// The fork restores the parent's native bytes under its own identity.
			if req.Prefix == nil || !bytes.Equal(req.Prefix.NativeSequence().CloneBytes(), parent.Prepared.NativeSequence().CloneBytes()) {
				t.Error("aside did not inherit the frozen native prefix")
			}
			asidePrior = req.Prefix
		}
		return estimateAssignmentTestPrefix(ctx, req)
	}, stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		cached, written, reasoning := 600, 100, 2
		finish := func() error {
			return emit(llm.StreamEvent{Kind: "completed", Usage: &llm.Usage{InputTokens: 1000, OutputTokens: 10, CachedInputTokens: &cached, CacheWriteTokens: &written, ReasoningOutputTokens: &reasoning}})
		}
		if !strings.Contains(req.ConversationID, "/btw_") {
			if parentCalls.Add(1) == 1 {
				call := llm.ToolCall{ID: "main-read", Name: "read", Arguments: []byte(`{"path":"fixture.txt"}`)}
				if err := emit(llm.StreamEvent{Kind: "call", Call: &call}); err != nil {
					return err
				}
				return finish()
			}
			parent = req
			close(mainReady)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			if err := emit(llm.StreamEvent{Kind: "text", Text: "main finished"}); err != nil {
				return err
			}
			return finish()
		}
		checkAssignmentTestPrefix(t, req, asidePrior)
		asidePrior = req.Prepared
		if req.System != parent.System || req.System != systemTemplate || !reflect.DeepEqual(req.Selection, parent.Selection) || req.OutputTokens != parent.OutputTokens {
			return errors.New("aside changed main system instructions, selection, or output allowance")
		}
		if !reflect.DeepEqual(req.Tools, parent.Tools) || !reflect.DeepEqual(req.Tools, r.Tools.Definitions()) {
			return errors.New("aside changed full main tool schemas")
		}
		if asideCalls.Add(1) == 1 {
			if len(req.Messages) < len(parent.Messages)+3 {
				return errors.New("missing shared prefix")
			}
			if !reflect.DeepEqual(parent.Messages, req.Messages[:len(parent.Messages)]) {
				return errors.New("inherited main prefix changed")
			}
			instruction := req.Messages[len(parent.Messages)]
			if instruction.Content != btwInstruction || instruction.Role() != "developer" || !instruction.Type.IsRuntime() {
				return errors.New("missing turn-local aside instruction")
			}
			for _, call := range []llm.ToolCall{
				{ID: "write", Name: "write", Arguments: []byte(`{"path":"forbidden.txt","content":"bad"}`)},
				{ID: "shell", Name: "shell", Arguments: []byte(`{"command":"touch forbidden-shell.txt"}`)},
				{ID: "question", Name: "question", Arguments: []byte(`{"questions":[]}`)},
				{ID: "spawn", Name: "subagent", Arguments: []byte(`{"action":"new","id":"sub:bad","assignment":"bad"}`)},
				{ID: "diff", Name: "child_diff", Arguments: []byte(`{"child_id":"sub:test"}`)},
				{ID: "read", Name: "read", Arguments: []byte(`{"path":"fixture.txt"}`)},
			} {
				if err := emit(llm.StreamEvent{Kind: "call", Call: &call}); err != nil {
					return err
				}
			}
			return finish()
		}
		failures := 0
		for _, m := range req.Messages {
			if m.Type == llm.TypeToolResult && strings.Contains(m.Content, "unknown_tool") {
				failures++
			}
		}
		if failures != 5 {
			return errors.New("forbidden dispatch did not return five failures")
		}
		if err := emit(llm.StreamEvent{Kind: "text", Text: "## Aside answer\n\nVerified evidence."}); err != nil {
			return err
		}
		return finish()
	}}
	done := make(chan error, 1)
	go func() {
		m := llm.Message{Type: llm.TypeUserInput, Content: "Keep main working"}
		_, err := r.Run(&m)
		done <- err
	}()
	select {
	case <-mainReady:
	case <-time.After(3 * time.Second):
		t.Fatal("main not ready")
	}
	id, err := r.startBTW("What is in fixture.txt?")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	v, err := r.jobs().Wait(ctx, "main", id, nil)
	if err != nil || v.Status != "completed" || !strings.Contains(v.Stdout, "Verified evidence") {
		t.Fatal(v, err)
	}
	for {
		select {
		case event := <-events:
			if event.Kind != "btw_result" {
				continue
			}
			entry, err := r.Store.Entry(event.EntryID)
			if err != nil {
				t.Fatal(err)
			}
			detail, err := r.Store.ReadInspection(context.Background(), entry.ID)
			if err != nil || !strings.Contains(detail.Text, "## Aside answer") {
				t.Fatal(detail.Text, err)
			}
			goto inspected
		case <-ctx.Done():
			t.Fatal("missing aside popup")
		}
	}
inspected:
	select {
	case err := <-done:
		t.Fatal("aside interrupted main", err)
	default:
	}
	for _, path := range []string{"forbidden.txt", "forbidden-shell.txt"} {
		if _, err := os.Stat(filepath.Join(r.Workspace.Root, path)); !os.IsNotExist(err) {
			t.Fatal("aside mutated files", err)
		}
	}
	if r.HasNotifications() || r.PendingQuestion() != nil {
		t.Fatal("aside steered main or opened a question")
	}
	messages, err := r.Store.Messages(r.Current())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if strings.Contains(m.Content, "Verified evidence") || m.Content == btwInstruction {
			t.Fatal("aside leaked into parent context")
		}
	}
	u := r.UsageSnapshot()
	if u.Totals.Requests != 3 || u.Totals.Tokens.InputTokens != 3000 || *u.Totals.Tokens.CachedInputTokens != 1800 || u.Reported.Tokens.InputTokens != 1000 {
		t.Fatal(u)
	}
	r.Interrupt()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestBTWAdmissionAndCancellation(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	if _, err := r.startBTW("question"); err == nil {
		t.Fatal("empty session persisted by aside")
	}
	seedRuntime(t, r, "context")
	r.Provider = &childProvider{stream: func(ctx context.Context, _ llm.Request, _ func(llm.StreamEvent) error) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	for _, q := range []string{"", strings.Repeat("x", 4097), "bad\x00question"} {
		if _, err := r.startBTW(q); err == nil {
			t.Fatal("accepted invalid question")
		}
	}
	for range maxChildSlots {
		if _, err := r.startBTW("wait"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.startBTW("overflow"); err == nil {
		t.Fatal("capacity exceeded")
	}
	if _, err := r.Command("/new"); err != nil {
		t.Fatal(err)
	}
	if len(r.jobs().Live()) != 0 || r.UsageSnapshot().Totals.Requests != 0 {
		t.Fatal("reset retained aside jobs or counters")
	}
}

func TestBTWBypassesLocalCapacityAndReportsUpstreamFailure(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		name := "accepted"
		if rejected {
			name = "upstream_rejected"
		}
		t.Run(name, func(t *testing.T) {
			r, events := runtimeFixture(t, nil)
			seedRuntime(t, r, "Unchanged main evidence")
			prefix, err := r.Store.Messages(r.Current())
			if err != nil {
				t.Fatal(err)
			}
			const failure = "upstream context_length_exceeded: aside input is too large"
			calls := 0
			r.Provider = &childProvider{
				estimate: func(context.Context, llm.Request) (llm.InputEstimate, error) {
					return llm.InputEstimate{Input: 2 * r.selection.Model.Budget.ContextLimit, Estimated: true}, nil
				},
				stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
					calls++
					if req.NoTools || calls > 2 || len(req.Messages) < len(prefix) || !reflect.DeepEqual(req.Messages[:len(prefix)], prefix) {
						return errors.New("aside compacted or changed its inherited prefix")
					}
					if calls == 1 {
						return emit(llm.StreamEvent{Kind: "call", Call: &llm.ToolCall{ID: "aside-read", Name: "read", Arguments: json.RawMessage(`{"path":"."}`)}})
					}
					if rejected {
						return &llm.ContextLengthError{Err: errors.New(failure)}
					}
					return emit(llm.StreamEvent{Kind: "text", Text: "Upstream accepted the aside."})
				},
			}
			id, err := r.startBTW("Answer without changing main history")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			job, err := r.jobs().Wait(ctx, "main", id, nil)
			wantStatus := "completed"
			if rejected {
				wantStatus = "failed"
			}
			if err != nil || job.Status != wantStatus || calls != 2 || rejected && !strings.Contains(job.Stderr, failure) {
				t.Fatal("aside did not defer capacity to upstream", job, err, calls)
			}
			var compactions int
			if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM model_requests WHERE purpose='compaction'`).Scan(&compactions); err != nil || compactions != 0 {
				t.Fatal("aside requested automatic compaction", compactions, err)
			}
			after, err := r.Store.Messages(r.Current())
			if err != nil || !reflect.DeepEqual(after, prefix) || r.checkContext(false) != nil || r.HasNotifications() {
				t.Fatal("aside changed or invalidated main context", err)
			}
			for {
				select {
				case event := <-events:
					if event.Kind == "btw_result" {
						if rejected && !strings.Contains(event.Text, failure) {
							t.Fatal("aside popup omitted the upstream failure", event.Text)
						}
						return
					}
				case <-ctx.Done():
					t.Fatal("aside result was not published")
				}
			}
		})
	}
}

func TestBTWPartialRecoveryDoesNotCompact(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Unchanged main evidence")
	calls := 0
	r.Provider = &childProvider{
		estimate: func(context.Context, llm.Request) (llm.InputEstimate, error) {
			return llm.InputEstimate{Input: 2 * r.selection.Model.Budget.ContextLimit, Estimated: true}, nil
		},
		stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
			calls++
			if req.NoTools || calls > 2 {
				return errors.New("aside attempted compaction")
			}
			if calls == 1 {
				if err := partialRetryText(emit, "Partial aside evidence"); err != nil {
					return err
				}
				return partialRetryFailure(req)
			}
			partialRetryWarning(t, req)
			return emit(llm.StreamEvent{Kind: "text", Text: "Recovered aside answer"})
		},
	}
	id, err := r.startBTW("Answer the separate question")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	job, err := r.jobs().Wait(ctx, "main", id, nil)
	if err != nil || job.Status != "completed" || calls != 2 || job.Stdout != "Recovered aside answer" {
		t.Fatal("aside recovery compacted or leaked partial output", job, err, calls)
	}
}

func TestUsageTotalsAccumulateAndSnapshotDoesNotAlias(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	cached, written, reasoning := 500, 100, 8
	u := llm.Usage{InputTokens: 1000, OutputTokens: 10, CachedInputTokens: &cached, CacheWriteTokens: &written, ReasoningOutputTokens: &reasoning}
	r.recordUsage(&u)
	r.recordUsage(&u)
	snapshot := r.UsageSnapshot()
	if snapshot.Totals.Requests != 2 || snapshot.Totals.Tokens.InputTokens != 2000 || *snapshot.Totals.Tokens.CachedInputTokens != 1000 || *snapshot.Totals.Tokens.CacheWriteTokens != 200 || *snapshot.Totals.Tokens.ReasoningOutputTokens != 16 {
		t.Fatal(snapshot)
	}
	*snapshot.Totals.Tokens.CachedInputTokens = 99
	cached = 99
	if *r.UsageSnapshot().Totals.Tokens.CachedInputTokens != 1000 {
		t.Fatal("aliased counters")
	}
	r.recordUsage(nil)
	r.recordUsage(&llm.Usage{InputTokens: 200, OutputTokens: 2})
	snapshot = r.UsageSnapshot()
	if snapshot.Totals.ReportedRequests != 3 || snapshot.Totals.Requests != 4 || snapshot.Totals.Tokens.CachedInputTokens != nil {
		t.Fatal("missing counters presented as zero", snapshot)
	}
}

func TestBTWRejectsReadOnlyAndPendingRedo(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "question context")
	if _, err := historytest.DB(t, r.Store).Exec("UPDATE sessions SET read_only=1 WHERE id=?", r.Current()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.startBTW("question"); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatal(err)
	}
	if _, err := historytest.DB(t, r.Store).Exec("UPDATE sessions SET read_only=0 WHERE id=?", r.Current()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Command("/undo"); err != nil {
		t.Fatal(err)
	}
	before, err := r.Store.Session(r.Current())
	if err != nil || before.RedoTip == 0 {
		t.Fatal(before, err)
	}
	if _, err := r.startBTW("question"); err == nil || !strings.Contains(err.Error(), "redo") {
		t.Fatal(err)
	}
	after, err := r.Store.Session(r.Current())
	if err != nil || before.RedoTip != after.RedoTip || len(r.jobs().Live()) != 0 {
		t.Fatal("aside changed redo or launched work", after, err)
	}
}
