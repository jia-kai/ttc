package jobs

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"

	"ttc/internal/scratch"
)

// listSnapshot stores JSONL outside the lossy capture pool. Files are only
// open during encoding or a read, not for the lifetime of the job handle.
type listSnapshot struct {
	dir  string
	refs atomic.Int64 // One manager reference plus any outstanding reads and searches.
}

// removeListSnapshot releases one reference. A read admitted before eviction
// can still open the files even if the handle is no longer discoverable.
func (c *content) removeListSnapshot() { c.list.release() }

func (s *listSnapshot) release() {
	if s != nil && s.refs.Add(-1) == 0 {
		_ = os.RemoveAll(s.dir)
	}
}

// Pool eviction may run on a process output writer or under Manager.mu.
// Keep filesystem cleanup off both paths and join it after the last eviction.
func (cache *contentCache) drainSpools() {
	for {
		cache.mu.Lock()
		batch := cache.spools
		if len(batch) == 0 {
			cache.spools = nil
			cache.mu.Unlock()
			return
		}
		cache.spools = []*listSnapshot{}
		cache.mu.Unlock()
		for _, s := range batch {
			s.release()
		}
	}
}

func (m *Manager) listSnapshot(ctx context.Context, owner string, rows []Metadata) (string, error) {
	c, err := m.createVirtual(ctx, owner, "list", func(ctx context.Context, j *job) error {
		root, err := scratch.Verify()
		if err != nil {
			return err
		}
		dir, err := os.MkdirTemp(root, "job-list-")
		if err != nil {
			return err
		}
		j.recordLogs = new(recordLogs)
		j.list = &listSnapshot{dir: dir}
		j.list.refs.Store(1)
		return writeListing(ctx, dir, rows)
	})
	if err != nil {
		return "", err
	}
	return c.id, nil
}

// writeListing streams one metadata row at a time and supplies an empty stderr
// for the ordinary file-backed job_read path, including stream=both.
func writeListing(ctx context.Context, dir string, rows []Metadata) (err error) {
	if err := os.WriteFile(filepath.Join(dir, "stderr"), nil, 0600); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for i := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := enc.Encode(&rows[i]); err != nil {
			return err
		}
	}
	return w.Flush()
}
