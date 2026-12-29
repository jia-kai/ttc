package cas

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"ttc/internal/sqlitefile"
)

// Bytes sums the physical file lengths of the database, WAL and external
// objects, including orphaned files. Concurrent writes can affect the count.
func (s *Store) Bytes(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	dir, err := s.openObjects()
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	size, err := sqlitefile.Bytes(ctx, filepath.Join(s.root, databaseName))
	if err != nil {
		return 0, err
	}
	err = walkFiles(ctx, dir, func(_, _ string, n int64) { size += n })
	return size, err
}

// Sweep removes objects absent from live, truncates the WAL and compacts the
// database when at least 1 MiB and 20% of its pages are free. The caller must
// hold exclusive maintenance access. The optional synchronous callback reports
// rows inspected, not committed deletions. Missing marks abort the transaction;
// errors after commit can leave orphaned files or free pages for a later sweep.
func (s *Store) Sweep(ctx context.Context, live map[[32]byte]struct{}, report func(done, total int64)) error {
	// Inventory the filesystem independently of SQLite so interrupted writes
	// and interrupted sweeps are collected even if there is no matching row.
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := s.openObjects()
	if err != nil {
		return err
	}
	defer dir.Close()
	files := make(map[string]map[string]int64)
	err = walkFiles(ctx, dir, func(shard, name string, size int64) {
		if files[shard] == nil {
			files[shard] = make(map[string]int64)
		}
		files[shard][name] = size
	})
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := sweepRows(ctx, tx, live, files, report); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Never unlink before commit: a rollback must leave every object readable.
	for shard, names := range files {
		if len(names) == 0 {
			continue
		}
		err := withShard(dir, shard, func(dir *os.File) error {
			for name := range names {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil {
					return fmt.Errorf("remove %s: %w", name, err)
				}
			}
			return dir.Sync()
		})
		if err != nil {
			return err
		}
	}
	// VACUUM rewrites the entire database. Let SQLite reuse small amounts of
	// slack, but retry substantial reclamation even if no rows died this time.
	var free, pages, pageSize int64
	if err := s.db.QueryRowContext(ctx, `SELECT freelist_count, page_count, page_size
		FROM pragma_freelist_count, pragma_page_count, pragma_page_size`).Scan(&free, &pages, &pageSize); err != nil {
		return fmt.Errorf("measure free CAS pages: %w", err)
	}
	if free*pageSize < 1<<20 || free*5 < pages {
		return sqlitefile.Checkpoint(ctx, s.db)
	}
	return sqlitefile.Reclaim(ctx, s.db, true, nil)
}

// Use bounded keyset pages so even a mostly unreachable store needs no
// in-memory copy of all dead hashes. Close each cursor before mutating its table.
func sweepRows(ctx context.Context, tx *sql.Tx, live map[[32]byte]struct{}, files map[string]map[string]int64, report func(int64, int64)) error {
	var total, done, kept int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM objects").Scan(&total); err != nil {
		return err
	}
	last := []byte{}
	for done < total {
		if report != nil {
			report(done, total)
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, stored_size FROM objects
			WHERE id > ? ORDER BY id LIMIT 512`, last)
		if err != nil {
			return err
		}
		var dead []any
		before := done
		for rows.Next() {
			var size int64
			if err := rows.Scan(&last, &size); err != nil {
				rows.Close()
				return err
			}
			if len(last) != 32 {
				rows.Close()
				return fmt.Errorf("invalid object ID length %d", len(last))
			}
			done++
			if _, ok := live[[32]byte(last)]; !ok {
				dead = append(dead, last)
				continue
			}
			kept++
			if size > inlineLimit {
				id := hex.EncodeToString(last)
				shard := files[id[:2]]
				if n, ok := shard[id[2:]]; !ok || n != size {
					rows.Close()
					return fmt.Errorf("missing or wrong-sized external object %s", id)
				}
				delete(shard, id[2:])
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if done == before {
			return fmt.Errorf("expected %d objects, found %d", total, done)
		}
		if len(dead) != 0 {
			q := `DELETE FROM objects WHERE id IN (?` + strings.Repeat(",?", len(dead)-1) + `)`
			if _, err := tx.ExecContext(ctx, q, dead...); err != nil {
				return err
			}
		}
	}
	if kept != int64(len(live)) {
		return fmt.Errorf("missing %d marked objects", int64(len(live))-kept)
	}
	if report != nil {
		report(done, total)
	}
	return ctx.Err()
}

func walkFiles(ctx context.Context, dir *os.File, visit func(shard, name string, size int64)) error {
	return walkNames(ctx, dir, func(shard string) error {
		if len(shard) != 2 || strings.Trim(shard, "0123456789abcdef") != "" {
			return nil
		}
		return withShard(dir, shard, func(sub *os.File) error {
			return walkNames(ctx, sub, func(name string) error {
				if !ValidID(shard+name) && !strings.HasPrefix(name, ".ttc-") {
					return nil
				}
				var stat unix.Stat_t
				err := unix.Fstatat(int(sub.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW)
				if err == unix.ENOENT {
					return nil // A concurrent writer may have renamed its temporary file.
				}
				if err != nil {
					return err
				}
				if !privateObject(&stat) {
					return fmt.Errorf("unsafe CAS file %s", name)
				}
				visit(shard, name, stat.Size)
				return nil
			})
		})
	})
}

func walkNames(ctx context.Context, dir *os.File, visit func(string) error) error {
	for {
		names, err := dir.Readdirnames(128)
		if err == io.EOF {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(name); err != nil {
				return err
			}
		}
	}
}
