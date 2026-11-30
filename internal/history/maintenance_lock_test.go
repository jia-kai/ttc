package history

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ttc/internal/filelock"

	"golang.org/x/sys/unix"
)

func assertLifetimeShared(t *testing.T, s *Store) {
	t.Helper()
	probe, err := os.OpenFile(filepath.Join(s.Root, "history-use.lock"), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatal("Store lost its lifetime lock", err)
	}
	if err := unix.Flock(int(probe.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		t.Fatal("Store retained exclusive rather than shared lifetime use", err)
	}
}

func TestMaintainDefersSweepUntilOtherStoreCloses(t *testing.T) {
	s, old, _, _ := historyFixture(t)
	if _, err := s.db.Exec("UPDATE entries SET content_json=json_set(content_json,'$.content',?)", strings.Repeat("old payload", 100000)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ageLineage(t, s, old.LineageID, now.Add(-31*24*time.Hour))
	other, err := Open(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	result, err := s.maintain(context.Background(), now, "", 1, func(p MaintenanceProgress) {
		t.Errorf("deferred maintenance entered phase %q", p.Phase)
	})
	if err != nil || !result.Deferred || result.RemovedLineages != 0 || result.RemovedEntries != 0 || result.Stats.Entries == 0 {
		t.Fatal("expected deferred maintenance with storage statistics", result, err)
	}
	if _, err := other.Session(old.ID); err != nil {
		t.Fatal("deferred maintenance removed eligible history", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "history-maintenance.time")); !os.IsNotExist(err) {
		t.Fatal("deferral advanced the maintenance timestamp", err)
	}
	beforeRetry := physicalHistoryBytes(t, s)
	// The active Store can still commit normally after the other Store's check.
	active, _ := startHistorySession(t, other, t.TempDir(), old.Model, "new recent work")
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	// With the other lifetime reader gone, this detects a shared lock lost by
	// the failed SH->EX conversion, before a new opener can hide that mistake.
	assertLifetimeShared(t, s)
	opener, err := Open(s.Root)
	if err != nil {
		t.Fatal("failed conversion blocked an ordinary opener", err)
	}
	opener.Close()
	result, err = s.maintain(context.Background(), now, active.ID, 1, func(p MaintenanceProgress) {
		if p.Phase != "discovery" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		init, err := filelock.Acquire(ctx, filepath.Join(s.Root, "history-init.lock"))
		if init != nil {
			init.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Error("sweep did not fence concurrent openers", err)
		}
	})
	if err != nil || result.Deferred || result.RemovedLineages != 1 || result.Stats.Bytes >= beforeRetry/2 || result.Stats.Entries == 0 {
		t.Fatal("deferred maintenance did not retry", beforeRetry, result, err)
	}
	assertLifetimeShared(t, s)
	opener, err = Open(s.Root)
	if err != nil {
		t.Fatal("completed maintenance blocked an ordinary opener", err)
	}
	opener.Close()
}

func TestExclusiveHistoryUseRestoresLifetimeLockAfterError(t *testing.T) {
	s, _, _, _ := historyFixture(t)
	want := errors.New("controlled compaction failure")
	s.mu.Lock()
	deferred, err := s.withExclusiveHistoryUse(context.Background(), func() error {
		probe, err := os.OpenFile(filepath.Join(s.Root, "history-use.lock"), os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer probe.Close()
		if err := unix.Flock(int(probe.Fd()), unix.LOCK_SH|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Error("compaction did not hold exclusive lifetime use", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		init, err := filelock.Acquire(ctx, filepath.Join(s.Root, "history-init.lock"))
		if init != nil {
			init.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Error("compaction did not fence openers and other reclaimers", err)
		}
		return want
	})
	s.mu.Unlock()
	if deferred || !errors.Is(err, want) {
		t.Fatal(deferred, err)
	}
	assertLifetimeShared(t, s)
	opener, err := Open(s.Root)
	if err != nil {
		t.Fatal("failed compaction did not release init/exclusive-use locks", err)
	}
	opener.Close()
}

func TestMaintenanceInitLockWaitHonorsContext(t *testing.T) {
	s, _, _, _ := historyFixture(t)
	init, err := filelock.Acquire(context.Background(), filepath.Join(s.Root, "history-init.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer init.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	s.mu.Lock()
	deferred, err := s.withExclusiveHistoryUse(ctx, func() error {
		t.Error("maintenance ran without the initialization lock")
		return nil
	})
	s.mu.Unlock()
	if deferred || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("maintenance ignored initialization-lock wait deadline", deferred, err)
	}
	assertLifetimeShared(t, s)
}

func TestCurrentOpenLifetimeWaitReportsMaintenance(t *testing.T) {
	s, _, _, _ := historyFixture(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.Acquire(context.Background(), filepath.Join(s.Root, "history-use.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	opened, err := Open(s.Root)
	if opened != nil {
		opened.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "history maintenance in progress; retry when finished") || strings.Contains(err.Error(), "stop all TTC instances") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("current-schema opener gave misleading migration guidance", err)
	}
}
