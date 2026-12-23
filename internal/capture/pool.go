package capture

import (
	"container/list"
	"sync"
)

// Pool bounds ring allocations and retained descriptor charges in one LRU.
// Eviction truncates active rings but only detaches finished pairs, so readers
// already holding the pair can finish without losing bytes.
type Pool struct {
	mu          sync.Mutex
	limit, used int
	allocated   list.List // *Buffer or *Entry, least recently used first.
}

// NewPool creates a runtime owner. Limits must leave room for two stream rings.
func NewPool(limit int) *Pool {
	if limit < 2 {
		panic("capture pool limit must be at least two bytes")
	}
	return &Pool{limit: limit}
}

// Entry represents a finished pair retained as one LRU item.
type Entry struct {
	pool    *Pool
	element *list.Element
	streams [2]*Buffer
	weight  int // Ring allocations plus descriptor charge, in bytes.
	onEvict func()
}

// Retain consumes two finished buffers from p (nil for absent streams). Neither
// may be written or retained again, even on rejection. It returns nil without
// calling onEvict if the allocations plus charge in bytes exceed the budget or
// all previously nonempty output is gone. Originally empty pairs are eligible.
// On eviction, the evicting operation runs onEvict once after unlocking p.
func (p *Pool) Retain(stdout, stderr *Buffer, charge int, onEvict func()) *Entry {
	if charge < 0 || stdout != nil && stdout == stderr {
		panic("invalid capture pair or charge")
	}
	var callbacks []func()
	p.mu.Lock()
	defer func() { p.unlock(callbacks) }()
	streams := [2]*Buffer{stdout, stderr}
	var allocated int
	var hadOutput bool
	for _, b := range streams {
		if b == nil {
			continue
		}
		if b.pool != p || b.finished {
			panic("capture buffer not owned by pool")
		}
		hadOutput = hadOutput || b.total > 0
		allocated += len(b.data)
		b.finished = true
		b.detach()
	}
	if charge > p.limit-allocated || hadOutput && allocated == 0 {
		return nil
	}
	e := &Entry{pool: p, streams: streams, weight: allocated + charge, onEvict: onEvict}
	callbacks = p.makeRoom(e.weight)
	e.element = p.allocated.PushBack(e)
	p.used += e.weight
	return e
}

// Touch promotes a resident pair and reports whether it was still available.
// A nil or evicted entry returns false.
func (e *Entry) Touch() bool {
	if e == nil || e.pool == nil {
		return false
	}
	e.pool.mu.Lock()
	defer e.pool.mu.Unlock()
	if e.element == nil {
		return false
	}
	e.pool.allocated.MoveToBack(e.element)
	return true
}

// makeRoom reserves space under the pool lock. The caller adds the new weight.
func (p *Pool) makeRoom(weight int) []func() {
	var callbacks []func()
	for weight > p.limit-p.used {
		callbacks = p.evictOldest(callbacks, false)
	}
	return callbacks
}

func (p *Pool) evictOldest(callbacks []func(), clearing bool) []func() {
	switch item := p.allocated.Front().Value.(type) {
	case *Buffer:
		item.detach()
		if clearing {
			// No future writes: there is no need to replay discarded bytes
			// to recover lexical state at the start of the next write.
			item.truncated = item.total > 0
			item.droppedLines = item.totalLines
			item.size = 0
			item.clean = nil
		} else {
			item.drop(item.size)
			item.trimCleanIndex()
		}
		item.data = nil
		item.start = 0
	case *Entry:
		p.allocated.Remove(item.element)
		p.used -= item.weight
		item.element = nil
		item.streams = [2]*Buffer{}
		if item.onEvict != nil {
			callbacks = append(callbacks, item.onEvict)
			item.onEvict = nil
		}
	default:
		panic("invalid capture LRU item")
	}
	return callbacks
}

func (p *Pool) unlock(callbacks []func()) {
	p.mu.Unlock()
	for _, fn := range callbacks {
		fn()
	}
}

// Clear releases all retained entries and rings once the runtime joins its writers.
func (p *Pool) Clear() {
	p.mu.Lock()
	var callbacks []func()
	for p.allocated.Len() != 0 {
		callbacks = p.evictOldest(callbacks, true)
	}
	p.unlock(callbacks)
}

// Stats reports retained allocation including descriptor charges, and the
// configured shared limit, both in bytes.
func (p *Pool) Stats() (used, limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.used, p.limit
}
