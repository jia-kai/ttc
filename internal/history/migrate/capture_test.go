package migrate

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ttc/internal/history/capture"
)

func captureID(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

func writeCaptureFile(t *testing.T, dir, category, data string) string {
	t.Helper()
	path := filepath.Join(dir, "lineages", "sample", category, captureID(data))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func captureRoot(t *testing.T) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

type captureStore map[string][]byte

func (s captureStore) Put(b []byte) (string, error) {
	id := captureID(string(b))
	if _, ok := s[id]; ok {
		return "", fmt.Errorf("duplicate write: %s", id)
	}
	s[id] = b
	return id, nil
}

func (s captureStore) Get(id string, limit int64) ([]byte, error) {
	b, ok := s[id]
	if !ok || int64(len(b)) > limit {
		return nil, fmt.Errorf("invalid read: %s", id)
	}
	return b, nil
}

func TestCaptureMigrationRelocatedTree(t *testing.T) {
	root := captureRoot(t)
	old := t.TempDir()
	write := func(category, data string) string {
		path := writeCaptureFile(t, root.Name(), category, data)
		return old + strings.TrimPrefix(path, root.Name())
	}
	chunk := filepath.Base(write("boundarychunks", "π"))
	parts := fmt.Sprintf(`{"hash":%q,"bytes":2,"chars":1}`, chunk)
	manifest := write("boundaryraw", fmt.Sprintf(`{"bytes":4,"chars":2,"sha256":%q,"chunks":[%s,%s]}`, captureID("ππ"), parts, parts))
	composed := write("boundaryraw", fmt.Sprintf(`{"bytes":2,"chars":1,"chunks":[%s]}`, parts))
	item := fmt.Sprintf(`{"section":"Input","name":"message","hash":%q,"readable":%q,"expanded":%q,"json":%q}`, captureID("provider"), manifest, manifest, composed)
	c := newCaptureMigration(root)
	s := captureStore{}
	if _, err := c.items(t.Context(), s, write("boundaryitems", "["+item+"]")); err != nil {
		t.Fatal(err)
	}
	id, err := c.items(t.Context(), s, write("boundaryitems", "["+item+","+item+"]"))
	if err != nil {
		t.Fatal(err)
	}
	items, err := capture.LoadItems(s, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0] != items[1] || items[0].Section != "Input" || items[0].Name != "message" || items[0].Hash != captureID("provider") || items[0].Readable != items[0].Expanded {
		t.Fatalf("items: %+v", items)
	}
	for ref, want := range map[string]string{items[0].Readable: "ππ", items[0].JSON: "π"} {
		m, err := capture.LoadManifest(s, ref)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for _, part := range m.Chunks {
			got += string(s[part.Hash])
		}
		if got != want || m.Bytes != len(want) || m.Chars != len(want)/2 {
			t.Fatalf("manifest %+v produced %q, want %q", m, got, want)
		}
	}
}

func TestCaptureMigrationIntegrity(t *testing.T) {
	root := captureRoot(t)
	chunk := writeCaptureFile(t, root.Name(), "boundarychunks", "π")
	valid := fmt.Sprintf(`{"bytes":2,"chars":1,"sha256":%q,"chunks":[{"hash":%q,"bytes":2,"chars":1}]}`, captureID("π"), filepath.Base(chunk))
	for name, data := range map[string]string{
		"body hash":   strings.Replace(valid, captureID("π"), captureID("x"), 1),
		"chunk chars": strings.ReplaceAll(valid, `"chars":1`, `"chars":2`),
		"total":       strings.Replace(valid, `"bytes":2`, `"bytes":3`, 1),
		"missing":     strings.ReplaceAll(valid, captureID("π"), captureID("x")),
		"chunk path":  strings.ReplaceAll(valid, captureID("π"), "../"+captureID("π")),
	} {
		t.Run(name, func(t *testing.T) {
			path := writeCaptureFile(t, root.Name(), "boundaryraw", data)
			if _, err := newCaptureMigration(root).manifest(t.Context(), captureStore{}, path); err == nil {
				t.Fatal("accepted invalid manifest")
			}
		})
	}
	if err := os.WriteFile(chunk, []byte("λ"), 0600); err != nil {
		t.Fatal(err)
	}
	path := writeCaptureFile(t, root.Name(), "boundaryraw", valid)
	if _, err := newCaptureMigration(root).manifest(t.Context(), captureStore{}, path); err == nil {
		t.Fatal("accepted modified chunk")
	}
}

func TestLegacyArtifactConfinement(t *testing.T) {
	root := captureRoot(t)
	outside := writeCaptureFile(t, t.TempDir(), "prompts", "sample")
	check := func(path string) {
		t.Helper()
		if _, err := readLegacyArtifact(root, path, "prompts", 6); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
	check(outside)
	if err := root.Symlink(filepath.Dir(filepath.Dir(filepath.Dir(outside))), "lineages"); err != nil {
		t.Fatal(err)
	}
	check(outside)
	if err := root.Remove("lineages"); err != nil {
		t.Fatal(err)
	}
	local := writeCaptureFile(t, root.Name(), "prompts", "sample")
	check(strings.Replace(local, "/sample/", "/unused/../sample/", 1))
	check(strings.Replace(local, "/prompts/", "/other/", 1))
	if _, err := readLegacyArtifact(root, local, "prompts", 5); err == nil {
		t.Fatal("accepted oversized artifact")
	}
	if err := os.Rename(local, local+".save"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(local)+".save", local); err != nil {
		t.Fatal(err)
	}
	check(local)
}
