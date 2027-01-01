// Package jobs owns a runtime's workers, frozen results, and actor-scoped handles.
package jobs

import (
	"container/list"
	"context"
	"errors"
	"os/exec"
	"sort"
	"sync"
	"time"

	"ttc/internal/capture"
	"ttc/internal/lsp"
	"ttc/internal/managed"
	"ttc/internal/prompts"
)

// ErrNotFound identifies a stale or inaccessible job handle without exposing
// another actor's jobs. Callers can map it to their own error protocol.
var ErrNotFound = errors.New(prompts.JobNotFound)

// Snapshot is an immutable job view. ExitCode is nil until an exit is observed.
type Snapshot struct {
	command               string             // Exact launch command; exposed only by explicit inspection.
	referenceLabel        string             // Launch-time display identity, independent of capture output.
	Background            bool               `json:"background,omitempty"`
	Easy                  bool               `json:"easy,omitempty"` // Subagent creation requested easy routing, including fallback.
	Promoted              bool               `json:"promoted,omitempty"`
	TimeoutSeconds        *float64           `json:"timeout_seconds,omitempty"` // Nil means no execution deadline.
	ForegroundWaitSeconds *float64           `json:"max_fg_wait_seconds,omitempty"`
	CancellationReason    string             `json:"cancellation_reason,omitempty"`
	ID                    string             `json:"job_id"`
	Kind                  string             `json:"kind"`
	Owner                 string             `json:"owner_actor_id"`
	Label                 string             `json:"label"`
	RecordDir             string             `json:"record_dir,omitempty"`   // Raw logs owned by the shell recorder or external run.
	RecordError           string             `json:"record_error,omitempty"` // Recording or observation failure, independent of exit status.
	Grep                  *GrepOrigin        `json:"grep_origin,omitempty"`  // Immutable filter and source snapshot bounds.
	Status                string             `json:"status"`
	Stdout                string             `json:"stdout"`
	Stderr                string             `json:"stderr"`
	StartedAt             string             `json:"started_at"` // UTC RFC3339Nano launch time.
	FinishedAt            string             `json:"finished_at,omitempty"`
	ExitCode              *int               `json:"exit_code,omitempty"`
	Signal                string             `json:"signal,omitempty"`
	Truncated             bool               `json:"truncated"`
	StdoutTruncated       bool               `json:"-"` // Per-stream preview state for boundaries that suppress stderr.
	StdoutSelection       *capture.Selection `json:"stdout_selection,omitempty"`
	StderrSelection       *capture.Selection `json:"stderr_selection,omitempty"`
}

type job struct {
	result                  resultState
	view                    Snapshot
	startedAt               time.Time // Immutable launch time; ordering never depends on capture updates.
	finishedAt              time.Time // Paired with terminal status; guarded by Manager.mu once published.
	cmd                     *exec.Cmd
	ctx                     context.Context
	cancel                  context.CancelFunc
	done                    chan struct{}
	published               chan struct{} // Closed after all terminal callbacks return.
	promoted                chan struct{} // Closed once when foreground shell ownership moves to background.
	foregroundResultPending bool          // Reserved at launch; the original foreground call owns the first handoff.
	stdout, stderr          *capture.Buffer
	recordLogs              *recordLogs
	list                    *listSnapshot // Private spool for a frozen job listing, never a record_dir.
	recordPreview           outputPreview
	cancelReason            string // Protected by Manager.mu; first cancellation wins.
	client                  *lsp.Client
	output                  *capture.OutputOptions // Nil retains compact previews for non-shell tasks.
	inspector               Inspector
}

