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

	"golang.org/x/sys/unix"
)

const historyMaintenanceThreshold int64 = 2 * 1024 * 1024 * 1024
const historyMaintenanceInterval = 7 * 24 * time.Hour
const historyReclaimTimeout = 2 * time.Minute

// MaintenanceResult reports the post-maintenance history footprint and the
// numbers of whole conversation families and entry rows removed. Deletions may have committed
// even if later asset removal, disk reclamation, or statistics collection fails.
type MaintenanceResult struct {
	Stats           StorageStats
	RemovedLineages int
	RemovedEntries  int64
	Deferred        bool // Another Store was open; no sweep or reclamation ran.
}

// MaintenanceProgress describes one sweep phase. Total zero means the amount
// of work is unknown. Counts describe processed candidates, not committed
// deletions; activity rechecks can retain candidates and SQL can still roll back.
type MaintenanceProgress struct {
	Phase            string
	Completed, Total int64
}

func reportMaintenance(report func(MaintenanceProgress), phase string, completed, total int64) {
	if report != nil {
		report(MaintenanceProgress{Phase: phase, Completed: completed, Total: total})
	}
}

// Maintain refreshes the loaded session's activity and returns storage statistics.
// Maintenance runs only when the last successful check was at least seven days
// ago or its timestamp is missing or malformed. The timestamp is persisted in
// history-maintenance.time under Root, including successful checks below the size
// threshold; failed, canceled, or deferred checks do not advance it. A file
// lock serializes the check and maintenance across Stores using the same Root.
// Only when the initial database plus WAL lengths total at least 2 GiB does it
// purge families inactive for thirty days. The protected session's entire family
// survives. It performs one sweep and never evicts newer families to reach a
// target size. Above the size threshold it also attempts to reclaim SQLite free
// pages and WAL residue,
// including space left by an earlier interrupted reclamation. Large databases
// with no deletions or free pages need only a checkpoint, not another VACUUM.
// Credentials, exports, and user workspace files are untouched. Reclamation has
// a two-minute limit, shortened by ctx's deadline.
//
// Calls serialize with this Store's writes. Above-threshold maintenance requires
// exclusive lifetime use, so it returns statistics with Deferred set if another
// Store is open. Cancellation while waiting for this Store's mutex is checked
// once the current operation releases it. On error, removal counts still
// describe committed deletions; Stats is valid only on success.
// The optional report callback runs synchronously under the Store mutex and
// must not call Store methods. No cleanup progress is emitted below the threshold.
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
	stampPath := filepath.Join(s.Root, "history-maintenance.time")
	stamp, err := os.ReadFile(stampPath)
	if err != nil && !os.IsNotExist(err) {
		return result, fmt.Errorf("read history maintenance time: %w", err)
	}
	if last, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(stamp))); err == nil && now.Sub(last) < historyMaintenanceInterval {
		result.Stats, err = s.storageStatsLocked(ctx)
		return result, err
	}
	size, err := s.storageBytes(ctx)
	if err != nil {
		return result, fmt.Errorf("measure history before maintenance: %w", err)
	}
	if size >= threshold {
		deferred, err := s.withExclusiveHistoryUse(ctx, func() error {
			var sweepErr error
			result, sweepErr = s.sweepAndReclaim(ctx, now, report)
			return sweepErr
		})
		if err != nil {
			return result, err
		}
		result.Deferred = deferred
		if !deferred {
			reportMaintenance(report, "statistics", 0, 0)
		}
	}
	result.Stats, err = s.storageStatsLocked(ctx)
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if result.Deferred {
		return result, nil
	}
	if err := privatefile.AtomicFile(stampPath, []byte(now.UTC().Format(time.RFC3339Nano)+"\n"), 0600); err != nil {
		// AtomicFile can fail syncing the directory after replacing the stamp.
		// Invalidate it so a visible but unconfirmed write cannot delay retries.
		if removeErr := os.Remove(stampPath); removeErr != nil && !os.IsNotExist(removeErr) {
			err = errors.Join(err, fmt.Errorf("invalidate history maintenance time: %w", removeErr))
		}
		return result, fmt.Errorf("record successful history maintenance: %w", err)
	}
	return result, nil
}

// sweepAndReclaim runs under s.mu and exclusive lifetime use.
func (s *Store) sweepAndReclaim(ctx context.Context, now time.Time, report func(MaintenanceProgress)) (MaintenanceResult, error) {
	result, err := s.cleanupLocked(ctx, now, report)
	if err != nil {
		err = fmt.Errorf("purge inactive history: %w", err)
	}
	if result.RemovedLineages > 0 {
		// Asset errors cannot undo committed deletion. Still attempt reclamation.
		return result, errors.Join(err, s.reclaimHistory(ctx, true, report))
	}
	if err != nil {
		return result, err
	}
	// Retry reclamation left by an earlier invocation without forcing eviction.
	var freePages int64
	if err := s.db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freePages); err != nil {
		return result, fmt.Errorf("inspect reclaimable history pages: %w", err)
	}
	return result, s.reclaimHistory(ctx, freePages > 0, report)
}

// reclaimHistory requires exclusive lifetime use, including for WAL-only truncation.
func (s *Store) reclaimHistory(ctx context.Context, compact bool, report func(MaintenanceProgress)) error {
	ctx, cancel := context.WithTimeout(ctx, historyReclaimTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if compact {
		reportMaintenance(report, "reclamation", 0, 0)
		// Release the sweep's WAL before allocating VACUUM's compacted copy.
		reportMaintenance(report, "checkpoint", 0, 0)
		if err := s.checkpointHistory(ctx); err != nil {
			return err
		}
		// VACUUM preserves explicit INTEGER PRIMARY KEY identities and all logical
		// rows. In WAL mode its compacted pages must then be checkpointed to shrink
		// the physical files measured by StorageStats.
		reportMaintenance(report, "vacuum", 0, 0)
		if _, err := s.db.ExecContext(ctx, "VACUUM"); err != nil {
			return fmt.Errorf("compact history after purge: %w", err)
		}
	}
	reportMaintenance(report, "checkpoint", 0, 0)
	return s.checkpointHistory(ctx)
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

func (s *Store) checkpointHistory(ctx context.Context) error {
	var busy, frames, checkpointed int
	if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil {
		return fmt.Errorf("checkpoint history during reclamation: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("checkpoint history during reclamation: database busy (%d of %d WAL frames checkpointed)", checkpointed, frames)
	}
	return nil
}
