package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"ttc/internal/cas"
	"ttc/internal/history/capture"
)

// Never open a recorded path directly. Its data directory may have moved;
// only the lineage, category and content address identify the local file.
func legacyLocation(path, category string) (string, error) {
	dir := filepath.Dir(path)
	lineage := filepath.Dir(dir)
	name := filepath.Base(path)
	id := name
	if category == "compactions" {
		var ok bool
		id, ok = strings.CutSuffix(strings.TrimSuffix(name, ".jsonl"), ".md")
		if !ok {
			return "", fmt.Errorf("invalid archive path %q", path)
		}
	}
	if filepath.Clean(path) != path || filepath.Base(filepath.Dir(lineage)) != "lineages" ||
		filepath.Base(dir) != category || !cas.ValidID(id) {
		return "", fmt.Errorf("invalid %s artifact path %q", category, path)
	}
	return filepath.Join("lineages", filepath.Base(lineage), category, name), nil
}

func readLegacyArtifact(root *os.Root, path, category string, limit int64) ([]byte, error) {
	local, err := legacyLocation(path, category)
	if err != nil {
		return nil, err
	}
	// Root.OpenFile follows symlinks within the root even with O_NOFOLLOW.
	info, err := root.Lstat(local)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", local)
	}
	f, err := root.OpenFile(local, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("artifact changed while opening: %s", local)
	}
	if opened.Size() > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	data := make([]byte, opened.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if category == "compactions" {
		// The archive address covers both files together. The caller checks it.
		return data, nil
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != filepath.Base(path) {
		return nil, fmt.Errorf("artifact hash mismatch: %s", path)
	}
	return data, nil
}

type legacyManifest struct {
	Bytes  int    `json:"bytes"`
	Chars  int    `json:"chars"`
	Hash   string `json:"sha256"`
	Chunks []struct {
		Hash  string `json:"hash"`
		Bytes int    `json:"bytes"`
		Chars int    `json:"chars"`
	} `json:"chunks"`
}

type legacyItem struct {
	Section  string `json:"section"`
	Name     string `json:"name"`
	Hash     string `json:"hash"`
	Readable string `json:"readable"`
	Expanded string `json:"expanded"`
	JSON     string `json:"json"`
}

const (
	captureCacheEntries = 64 << 10
	legacyChunkBytes    = (128 << 10) + 4
)

// One migration owns the caches across CAS batches. A failed batch aborts
// the migration. Retain chunk bytes to verify overlapping whole-body hashes
// without reopening the same files in successive requests.
type captureMigration struct {
	root       *os.Root
	converted  map[string]string
	nodes      map[[sha256.Size]byte]string
	chunks     map[string][]byte
	chunkBytes int
}

func newCaptureMigration(root *os.Root) *captureMigration {
	return &captureMigration{
		root:      root,
		converted: make(map[string]string),
		chunks:    make(map[string][]byte),
		nodes:     make(map[[sha256.Size]byte]string),
	}
}

// Request item lists often repeat a long prefix. Avoid a CAS query per
// unchanged item or subtree when building a different root.
type captureNodes struct {
	w   cas.Writer
	ids map[[sha256.Size]byte]string
}

func (n captureNodes) Put(data []byte) (string, error) {
	key := sha256.Sum256(data)
	if id, ok := n.ids[key]; ok {
		return id, nil
	}
	id, err := n.w.Put(data)
	if err != nil {
		return "", err
	}
	if len(n.ids) >= captureCacheEntries {
		clear(n.ids)
	}
	n.ids[key] = id
	return id, nil
}

func (c *captureMigration) convert(ctx context.Context, w cas.Writer, path, category string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	local, err := legacyLocation(path, category)
	if err != nil {
		return "", err
	}
	if id, ok := c.converted[local]; ok {
		return id, nil
	}
	data, err := readLegacyArtifact(c.root, local, category, 16<<20)
	if err != nil {
		return "", err
	}
	var id string
	if category == "boundaryitems" {
		id, err = c.saveItems(ctx, w, data)
	} else {
		id, err = c.saveManifest(ctx, w, local, data)
	}
	if err != nil {
		return "", fmt.Errorf("convert %s: %w", local, err)
	}
	if len(c.converted) >= captureCacheEntries {
		clear(c.converted)
	}
	c.converted[local] = id
	return id, nil
}

func (c *captureMigration) manifest(ctx context.Context, w cas.Writer, path string) (string, error) {
	return c.convert(ctx, w, path, "boundaryraw")
}

func (c *captureMigration) saveManifest(ctx context.Context, w cas.Writer, path string, data []byte) (string, error) {
	var old *legacyManifest
	if err := json.Unmarshal(data, &old); err != nil {
		return "", err
	}
	if old == nil || old.Bytes < 0 || old.Bytes > 256<<20 || old.Chars < 0 || old.Chars > old.Bytes {
		return "", errors.New("invalid capture size")
	}
	dir := filepath.Join(filepath.Dir(filepath.Dir(path)), "boundarychunks")
	m := capture.Manifest{Hash: old.Hash, Chunks: make([]capture.Chunk, 0, len(old.Chunks))}
	h := sha256.New()
	for _, chunk := range old.Chunks {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !cas.ValidID(chunk.Hash) || chunk.Bytes < 1 || chunk.Bytes > legacyChunkBytes || chunk.Bytes > old.Bytes-m.Bytes {
			return "", errors.New("invalid capture chunk")
		}
		b, err := c.chunk(w, filepath.Join(dir, chunk.Hash))
		if err != nil {
			return "", err
		}
		if len(b) != chunk.Bytes || utf8.RuneCount(b) != chunk.Chars {
			return "", fmt.Errorf("capture chunk counts mismatch: %s", chunk.Hash)
		}
		if old.Hash != "" {
			h.Write(b)
		}
		m.Bytes += chunk.Bytes
		m.Chars += chunk.Chars
		m.Chunks = append(m.Chunks, capture.Chunk{Hash: chunk.Hash, Bytes: chunk.Bytes, Chars: chunk.Chars})
	}
	if m.Bytes != old.Bytes || m.Chars != old.Chars {
		return "", errors.New("capture totals mismatch")
	}
	// Composed inspection views have only per-chunk hashes.
	if old.Hash != "" && hex.EncodeToString(h.Sum(nil)) != old.Hash {
		return "", errors.New("capture body hash mismatch")
	}
	return capture.SaveManifest(captureNodes{w, c.nodes}, m)
}

func (c *captureMigration) chunk(w cas.Writer, path string) ([]byte, error) {
	if b, ok := c.chunks[path]; ok {
		return b, nil
	}
	b, err := readLegacyArtifact(c.root, path, "boundarychunks", legacyChunkBytes)
	if err != nil {
		return nil, err
	}
	if _, err := w.Put(b); err != nil {
		return nil, err
	}
	if len(c.chunks) >= captureCacheEntries || c.chunkBytes+len(b) > 32<<20 {
		clear(c.chunks)
		c.chunkBytes = 0
	}
	c.chunks[path] = b
	c.chunkBytes += len(b)
	return b, nil
}

func (c *captureMigration) items(ctx context.Context, w cas.Writer, path string) (string, error) {
	return c.convert(ctx, w, path, "boundaryitems")
}

func (c *captureMigration) saveItems(ctx context.Context, w cas.Writer, data []byte) (string, error) {
	var old []legacyItem
	if err := json.Unmarshal(data, &old); err != nil {
		return "", err
	}
	if old == nil {
		return "", errors.New("missing inspection item list")
	}
	items := make([]capture.Item, len(old))
	for i, item := range old {
		for _, ref := range []*string{&item.Readable, &item.Expanded, &item.JSON} {
			id, err := c.manifest(ctx, w, *ref)
			if err != nil {
				return "", err
			}
			*ref = id
		}
		items[i] = capture.Item{
			Section: item.Section, Name: item.Name, Hash: item.Hash,
			Readable: item.Readable, Expanded: item.Expanded, JSON: item.JSON,
		}
	}
	return capture.SaveItems(captureNodes{w, c.nodes}, items)
}
