package jobs

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"time"

	"ttc/internal/managed"
	"ttc/internal/prompts"
)

const maxRunningJobs = 32

// DefaultCapacityWait is the tool-level admission budget, before execution.
const DefaultCapacityWait = 30 * time.Second

// ErrCapacity means no non-agent slot was available within the wait budget.
var ErrCapacity = fmt.Errorf(prompts.JobCapacity, maxRunningJobs)

// Ticket reserves one non-agent slot for one owner in one manager. Copies
// share the same claim. Release it on every path, including after launching.
type Ticket struct{ claim *reservation }

// Manager.mu protects transitions queued -> held -> starting -> spent. A
// queued claim has an element; held and starting claims count against reserved.
type reservation struct {
	m           *Manager
	owner       string
	ctx         context.Context
	scope       *managed.Scope
	deadline    time.Time
	element     *list.Element
	ready, done chan struct{}
	stopCancel  func() bool
	starting    bool // Only the launcher may transfer or release during process setup.
	spent       bool
	err         error
}

func agentJob(kind string) bool { return kind == "subagent" || kind == "btw" }

func (m *Manager) hasCapacityLocked() bool {
	n := m.reserved
	for _, j := range m.active {
		if !agentJob(j.view.Kind) {
			n++
		}
	}
	return n < maxRunningJobs
}

// Reserve waits in FIFO order for a slot. Zero means try once. The wait
// budget ends at grant, but caller cancellation and actor teardown revoke an
// unconsumed ticket. After transfer the worker has its own execution context.
func (m *Manager) Reserve(ctx context.Context, owner string, wait time.Duration) (*Ticket, error) {
	if wait < 0 {
		return nil, errors.New(prompts.JobCapacityWaitNegative)
	}
	r := &reservation{m: m, owner: owner, ctx: ctx, ready: make(chan struct{}), done: make(chan struct{})}
	if wait > 0 {
		r.deadline = time.Now().Add(wait)
	}
	m.mu.Lock()
	if m.closed || m.ctx.Err() != nil {
		m.mu.Unlock()
		return nil, errors.New(prompts.RuntimeEnded)
	}
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	r.scope = m.scopeLocked(owner)
	if !r.scope.Register(func() { r.cancel(errors.New(prompts.RuntimeEnded)) }, r.done) {
		m.mu.Unlock()
		return nil, errors.New(prompts.RuntimeEnded)
	}
	r.stopCancel = context.AfterFunc(ctx, func() { r.cancel(ctx.Err()) })
	r.element = m.waiters.PushBack(r)
	m.dispatchLocked()
	if r.element != nil && wait > 0 {
		m.mu.Unlock()
		timer := time.NewTimer(time.Until(r.deadline))
		select {
		case <-r.ready:
		case <-timer.C:
		case <-m.ctx.Done():
		}
		timer.Stop()
		m.mu.Lock()
	}
	defer m.mu.Unlock()
	if !r.spent {
		if err := r.invalidLocked(); err != nil {
			r.finishLocked(err)
		} else if r.element != nil {
			r.finishLocked(ErrCapacity)
		}
	}
	if r.spent {
		m.dispatchLocked()
		return nil, r.err
	}
	return &Ticket{claim: r}, nil
}

func (r *reservation) invalidLocked() error {
	if r.m.closed || r.m.ctx.Err() != nil || r.scope.Closed() {
		return errors.New(prompts.RuntimeEnded)
	}
	return r.ctx.Err()
}

// Assign capacity before waking the caller. A new launch can never steal
// the slot from a slower goroutine that has already won admission.
func (m *Manager) dispatchLocked() {
	for m.waiters.Len() != 0 && m.hasCapacityLocked() {
		r := m.waiters.Front().Value.(*reservation)
		if err := r.invalidLocked(); err != nil {
			r.finishLocked(err)
			continue
		}
		if !r.deadline.IsZero() && !time.Now().Before(r.deadline) {
			r.finishLocked(ErrCapacity)
			continue
		}
		m.waiters.Remove(r.element)
		r.element = nil
		m.reserved++
		close(r.ready)
	}
}

func (r *reservation) finishLocked(err error) {
	if r.element != nil {
		r.m.waiters.Remove(r.element)
		r.element = nil
		close(r.ready)
	} else {
		r.m.reserved--
	}
	r.spent, r.err = true, err
	r.stopCancel()
	close(r.done)
	r.scope.Release(r.done)
}

func (r *reservation) cancel(err error) {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if !r.spent && !r.starting {
		r.finishLocked(err)
		r.m.dispatchLocked()
	}
}

// Release returns unused capacity. It is harmless after transfer or release.
func (t *Ticket) Release() {
	if t != nil && t.claim != nil {
		t.claim.cancel(nil)
	}
}

// launchTicket gives direct, non-waiting Go callers the same admission path
// as tools. Supplied tickets never fall back to a fresh claim.
func (m *Manager) launchTicket(owner string, t *Ticket) (*Ticket, error) {
	if t == nil {
		return m.Reserve(m.ctx, owner, 0)
	}
	if t.claim == nil || t.claim.m != m || t.claim.owner != owner {
		return nil, errors.New(prompts.JobTicketInvalid)
	}
	return t, nil
}

func (t *Ticket) validateLocked() error {
	r := t.claim
	if r.spent || r.starting {
		if r.err != nil {
			return r.err
		}
		return errors.New(prompts.JobTicketInvalid)
	}
	return r.invalidLocked()
}

// Transfer and registration are a single state change under Manager.mu.
func (m *Manager) registerWorkerLocked(j *job, t *Ticket) {
	if t != nil {
		t.claim.finishLocked(nil)
	}
	m.registerLocked(j)
	m.wg.Add(1)
}
