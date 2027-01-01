package history

import (
	"sync"
	"testing"
	"time"

	"ttc/internal/llm"
)

func TestJobSequenceSharedByCompactionAndParallelForks(t *testing.T) {
	s, original, turn, request := historyFixture(t)
	if err := s.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	next := func(store *Store, id string, want uint64) {
		t.Helper()
		if got, err := store.NextJobSequence(t.Context(), id); err != nil || got != want {
			t.Fatalf("next sequence = %d, %v; want %d", got, err, want)
		}
	}
	next(s, original.ID, 1)
	fork, err := s.Load(original.ID)
	if err != nil {
		t.Fatal(err)
	}
	next(s, fork.ID, 2)
	before, err := s.Session(original.ID)
	if err != nil {
		t.Fatal(err)
	}
	handoff := llm.NewCompactionContext("test")
	handoff.RequestID = request
	continued, err := s.continueFixture(original.ID, handoff, before.EntryTip, before.EntryTip+1, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	next(s, continued.ID, 3)
	// Workers bound before the handoff still allocate from the archived root.
	next(s, original.ID, 4)
	other, err := Open(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	const rounds = 16
	issued := make(chan uint64, 2*rounds)
	var wg sync.WaitGroup
	for store, id := range map[*Store]string{s: continued.ID, other: fork.ID} {
		wg.Go(func() {
			for range rounds {
				n, err := store.NextJobSequence(t.Context(), id)
				if err != nil {
					t.Error(err)
					return
				}
				issued <- n
			}
		})
	}
	wg.Wait()
	close(issued)
	seen := make(map[uint64]bool)
	for n := range issued {
		if n <= 4 || n > 4+2*rounds || seen[n] {
			t.Fatalf("invalid or reused sequence: %d", n)
		}
		seen[n] = true
	}
	next(other, continued.ID, 5+2*rounds)
	fresh, _ := startHistorySession(t, s, t.TempDir(), original.Model, "new")
	next(s, fresh.ID, 1)
}

func TestJobSequenceRejectsCorruptOrExhaustedCounter(t *testing.T) {
	s, original, _, _ := historyFixture(t)
	for _, value := range []any{-1, "invalid", int64(1<<63 - 1)} {
		if _, err := s.db.Exec(`UPDATE sessions SET metadata_json=json_set(metadata_json,'$.job_sequence',?) WHERE id=?`, value, original.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.NextJobSequence(t.Context(), original.ID); err == nil {
			t.Fatalf("accepted invalid counter %v", value)
		}
	}
}
