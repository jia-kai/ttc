package session

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"

	"ttc/internal/historytest"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

func lifetimeUsage() llm.Usage {
	cached, written, reasoning := 40, 10, 5
	return llm.Usage{InputTokens: 100, OutputTokens: 20, CachedInputTokens: &cached, CacheWriteTokens: &written, ReasoningOutputTokens: &reasoning}
}

func assertLifetimeTotals(t *testing.T, r *Runtime, requests int) {
	t.Helper()
	u := lifetimeUsage()
	u.InputTokens *= requests
	u.OutputTokens *= requests
	*u.CachedInputTokens *= requests
	*u.CacheWriteTokens *= requests
	*u.ReasoningOutputTokens *= requests
	want := UsageTotals{Requests: requests, ReportedRequests: requests, Tokens: u}
	if got := r.UsageSnapshot().Totals; !reflect.DeepEqual(got, want) {
		t.Fatalf("run totals = %+v (%+v), want %+v (%+v)", got, got.Tokens, want, want.Tokens)
	}
}

func TestUsageLifetimeAcrossSessionChangesWithChild(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	parentCalls := 0
	r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		if !strings.HasPrefix(req.ConversationID, "agent_") {
			parentCalls++
			if parentCalls == 1 {
				call := llm.ToolCall{ID: "child", Name: "subagent", Arguments: []byte(`{"action":"new","id":"sub:audit","assignment":"audit"}`)}
				if err := emit(llm.StreamEvent{Kind: "call", Call: &call}); err != nil {
					return err
				}
				if err := emit(llm.StreamEvent{Kind: "call", Call: &llm.ToolCall{ID: "wait", Name: "await", Arguments: []byte(`{"deadline_seconds":10}`)}}); err != nil {
					return err
				}
			} else if err := emit(llm.StreamEvent{Kind: "text", Text: "Audit complete."}); err != nil {
				return err
			}
		} else if err := emitFinish(emit, "Audit complete."); err != nil {
			return err
		}
		u := lifetimeUsage()
		return emit(llm.StreamEvent{Kind: "completed", Usage: &u})
	}}
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Run an audit"}); err != nil {
		t.Fatal(err)
	}
	assertLifetimeTotals(t, r, 3) // Parent tool request, child answer, parent answer.
	if got := r.UsageSnapshot().Reported; got == nil || !reflect.DeepEqual(got.Tokens, lifetimeUsage()) {
		t.Fatal("parent context usage included child/run totals", got)
	}
	saved := r.Current()
	for _, command := range []string{"/branch 0", "/redo", "/undo", "/redo", "/load " + saved, "/clear", "/load " + saved} {
		if _, err := r.Command(command); err != nil {
			t.Fatal(command, err)
		}
		assertLifetimeTotals(t, r, 3)
		got := r.UsageSnapshot()
		if strings.HasPrefix(command, "/load ") {
			if got.Reported == nil || !reflect.DeepEqual(got.Reported.Tokens, lifetimeUsage()) || got.Input <= 0 {
				t.Fatal(command, "did not restore parent context counters", got)
			}
		} else if got.Reported != nil || got.Input != 0 {
			t.Fatal(command, "retained parent context counters", got)
		}
	}
	if _, err := r.Command("/load missing-session"); err == nil {
		t.Fatal("invalid session loaded")
	}
	assertLifetimeTotals(t, r, 3)
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Continue after loading"}); err != nil {
		t.Fatal(err)
	}
	assertLifetimeTotals(t, r, 4)
	if _, err := r.Command("/new"); err != nil {
		t.Fatal(err)
	}
	if got := r.UsageSnapshot().Totals; !reflect.DeepEqual(got, UsageTotals{}) {
		t.Fatal("/new retained run totals", got)
	}
	if _, err := r.Command("/load " + saved); err != nil {
		t.Fatal(err)
	}
	if got := r.UsageSnapshot().Totals; !reflect.DeepEqual(got, UsageTotals{}) {
		t.Fatal("loading history rebuilt totals after /new", got)
	}
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Start counting again"}); err != nil {
		t.Fatal(err)
	}
	assertLifetimeTotals(t, r, 1)
}

func TestUsageLifetimeRestartRestoresParentButNotRunTotals(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Provider = &childProvider{stream: func(_ context.Context, _ llm.Request, emit func(llm.StreamEvent) error) error {
		if err := emit(llm.StreamEvent{Kind: "text", Text: "Durable answer"}); err != nil {
			return err
		}
		u := lifetimeUsage()
		return emit(llm.StreamEvent{Kind: "completed", Usage: &u})
	}}
	r.Emit = nil
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Save a response"}); err != nil {
		t.Fatal(err)
	}
	if r.UsageSnapshot().Totals.ReportedRequests != 1 {
		t.Fatal("missing usage before restart")
	}
	saved, selection := r.Current(), r.CurrentSelection()
	r.Close()
	restarted, err := New(context.Background(), r.Store, r.Workspace, r.Provider, selection, StartupOptions{AttachSession: saved}, r.Skills, tool.WebSearchConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	if got := restarted.UsageSnapshot(); !reflect.DeepEqual(got.Totals, UsageTotals{}) || got.Reported == nil || !reflect.DeepEqual(got.Reported.Tokens, lifetimeUsage()) {
		t.Fatal("restart did not separate parent and run counters", got)
	}
	current, err := restarted.CurrentSession()
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := restarted.Store.ReplayAt(t.Context(), current.ReplaySource()); err != nil || len(replay.Rows) == 0 {
		t.Fatal("restart lost history rather than ignoring its usage", replay, err)
	}
	if _, err := restarted.Command("/load " + saved); err != nil {
		t.Fatal(err)
	}
	if got := restarted.UsageSnapshot().Totals; !reflect.DeepEqual(got, UsageTotals{}) {
		t.Fatal("load rebuilt counters after restart", got)
	}
}

