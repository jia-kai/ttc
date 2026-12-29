package capture

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
)

// LoadManifest reads the ordered index without fetching chunk bodies.
func LoadManifest(r Reader, id string) (Manifest, error) {
	var m Manifest
	w := Walker{r: r}
	root, err := w.walk(id, chunks, nil, func(e edge) error {
		m.Chunks = append(m.Chunks, Chunk{Hash: e.id, Bytes: e.bytes, Chars: e.chars})
		return nil
	})
	if err != nil {
		return Manifest{}, err
	}
	m.Bytes, m.Chars = root.bytes, root.chars
	if root.hasHash {
		m.Hash = hex.EncodeToString(root.hash[:])
	}
	return m, nil
}

// VisitRange visits only chunks intersecting the requested code point range.
// The callback gets a chunk-local offset and count. The result is the total
// stream length in code points, including when offset is past the end.
func VisitRange(r Reader, id string, offset, limit int, visit func(Chunk, int, int) error) (int, error) {
	if offset < 0 || limit < 0 {
		return 0, errInvalid
	}
	w := Walker{r: r, skip: func(chars int) bool {
		if limit == 0 {
			return true
		}
		if offset >= chars {
			offset -= chars
			return true
		}
		return false
	}}
	root, err := w.walk(id, chunks, nil, func(e edge) error {
		n := min(limit, e.chars-offset)
		err := visit(Chunk{Hash: e.id, Bytes: e.bytes, Chars: e.chars}, offset, n)
		offset = 0
		limit -= n
		return err
	})
	return root.chars, err
}

