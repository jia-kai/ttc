package capture

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

type memory struct {
	data map[string][]byte
	gets map[string]int
}

func newMemory() *memory {
	return &memory{make(map[string][]byte), make(map[string]int)}
}

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (s *memory) Put(b []byte) (string, error) {
	id := digest(b)
	s.data[id] = b
	return id, nil
}

func (s *memory) Get(id string, limit int64) ([]byte, error) {
	s.gets[id]++
	b, ok := s.data[id]
	if !ok || int64(len(b)) > limit {
		return nil, errors.New("missing or oversized")
	}
	return b, nil
}

func manifest(n int) Manifest {
	m := Manifest{Bytes: n * 3, Chars: n}
	for i := range n {
		m.Chunks = append(m.Chunks, Chunk{digest([]byte(strconv.Itoa(i))), 3, 1})
	}
	return m
}

func TestManifest(t *testing.T) {
	s := newMemory()
	for _, n := range []int{0, 1, 2, 64, 65, 4096} {
		m := manifest(n)
		for _, hashed := range []bool{false, true} {
			if hashed {
				m.Hash = digest(nil)
				if n == 1 {
					m.Hash = m.Chunks[0].Hash
				}
			}
			id, err := SaveManifest(s, m)
			if err != nil {
				t.Fatal(err)
			}
			if n == 1 && len(s.data[id]) != 42 {
				t.Fatal("single chunk did not use short form")
			}
			got, err := LoadManifest(s, id)
			if err != nil || !reflect.DeepEqual(got, m) {
				t.Fatalf("round trip %d: %v", n, err)
			}
		}
	}
}

func TestPersistentInsertion(t *testing.T) {
	s := newMemory()
	m := manifest(10_000)
	before, err := SaveManifest(s, m)
	if err != nil {
		t.Fatal(err)
	}
	objects := len(s.data)
	m.Chunks = slices.Insert(m.Chunks, 100, m.Chunks[123])
	m.Bytes += 3
	m.Chars++
	after, err := SaveManifest(s, m)
	if err != nil || before == after {
		t.Fatal(before, after, err)
	}
	if added := len(s.data) - objects; added > objects/10 {
		t.Fatalf("insertion added %d blocks to %d", added, objects)
	}
	got, err := LoadManifest(s, before)
	if err != nil || !reflect.DeepEqual(got, manifest(10_000)) {
		t.Fatal("old root changed", err)
	}
}

func TestVisitRange(t *testing.T) {
	s := newMemory()
	var m Manifest
	var text strings.Builder
	for i := range 4096 {
		part := "界🙂" + strconv.Itoa(i)
		body, _ := s.Put([]byte(part))
		chars := utf8.RuneCountInString(part)
		m.Chunks = append(m.Chunks, Chunk{body, len(part), chars})
		m.Bytes += len(part)
		m.Chars += chars
		text.WriteString(part)
	}
	m.Hash = digest([]byte(text.String()))
	id, err := SaveManifest(s, m)
	if err != nil {
		t.Fatal(err)
	}
	runes := []rune(text.String())
	for _, test := range [][2]int{{0, 0}, {0, 3}, {3, 1}, {2, 1500}, {m.Chars / 2, 130}, {m.Chars - 3, 8}, {m.Chars, 1}, {m.Chars + 1, 2}} {
		offset, limit := test[0], test[1]
		var got strings.Builder
		total, err := VisitRange(s, id, offset, limit, func(c Chunk, start, n int) error {
			if n <= 0 {
				t.Fatal("empty chunk visit")
			}
			got.WriteString(string([]rune(string(s.data[c.Hash]))[start : start+n]))
			return nil
		})
		want := string(runes[min(offset, m.Chars):min(offset+limit, m.Chars)])
		if err != nil || total != m.Chars || got.String() != want {
			t.Fatalf("range %v: total %d, text %q, err %v", test, total, got.String(), err)
		}
	}
}

func TestVisitRangeSkipsSubtrees(t *testing.T) {
	s := newMemory()
	m := manifest(10_000)
	id, err := SaveManifest(s, m)
	if err != nil {
		t.Fatal(err)
	}
	root, edges, err := decode(s.data[id])
	if err != nil || root.height < 2 || len(edges) < 3 {
		t.Fatal("expected multi-level tree", err)
	}
	delete(s.data, edges[0].id)
	delete(s.data, edges[len(edges)-1].id)
	offset := edges[0].chars
	var got []Chunk
	visit := func(c Chunk, _, _ int) error { got = append(got, c); return nil }
	total, err := VisitRange(s, id, offset, 1, visit)
	if err != nil || total != m.Chars || !slices.Equal(got, m.Chunks[offset:offset+1]) {
		t.Fatal(total, got, err)
	}
	if len(s.gets) != int(root.height)+1 {
		t.Fatalf("loaded %d objects at height %d", len(s.gets), root.height)
	}
	if _, err = VisitRange(s, id, offset-1, 1, visit); err == nil {
		t.Fatal("missed requested missing subtree")
	}
}

