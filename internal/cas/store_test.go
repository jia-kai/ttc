package cas

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func openTestStore(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func noise(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(42)).Read(b)
	return b
}

func TestStorageAndReadLimits(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cas ?#")
	s := openTestStore(t, root)
	for _, raw := range [][]byte{nil, []byte("hello"), bytes.Repeat([]byte("x"), 1<<20), noise(inlineLimit), noise(inlineLimit + 1)} {
		hash := sha256.Sum256(raw)
		id := hex.EncodeToString(hash[:])
		for range 2 {
			if got, err := s.Put(raw); err != nil || got != id {
				t.Fatalf("put %d bytes: %q %v", len(raw), got, err)
			}
		}
		var size int
		var inline []byte
		if err := s.db.QueryRow(`SELECT stored_size,data FROM objects WHERE id=?`, hash[:]).Scan(&size, &inline); err != nil {
			t.Fatal(err)
		}
		switch {
		case len(raw) <= inlineLimit:
			if len(inline) != size || !bytes.Equal(inline, raw) {
				t.Fatal("small or incompressible data should be raw")
			}
		case len(raw) == 1<<20:
			if len(inline) != size || !bytes.HasPrefix(inline, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
				t.Fatal("expected inline zstd")
			}
		default:
			if inline != nil {
				t.Fatal("external object has inline data")
			}
			path := filepath.Join(root, "objects", id[:2], id[2:])
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 || info.Size() != int64(size) {
				t.Fatalf("object stat: %v %v", info, err)
			}
		}
		got, err := s.Get(id, int64(len(raw)))
		if err != nil || !bytes.Equal(raw, got) {
			t.Fatalf("read %d bytes: %v", len(raw), err)
		}
		if len(raw) > 0 {
			if _, err = s.Get(id, int64(len(raw)-1)); !errors.Is(err, ErrTooLarge) {
				t.Fatalf("oversized: %v", err)
			}
		}
	}
	var count, external int
	if err := s.db.QueryRow(`SELECT count(*),sum(data IS NULL) FROM objects`).Scan(&count, &external); err != nil || count != 5 || external != 1 {
		t.Fatalf("objects %d external %d: %v", count, external, err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Lstat(filepath.Join(root, databaseName) + suffix)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("database %s: %v %v", suffix, info, err)
		}
	}
}

func TestInvalidAndCorruptObjects(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
	for _, id := range []string{"", strings.Repeat("A", 64), strings.Repeat("z", 64), strings.Repeat("../", 22)} {
		if ValidID(id) {
			t.Errorf("accepted %q", id)
		}
	}
	id, err := s.Put(bytes.Repeat([]byte("x"), 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE objects SET raw_size=1000`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Get(id, 1000); err == nil {
		t.Fatal("accepted false raw size")
	}
	if _, err = s.db.Exec(`UPDATE objects SET raw_size=1048576, id=zeroblob(32)`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Get(strings.Repeat("0", 64), 1<<20); err == nil {
		t.Fatal("accepted incorrect digest")
	}
	large := noise(1 << 17)
	id, err = s.Put(large)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(s.objectPath(id), make([]byte, len(large)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Put(large); err == nil {
		t.Fatal("reused damaged external object")
	}
}

func TestBatchRollbackAndRetry(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
	data := noise(1 << 17)
	abort := errors.New("abort batch")
	err := s.Batch(func(w Writer) error {
		for _, raw := range [][]byte{data, []byte("pointer")} {
			if _, err := w.Put(raw); err != nil {
				return err
			}
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	var n int
	if err = s.db.QueryRow("SELECT count(*) FROM objects").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rollback: %d %v", n, err)
	}
	if _, err = s.Put(data); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentOpensAndWriters(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cas")
	var wg sync.WaitGroup
	large := noise(1 << 17)
	for i := range 4 {
		wg.Go(func() {
			s, err := Open(root)
			if err != nil {
				t.Error(err)
				return
			}
			defer s.Close()
			for _, raw := range [][]byte{large, []byte(fmt.Sprint(i))} {
				id, err := s.Put(raw)
				if err != nil {
					t.Error(err)
					return
				}
				got, err := s.Get(id, int64(len(raw)))
				if err != nil || !bytes.Equal(got, raw) {
					t.Errorf("read: %v", err)
				}
			}
		})
	}
	wg.Wait()
	s := openTestStore(t, root)
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM objects").Scan(&n); err != nil || n != 5 {
		t.Fatalf("concurrent writes: %d %v", n, err)
	}
}

func TestSchemaDetection(t *testing.T) {
	for _, v := range []int{0, schemaVersion + 1} {
		root := filepath.Join(t.TempDir(), "cas")
		if ok, err := NeedsUpgrade(root); !ok || err != nil {
			t.Fatal(ok, err)
		}
		s := openTestStore(t, root)
		for pragma, want := range map[string]string{"journal_mode": "wal", "synchronous": "2", "foreign_keys": "1", "busy_timeout": "5000"} {
			var got string
			if err := s.db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
				t.Fatalf("%s: got %q, want %q: %v", pragma, got, want, err)
			}
		}
		if ok, err := NeedsUpgrade(root); ok || err != nil {
			t.Fatal(ok, err)
		}
		if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version=%d", v)); err != nil {
			t.Fatal(err)
		}
		if _, err := NeedsUpgrade(root); err == nil {
			t.Fatalf("accepted version %d", v)
		}
		if other, err := Open(root); err == nil {
			other.Close()
			t.Fatalf("overwrote version %d", v)
		}
	}
}

func (s *Store) objectPath(id string) string { return filepath.Join(s.objects, id[:2], id[2:]) }

func TestSymlinks(t *testing.T) {
	for _, name := range []string{"cas.sqlite", "cas.sqlite-wal", "cas.sqlite-shm", "cas.sqlite-journal", "objects"} {
		root := filepath.Join(t.TempDir(), "cas")
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(t.TempDir(), filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
		if s, err := Open(root); err == nil {
			s.Close()
			t.Fatalf("accepted symlink: %s", name)
		}
	}
	s := openTestStore(t, filepath.Join(t.TempDir(), "cas"))
	large := noise(1 << 17)
	id, err := s.Put(large)
	if err != nil {
		t.Fatal(err)
	}
	path := s.objectPath(id)
	for _, p := range []string{path, filepath.Dir(path), s.objects} {
		if err = os.Rename(p, p+".target"); err != nil {
			t.Fatal(err)
		}
		if err = os.Symlink(p+".target", p); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Get(id, 1<<17); err == nil {
			t.Fatalf("read symlink %s", p)
		}
		if _, err = s.Put(large); err == nil {
			t.Fatalf("reused symlink %s", p)
		}
		if err = os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(p+".target", p); err != nil {
			t.Fatal(err)
		}
	}
}
