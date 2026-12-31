package jobs

import (
	"container/list"
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"ttc/internal/prompts"
)

const recentCompletions = 64

func runtimePrefix() string {
	var nonce [4]byte
	rand.Read(nonce[:])
	return fmt.Sprintf("j-%x-", nonce)
}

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

// Allocate only at successful registration. Absence of an issued ID then
// proves eviction without retaining a tombstone for every prior job.
func (m *Manager) registerLocked(j *job) {
	m.sequence++
	j.view.ID = m.prefix + strconv.FormatUint(m.sequence, 16)
	m.jobs[j.view.ID] = j
	if j.view.Status == "running" {
		m.active[j.view.ID] = j
	} else {
		m.finishLocked(j)
	}
}

func (m *Manager) evictedLocked(actor, id string) bool {
	if actor != "main" || m.jobs[id] != nil || !strings.HasPrefix(id, m.prefix) {
		return false
	}
	suffix := id[len(m.prefix):]
	n, err := strconv.ParseUint(suffix, 16, 64)
	return err == nil && n > 0 && n <= m.sequence && strconv.FormatUint(n, 16) == suffix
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
			old.result.overflow = m.overflow.PushBack(old)
			m.unreadByOwner[old.resultOwner()]++
		}
	}
}

func (j *job) resultOwner() string {
	if agentJob(j.view.Kind) {
		return "main"
	}
	return j.view.Owner
}

// Check distinct owners before walking a potentially long list of retained
// children's jobs on every main request without a reminder.
func (m *Manager) hasUnreadOverflowLocked(actor string, retained func(string) bool) bool {
	if m.unreadByOwner[actor] > 0 {
		return true
	}
	if actor == "main" {
		for owner := range m.unreadByOwner {
			if !retained(owner) {
				return true
			}
		}
	}
	return false
}

// UnreadOverflow returns the oldest unread IDs routed to actor outside the
// recent window. Main inherits closed actors' results. retained must be pure.
// If supplied, pending lazily projects completion notices for this admission;
// results they would acknowledge are skipped without changing retention.
func (m *Manager) UnreadOverflow(actor string, limit int, retained func(string) bool, pending func() []*Receipt) []string {
	m.mu.Lock()
	if limit <= 0 || !m.hasUnreadOverflowLocked(actor, retained) {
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
	var ids []string
	for e := m.overflow.Front(); e != nil && len(ids) < limit; e = e.Next() {
		j := e.Value.(*job)
		owner := j.resultOwner()
		if !skip[j] && (owner == actor || actor == "main" && !retained(owner)) {
			ids = append(ids, j.view.ID)
		}
	}
	return ids
}

func (m *Manager) evictIfReadyLocked(j *job) {
	if e := j.result.overflow; e != nil && j.result.read {
		m.overflow.Remove(e)
		owner := j.resultOwner()
		m.unreadByOwner[owner]--
		if m.unreadByOwner[owner] == 0 {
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
