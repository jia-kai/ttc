package cas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSweepAndBytes(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
	ctx := t.Context()
	data := [][]byte{[]byte("keep"), noise(inlineLimit * 2), []byte("discard"), noise(inlineLimit * 3)}
	var ids []string
	for _, b := range data {
		id, err := s.Put(b)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// A failed batch leaves a published file without a committed row.
	var orphan string
	abort := errors.New("abort")
	err := s.Batch(func(w Writer) error {
		id, err := w.Put(noise(inlineLimit * 4))
		if err != nil {
			return err
		}
		orphan = s.objectPath(id)
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	temp := filepath.Join(filepath.Dir(orphan), ".ttc-123")
	unrelated := filepath.Join(filepath.Dir(orphan), "notes")
	for _, p := range []string{temp, unrelated} {
		if err := os.WriteFile(p, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(s.root, databaseName)
	var want int64
	for _, p := range []string{db, db + "-wal", s.objectPath(ids[1]), s.objectPath(ids[3]), orphan, temp} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		want += info.Size()
	}
	if n, err := s.Bytes(ctx); err != nil || n != want {
		t.Fatalf("Bytes = %d, %v, want %d", n, err, want)
	}
	live := map[[32]byte]struct{}{sha256.Sum256(data[0]): {}, sha256.Sum256(data[1]): {}}
	var done, total int64
	if err := s.Sweep(ctx, live, func(d, n int64) { done, total = d, n }); err != nil {
		t.Fatal(err)
	}
	if done != 4 || total != 4 {
		t.Fatal(done, total)
	}
	for i, id := range ids {
		got, err := s.Get(id, int64(len(data[i])))
		if i < 2 {
			if err != nil || !bytes.Equal(got, data[i]) {
				t.Fatalf("live object %s: %v", id, err)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("dead object %s: %v", id, err)
		}
	}
	for _, path := range []string{orphan, temp, s.objectPath(ids[3])} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived: %v", path, err)
		}
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Bytes(ctx); err != nil || n >= want {
		t.Fatal(n, err)
	}
	if err := s.Sweep(ctx, live, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSweepRollbackAndCheckpoint(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
	const count = 1025
	if err := s.Batch(func(w Writer) error {
		for i := range count {
			if _, err := w.Put(fmt.Appendf(nil, "object %d", i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkCount := func(want int) {
		t.Helper()
		var n int
		if err := s.db.QueryRow("SELECT count(*) FROM objects").Scan(&n); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := s.Sweep(ctx, nil, func(done, total int64) {
		if done > 0 && done < total {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	checkCount(count)
	if _, err := s.Bytes(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := s.Sweep(t.Context(), map[[32]byte]struct{}{{}: {}}, nil); err == nil {
		t.Fatal("missing mark accepted")
	}
	checkCount(count)
	version := sweepPragma(t, s, "schema_version")
	if err := s.Sweep(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	checkCount(0)
	// The database is almost entirely free, but too small to merit VACUUM.
	if sweepPragma(t, s, "schema_version") != version || sweepPragma(t, s, "freelist_count") == 0 {
		t.Fatal("unexpected compaction of a small store")
	}
	if info, err := os.Stat(filepath.Join(s.root, databaseName+"-wal")); err != nil || info.Size() != 0 {
		t.Fatal(info, err)
	}
}

func sweepPragma(t *testing.T, s *Store, name string) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRow("PRAGMA " + name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func putInlineObjects(t *testing.T, s *Store, count int) [][32]byte {
	t.Helper()
	data := noise(inlineLimit)
	var hashes [][32]byte
	if err := s.Batch(func(w Writer) error {
		for i := range count {
			data[0] = byte(i)
			if _, err := w.Put(data); err != nil {
				return err
			}
			hashes = append(hashes, sha256.Sum256(data))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return hashes
}

func TestSweepCompactsOnlyAfterSubstantialDeletions(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
	hashes := putInlineObjects(t, s, 128)
	version := sweepPragma(t, s, "schema_version") // VACUUM increments this; a checkpoint does not.
	for _, removed := range []int{1, 20, 48} {
		live := make(map[[32]byte]struct{})
		for _, hash := range hashes[removed:] {
			live[hash] = struct{}{}
		}
		if err := s.Sweep(t.Context(), live, nil); err != nil {
			t.Fatal(err)
		}
		free := sweepPragma(t, s, "freelist_count")
		compacted := sweepPragma(t, s, "schema_version") != version
		if removed == 20 && free*sweepPragma(t, s, "page_size") < 1<<20 {
			t.Fatal("expected more than 1 MiB of free pages below the percentage threshold")
		}
		if compacted != (removed == 48) || compacted && free != 0 {
			t.Fatalf("removed %d: compacted=%v, free=%d", removed, compacted, free)
		}
	}
}

func TestSweepMissingExternalRollsBack(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
	b := noise(inlineLimit * 2)
	id, err := s.Put(b)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.Put([]byte("other"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.objectPath(id)); err != nil {
		t.Fatal(err)
	}
	if err := s.Sweep(t.Context(), map[[32]byte]struct{}{sha256.Sum256(b): {}}, nil); err == nil {
		t.Fatal("missing external object accepted")
	}
	if _, err := s.Get(other, 5); err != nil {
		t.Fatal(err)
	}
}

func TestSweepRetriesInterruptedFileRemoval(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
	putInlineObjects(t, s, 24)
	id, err := s.Put(noise(inlineLimit * 2))
	if err != nil {
		t.Fatal(err)
	}
	path := s.objectPath(id)
	shard := filepath.Dir(path)
	// Swap the shard after inventory. Unlink must not follow the replacement,
	// even though row deletion has already committed by the time it runs.
	err = s.Sweep(t.Context(), nil, func(done, total int64) {
		if done != total {
			return
		}
		if err := os.Rename(shard, shard+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(shard+".moved", shard); err != nil {
			t.Fatal(err)
		}
	})
	if err == nil {
		t.Fatal("sweep accepted a replaced shard")
	}
	if _, err := s.Get(id, inlineLimit*2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected committed deletion: %v", err)
	}
	if err := os.Remove(shard); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(shard+".moved", shard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if sweepPragma(t, s, "freelist_count") == 0 {
		t.Fatal("expected free pages from interrupted sweep")
	}
	if err := s.Sweep(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if sweepPragma(t, s, "freelist_count") != 0 {
		t.Fatal("retry did not reclaim free pages")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("orphan survived retry: %v", err)
	}
}

func TestSweepRejectsSymlinks(t *testing.T) {
	for _, level := range []string{"objects", "shard", "file"} {
		t.Run(level, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
			outside := t.TempDir()
			shard, name := "aa", strings.Repeat("b", 62)
			var link, target string
			switch level {
			case "objects":
				if err := os.Remove(s.objects); err != nil {
					t.Fatal(err)
				}
				link, target = s.objects, outside
				outside = filepath.Join(outside, shard)
				if err := os.Mkdir(outside, 0700); err != nil {
					t.Fatal(err)
				}
			case "shard":
				link, target = filepath.Join(s.objects, shard), outside
			case "file":
				if err := os.Mkdir(filepath.Join(s.objects, shard), 0700); err != nil {
					t.Fatal(err)
				}
				link, target = filepath.Join(s.objects, shard, name), filepath.Join(outside, name)
			}
			file := filepath.Join(outside, name)
			if err := os.WriteFile(file, []byte("safe"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Bytes(t.Context()); err == nil {
				t.Fatal("symlink counted")
			}
			if err := s.Sweep(t.Context(), nil, nil); err == nil {
				t.Fatal("symlink accepted")
			}
			if b, err := os.ReadFile(file); err != nil || string(b) != "safe" {
				t.Fatal(b, err)
			}
		})
	}
}
