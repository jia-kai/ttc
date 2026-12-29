package history

import (
	"crypto/sha256"
	"sync"

	"ttc/internal/cas"
)

// The cache retains immutable artifact/index metadata only, never JSON or
// rendered bodies. FIFO bounds include all chunks across all three projections.
const boundaryItemCacheEntries = 16 << 10
const boundaryItemCacheChunks = 64 << 10
const boundaryItemCacheLabelBytes = 256 // Combined provider labels per entry.
const boundaryItemCacheNodes = 32 << 10

type boundaryItemKey struct {
	hash, section, name string
	version             int
}
type boundaryItemCache struct {
	mu        sync.Mutex
	entries   map[boundaryItemKey]preparedItem
	order     []boundaryItemKey
	chunks    int
	nodes     map[[32]byte]string
	nodeOrder [][32]byte
}

// A batch may reuse its own additions. Keep them private until CAS commit and
// invalidate on failure so no future capture can reference a rolled-back ID.
func (c *boundaryItemCache) batch(store *cas.Store, fn func(cas.Writer) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := store.Batch(fn); err != nil {
		c.clear()
		return err
	}
	return nil
}

// The sweep can remove prepared but unpublished objects.
func (c *boundaryItemCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clear()
}

func (c *boundaryItemCache) clear() {
	c.entries, c.order, c.chunks = nil, nil, 0
	c.nodes, c.nodeOrder = nil, nil
}

func itemChunks(p preparedItem) int {
	return len(p.readable.Chunks) + len(p.expanded.Chunks) + len(p.native.Chunks)
}

func (c *boundaryItemCache) put(key boundaryItemKey, p preparedItem) {
	n := itemChunks(p)
	if n > boundaryItemCacheChunks || len(key.section)+len(key.name) > boundaryItemCacheLabelBytes {
		return
	}
	if c.entries == nil {
		c.entries = make(map[boundaryItemKey]preparedItem)
	}
	if _, ok := c.entries[key]; ok {
		return
	}
	for len(c.order) > 0 && (len(c.order) >= boundaryItemCacheEntries || c.chunks+n > boundaryItemCacheChunks) {
		old := c.order[0]
		c.order = c.order[1:]
		c.chunks -= itemChunks(c.entries[old])
		delete(c.entries, old)
	}
	c.entries[key] = p
	c.order = append(c.order, key)
	c.chunks += n
}

// SaveItems emits both individual items and ordered tree blocks. A digest hit
// avoids rereading and decompressing a known immutable object on every request.
// Restrict this writer to item-tree metadata within a cache batch.
type itemTreeWriter struct {
	writer cas.Writer
	cache  *boundaryItemCache
}

func (w itemTreeWriter) Put(data []byte) (string, error) {
	c := w.cache
	hash := sha256.Sum256(data)
	if id, ok := c.nodes[hash]; ok {
		return id, nil
	}
	id, err := w.writer.Put(data)
	if err != nil {
		return "", err
	}
	if c.nodes == nil {
		c.nodes = make(map[[32]byte]string)
	}
	if len(c.nodeOrder) == boundaryItemCacheNodes {
		delete(c.nodes, c.nodeOrder[0])
		c.nodeOrder = c.nodeOrder[1:]
	}
	c.nodes[hash] = id
	c.nodeOrder = append(c.nodeOrder, hash)
	return id, nil
}
