// Package sqlitefile measures and reclaims WAL-mode SQLite storage.
package sqlitefile

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"
)

// Bytes sums the physical lengths of the database at path and its WAL (if
// present), excluding shared memory. This is not a snapshot across writers.
func Bytes(ctx context.Context, path string) (int64, error) {
	var size int64
	for _, suffix := range []string{"", "-wal"} {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		info, err := os.Lstat(path + suffix)
		if os.IsNotExist(err) && suffix == "-wal" {
			continue
		}
		if err != nil {
			return 0, err
		}
		if !info.Mode().IsRegular() {
			return 0, fmt.Errorf("%s%s must be a regular file", path, suffix)
		}
		size += info.Size()
	}
	return size, ctx.Err()
}

// Reclaim truncates the WAL and compacts the database if compact is true or
// free pages remain from a previous sweep. Callers must have exclusive use
// and must not rely on implicit rowids surviving VACUUM. The optional phase
// callback runs synchronously. Reclamation is limited to two minutes.
func Reclaim(ctx context.Context, db *sql.DB, compact bool, report func(phase string)) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !compact {
		var freePages int64
		if err := db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freePages); err != nil {
			return fmt.Errorf("inspect reclaimable pages: %w", err)
		}
		compact = freePages > 0
	}
	if report == nil {
		report = func(string) {}
	}
	if compact {
		report("reclamation")
		// Release the sweep's WAL before allocating VACUUM's compacted copy.
		report("checkpoint")
		if err := Checkpoint(ctx, db); err != nil {
			return err
		}
		report("vacuum")
		if _, err := db.ExecContext(ctx, "VACUUM"); err != nil {
			return fmt.Errorf("compact database: %w", err)
		}
	}
	// VACUUM also writes through the WAL.
	report("checkpoint")
	return Checkpoint(ctx, db)
}

// Checkpoint truncates the WAL without compacting the database. The caller
// must hold exclusive access; outstanding readers can prevent truncation.
func Checkpoint(ctx context.Context, db *sql.DB) error {
	var busy, frames, checkpointed int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil {
		return fmt.Errorf("checkpoint database: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("checkpoint database busy (%d of %d WAL frames checkpointed)", checkpointed, frames)
	}
	return ctx.Err()
}
