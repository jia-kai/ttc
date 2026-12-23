package jobs

import (
	"sync"
	"unsafe"

	"ttc/internal/capture"
)

// content holds just the source and identity required to answer job_read.
// It never holds a worker, command, preview, inspector or scheduler handle.
type content struct {
	id, owner, kind, status string
	exitCode                *int
	cancellationReason      string
	recordError             string
	grep                    *GrepOrigin
	stdout, stderr          *capture.Buffer
	dir                     string
	logs                    *recordLogs
	list                    *listSnapshot
	entry                   *capture.Entry
}

func (j *job) content() *content {
	v := j.view
	c := &content{id: v.ID, owner: v.Owner, kind: v.Kind, status: v.Status,
		exitCode: v.ExitCode, cancellationReason: v.CancellationReason, recordError: v.RecordError, grep: v.Grep,
		stdout: j.stdout, stderr: j.stderr, logs: j.recordLogs, list: j.list}
	if c.list != nil {
		c.dir = c.list.dir
	} else if v.Kind == "shell" || v.Kind == "watch" {
		c.dir = v.RecordDir
	}
	return c
}

// charge budgets descriptors, indexes and identity, not file contents. Reserve
// the full lazy file indexes up front. The pool charges ring payload separately.
func (c *content) charge() int {
	const bookkeeping = 256 // LRU entry, list node, lookup and eviction callback.
	n := bookkeeping + int(unsafe.Sizeof(*c)) + len(c.id) + len(c.owner) + len(c.kind) + len(c.status)
	n += len(c.dir) + len(c.recordError) + len(c.cancellationReason)
	n += c.stdout.DescriptorCharge() + c.stderr.DescriptorCharge()
	if c.logs != nil {
		n += int(unsafe.Sizeof(*c.logs)) + 2*capture.FileIndexCharge
	}
	if c.list != nil {
		n += int(unsafe.Sizeof(*c.list))
	}
	if c.grep != nil {
		n += int(unsafe.Sizeof(*c.grep)) + len(c.grep.Pattern) + len(c.grep.SourceJobID) + len(c.grep.RecordError)
	}
	return n
}

// The capture pool can reclaim content from a writer without taking Manager.mu.
// Lock order is manager -> content -> pool. Pool callbacks run after pool unlock.
type contentCache struct {
	mu      sync.Mutex
	byID    map[string]*content
	grants  map[string]map[string]struct{}
	spools  []*listSnapshot // Non-nil while a single cleanup worker drains evictions.
	cleanup sync.WaitGroup
}

// retain transfers a finished job's streams from scheduler ownership to the
// output LRU. Publish the index before Retain: another writer may reclaim the
// entry immediately. Manager.mu excludes lookups until its ticket is installed.
func (cache *contentCache) retain(pool *capture.Pool, c *content) {
	cache.mu.Lock()
	if cache.byID == nil {
		cache.byID = make(map[string]*content)
	}
	cache.byID[c.id] = c
	cache.mu.Unlock()
	release := func() {
		cache.mu.Lock()
		delete(cache.byID, c.id)
		for actor, ids := range cache.grants {
			delete(ids, c.id)
			if len(ids) == 0 {
				delete(cache.grants, actor)
			}
		}
		if c.list != nil {
			if cache.spools == nil {
				cache.cleanup.Go(cache.drainSpools)
			}
			cache.spools = append(cache.spools, c.list)
		}
		cache.mu.Unlock()
	}
	c.entry = pool.Retain(c.stdout, c.stderr, c.charge(), release)
	if c.entry == nil {
		release()
	}
}

func (cache *contentCache) allowed(actor, owner, id string) bool {
	if allowed(actor, owner) {
		return true
	}
	_, granted := cache.grants[actor][id]
	return granted
}

// acquireContentLocked resolves both scheduler and cache-only IDs. Pin any
// temporary file before the cache lock is released so valid reads can finish.
func (m *Manager) acquireContentLocked(actor, id string) *content {
	cache := &m.content
	cache.mu.Lock()
	defer cache.mu.Unlock()
	var c *content
	if j := m.jobs[id]; j != nil {
		if !cache.allowed(actor, j.view.Owner, id) {
			return nil
		}
		c = j.content()
	} else {
		c = cache.byID[id]
		if c == nil || !cache.allowed(actor, c.owner, id) || !c.entry.Touch() {
			return nil
		}
	}
	if c.list != nil {
		c.list.refs.Add(1)
	}
	return c
}
