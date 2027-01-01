package jobs

import (
	"container/list"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"ttc/internal/prompts"
)

const recentCompletions = 64

type sequenceRange struct{ first, last uint64 }

// RunningAsides counts the live /btw jobs sharing the session's child slots.
func (m *Manager) RunningAsides() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, j := range m.active {
		if j.view.Kind == "btw" {
			n++
		}
	}
	return n
}

// Only this manager's own allocations imply eviction on a later miss.
// Concurrent forks can interleave allocations from the same counter.
func (m *Manager) assignIDLocked(j *job) error {
	n := m.sequence + 1
	if m.NextSequence != nil {
		var err error
		n, err = m.NextSequence()
		if err != nil {
			return err
		}
	}
	if n <= m.sequence {
		return errors.New("job sequence did not advance")
	}
	if len(m.issued) == 0 || n != m.sequence+1 {
		m.issued = append(m.issued, sequenceRange{first: n, last: n})
	} else {
		m.issued[len(m.issued)-1].last = n
	}
	m.sequence = n
	j.view.ID = "j-" + strconv.FormatUint(n, 16)
	return nil
}

func (m *Manager) registerLocked(j *job) {
	m.jobs[j.view.ID] = j
	if j.view.Status == "running" {
		m.active[j.view.ID] = j
	} else {
		m.finishLocked(j)
	}
}

func (m *Manager) evictedLocked(actor, id string) bool {
	suffix, ok := strings.CutPrefix(id, "j-")
	if actor != "main" || m.jobs[id] != nil || !ok {
		return false
	}
	n, err := strconv.ParseUint(suffix, 16, 64)
	if err != nil || strconv.FormatUint(n, 16) != suffix {
		return false
	}
	i := sort.Search(len(m.issued), func(i int) bool { return m.issued[i].last >= n })
	return i < len(m.issued) && m.issued[i].first <= n
}

func (m *Manager) unavailableLocked(actor, id string) error {
	if m.evictedLocked(actor, id) {
		return &unavailableIDs{evicted: []string{id}}
	}
	return ErrNotFound
}

type unavailableIDs struct{ unknown, evicted []string }

func (ids *unavailableIDs) add(m *Manager, actor, id string) {
	if m.evictedLocked(actor, id) {
		ids.evicted = append(ids.evicted, id)
	} else {
		ids.unknown = append(ids.unknown, id)
	}
}

func (ids *unavailableIDs) err() error {
	if len(ids.unknown)+len(ids.evicted) == 0 {
		return nil
	}
	sort.Strings(ids.unknown)
	sort.Strings(ids.evicted)
	return ids
}

func (ids *unavailableIDs) Error() string {
	var parts []string
	if len(ids.unknown) != 0 {
		parts = append(parts, fmt.Sprintf(prompts.JobIDsNotFound, ids.unknown))
	}
	if len(ids.evicted) != 0 {
		parts = append(parts, fmt.Sprintf(prompts.JobIDsEvicted, ids.evicted))
	}
	return strings.Join(parts, " ")
}

func (*unavailableIDs) Unwrap() error { return ErrNotFound }

// controlSelectionLocked validates all IDs before mutating any job. A grant
// allows reading, not waiting for or discarding another actor's results.
func (m *Manager) controlSelectionLocked(actor string, selected map[string]struct{}, readOnlyErr error) error {
	var missing unavailableIDs
	var denied error
	for id := range selected {
		j := m.jobs[id]
		if j != nil && allowed(actor, j.view.Owner) {
			continue
		}
		if readOnlyErr != nil && j != nil && m.canReadLocked(actor, j) {
			denied = readOnlyErr
		} else {
			missing.add(m, actor, id)
		}
	}
	if err := missing.err(); err != nil {
		return err
	}
	return denied
}

// ErrAwaitReadOnly means a selected job is visible only through a read grant.
var ErrAwaitReadOnly = errors.New(prompts.AwaitReadOnly)

// PendingJobs validates a distinct wait selection and removes terminal IDs
// from it atomically. Read-only grants do not permit waiting.
func (m *Manager) PendingJobs(actor string, selected map[string]struct{}) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.controlSelectionLocked(actor, selected, ErrAwaitReadOnly); err != nil {
		return err
	}
	for id := range selected {
		if m.jobs[id].view.Status != "running" {
			delete(selected, id)
		}
	}
	return nil
}

// ErrRunning indicates an attempt to acknowledge unfinished work.
var ErrRunning = errors.New(prompts.JobMarkRunning)

// MarkRead atomically acknowledges selected finished results without reading
// their output. Already-read retained jobs are valid. Aged jobs expire now.
func (m *Manager) MarkRead(actor string, selected map[string]struct{}) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.controlSelectionLocked(actor, selected, nil); err != nil {
		return err
	}
	for id := range selected {
		if m.jobs[id].view.Status == "running" {
			return ErrRunning
		}
	}
	for id := range selected {
		m.markReadLocked(m.jobs[id])
	}
	return nil
}

