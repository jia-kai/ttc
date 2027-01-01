package jobs

import (
	"context"
	"errors"
	"time"

	"ttc/internal/prompts"
)

// createVirtual publishes a synchronous result without a worker slot or exit
// notice. Prepare must finish all fallible work, including any initial page,
// before returning. Attach output to j as it is acquired: the manager either
// takes ownership at commit or releases it before teardown.
func (m *Manager) createVirtual(ctx context.Context, owner, kind string, prepare func(context.Context, *job) error) (*content, error) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	if !m.RegisterOwned(owner, cancel, done) {
		cancel()
		return nil, errors.New(prompts.RuntimeEnded)
	}
	j := &job{view: Snapshot{Owner: owner, Kind: kind}, startedAt: time.Now().UTC()}
	defer func() {
		if j.view.ID == "" {
			if j.stdout != nil {
				j.stdout.Release()
			}
			j.list.release()
		}
		cancel()
		close(done)
		m.ReleaseOwned(owner, done)
	}()
	if err := prepare(ctx, j); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if m.closed || m.ctx.Err() != nil || m.scopeLocked(owner).Closed() {
		m.mu.Unlock()
		return nil, errors.New(prompts.RuntimeEnded)
	}
	if err := m.assignIDLocked(j); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	j.finishedAt = time.Now().UTC()
	j.view.StartedAt = j.startedAt.Format(time.RFC3339Nano)
	j.view.FinishedAt = j.finishedAt.Format(time.RFC3339Nano)
	j.view.Label = j.view.Kind
	j.view.Status = "completed"
	j.done = make(chan struct{})
	close(j.done)
	j.published = j.done
	if j.stdout == nil {
		j.stdout = m.pool.NewBuffer(1)
	}
	j.stderr = m.pool.NewBuffer(1)
	m.registerLocked(j)
	m.mu.Unlock()
	if m.OnState != nil {
		m.OnState(cloneSnapshot(j.view))
	}
	return j.content(), nil
}
