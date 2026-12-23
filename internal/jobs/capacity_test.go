package jobs

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func reserveTicket(t *testing.T, m *Manager, ctx context.Context, owner string) *Ticket {
	t.Helper()
	ticket, err := m.Reserve(ctx, owner, 0)
	if err != nil || ticket == nil {
		t.Fatalf("reserve for %q: ticket %p, error %v", owner, ticket, err)
	}
	return ticket
}

// Leave all but the returned ticket occupied until the manager closes.
func fillCapacity(t *testing.T, m *Manager) *Ticket {
	t.Helper()
	for range maxRunningJobs - 1 {
		reserveTicket(t, m, t.Context(), "main")
	}
	return reserveTicket(t, m, t.Context(), "main")
}

func checkFull(t *testing.T, m *Manager) {
	t.Helper()
	if ticket, err := m.Reserve(t.Context(), "main", 0); ticket != nil || !errors.Is(err, ErrCapacity) {
		t.Fatalf("immediate reservation at capacity: ticket %p, error %v", ticket, err)
	}
}

type reservationResult struct {
	ticket *Ticket
	err    error
}

// Run inside synctest so each caller is queued before the next one starts.
func queueReservation(t *testing.T, m *Manager, ctx context.Context, owner string, depth int) <-chan reservationResult {
	t.Helper()
	result := make(chan reservationResult, 1)
	go func() {
		ticket, err := m.Reserve(ctx, owner, time.Hour)
		result <- reservationResult{ticket, err}
	}()
	synctest.Wait()
	m.mu.Lock()
	got := m.waiters.Len()
	m.mu.Unlock()
	if got != depth {
		t.Fatalf("after queuing %q: %d waiters, want %d", owner, got, depth)
	}
	return result
}

func grantedTicket(t *testing.T, result <-chan reservationResult) *Ticket {
	t.Helper()
	synctest.Wait()
	select {
	case r := <-result:
		if r.err != nil || r.ticket == nil {
			t.Fatalf("grant: ticket %p, error %v", r.ticket, r.err)
		}
		return r.ticket
	default:
		t.Fatal("next waiter did not receive the free slot")
		return nil
	}
}

func TestCapacityFIFOAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		slot := fillCapacity(t, m)
		first := queueReservation(t, m, t.Context(), "main/a", 1)
		start := time.Now()
		checkFull(t, m)
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("zero wait took %v", elapsed)
		}
		if ticket, err := m.Reserve(t.Context(), "main", time.Second); ticket != nil || !errors.Is(err, ErrCapacity) || time.Since(start) != time.Second {
			t.Fatalf("timeout after %v: ticket %p, error %v", time.Since(start), ticket, err)
		}
		second := queueReservation(t, m, t.Context(), "main/b", 2)
		slot.Release()
		checkFull(t, m) // An immediate caller cannot jump ahead of the queue.
		grantedTicket(t, first).Release()
		grantedTicket(t, second).Release()
		reserveTicket(t, m, t.Context(), "main")
		checkFull(t, m)
	})
}

func TestCapacityCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := New(t.Context(), nil)
		defer m.Close()
		slot := fillCapacity(t, m)
		ctx, cancel := context.WithCancel(t.Context())
		first := queueReservation(t, m, ctx, "main/a", 1)
		other, stop := context.WithCancel(t.Context())
		defer stop()
		second := queueReservation(t, m, other, "main/b", 2)
		third := queueReservation(t, m, t.Context(), "main/c", 3)
		cancel()
		if r := <-first; r.ticket != nil || !errors.Is(r.err, context.Canceled) {
			t.Fatalf("cancelled waiter: %+v", r)
		}
		slot.Release()
		unused := grantedTicket(t, second)
		stop()
		grantedTicket(t, third)
		unused.Release()
		checkFull(t, m)
	})
}

func TestCapacityOwnerAndManagerShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := New(t.Context(), nil)
		fillCapacity(t, m).Release()
		reserveTicket(t, m, t.Context(), "main/a")
		child := queueReservation(t, m, t.Context(), "main/a/child", 1)
		sibling := queueReservation(t, m, t.Context(), "main/ab", 2)
		m.StopOwned("main/a")
		if r := <-child; r.ticket != nil || r.err == nil || errors.Is(r.err, ErrCapacity) {
			t.Fatalf("stopped descendant: %+v", r)
		}
		grantedTicket(t, sibling)
		waiting := queueReservation(t, m, t.Context(), "main", 1)
		m.Close()
		if r := <-waiting; r.ticket != nil || r.err == nil || errors.Is(r.err, ErrCapacity) {
			t.Fatalf("closed manager: %+v", r)
		}
	})
}

func TestCapacityRejectsInvalidTicketsWithSpareSlots(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	other := New(t.Context(), nil)
	defer other.Close()
	const owner = "main/a"
	reject := func(name string, ticket *Ticket) {
		t.Helper()
		launch, err := m.LaunchShell(owner, ShellOptions{Command: "true", Ticket: ticket})
		if err == nil || launch.ID() != "" {
			t.Fatalf("%s ticket launched %q: %v", name, launch.ID(), err)
		}
	}
	reject("foreign", reserveTicket(t, other, t.Context(), owner))
	reject("wrong owner", reserveTicket(t, m, t.Context(), "main"))
	original := reserveTicket(t, m, t.Context(), owner)
	copied := *original
	original.Release()
	reject("copy of released", &copied)
	reject("released", original)
	stale := reserveTicket(t, m, t.Context(), owner)
	m.StopOwned(owner)
	m.BeginOwned(owner)
	reject("previous assignment", stale)
	ctx, cancel := context.WithCancel(t.Context())
	unused := reserveTicket(t, m, ctx, owner)
	cancel()
	reject("cancelled", unused)
}

func TestCapacityShellTransferAndFailedStart(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	slot := fillCapacity(t, m)
	if launch, err := m.LaunchShell("main", ShellOptions{Command: "true", Workdir: t.TempDir() + "/missing", Ticket: slot}); err == nil || launch.ID() != "" {
		t.Fatalf("launch in missing workdir: job %q, error %v", launch.ID(), err)
	}
	ticket := reserveTicket(t, m, t.Context(), "main")
	slot.Release()
	checkFull(t, m)
	launch, err := m.LaunchShell("main", ShellOptions{Command: "exec sleep 600", Background: true, Ticket: ticket})
	if err != nil {
		t.Fatal(err)
	}
	ticket.Release()
	checkFull(t, m)
	if _, err := m.Stop("main", launch.ID()); err != nil {
		t.Fatal(err)
	}
	reserveTicket(t, m, t.Context(), "main")
}

func TestCapacityConcurrentTicketUse(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	ticket := reserveTicket(t, m, t.Context(), "main")
	start := make(chan struct{})
	var wg sync.WaitGroup
	const contenders = 16
	started := make(chan Launch, contenders)
	for range contenders {
		copy := *ticket
		wg.Go(func() {
			<-start
			if launch, err := m.LaunchShell("main", ShellOptions{Command: "true", Ticket: &copy}); err == nil {
				started <- launch
			}
		})
	}
	close(start)
	wg.Wait()
	if len(started) != 1 {
		t.Fatalf("one ticket started %d jobs", len(started))
	}
	if _, err := (<-started).Wait(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	slot := fillCapacity(t, m)
	for range contenders {
		wg.Go(slot.Release)
	}
	wg.Wait()
	reserveTicket(t, m, t.Context(), "main")
	checkFull(t, m)
}