// MarkAllRead atomically acknowledges finished unread jobs controlled by actor,
// except those owned by other running agents. It returns the number newly
// marked. Aged jobs expire immediately.
func (m *Manager) MarkAllRead(actor string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Assignment workers and their jobs share an owner. Check both under the
	// same lock so a follow-up cannot start between selection and marking.
	protected := make(map[string]bool)
	for _, j := range m.active {
		if agentJob(j.view.Kind) && j.view.Owner != actor {
			protected[j.view.Owner] = true
		}
	}
	count := 0
	for _, j := range m.jobs {
		if j.view.Status != "running" && !j.result.read && !protected[j.view.Owner] && allowed(actor, j.view.Owner) {
			m.markReadLocked(j)
			count++
		}
	}
	return count
}

// MarkOwnedRead acknowledges a child's finished resources after StopOwned
// joins their publications and before the child goes idle. Assignment and
// aside results are consumed independently by the root.
func (m *Manager) MarkOwnedRead(actor string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.recent {
		if j != nil && j.resultOwner() == actor && !j.result.read {
			m.markReadLocked(j)
		}
	}
	if overflow := m.unreadByOwner[actor]; overflow != nil {
		for overflow.Len() != 0 {
			m.markReadLocked(overflow.Front().Value.(*job))
		}
	}
}

func (m *Manager) markReadLocked(j *job) {
	j.result.read = true
	m.evictIfReadyLocked(j)
}

// Age and delivery are independent. The second transition evicts the job.
// A child can publish its answer before the supervisor returns from run.
type resultState struct {
	overflow        *list.Element // Position beyond the protected completion window, if any.
	read            bool
	completePreview bool
	pendingAnswer   *string
}

func (j *job) answerComplete(answer string) bool {
	return j.stdout.Equals(answer) && j.stderr.Equals("")
}

// finishLocked runs once per terminal transition, including completed-only
// jobs. Commit order, not clocks or the order of launches, determines age.
func (m *Manager) finishLocked(j *job) {
	if answer := j.result.pendingAnswer; answer != nil {
		j.result.read = j.answerComplete(*answer)
		j.result.pendingAnswer = nil
	}
	old := m.recent[m.nextRecent]
	m.recent[m.nextRecent] = j
	m.nextRecent = (m.nextRecent + 1) % len(m.recent)
	if old != nil {
		if old.result.read {
			m.evictLocked(old)
		} else {
			owner := old.resultOwner()
			if m.unreadByOwner[owner] == nil {
				m.unreadByOwner[owner] = list.New()
			}
			old.result.overflow = m.unreadByOwner[owner].PushBack(old)
		}
	}
}

func (j *job) resultOwner() string {
	if agentJob(j.view.Kind) {
		return "main"
	}
	return j.view.Owner
}

// UnreadOverflow returns the oldest unread IDs routed to actor outside the
// recent window. Child resources are never routed to the root.
// If supplied, pending lazily projects completion notices for this admission;
// results they would acknowledge are skipped without changing retention.
func (m *Manager) UnreadOverflow(actor string, limit int, pending func() []*Receipt) []string {
	m.mu.Lock()
	if limit <= 0 || m.unreadByOwner[actor] == nil {
		m.mu.Unlock()
		return nil
	}
	var skip map[*job]bool
	if pending != nil {
		m.mu.Unlock() // Decode the notice batch outside the manager lock.
		receipts := pending()
		m.mu.Lock()
		for _, r := range receipts {
			if r == nil || r.read {
				continue
			}
			j := m.jobs[r.id]
			if j != nil && j.result.overflow != nil && allowed(actor, j.view.Owner) && r.coversCompletion(j) {
				if skip == nil {
					skip = make(map[*job]bool)
				}
				skip[j] = true
			}
		}
	}
	defer m.mu.Unlock()
	overflow := m.unreadByOwner[actor] // May have drained during notice decoding.
	if overflow == nil {
		return nil
	}
	var ids []string
	for e := overflow.Front(); e != nil && len(ids) < limit; e = e.Next() {
		j := e.Value.(*job)
		if !skip[j] {
			ids = append(ids, j.view.ID)
		}
	}
	return ids
}

func (m *Manager) evictIfReadyLocked(j *job) {
	if e := j.result.overflow; e != nil && j.result.read {
		owner := j.resultOwner()
		overflow := m.unreadByOwner[owner]
		overflow.Remove(e)
		if overflow.Len() == 0 {
			delete(m.unreadByOwner, owner)
		}
		j.result.overflow = nil
		m.evictLocked(j)
	}
}

func (m *Manager) evictLocked(j *job) {
	delete(m.jobs, j.view.ID)
	m.content.retain(m.pool, j.content())
}
