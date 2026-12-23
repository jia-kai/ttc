package jobs

import (
	"errors"
	"testing"

	"ttc/internal/capture"
)

func TestWatchReservationTransfer(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	dir, _ := watchFixture(t, false)
	output := capture.OutputOptions{}
	slot := fillCapacity(t, m)
	if rejected, err := m.StartWatch("main", dir, "", output, nil); !errors.Is(err, ErrCapacity) || rejected.ID() != "" {
		t.Fatalf("reattach took a reserved slot: job %q, error %v", rejected.ID(), err)
	}
	launch, err := m.StartWatch("main", dir, "", output, slot)
	id := launch.ID()
	if err != nil || launch.Snapshot().ID != id {
		t.Fatalf("reserved watcher %q: %v", id, err)
	}
	slot.Release()
	checkFull(t, m)
	if _, err := m.Stop("main", id); err != nil {
		t.Fatal(err)
	}
	if reused, err := m.StartWatch("main", dir, "", output, slot); err == nil || reused.ID() != "" {
		t.Fatalf("spent ticket started watcher %q: %v", reused.ID(), err)
	}
	free := reserveTicket(t, m, t.Context(), "main")
	free.Release()
	free.Release()
	if _, err := m.StartWatch("main", dir, "", output, nil); err != nil {
		t.Fatal(err)
	}
	checkFull(t, m)
}

func TestWatchReservationFailedStart(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	slot := fillCapacity(t, m)
	if launch, err := m.StartWatch("main", t.TempDir(), "", capture.OutputOptions{}, slot); err == nil || launch.ID() != "" {
		t.Fatalf("missing watch identity: job %q, error %v", launch.ID(), err)
	}
	reserveTicket(t, m, t.Context(), "main")
	slot.Release()
	checkFull(t, m)
}