func itemList(n int, id string) []Item {
	list := make([]Item, n)
	for i := range list {
		name := strconv.Itoa(i % 501)
		list[i] = Item{"🔍", name, digest([]byte(name)), id, id, id}
	}
	return list
}

func TestOrderedItemsAndSharedWalk(t *testing.T) {
	s := newMemory()
	m := manifest(256)
	root, err := SaveManifest(s, m)
	if err != nil {
		t.Fatal(err)
	}
	list := itemList(1000, root)
	a, err := SaveItems(s, list)
	if err != nil {
		t.Fatal(err)
	}
	b, err := SaveItems(s, list[:999])
	if err != nil || a == b {
		t.Fatal(err)
	}
	hashes, err := LoadHashes(s, a)
	if err != nil || len(hashes) != len(list) {
		t.Fatal(err)
	}
	for i, v := range list {
		if hashes[i] != v.Hash {
			t.Fatal(i)
		}
	}
	for id := range s.gets {
		if s.data[id][0] != items {
			t.Fatal("diff fetched a non-index object")
		}
	}
	got, err := LoadItems(s, a)
	if err != nil || !slices.Equal(got, list) {
		t.Fatal(err)
	}
	clear(s.gets)
	live := map[string]bool{root: true} // also reached as untyped data
	w := NewWalker(s, func(id string) error { live[id] = true; return nil })
	for _, id := range []string{a, b, a} {
		if err = w.Items(id); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Manifest(root); err != nil {
		t.Fatal(err)
	}
	for id := range s.data {
		if !live[id] || s.gets[id] != 1 {
			t.Fatalf("node %s: live %t reads %d", id, live[id], s.gets[id])
		}
	}
	for _, c := range m.Chunks {
		if !live[c.Hash] || s.gets[c.Hash] != 0 {
			t.Fatal("chunk not marked opaquely")
		}
	}
	if w.Manifest(a) == nil || w.Items(root) == nil {
		t.Fatal("accepted wrong type on cache hit")
	}
}

func TestInvalidMetadata(t *testing.T) {
	s := newMemory()
	m := manifest(512)
	id, err := SaveManifest(s, m)
	if err != nil {
		t.Fatal(err)
	}
	w := NewWalker(s, func(string) error { return nil })
	if err = w.Manifest(id); err != nil {
		t.Fatal(err)
	}
	b := bytes.Clone(s.data[id])
	b[34]++ // first child's authenticated count differs from the cached child
	for _, bad := range [][]byte{nil, {chunks, 255}, b, b[:len(b)-1], {item, 0}} {
		id, _ := s.Put(bad)
		if w.Manifest(id) == nil {
			t.Fatal("GC accepted bad metadata")
		}
		if _, err = LoadManifest(s, id); err == nil {
			t.Fatal("loaded bad metadata")
		}
	}
	m.Chunks[0].Hash = "not a hash"
	if _, err = SaveManifest(s, m); err == nil {
		t.Fatal("stored bad hash")
	}
	m = manifest(1)
	m.Chars++
	if _, err = SaveManifest(s, m); err == nil {
		t.Fatal("stored bad totals")
	}
}

func TestItemIntegrityAndMarkFailure(t *testing.T) {
	s := newMemory()
	root, err := SaveManifest(s, manifest(1))
	if err != nil {
		t.Fatal(err)
	}
	id, err := SaveItems(s, itemList(1, root))
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop marking")
	w := NewWalker(s, func(string) error { return stop })
	if err = w.Items(id); !errors.Is(err, stop) {
		t.Fatalf("lost mark failure: %v", err)
	}
	w = NewWalker(s, func(string) error { return nil })
	if err = w.Items(id); err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(s.data[id])
	bad[len(bad)-1] ^= 1 // comparison hash disagrees with the referenced item
	invalid, _ := s.Put(bad)
	if w.Items(invalid) == nil {
		t.Fatal("cached item escaped comparison hash check")
	}
	if _, err = LoadItems(s, invalid); err == nil {
		t.Fatal("loaded inconsistent item")
	}
	delete(s.data, root)
	if NewWalker(s, func(string) error { return nil }).Items(id) == nil {
		t.Fatal("missing projection ignored")
	}
}

func BenchmarkManifestInsertion(b *testing.B) {
	m := manifest(10_000)
	s := newMemory()
	if _, err := SaveManifest(s, m); err != nil {
		b.Fatal(err)
	}
	before := len(s.data)
	m.Chunks = slices.Insert(m.Chunks, 100, m.Chunks[123])
	m.Bytes += 3
	m.Chars++
	for b.Loop() {
		if _, err := SaveManifest(s, m); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(len(s.data)-before), "new-blocks/edit")
}

func BenchmarkDiffIndex(b *testing.B) {
	s := newMemory()
	id, err := SaveItems(s, itemList(10_000, digest(nil)))
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := LoadHashes(s, id); err != nil {
			b.Fatal(err)
		}
	}
}
