package tui

import (
	"context"
	"strings"
	"time"
)

const quotaRefreshInterval = 60 * time.Second

// quotaRefresh belongs to the controller event loop. A single pending bit
// coalesces model results until the next eligible refresh, and only its
// worker calls the provider. There is no periodic lookup while idle.
type quotaRefresh struct {
	lookup    func(context.Context) (string, error)
	pending   bool
	nextStart time.Time
	done      <-chan quotaResult // Nil unless a lookup is in flight.
	cancel    context.CancelFunc
}

type quotaResult struct {
	started time.Time
	summary string // Empty on failure.
}

func (q *quotaRefresh) request(ctx context.Context, now time.Time) {
	if q.lookup != nil {
		q.pending = true
		q.start(ctx, now)
	}
}

func (q *quotaRefresh) start(ctx context.Context, now time.Time) {
	if !q.pending || q.done != nil || now.Before(q.nextStart) || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	done := make(chan quotaResult, 1)
	q.pending = false
	q.done, q.cancel = done, cancel
	go func(lookup func(context.Context) (string, error)) {
		started := time.Now()
		summary, err := lookup(ctx)
		if err != nil || ctx.Err() != nil {
			summary = ""
		}
		done <- quotaResult{started: started, summary: strings.TrimSpace(summary)}
	}(q.lookup)
}

func (q *quotaRefresh) finish(result quotaResult) {
	q.nextStart = result.started.Add(quotaRefreshInterval)
	q.cancel()
	q.done, q.cancel = nil, nil
}

func (q *quotaRefresh) close() {
	if q.done != nil {
		q.cancel()
		q.finish(<-q.done)
	}
}
