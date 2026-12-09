package resultdelivery

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSaveUsesExactTextHashAndReplacesExistingFile(t *testing.T) {
	root := privateTestRoot(t)
	const text = "saved\n\x00"
	const hash = "248435704e7301957c6a73b7c59d8b4c40c30c4a90a7f8617e41114eed43109b"
	ref, err := saveAt(root, text)
	if err != nil {
		t.Fatal(err)
	}
	want := Ref{Path: filepath.Join(root, "tools", "res-"+hash), Bytes: int64(len(text)), SHA256: hash}
	if ref != want || !ref.availableAt(root) {
		t.Fatalf("unexpected result ref: %+v, want %+v", ref, want)
	}
	if other, err := saveAt(root, "saved\n"); err != nil || other.Path == ref.Path {
		t.Fatalf("different text shared a path: %+v, %v", other, err)
	}
	const corrupt = "changed"
	if err := os.WriteFile(ref.Path, []byte(corrupt), 0600); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(ref.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if repaired, err := saveAt(root, text); err != nil || repaired != ref || !ref.availableAt(root) {
		t.Fatalf("same text did not repair the original path: %+v, %v", repaired, err)
	}
	if got, err := io.ReadAll(old); err != nil || string(got) != corrupt {
		t.Fatalf("old file was changed in place: %q, %v", got, err)
	}
	if files, err := os.ReadDir(filepath.Dir(ref.Path)); err != nil || len(files) != 2 {
		t.Fatalf("expected only two distinct payloads: %v, %v", files, err)
	}
}

func TestScratchRefChecksExactBytesAndFileType(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(string) error
	}{
		{"removed", os.Remove},
		{"same size changed", func(path string) error { return os.WriteFile(path, []byte("changed"), 0600) }},
		{"grown", func(path string) error { return os.WriteFile(path, []byte("original longer"), 0600) }},
		{"unsafe mode", func(path string) error { return os.Chmod(path, 0644) }},
		{"symlink to exact data", func(path string) error {
			target := filepath.Join(filepath.Dir(path), "exact")
			if err := os.Rename(path, target); err != nil {
				return err
			}
			return os.Symlink(target, path)
		}},
		{"fifo", func(path string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return unix.Mkfifo(path, 0600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := privateTestRoot(t)
			const text = "saved\n\x00"
			ref, err := saveAt(root, text)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.change(ref.Path); err != nil {
				t.Fatal(err)
			}
			if ref.availableAt(root) {
				t.Fatal("invalid scratch file verified")
			}
			if repaired, err := saveAt(root, text); err != nil || repaired != ref || !ref.availableAt(root) {
				t.Fatalf("invalid scratch file not replaced: %+v, %v", repaired, err)
			}
		})
	}
}

func TestScratchRefValidatesLegacyCallIDPath(t *testing.T) {
	root := privateTestRoot(t)
	ref, err := saveAt(root, "data")
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(root, "tools", "res-call_abc-42")
	if err := os.Rename(ref.Path, legacy); err != nil {
		t.Fatal(err)
	}
	ref.Path = legacy
	if !ref.availableAt(root) {
		t.Fatal("rejected a valid call-ID ref")
	}
	bad := ref
	bad.SHA256 = "248435704e7301957c6a73b7c59d8b4c40c30c4a90a7f8617e41114eed43109b"
	if bad.availableAt(root) {
		t.Fatal("accepted a legacy ref with the wrong digest")
	}
	ref.Path = filepath.Join(root, "res-call_abc-42")
	if err := os.Link(legacy, ref.Path); err != nil {
		t.Fatal(err)
	}
	if ref.availableAt(root) {
		t.Fatal("accepted a path outside tools")
	}
}

func TestDeliveryAvailabilityWithoutScratch(t *testing.T) {
	if !(Delivery{Text: "inline"}).Available() {
		t.Fatal("inline delivery should always be available")
	}
	if (Delivery{Text: "notice", Overflow: &Ref{Bytes: 10}}).Available() {
		t.Fatal("pathless overflow should be unavailable")
	}
}

func TestSaveNormalizesRestrictiveUmask(t *testing.T) {
	root := privateTestRoot(t)
	// Don't run in parallel: umask is process-wide. Set it only after t.TempDir.
	oldUmask := unix.Umask(0777)
	defer unix.Umask(oldUmask)
	// Competing initial saves must never observe a partially initialized directory.
	const text = "payload"
	var saves sync.WaitGroup
	for range 8 {
		saves.Go(func() {
			if ref, err := saveAt(root, text); err != nil || !ref.availableAt(root) {
				t.Errorf("failed under restrictive umask: %+v, %v", ref, err)
			}
		})
	}
	saves.Wait()
	ref, err := saveAt(root, text)
	if err != nil || !ref.availableAt(root) {
		t.Fatalf("failed under restrictive umask: %+v, %v", ref, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != "tools" {
		t.Fatalf("unexpected directory entries: %v, %v", entries, err)
	}
	for path, mode := range map[string]os.FileMode{filepath.Dir(ref.Path): 0700, ref.Path: 0600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s not created with mode %o: %v, %v", path, mode, info, err)
		}
	}
}

func TestSaveRejectsUnsafeExistingTools(t *testing.T) {
	for _, mode := range []os.FileMode{0000, 0500, 0755, 0700 | os.ModeSticky} {
		t.Run(mode.String(), func(t *testing.T) {
			root := privateTestRoot(t)
			tools := filepath.Join(root, "tools")
			if err := os.Mkdir(tools, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(tools, mode); err != nil {
				t.Fatal(err)
			}
			if _, err := saveAt(root, "payload"); err == nil {
				t.Fatal("accepted an unsafe existing tools directory")
			}
			info, err := os.Lstat(tools)
			if err != nil || info.Mode() != os.ModeDir|mode {
				t.Fatalf("existing directory changed: %v, %v", info, err)
			}
			if err := os.Chmod(tools, 0700); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("symlink", func(t *testing.T) {
		root := privateTestRoot(t)
		target := privateTestRoot(t)
		tools := filepath.Join(root, "tools")
		if err := os.Symlink(target, tools); err != nil {
			t.Fatal(err)
		}
		if _, err := saveAt(root, "payload"); err == nil {
			t.Fatal("accepted a symlink to a private directory")
		}
		if files, err := os.ReadDir(target); err != nil || len(files) != 0 {
			t.Fatalf("wrote through the symlink: %v, %v", files, err)
		}
	})
}

func privateTestRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "uid")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}
