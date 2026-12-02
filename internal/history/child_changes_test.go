package history

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"ttc/internal/llm"
)

func TestChildChangesSpanContinuationAndPreserveEarlierAssignments(t *testing.T) {
	s, source, _, mainRequest := historyFixture(t)
	const child = "main/child_test"
	start := func(session string) (string, int64) {
		t.Helper()
		turn, err := s.BeginChildTurn(session, child, source.Model)
		if err != nil {
			t.Fatal(err)
		}
		request, err := s.StartRequest(session, turn, child, "coding", source.Model)
		if err != nil {
			t.Fatal(err)
		}
		return turn, request
	}
	change := func(session, turn, actor string, req int64, paths json.RawMessage) {
		t.Helper()
		call, err := s.CallIntent(session, turn, actor, req, llm.ToolCall{ID: NewID("p"), Name: "edit", Arguments: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.CommitChange(session, call, paths, true); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(session, turn string, count int) {
		t.Helper()
		record := ChildFinish{ChildID: child, TurnID: turn, JobID: "job", Outcome: "completed", Persistent: true, ContextState: "idle"}
		if _, err := s.FinishChildTurn(session, &record); err != nil || record.TrackedFileCount == nil || *record.TrackedFileCount != count {
			t.Fatalf("expected %d tracked files; got %+v, %v", count, record, err)
		}
	}
	first, firstRequest := start(source.ID)
	change(source.ID, first, child, firstRequest, json.RawMessage(`[{"path":"old","applied":true}]`))
	finish(source.ID, first, 1)
	second, secondRequest := start(source.ID)
	change(source.ID, second, child, secondRequest, json.RawMessage(`[{"path":"same","applied":true}]`))
	change(source.ID, "", "main", mainRequest, json.RawMessage(`[{"path":"same","applied":true}]`))
	current, err := s.Session(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	continued, err := s.continueFixture(source.ID, llm.NewCompactionContext("summary"), current.EntryTip, current.EntryTip+1, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// A call can have been admitted before the route moved; its mutation
	// still belongs to that assignment even if applied in the continuation.
	change(continued.ID, second, child, secondRequest, json.RawMessage(`[{"path":"same","applied":true},{"path":"unapplied","applied":false}]`))
	finish(continued.ID, second, 1)

	for _, tc := range []struct {
		requested, want string
		owners          []bool
	}{{"", second, []bool{true, false, true}}, {first, first, []bool{true}}} {
		var owners []bool
		resolved, err := s.ReadChildChanges(t.Context(), continued.ID, child, tc.requested, func(owned bool, _ json.RawMessage) error {
			owners = append(owners, owned)
			return nil
		})
		if err != nil || resolved != tc.want || !slices.Equal(owners, tc.owners) {
			t.Fatalf("resolved=%q own=%v err=%v; want %q %v", resolved, owners, err, tc.want, tc.owners)
		}
	}
	if _, err := s.ReadChildChanges(t.Context(), source.ID, child, second, func(bool, json.RawMessage) error { return nil }); !errors.Is(err, ErrChildAssignmentNotFound) {
		t.Fatal("archived predecessor saw future continuation assignment", err)
	}
}
