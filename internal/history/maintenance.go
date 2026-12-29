package history

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ttc/internal/filelock"
	"ttc/internal/privatefile"
	"ttc/internal/sqlitefile"

	"golang.org/x/sys/unix"
)

const historyMaintenanceThreshold int64 = 2 * 1024 * 1024 * 1024
const historyMaintenanceInterval = 7 * 24 * time.Hour

// MaintenanceResult reports the post-maintenance footprint and committed
// deletions, even if reclamation, artifact collection or statistics later fail.
type MaintenanceResult struct {
	Stats           StorageStats // Valid only on success.
	RemovedLineages int
	RemovedEntries  int64
	Deferred        bool // Another Store was open; no exclusive work ran.
}

// MaintenanceProgress describes one phase. Total zero means the amount of work
// is unknown. Counts describe processed candidates, not committed deletions.
type MaintenanceProgress struct {
	Phase            string
	Completed, Total int64
}

func reportMaintenance(report func(MaintenanceProgress), phase string, completed, total int64) {
	if report != nil {
		report(MaintenanceProgress{Phase: phase, Completed: completed, Total: total})
	}
}

// Maintain runs at startup, before this store is handed to runtime workers.
// It must not race preparation or publication of artifacts by the same store.
// It refreshes the loaded session's activity and returns storage statistics.
// Two independent weekly checks run on missing, malformed or expired timestamps:
//
//   - When the history database plus WAL occupies at least 2 GiB, purge families
//     inactive for thirty days, then reclaim free pages and truncate the WAL.
//     The loaded session's family survives; no newer history is evicted to hit a
//     size target. Below threshold the check succeeds without a sweep.
//   - Collect unreachable artifacts regardless of database size, after any purge.
//
// Checks serialize across stores. If another Store is open, exclusive work is
// deferred for retry. The optional report runs synchronously under the Store
// mutex and must not call Store methods.
func (s *Store) Maintain(ctx context.Context, now time.Time, protectedSession string, report func(MaintenanceProgress)) (MaintenanceResult, error) {
	return s.maintain(ctx, now, protectedSession, historyMaintenanceThreshold, report)
}

// RefreshLoadedActivity records use of the loaded session's family for future
// retention checks without scanning history statistics or purging.
// Empty or unsaved session IDs are harmless no-ops. Activity never moves backward.
func (s *Store) RefreshLoadedActivity(ctx context.Context, now time.Time, session string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.refreshLoadedActivity(ctx, now, session)
}

// maintain keeps the production threshold fixed while allowing small fixtures.
func (s *Store) maintain(ctx context.Context, now time.Time, protectedSession string, threshold int64, report func(MaintenanceProgress)) (MaintenanceResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result MaintenanceResult
	if err := s.refreshLoadedActivity(ctx, now, protectedSession); err != nil {
		return result, err
	}
	lock, err := filelock.Acquire(ctx, filepath.Join(s.Root, "history-maintenance.lock"))
	if err != nil {
		return result, fmt.Errorf("coordinate history maintenance: %w", err)
	}
	defer lock.Close()
	history := maintenanceClock{filepath.Join(s.Root, "history-maintenance.time"), "history maintenance"}
	gc := maintenanceClock{filepath.Join(s.Root, "cas-gc.time"), "artifact collection"}
	check, err := history.due(now)
	if err != nil {
		return result, err
	}
	collect, err := gc.due(now)
	if err != nil {
		return result, err
	}
	var sweep bool
	if check {
		size, err := s.storageBytes(ctx)
		if err != nil {
			return result, fmt.Errorf("measure history before maintenance: %w", err)
		}
		sweep = size >= threshold
	}
	var gcErr error
	if sweep || collect {
		deferred, err := s.withExclusiveHistoryUse(ctx, func() error {
			if sweep {
				var err error
				result, err = s.sweepAndReclaim(ctx, now, report)
				if err != nil {
					return err
				}
			}
			if collect {
				reportMaintenance(report, "cas-gc", 0, 0)
				if err := s.collectArtifacts(ctx, report); err != nil {
					gcErr = fmt.Errorf("collect history artifacts: %w", err)
				}
			}
			return nil
		})
		if err != nil {
			return result, errors.Join(err, gcErr)
		}
		result.Deferred = deferred
		if !deferred {
			reportMaintenance(report, "statistics", 0, 0)
		}
	}
	result.Stats, err = s.storageStatsLocked(ctx)
	if err != nil {
		return result, errors.Join(err, gcErr)
	}
	if err := ctx.Err(); err != nil {
		return result, errors.Join(err, gcErr)
	}
	// A failed or deferred collection should not repeat a successful history check.
	if check && (!sweep || !result.Deferred) {
		err = history.record(now)
	}
	if collect && !result.Deferred && gcErr == nil {
		gcErr = gc.record(now)
	}
	return result, errors.Join(err, gcErr)
}