// Manager owns jobs for one runtime. Close cancels and joins all process groups.
type Manager struct {
	wg            sync.WaitGroup
	mu            sync.Mutex
	ctx           context.Context
	cancel        context.CancelFunc
	jobs          map[string]*job
	sequence      uint64          // Highest registered ID in this generation, guarded by mu.
	issued        []sequenceRange // Contiguous runs, excluding IDs issued by other forks.
	reserved      int             // Granted tickets not yet transferred to workers.
	waiters       list.List       // FIFO of *reservation, protected by mu.
	active        map[string]*job // Running subset of jobs; independent of unread history size.
	recent        [recentCompletions]*job
	nextRecent    int
	unreadByOwner map[string]*list.List // Older unread jobs in completion order per result owner.
	content       contentCache
	scopes        map[string]*managed.Scope
	closed        bool
	// NextSequence durably allocates the next session-wide job number. Set
	// before launching jobs; nil uses a private sequence. Called under mu,
	// so it must not acquire runtime locks or call back into the manager.
	NextSequence func() (uint64, error)
	// Notify delivers background completions outside the manager lock. Set before
	// launching jobs; it must not synchronously stop or join the job being notified.
	Notify func(Snapshot)
	// OnState publishes launch and terminal states outside the manager lock.
	// Set before launching jobs; callbacks must not wait for this job to finish.
	OnState   func(Snapshot)
	pool      *capture.Pool
	grepScans chan struct{} // Bounds temporary whole-stream snapshots outside the capture pool.
}

// New constructs a live supervisor; foreground contexts do not own background jobs.
func New(ctx context.Context, notify func(Snapshot)) *Manager {
	ctx, cancel := context.WithCancel(ctx)
	return &Manager{
		ctx: ctx, cancel: cancel, Notify: notify,
		jobs: make(map[string]*job), active: make(map[string]*job),
		unreadByOwner: make(map[string]*list.List),
		content:       contentCache{grants: make(map[string]map[string]struct{})}, scopes: make(map[string]*managed.Scope),
		pool: capture.NewPool(capture.SharedLimit), grepScans: make(chan struct{}, 2),
	}
}

// ValidateReadGrants checks that every handle is accessible to the grantor.
func (m *Manager) ValidateReadGrants(grantor string, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		j, ok := m.jobs[id]
		if !ok || !allowed(grantor, j.view.Owner) {
			return m.unavailableLocked(grantor, id)
		}
	}
	return nil
}

// AddReadGrants installs previously validated handles after delivery commits.
func (m *Manager) AddReadGrants(actor string, ids []string) {
	if len(ids) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.content.mu.Lock()
	defer m.content.mu.Unlock()
	for _, id := range ids {
		if m.jobs[id] != nil || m.content.byID[id] != nil {
			if m.content.grants[actor] == nil {
				m.content.grants[actor] = make(map[string]struct{})
			}
			m.content.grants[actor][id] = struct{}{}
		}
	}
}

// ClearReadGrants releases capabilities when an actor context closes.
func (m *Manager) ClearReadGrants(actor string) {
	m.content.mu.Lock()
	delete(m.content.grants, actor)
	m.content.mu.Unlock()
}

func (m *Manager) canReadLocked(actor string, j *job) bool {
	m.content.mu.Lock()
	defer m.content.mu.Unlock()
	return m.content.allowed(actor, j.view.Owner, j.view.ID)
}

func allowed(owner, jobOwner string) bool {
	return owner == "main" || owner == jobOwner
}

// View rejects stale or unrelated handles and returns a copy.
func (m *Manager) View(owner, id string) (Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || !allowed(owner, j.view.Owner) {
		return Snapshot{}, m.unavailableLocked(owner, id)
	}
	return preview(j), nil
}

// Stop cancels a whole process group and joins its terminal callbacks, so its
// completion notification is published before returning. The returned snapshot
// contains metadata only; stopping never acquires captured output.
func (m *Manager) Stop(owner, id string) (Snapshot, error) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok || !allowed(owner, j.view.Owner) {
		err := m.unavailableLocked(owner, id)
		m.mu.Unlock()
		return Snapshot{}, err
	}
	if j.view.Kind == "subagent" && j.view.Owner == owner {
		m.mu.Unlock()
		return Snapshot{}, errors.New(prompts.JobCannotStopOwnTask)
	}
	cancelJob(j, "explicit_stop")
	published := j.published
	m.mu.Unlock()
	<-published
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneSnapshot(j.view), nil
}

