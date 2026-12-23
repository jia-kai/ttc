package jobs

import (
	"context"
	"time"
)

// Launch retains a job for the launching call's initial result, independently
// of handle eviction. Only ID is valid on a zero Launch. Discard the handle
// after delivering the result so the capture buffers can be reclaimed.
type Launch struct {
	m *Manager
	j *job
}

// ID returns the job ID without acquiring output, or "" for a zero Launch.
func (l Launch) ID() string {
	if l.j == nil {
		return ""
	}
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	return l.j.view.ID
}

// Snapshot returns the current view, including the selected output preview.
func (l Launch) Snapshot() Snapshot {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	return preview(l.j)
}

// Wait is Manager.Wait for the launched job, without a handle lookup.
func (l Launch) Wait(ctx context.Context, update func(Snapshot)) (Snapshot, error) {
	l.m.mu.Lock()
	return l.waitLocked(ctx, l.j.view.Owner, nil, update)
}

// WaitForeground promotes the same shell after budget without changing its
// deadline. Zero promotes immediately. The original call receives the running
// handoff even when promotion and completion both precede waiter registration.
func (l Launch) WaitForeground(ctx context.Context, budget time.Duration, update func(Snapshot)) (Snapshot, error) {
	l.m.mu.Lock()
	return l.waitLocked(ctx, l.j.view.Owner, &budget, update)
}

// Wait observes exit without claiming the launching call's promotion handoff.
// Cancellation stops foreground work only.
func (m *Manager) Wait(ctx context.Context, owner, id string, update func(Snapshot)) (Snapshot, error) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok || !allowed(owner, j.view.Owner) {
		err := m.unavailableLocked(owner, id)
		m.mu.Unlock()
		return Snapshot{}, err
	}
	return (Launch{m, j}).waitLocked(ctx, owner, nil, update)
}

// waitLocked releases the manager lock after claiming any pending handoff.
// Once registered, a waiter never needs the public handle again.
func (l Launch) waitLocked(ctx context.Context, owner string, budget *time.Duration, update func(Snapshot)) (Snapshot, error) {
	m, j := l.m, l.j
	done := j.done
	var expiry <-chan time.Time
	if budget != nil {
		seconds := budget.Seconds()
		j.view.ForegroundWaitSeconds = &seconds
		timer := time.NewTimer(*budget)
		defer timer.Stop()
		expiry = timer.C
	}
	var promoted <-chan struct{}
	if budget != nil && j.foregroundResultPending {
		promoted = j.promoted
		j.foregroundResultPending = false
	}
	m.mu.Unlock()
	// A claimed promotion owns the original tool result even if the process
	// finishes before this goroutine resumes. Terminal delivery then belongs
	// exclusively to the background completion callback.
	handoff := func() (Snapshot, bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if promoted != nil && j.view.Promoted {
			// Promotion already transferred terminal delivery to Notify. The
			// original call must return a handoff even when it registers after
			// completion; derive it without retaining a second output payload.
			view := preview(j)
			view.Status = "running"
			view.FinishedAt, view.Signal, view.CancellationReason = "", "", ""
			view.ExitCode = nil
			return view, true
		}
		return Snapshot{}, false
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if update != nil {
			m.mu.Lock()
			view := compactPreview(j)
			m.mu.Unlock()
			if view.Status == "running" {
				if view.RecordDir != "" {
					view = j.selectRecordOutput(ctx, view.RecordDir, j.recordTailOptions(1024)).apply(view)
				}
				update(view)
			}
		}
		select {
		case <-done:
			if view, ok := handoff(); ok {
				return view, nil
			}
			return l.Snapshot(), nil
		case <-promoted:
			view, _ := handoff()
			return view, nil
		case <-ctx.Done():
			m.mu.Lock()
			if j.view.Background {
				view := preview(j)
				m.mu.Unlock()
				if promoted, ok := handoff(); ok {
					return promoted, nil
				}
				if view.Status != "running" {
					<-done
					return l.Snapshot(), nil
				}
				return view, nil
			}
			cancelJob(j, "caller_cancelled")
			m.mu.Unlock()
			<-done
			return l.Snapshot(), nil
		case <-expiry:
			// Caller cancellation still owns foreground work until promotion.
			if ctx.Err() != nil {
				expiry = nil
				continue
			}
			m.mu.Lock()
			view, err := l.promoteLocked(owner)
			if promoted, ok := handoff(); ok {
				return promoted, nil
			}
			if err == nil && view.Status != "running" {
				<-done
				return l.Snapshot(), nil
			}
			return view, err
		case <-ticker.C:
		}
	}
}