type maintenanceClock struct {
	path, name string
}

func (c maintenanceClock) due(now time.Time) (bool, error) {
	stamp, err := os.ReadFile(c.path)
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read %s time: %w", c.name, err)
	}
	last, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(stamp)))
	return err != nil || now.Sub(last) >= historyMaintenanceInterval, nil
}

func (c maintenanceClock) record(now time.Time) error {
	if err := privatefile.AtomicFile(c.path, []byte(now.UTC().Format(time.RFC3339Nano)+"\n"), 0600); err != nil {
		// AtomicFile can fail syncing the directory after replacing the stamp.
		// Invalidate it so a visible but unconfirmed write cannot delay retries.
		if removeErr := os.Remove(c.path); removeErr != nil && !os.IsNotExist(removeErr) {
			err = errors.Join(err, fmt.Errorf("invalidate %s time: %w", c.name, removeErr))
		}
		return fmt.Errorf("record successful %s: %w", c.name, err)
	}
	return nil
}

// sweepAndReclaim runs under s.mu and exclusive lifetime use.
func (s *Store) sweepAndReclaim(ctx context.Context, now time.Time, report func(MaintenanceProgress)) (MaintenanceResult, error) {
	result, err := s.cleanupLocked(ctx, now, report)
	if err != nil {
		return result, fmt.Errorf("purge inactive history: %w", err)
	}
	return result, sqlitefile.Reclaim(ctx, s.db, result.RemovedLineages > 0, func(phase string) {
		reportMaintenance(report, phase, 0, 0)
	})
}

// withExclusiveHistoryUse requires s.mu and fences openers and other reclaimers
// with the initialization lock before converting this Store's lifetime lock.
// If another Store is open, it restores shared use and returns deferred without
// calling run.
func (s *Store) withExclusiveHistoryUse(ctx context.Context, run func() error) (deferred bool, err error) {
	init, err := filelock.Acquire(ctx, filepath.Join(s.Root, "history-init.lock"))
	if err != nil {
		return false, fmt.Errorf("coordinate exclusive history maintenance: %w", err)
	}
	defer init.Close()
	if s.useLock == nil {
		return false, fmt.Errorf("maintain history: store lifetime lock is closed")
	}
	fd := int(s.useLock.Fd())
	// flock conversion is not atomic and can drop the shared lock even on
	// failure. This is safe only while init fences openers and other reclaimers:
	// existing Stores never upgrade their lifetime lock without holding init.
	// Restore shared use before releasing init on every path, including a busy
	// conversion or canceled sweep. Restoration cannot contend under this fence.
	defer func() {
		var restoreErr error
		for {
			restoreErr = unix.Flock(fd, unix.LOCK_SH)
			if !errors.Is(restoreErr, unix.EINTR) {
				break
			}
		}
		if restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore shared history lifetime lock: %w", restoreErr))
		}
	}()
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return true, nil
		}
		return false, fmt.Errorf("acquire exclusive history lifetime use for maintenance: %w", err)
	}
	return false, run()
}