// LoadHashes reads the ordered comparison hashes without opening item objects.
func LoadHashes(r Reader, id string) ([]string, error) {
	var out []string
	w := Walker{r: r}
	_, err := w.walk(id, items, nil, func(e edge) error {
		out = append(out, e.hash)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// LoadItems reads ordered items, not their referenced manifests.
func LoadItems(r Reader, id string) ([]Item, error) {
	var out []Item
	w := Walker{r: r}
	budget := int64(maxItemBytes)
	_, err := w.walk(id, items, nil, func(e edge) error {
		v, err := readItem(r, e, budget)
		if err != nil {
			return err
		}
		budget -= int64(itemHeader + len(v.Section) + len(v.Name))
		out = append(out, v)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func readItem(r Reader, e edge, limit int64) (Item, error) {
	if limit < itemHeader {
		return Item{}, errInvalid
	}
	b, err := r.Get(e.id, limit)
	if err != nil {
		return Item{}, err
	}
	if len(b) < itemHeader || b[0] != item || hex.EncodeToString(b[1:33]) != e.hash {
		return Item{}, errInvalid
	}
	n := int(binary.LittleEndian.Uint32(b[129:]))
	labels := b[itemHeader:]
	if n < 0 || n > len(labels) {
		return Item{}, errInvalid
	}
	return Item{
		Hash:     e.hash,
		Readable: hex.EncodeToString(b[33:65]),
		Expanded: hex.EncodeToString(b[65:97]),
		JSON:     hex.EncodeToString(b[97:129]),
		Section:  string(labels[:n]),
		Name:     string(labels[n:]),
	}, nil
}

// Walker follows typed implicit references across captures during one GC pass.
// It caches completed metadata only, independently of raw object liveness: a
// blob reachable as opaque bytes may also be referenced as a structured root.
type Walker struct {
	r    Reader
	mark func(string) error
	seen map[[32]byte]metadata
	skip func(chars int) bool // only set on partial reads, never for GC
}

type metadata struct {
	kind, height byte
	hasHash      bool
	totals
	hash [32]byte
}

// NewWalker creates a sequential walker. Mark records live IDs and must allow
// repeated chunk references. The walker never fetches opaque chunk bodies.
func NewWalker(r Reader, mark func(string) error) *Walker {
	return &Walker{r: r, mark: mark, seen: make(map[[32]byte]metadata)}
}

// Manifest marks the manifest root, index blocks and raw chunks.
func (w *Walker) Manifest(id string) error {
	_, err := w.walk(id, chunks, nil, func(e edge) error { return w.mark(e.id) })
	return err
}

// Items marks an item sequence, including each item's three projections.
func (w *Walker) Items(id string) error {
	_, err := w.walk(id, items, nil, func(e edge) error {
		var key, hash [32]byte
		if _, err := appendID(key[:0], e.id); err != nil {
			return err
		}
		if _, err := appendID(hash[:0], e.hash); err != nil {
			return err
		}
		if m, ok := w.seen[key]; ok {
			if m.kind != item || m.hash != hash {
				return errInvalid
			}
			return nil
		}
		v, err := readItem(w.r, e, maxItemBytes)
		if err != nil {
			return err
		}
		if err = w.mark(e.id); err != nil {
			return err
		}
		for _, id := range []string{v.Readable, v.Expanded, v.JSON} {
			if err = w.Manifest(id); err != nil {
				return err
			}
		}
		w.seen[key] = metadata{kind: item, hash: hash}
		return nil
	})
	return err
}

// Validate each node before following edges, including the parent-provided
// totals. A corrupt graph cannot expand beyond the root's count and height.
func (w *Walker) walk(id string, kind byte, want *metadata, visit func(edge) error) (metadata, error) {
	var key [32]byte
	if w.seen != nil {
		if _, err := appendID(key[:0], id); err != nil {
			return metadata{}, err
		}
	}
	m, cached := w.seen[key]
	var edges []edge
	if !cached {
		b, err := w.r.Get(id, 34+64*maxFanout)
		if err != nil {
			return metadata{}, err
		}
		m, edges, err = decode(b)
		if err != nil {
			return metadata{}, fmt.Errorf("inspection node %s: %w", id, err)
		}
	}
	if m.kind != kind || want != nil && m != *want {
		return metadata{}, errInvalid
	}
	if cached {
		return m, nil
	}
	for _, e := range edges {
		if w.skip != nil && w.skip(e.chars) {
			continue
		}
		if m.height == 0 {
			if err := visit(e); err != nil {
				return metadata{}, err
			}
		} else {
			child := metadata{kind: kind, height: m.height - 1, totals: e.totals}
			if _, err := w.walk(e.id, kind, &child, visit); err != nil {
				return metadata{}, err
			}
		}
	}
	if w.seen != nil {
		if err := w.mark(id); err != nil {
			return metadata{}, err
		}
		w.seen[key] = m
	}
	return m, nil
}

func decode(b []byte) (metadata, []edge, error) {
	if len(b) < 2 || b[1] > maxHeight {
		return metadata{}, nil, errInvalid
	}
	m := metadata{kind: b[0], height: b[1]}
	b = b[2:]
	switch m.kind {
	case hashedChunks:
		if len(b) < 32 || m.height == 0 && len(b) == 32+40 { // one chunk must use the short form
			return metadata{}, nil, errInvalid
		}
		m.kind, m.hasHash, m.hash, b = chunks, true, [32]byte(b[:32]), b[32:]
	case singleChunk:
		if len(b) != 40 || m.height != 0 {
			return metadata{}, nil, errInvalid
		}
		m.kind, m.hasHash, m.hash = chunks, true, [32]byte(b[:32])
	case chunks, items:
	default:
		return metadata{}, nil, errInvalid
	}
	width := 40 // chunk leaf
	switch {
	case m.height > 0 && m.kind == chunks:
		width = 44
	case m.height > 0:
		width = 36
	case m.kind == items:
		width = 64
	}
	if len(b)%width != 0 || len(b)/width > maxFanout || m.height > 0 && len(b) == 0 {
		return metadata{}, nil, errInvalid
	}
	edges := make([]edge, len(b)/width)
	for i := range edges {
		e := &edges[i]
		e.id = hex.EncodeToString(b[:32])
		e.count = 1
		p := b[32:width]
		if m.height > 0 {
			e.count = int(binary.LittleEndian.Uint32(p))
			p = p[4:]
		}
		if m.kind == chunks {
			e.bytes = int(binary.LittleEndian.Uint32(p))
			e.chars = int(binary.LittleEndian.Uint32(p[4:]))
			if e.chars < e.count || m.height == 0 && e.bytes > maxChunk {
				return metadata{}, nil, errInvalid
			}
		} else if m.height == 0 {
			e.hash = hex.EncodeToString(p)
		}
		if m.add(*e) != nil {
			return metadata{}, nil, errInvalid
		}
		b = b[width:]
	}
	return m, edges, nil
}