func TestUsageLifetimeCompactionPreservesEveryCounter(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		name := "manual"
		if automatic {
			name = "automatic"
		}
		t.Run(name, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			compactionBudget(t, r)
			seedCompactionHistory(t, r, strings.Repeat("Earlier research notes. ", 400))
			if !automatic {
				if _, err := r.Store.Append(r.Current(), "", "main", "message", "user", true, llm.Message{Type: llm.TypeUserInput, Content: "Continue"}); err != nil {
					t.Fatal(err)
				}
			}
			u := lifetimeUsage()
			r.recordUsage(&u)
			before := r.Current()
			r.Provider = &childProvider{stream: func(_ context.Context, _ llm.Request, emit func(llm.StreamEvent) error) error {
				if err := emit(llm.StreamEvent{Kind: "text", Text: "Earlier research completed; continue the task."}); err != nil {
					return err
				}
				u := lifetimeUsage()
				return emit(llm.StreamEvent{Kind: "completed", Usage: &u})
			}}
			requests := 2
			if automatic {
				requests++ // Summary plus the coding response after handoff.
				if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Continue"}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := r.Command("/compact"); err != nil {
				t.Fatal(err)
			}
			if r.Current() == before {
				t.Fatal("test did not compact")
			}
			assertLifetimeTotals(t, r, requests)
		})
	}
}

func TestCompactionUsageCountsOnlyAttemptedInferenceDespitePersistenceFailure(t *testing.T) {
	for _, test := range []struct {
		name, trigger string
		calls         int
	}{
		{"system prompt", `CREATE TRIGGER fail_compaction BEFORE INSERT ON entries WHEN json_extract(NEW.content_json,'$.type')='system_prompt' BEGIN SELECT RAISE(ABORT, 'fixture compaction persistence failure'); END`, 0},
		{"input", `CREATE TRIGGER fail_compaction BEFORE INSERT ON entries WHEN json_extract(NEW.content_json,'$.type')='request_message' AND json_extract(NEW.content_json,'$.role')='user' BEGIN SELECT RAISE(ABORT, 'fixture compaction persistence failure'); END`, 0},
		{"instruction", `CREATE TRIGGER fail_compaction BEFORE INSERT ON entries WHEN json_extract(NEW.content_json,'$.type')='request_message' AND json_extract(NEW.content_json,'$.message.type')='runtime_instruction' BEGIN SELECT RAISE(ABORT, 'fixture compaction persistence failure'); END`, 0},
		{"reply", `CREATE TRIGGER fail_compaction BEFORE INSERT ON entries WHEN json_extract(NEW.content_json,'$.type')='request_message' AND json_extract(NEW.content_json,'$.message.content')='Earlier research completed.' BEGIN SELECT RAISE(ABORT, 'fixture compaction persistence failure'); END`, 1},
		{"handoff", `CREATE TRIGGER fail_compaction BEFORE INSERT ON sessions WHEN NEW.predecessor_id IS NOT NULL BEGIN SELECT RAISE(ABORT, 'fixture compaction persistence failure'); END`, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			compactionBudget(t, r)
			seedCompactionHistory(t, r, "Earlier research")
			if _, err := r.Store.Append(r.Current(), "", "main", "message", "user", true, llm.Message{Type: llm.TypeUserInput, Content: "Continue"}); err != nil {
				t.Fatal(err)
			}
			before := r.Current()
			u := lifetimeUsage()
			r.recordUsage(&u)
			calls := 0
			r.Provider = &childProvider{stream: func(_ context.Context, _ llm.Request, emit func(llm.StreamEvent) error) error {
				calls++
				if err := emit(llm.StreamEvent{Kind: "text", Text: "Earlier research completed."}); err != nil {
					return err
				}
				u := lifetimeUsage()
				return emit(llm.StreamEvent{Kind: "completed", Usage: &u})
			}}
			if _, err := historytest.DB(t, r.Store).Exec(test.trigger); err != nil {
				t.Fatal(err)
			}
			_, err := r.compactContext(context.Background(), "", r.CurrentSelection(), nil, false)
			if err == nil || !strings.Contains(err.Error(), "fixture compaction persistence failure") || calls != test.calls || r.Current() != before {
				t.Fatal("wrong failure boundary or provider attempts", err, calls)
			}
			assertLifetimeTotals(t, r, 1+test.calls)
		})
	}
}

func TestUsageLifetimeConcurrentRecordingAndSnapshots(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	const workers, responses = 8, 50
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range responses {
				u := lifetimeUsage()
				r.recordUsage(&u)
				snapshot := r.UsageSnapshot()
				if snapshot.Totals.Tokens.CacheWriteTokens != nil {
					*snapshot.Totals.Tokens.CacheWriteTokens = -1
				}
			}
		})
	}
	wg.Wait()
	assertLifetimeTotals(t, r, workers*responses)
}
