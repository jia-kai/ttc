// Package capture stores inspection metadata as immutable, content-addressed
// trees. The CAS authenticates objects; the tree validates their types, order
// and aggregate sizes. Chunk bodies are separate, opaque CAS objects.
package capture

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
)

// Writer stores an object and returns its lowercase SHA-256 ID.
type Writer interface{ Put([]byte) (string, error) }

// Reader returns authenticated objects up to the requested byte limit.
type Reader interface {
	Get(string, int64) ([]byte, error)
}

// Manifest indexes a raw or rendered stream. Chars counts Unicode code points.
// Hash authenticates the concatenation; composed displays may omit it.
type Manifest struct {
	Bytes, Chars int
	Hash         string
	Chunks       []Chunk
}

// Chunk describes a single CAS body and its byte and code point lengths.
type Chunk struct {
	Hash         string
	Bytes, Chars int
}

// Item pairs provider-owned labels and a comparison hash with three manifest IDs.
type Item struct {
	Section, Name, Hash      string
	Readable, Expanded, JSON string
}

// Version 1 object tags. Nodes start with tag and height (zero for leaves).
// Each edge starts with a binary SHA-256 ID. Internal edges add subtree
// counts, leaf edges add either chunk lengths or an item comparison hash.
// Integers are little-endian uint32; object length determines fanout.
const (
	chunks       byte = 0x11
	items        byte = 0x12
	item         byte = 0x13
	hashedChunks byte = 0x14 // full-stream hash follows height
	singleChunk  byte = 0x15 // full-stream hash equals the only edge ID

	minFanout    = 8
	maxFanout    = 64
	maxHeight    = 7 // min fanout 8 except the final block; 8^7 > maxCount
	maxCount     = 1_000_000
	maxBytes     = 256 << 20
	maxChunk     = (128 << 10) + 4
	maxItemBytes = 16 << 20
)

var errInvalid = errors.New("invalid inspection tree")

type totals struct{ count, bytes, chars int }

type edge struct {
	id string
	totals
	hash string // provider comparison hash on item leaves only
}

func (t *totals) add(e edge) error {
	if e.count < 1 || e.count > maxCount-t.count || e.bytes < 0 || e.bytes > maxBytes-t.bytes || e.chars < 0 || e.chars > e.bytes {
		return errInvalid
	}
	t.count += e.count
	t.bytes += e.bytes
	t.chars += e.chars
	return nil
}

func appendID(b []byte, id string) ([]byte, error) {
	if len(id) != 64 || strings.ContainsAny(id, "ABCDEF") {
		return nil, errInvalid
	}
	return hex.AppendDecode(b, []byte(id))
}

// SaveManifest indexes previously stored chunks without reading their bodies.
func SaveManifest(w Writer, m Manifest) (string, error) {
	if len(m.Chunks) > maxCount {
		return "", errInvalid
	}
	edges := make([]edge, len(m.Chunks))
	var sum totals
	for i, c := range m.Chunks {
		edges[i] = edge{id: c.Hash, totals: totals{1, c.Bytes, c.Chars}}
		if c.Bytes > maxChunk || c.Chars < 1 || sum.add(edges[i]) != nil {
			return "", errInvalid
		}
	}
	if sum.bytes != m.Bytes || sum.chars != m.Chars || len(edges) == 1 && m.Hash != "" && m.Hash != edges[0].id {
		return "", errInvalid
	}
	return save(w, chunks, edges, m.Hash)
}

// SaveItems stores each item independently, then indexes the ordered sequence,
// including repeated occurrences. Hashes in leaves allow diffing without loading
// individual items or their projections.
func SaveItems(w Writer, list []Item) (string, error) {
	if len(list) > maxCount {
		return "", errInvalid
	}
	edges := make([]edge, len(list))
	budget := maxItemBytes
	for i, v := range list {
		budget -= itemHeader + len(v.Section) + len(v.Name)
		if budget < 0 {
			return "", errInvalid
		}
		b := make([]byte, 1, itemHeader+len(v.Section)+len(v.Name))
		b[0] = item
		for _, id := range []string{v.Hash, v.Readable, v.Expanded, v.JSON} {
			var err error
			b, err = appendID(b, id)
			if err != nil {
				return "", err
			}
		}
		b = binary.LittleEndian.AppendUint32(b, uint32(len(v.Section)))
		b = append(b, v.Section...)
		b = append(b, v.Name...)
		id, err := w.Put(b)
		if err != nil {
			return "", err
		}
		edges[i] = edge{id: id, hash: v.Hash, totals: totals{count: 1}}
	}
	return save(w, items, edges, "")
}

const itemHeader = 1 + 4*32 + 4

// Group by digest, not position: an insertion perturbs the surrounding blocks
// only until the next common cut. Bound both fanout and tree height even for
// repetitive input. The last remaining block doubles as the root.
func save(w Writer, kind byte, level []edge, hash string) (string, error) {
	for height := byte(0); ; height++ {
		if blockSize(level) == len(level) {
			root, err := saveBlock(w, kind, height, level, hash)
			return root.id, err
		}
		// Reuse the consumed prefix; every block consumes at least one edge.
		next := level[:0]
		for len(level) > 0 {
			n := blockSize(level)
			parent, err := saveBlock(w, kind, height, level[:n], "")
			if err != nil {
				return "", err
			}
			level = level[n:]
			next = append(next, parent)
		}
		level = next
	}
}

func blockSize(level []edge) int {
	n := min(maxFanout, len(level))
	for i := minFanout - 1; i < n; i++ {
		if strings.HasPrefix(level[i].id, "0") {
			return i + 1
		}
	}
	return n
}

func saveBlock(w Writer, kind, height byte, edges []edge, hash string) (edge, error) {
	b := make([]byte, 2, 34+len(edges)*64)
	b[0], b[1] = kind, height
	var err error
	switch {
	case hash != "" && height == 0 && len(edges) == 1:
		b[0] = singleChunk
	case hash != "":
		b[0] = hashedChunks
		b, err = appendID(b, hash)
		if err != nil {
			return edge{}, err
		}
	}
	var parent edge
	for _, e := range edges {
		if err = parent.add(e); err != nil {
			return edge{}, err
		}
		b, err = appendID(b, e.id)
		if err != nil {
			return edge{}, err
		}
		if height > 0 {
			b = binary.LittleEndian.AppendUint32(b, uint32(e.count))
		}
		if kind == chunks {
			b = binary.LittleEndian.AppendUint32(b, uint32(e.bytes))
			b = binary.LittleEndian.AppendUint32(b, uint32(e.chars))
		} else if height == 0 {
			b, err = appendID(b, e.hash)
			if err != nil {
				return edge{}, err
			}
		}
	}
	parent.id, err = w.Put(b)
	return parent, err
}
