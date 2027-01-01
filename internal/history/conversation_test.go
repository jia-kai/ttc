package history

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"ttc/internal/llm"
	"ttc/internal/render"
	"ttc/internal/resultdelivery"
)

func TestAgentDirectoryUsesOnlyMatchingCompletionsAtSelectedCut(t *testing.T) {
	s, saved, _, _ := historyFixture(t)
	const actor = "sub:review"
	start := func(key string) (string, int64) {
		t.Helper()
		turn, err := s.BeginChildTurn(saved.ID, actor, saved.Model)
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.RecordChildState(saved.ID, ChildSnapshot{ChildID: actor, CacheKey: key, Independent: true, TurnID: turn, ContextState: "running", Outcome: "running"})
		if err != nil {
			t.Fatal(err)
		}
		return turn, id
	}
	turn, running := start("first")
	finished, err := s.FinishChildTurn(saved.ID, &ChildFinish{ChildID: actor, TurnID: turn, JobID: "j-1", ContextState: "idle", Outcome: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	_, second := start("second")
	for _, tc := range []struct {
		tip          int64
		key, outcome string
	}{
		{running, "first", "interrupted"}, {finished, "first", "completed"}, {second, "second", "interrupted"},
	} {
		agents, err := s.AgentRecords(t.Context(), tc.tip)
		if err != nil || len(agents) != 1 || agents[0].CacheKey != tc.key || agents[0].Outcome != tc.outcome || !agents[0].Independent || agents[0].ContextState != "idle" {
			t.Fatalf("cut %d: %+v, %v", tc.tip, agents, err)
		}
	}
}

func TestRestoreConversationChildGenerationAndSafeCut(t *testing.T) {
	s, saved, turn, request := historyFixture(t)
	const actor = "sub:worker"
	appendTask := func(session, id, text string) CommittedMessage {
		t.Helper()
		m, err := s.AppendMessage(session, turn, id, llm.Message{Type: llm.TypeUserInput, Content: text, InputSource: "task"})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	old := appendTask(saved.ID, actor, "before clear")
	appendTask(saved.ID, "sub:peer", "peer")
	task := appendTask(saved.ID, actor, "current")
	batch := func(prefix string, complete bool) {
		t.Helper()
		calls := []llm.ToolCall{{ID: prefix + "0", Name: "read", Arguments: json.RawMessage(`{}`)}, {ID: prefix + "1", Name: "read", Arguments: json.RawMessage(`{}`)}}
		_, ids, err := s.Assistant(saved.ID, turn, actor, request, llm.Message{Type: llm.TypeAssistant, Calls: calls})
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range []int{1, 0} {
			if _, err := s.CallResult(saved.ID, turn, actor, ids[j], json.RawMessage(`{"text":"not projected"}`), nil, nil, render.Markdown{}, false, resultdelivery.Delivery{Text: calls[j].ID}); err != nil {
				t.Fatal(err)
			}
			if !complete {
				break
			}
		}
	}
	batch("ok", true)
	batch("interrupted", false)
	fork, err := s.Load(saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	appendTask(saved.ID, actor, "source only")
	messages, start, err := s.RestoreConversation(t.Context(), fork.ID, actor, old.EntryID)
	if err != nil || start != 0 || len(messages) != 4 || messages[0].Content != "current" || messages[0].InputTimeMS != task.CreatedMS || messages[2].Content != "ok0" || messages[3].Content != "ok1" {
		t.Fatal(messages, start, err)
	}
	appendTask(fork.ID, actor, "resumed")
	again, _, err := s.RestoreConversation(t.Context(), fork.ID, actor, old.EntryID)
	if err != nil || len(again) != 5 || !reflect.DeepEqual(again[:4], messages) || again[4].Content != "resumed" {
		t.Fatal(again, err)
	}
}

func TestRestoreConversationHandoffs(t *testing.T) {
	s, saved, turn, _ := historyFixture(t)
	const actor = "sub:worker"
	first, err := s.AppendMessage(saved.ID, turn, actor, llm.Message{Type: llm.TypeAssistant, Content: "earlier"})
	if err != nil {
		t.Fatal(err)
	}
	replacement := []llm.Message{llm.NewCompactionContext("child handoff"), {Type: llm.TypeRuntimeContext, Content: "retained baseline"}}
	if err := s.RecordActorCompaction(saved.ID, turn, actor, saved.ID, first.EntryID, replacement); err != nil {
		t.Fatal(err)
	}
	tail := llm.Message{Type: llm.TypeAssistant, Content: "new"}
	last, err := s.AppendMessage(saved.ID, turn, actor, tail)
	if err != nil {
		t.Fatal(err)
	}
	// The replacement is behind the main handoff, while the suffix is copied
	// into the continuation and must only occur once.
	continued, err := s.continueFixture(saved.ID, llm.NewCompactionContext("root"), last.EntryID, last.EntryID, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := s.Load(continued.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{saved.ID, continued.ID, fork.ID} {
		messages, start, err := s.RestoreConversation(t.Context(), session, actor, 0)
		if err != nil || start != len(replacement) || !reflect.DeepEqual(messages, append(replacement, tail)) {
			t.Fatal(session, messages, start, err)
		}
		messages, start, err = s.RestoreConversation(t.Context(), session, actor, last.EntryID)
		if err != nil || start != 0 || len(messages) != 0 {
			t.Fatal(session, messages, start, err)
		}
	}
}
