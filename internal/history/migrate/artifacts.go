package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
	"ttc/internal/cas"
	"ttc/internal/history/archive"
	"ttc/internal/history/references"
	"ttc/internal/privatefile"
)

// Each CAS batch commits before the history transaction, never the reverse.
// On failure, retrying the original rows reuses already published objects.
func upgrade17(tx *sql.Tx, p *progressReporter, dir string, objects *cas.Store) error {
	if objects == nil {
		return fmt.Errorf("missing artifact store")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	ctx := context.Background()
	if p != nil {
		n, err := references.Count(tx)
		if err != nil {
			return err
		}
		p.start(n+2, "scan_artifacts")
	}
	size, err := legacySize(root)
	if err != nil {
		return err
	}
	if size > 0 {
		// Published batches survive an interrupted upgrade. Their bytes have
		// already been allocated and must not count against free space twice.
		published, err := objects.Bytes(ctx)
		if err != nil {
			return err
		}
		remaining := size - min(size, uint64(published))
		if err := checkSpace(dir, remaining); err != nil {
			return err
		}
	}
	p.advance(1)
	p.phase("import_artifacts")
	captures := newCaptureMigration(root)
	var writer cas.Writer
	saved := make(map[string]string)
	blob := func(category string, limit int64) func(string) (string, error) {
		return func(path string) (string, error) {
			local, err := legacyLocation(path, category)
			if err != nil {
				return "", err
			}
			if id, ok := saved[local]; ok {
				return id, nil
			}
			data, err := readLegacyArtifact(root, path, category, limit)
			if err != nil {
				return "", err
			}
			id, err := writer.Put(data)
			if err == nil {
				if len(saved) >= 65536 {
					clear(saved)
				}
				saved[local] = id
			}
			return id, err
		}
	}
	prompt := blob("prompts", 1<<20)
	snapshot := blob("snapshots", 8<<20)
	err = references.Rewrite(ctx, tx, references.Mapper{
		Batch: func(run func() error) error {
			return objects.Batch(func(w cas.Writer) error {
				writer = w
				defer func() { writer = nil }()
				return run()
			})
		},
		Advance: func() { p.advance(1) },
		Prompt: func(fields map[string]json.RawMessage) (bool, error) {
			id, err := prompt(text(fields, "path"))
			if err != nil {
				return false, err
			}
			delete(fields, "path")
			fields["object_id"], _ = json.Marshal(id)
			return true, nil
		},
		Snapshot: func(state map[string]json.RawMessage) (bool, error) {
			id, err := snapshot(text(state, "blob"))
			if err != nil {
				return false, err
			}
			if id != text(state, "hash") {
				return false, fmt.Errorf("snapshot hash mismatch")
			}
			delete(state, "blob")
			return true, nil
		},
		Manifest:   func(path string) (string, error) { return captures.manifest(ctx, writer, path) },
		Items:      func(path string) (string, error) { return captures.items(ctx, writer, path) },
		Transcript: func(fields map[string]json.RawMessage) (bool, error) { return importTranscript(root, writer, fields) },
	})
	if err != nil {
		return err
	}
	p.phase("rewrite_references")
	if _, err := root.Lstat("lineages"); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	// Table existence is the cleanup intent. It becomes visible atomically with
	// the new references and schema version; a rollback leaves no intent.
	_, err = tx.Exec(`CREATE TABLE pending_lineage_cleanup (id INTEGER PRIMARY KEY)`)
	return err
}

func importTranscript(root *os.Root, w cas.Writer, fields map[string]json.RawMessage) (bool, error) {
	mdPath, exactPath := text(fields, "transcript_path"), text(fields, "transcript_jsonl_path")
	if fields["transcript_path"] == nil && fields["transcript_jsonl_path"] == nil {
		return false, nil
	}
	if mdPath == "" || exactPath != mdPath+".jsonl" || !strings.HasSuffix(mdPath, ".md") {
		return false, fmt.Errorf("invalid child transcript pair")
	}
	md, err := readLegacyArtifact(root, mdPath, "compactions", math.MaxInt)
	if err != nil {
		return false, err
	}
	exact, err := readLegacyArtifact(root, exactPath, "compactions", math.MaxInt)
	if err != nil {
		return false, err
	}
	h := sha256.New()
	h.Write(md)
	h.Write(exact)
	if hex.EncodeToString(h.Sum(nil))+".md" != filepath.Base(mdPath) {
		return false, fmt.Errorf("child transcript hash mismatch: %s", mdPath)
	}
	mdID, err := w.Put(md)
	if err != nil {
		return false, err
	}
	exactID, err := w.Put(exact)
	if err != nil {
		return false, err
	}
	path, err := archive.Materialize(root.Name(), mdID, exactID, md, exact)
	if err != nil {
		return false, err
	}
	for key, value := range map[string]string{"transcript_path": path, "transcript_jsonl_path": path + ".jsonl", "transcript_id": mdID, "transcript_jsonl_id": exactID} {
		fields[key], _ = json.Marshal(value)
	}
	if warning := text(fields, "warning"); strings.Contains(warning, mdPath) {
		fields["warning"], _ = json.Marshal(strings.ReplaceAll(warning, mdPath, path))
	}
	return true, nil
}

// Validate the entire disposable tree, including unreferenced files, before
// importing anything. Never descend into a symlink or another filesystem.
func legacySize(root *os.Root) (uint64, error) {
	info, err := root.Stat(".")
	if err != nil {
		return 0, err
	}
	device := info.Sys().(*syscall.Stat_t).Dev
	if top, err := root.Lstat("lineages"); os.IsNotExist(err) {
		return 0, nil
	} else if err != nil {
		return 0, err
	} else if !top.IsDir() {
		return 0, fmt.Errorf("unsafe legacy artifact directory: lineages")
	}
	var size uint64
	err = fs.WalkDir(root.FS(), "lineages", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Dev != device || !d.IsDir() && (!info.Mode().IsRegular() || stat.Nlink != 1) {
			return fmt.Errorf("unsafe legacy artifact: %s", path)
		}
		if !d.IsDir() {
			n := uint64(info.Size()) + 256 // Allow for the object index, ignoring compression and deduplication.
			if filepath.Base(filepath.Dir(path)) == "compactions" {
				n += uint64(info.Size())
			}
			if size+n < size {
				return fmt.Errorf("legacy artifact size overflow")
			}
			size += n
		}
		return nil
	})
	return size, err
}