// ReadOptions selects a bounded stream page or creates a grep snapshot job.
// Grep searches the entire retained raw stream and requires an empty cursor.
type ReadOptions struct {
	Stream, Cursor      string
	TailLines           *int   // Nil uses Cursor; zero starts at EOF for each selected stream.
	Limit               int    // Source-byte page budget; default is supplied by the tool.
	Grep                string // Go RE2 expression, empty disables filtering.
	Literal, IgnoreCase bool
	StripANSI           *bool // Nil uses cleaned output; false selects raw capture.
}

// completeWorkerLocked commits the terminal result and releases mu before
// publication. Waiters may resume before notification; scope teardown waits
// for the worker's deferred close of published as well.
func (m *Manager) completeWorkerLocked(j *job, cancel context.CancelFunc) {
	delete(m.active, j.view.ID)
	m.dispatchLocked()
	j.cmd, j.ctx, j.cancel, j.client = nil, nil, nil, nil
	view := completionPreview(j)
	// Selection accounts for omitted source bytes and cleaning errors. ANSI
	// rendering can change the length even when the whole source was shown.
	j.result.completePreview = !view.Truncated && view.RecordError == ""
	m.finishLocked(j)
	m.mu.Unlock()
	if m.OnState != nil {
		m.OnState(view)
	}
	close(j.done)
	cancel()
	if view.Background && m.Notify != nil {
		m.Notify(view)
	}
}

// Close stops all jobs, waits for output capture, then discards every handle.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.cancel()
	var done []chan struct{}
	var scopes []*managed.Scope
	for _, scope := range m.scopes {
		scopes = append(scopes, scope)
	}
	for _, j := range m.active {
		cancelJob(j, "runtime_cleanup")
		done = append(done, j.done)
	}
	m.mu.Unlock()
	for _, scope := range scopes {
		scope.Cancel()
	}
	for _, scope := range scopes {
		scope.Join()
	}
	for _, d := range done {
		<-d
	}
	m.wg.Wait()
	m.mu.Lock()
	retired := m.jobs
	m.jobs = nil
	clear(m.active)
	m.content.mu.Lock()
	clear(m.content.grants)
	m.content.mu.Unlock()
	clear(m.recent[:])
	clear(m.unreadByOwner)
	m.pool.Clear()
	m.mu.Unlock()
	m.content.cleanup.Wait()
	for _, j := range retired {
		j.list.release()
	}
}

// Live returns running job metadata without copying stdout/stderr capture tails.
// Unlike recorded history, these handles belong to this active manager only.
// Results are oldest-started first, with job ID breaking equal launch times.
func (m *Manager) Live() []Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.active) == 0 {
		return nil
	}
	out := make([]Snapshot, 0, len(m.active))
	for _, j := range m.active {
		out = append(out, cloneSnapshot(j.view))
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := m.active[out[i].ID].startedAt, m.active[out[j].ID].startedAt
		if a.Equal(b) {
			return out[i].ID < out[j].ID
		}
		return a.Before(b)
	})
	return out
}

// Metadata returns controlled jobs in ID order, including finished jobs but
// excluding list snapshots. It never reads captured output.
func (m *Manager) Metadata(owner string) []Snapshot {
	return m.inventory(owner, func(j *job) Snapshot { return cloneSnapshot(j.view) })
}

// ListPreviews returns the same inventory as Metadata with captured output
// previews for the textual /jobs command.
func (m *Manager) ListPreviews(owner string) []Snapshot {
	return m.inventory(owner, preview)
}

func (m *Manager) inventory(owner string, project func(*job) Snapshot) []Snapshot {
	m.mu.Lock()
	out := make([]Snapshot, 0, len(m.jobs))
	for _, j := range m.jobs {
		if j.view.Kind != "list" && allowed(owner, j.view.Owner) {
			out = append(out, project(j))
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