func checkSpace(dir string, size uint64) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	available := st.Bavail * uint64(st.Bsize)
	const reserve = 16 << 20 // Headroom for SQLite journals and temporary writes.
	if available < reserve || size > available-reserve {
		return fmt.Errorf("not enough free space to upgrade history: %d bytes available, estimated %d bytes plus %d bytes working space; free space and retry", available, size, reserve)
	}
	return nil
}

// PendingCleanup reports whether a committed upgrade needs exclusive access to
// finish removing the old tree. An ordinary open must not remove unrelated files.
func PendingCleanup(db *sql.DB) (bool, error) {
	var pending bool
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='pending_lineage_cleanup')`).Scan(&pending)
	return pending, err
}

// Cleanup runs with exclusive history access after commit. A failed or
// interrupted deletion leaves the marker in place for the next startup.
func Cleanup(db *sql.DB, dir string) error {
	pending, err := PendingCleanup(db)
	if err != nil || !pending {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := legacySize(root); err != nil {
		return err
	}
	if err := root.RemoveAll("lineages"); err != nil {
		return fmt.Errorf("remove legacy history artifacts: %w", err)
	}
	if err := privatefile.SyncDir(dir); err != nil {
		return err
	}
	_, err = db.Exec(`DROP TABLE pending_lineage_cleanup`)
	return err
}
