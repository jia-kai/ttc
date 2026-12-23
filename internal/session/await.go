package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ttc/internal/jobs"
	"ttc/internal/prompts"
	"ttc/internal/render"
	"ttc/internal/tool"
)

// signalActorLocked is paired with queue admission under orderMu. The channel
// is only a hint: pending input is checked under that same lock before waiting.
func (r *Runtime) signalActorLocked(actor string) {
	if r.coordinator != nil {
		r.coordinator.wake()
	}
	ch := r.actorSignalLocked(actor)
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (r *Runtime) actorSignalLocked(actor string) chan struct{} {
	ch := r.actorSignals[actor]
	if ch == nil {
		ch = make(chan struct{}, 1)
		r.actorSignals[actor] = ch
	}
	return ch
}

// queueActorNotificationLocked routes only to the active owning assignment.
// Assignment cleanup joins publishers before removing this routing entry and
// opening its successor, so an old callback cannot target a new assignment.
func (r *Runtime) queueActorNotificationLocked(actor, content string) error {
	if strings.HasPrefix(actor, "main/btw_") {
		actor = "main"
	}
	assignment := r.actorAssignments[actor]
	if actor != "main" && (assignment == nil || !assignment.accepting) {
		return nil
	}
	id, err := r.Store.Append(r.Current(), "", actor, "status", "", false, map[string]any{"type": "runtime_event", "body": json.RawMessage(content)})
	if err != nil {
		r.orderError = errors.Join(r.orderError, err)
		return err
	}
	// Both actors use the same durable-reference ordering and coalescing.
	var incoming noticeKind
	_ = json.Unmarshal([]byte(content), &incoming)
	if assignment != nil {
		if err := assignment.runtimeNotices.enqueue(id, incoming); err != nil {
			r.orderError = errors.Join(r.orderError, err)
			return err
		}
		r.signalActorLocked(actor)
		return nil
	}
	err = r.enqueueMainNotificationLocked(id, incoming)
	r.orderError = errors.Join(r.orderError, err)
	return err
}

// Awaiting reports transient inference suspension, not assignment completion.
func (r *Runtime) Awaiting(actor string) bool {
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	return r.awaiting[actor]
}

type awaitRequest struct {
	duration       time.Duration
	timed          bool                // Distinguishes an explicit zero from an indefinite wait.
	pending        map[string]struct{} // Nil for ordinary waits. Protected by orderMu.
	allowedRunning int                 // Wake when at most this many selected jobs remain.
}

// Only the owner and main can wait on a job. Update both after queuing any
// completion notice, even if the actor would not receive that notice itself.
func (r *Runtime) completeAwaitJobLocked(v jobs.Snapshot) {
	for _, actor := range []string{"main", v.Owner} {
		request := r.awaitRequests[actor]
		if _, selected := request.pending[v.ID]; selected {
			delete(request.pending, v.ID)
			if len(request.pending) == request.allowedRunning {
				r.signalActorLocked(actor)
			}
		}
	}
}

// settleAwait waits after sibling foreground calls settle. The caller persists
// the await result after this returns, including cancellation and failure.
func (r *Runtime) settleAwait(ctx context.Context, actor string) error {
	r.orderMu.Lock()
	request, ok := r.awaitRequests[actor]
	r.orderMu.Unlock()
	if !ok {
		return tool.Fail("await_missing", prompts.AwaitRequestMissing)
	}
	var deadline time.Time
	if request.timed {
		deadline = time.Now().Add(request.duration)
	}
	reason, err := r.awaitActor(ctx, actor, deadline)
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	delete(r.awaitRequests, actor)
	if err == nil && reason == "deadline" {
		err = r.queueActorNotificationLocked(actor, `{"type":"await_deadline"}`)
	}
	return err
}

// completeAwait preserves registry warnings while replacing the provisional
// acknowledgment with the outcome and elapsed batch-admission-to-wakeup time.
func completeAwait(record tool.Record, elapsed time.Duration, waitErr error) (tool.Record, error) {
	var value map[string]any
	if err := json.Unmarshal(record.Result, &value); err != nil {
		return record, err
	}
	value["wait_time_seconds"] = json.Number(fmt.Sprintf("%.2f", elapsed.Seconds()))
	if waitErr != nil {
		code := "execution_failed"
		if errors.Is(waitErr, context.Canceled) {
			code = "cancelled"
		} else if errors.Is(waitErr, context.DeadlineExceeded) {
			code = "timeout"
		}
		value["ok"] = false
		value["error"] = tool.Fail(code, waitErr.Error())
	}
	result, err := json.Marshal(value)
	if err != nil {
		return record, err
	}
	record.Result = result
	record.Markdown = render.Tool(record.Name, record.Arguments, result)
	return record, nil
}

func (r *Runtime) awaitPendingLocked(actor string) bool {
	backlog, steering := &r.notifications, len(r.steers)
	if actor != "main" {
		assignment := r.actorAssignments[actor]
		if assignment == nil {
			return true
		}
		backlog, steering = &assignment.runtimeNotices, len(assignment.queued)
	}
	if r.orderError != nil || steering > 0 {
		return true
	}
	request := r.awaitRequests[actor]
	if request.pending == nil {
		return backlog.len() > 0
	}
	return len(request.pending) <= request.allowedRunning || backlog.len() > backlog.completions
}

func (r *Runtime) awaitActor(ctx context.Context, actor string, deadline time.Time) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r.orderMu.Lock()
	if actor != "main" && r.actorAssignments[actor] == nil {
		r.orderMu.Unlock()
		return "", tool.Fail("assignment_inactive", prompts.AwaitActorInactive)
	}
	ch := r.actorSignalLocked(actor)
	// Clear stale hints and recheck pending input and the group threshold.
	select {
	case <-ch:
	default:
	}
	if r.awaitPendingLocked(actor) {
		r.orderMu.Unlock()
		return "pending_input", nil
	}
	r.awaiting[actor] = true
	r.orderMu.Unlock()
	r.emit(Event{Kind: "awaiting", Actor: actor, Text: "Awaiting events"})
	defer func() {
		r.orderMu.Lock()
		delete(r.awaiting, actor)
		r.orderMu.Unlock()
		r.emit(Event{Kind: "resumed", Actor: actor, Text: "Resuming"})
	}()
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		timeout = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ch:
			// Hints coalesce. Check the entire pending set so a completion
			// cannot mask a simultaneous timer or message.
			r.orderMu.Lock()
			pending := r.awaitPendingLocked(actor)
			r.orderMu.Unlock()
			if pending {
				return "event", nil
			}
		case <-timeout:
			return "deadline", nil
		}
	}
}

func (r *Runtime) addAwaitTool() {
	type args struct {
		Deadline *int     `json:"deadline_seconds,omitempty"`
		JobIDs   []string `json:"job_ids,omitempty"`
		Minimum  *int     `json:"min_completed,omitempty"`
	}
	tool.Register(r.Tools, "await", prompts.ToolDescription("await"), map[string]any{
		"deadline_seconds": tool.IntegerRange(0, maxWakeupSeconds),
		"job_ids":          map[string]any{"type": "array", "items": tool.Property("string"), "minItems": 1, "uniqueItems": true},
		"min_completed":    map[string]any{"type": "integer", "minimum": 1},
	}, nil, func(a args) error {
		if a.Deadline != nil && (*a.Deadline < 0 || *a.Deadline > maxWakeupSeconds) {
			return tool.Fail("invalid_arguments", prompts.AwaitInvalidDeadline)
		}
		if a.JobIDs != nil && len(a.JobIDs) == 0 || a.Minimum != nil && (*a.Minimum < 1 || *a.Minimum > len(a.JobIDs)) {
			return tool.Fail("invalid_arguments", prompts.AwaitThreshold)
		}
		return nil
	}, func(ctx context.Context, x tool.Execution, a args) (any, error) {
		r.orderMu.Lock()
		defer r.orderMu.Unlock()
		if x.Actor != "main" && r.actorAssignments[x.Actor] == nil {
			return nil, tool.Fail("assignment_inactive", prompts.AwaitActorInactive)
		}
		if _, pending := r.awaitRequests[x.Actor]; pending {
			return nil, tool.Fail("await_pending", prompts.AwaitAlreadyRequested)
		}
		request := awaitRequest{}
		if a.JobIDs != nil {
			if a.Minimum != nil {
				request.allowedRunning = len(a.JobIDs) - *a.Minimum
			}
			// Registration and terminal state publication share orderMu. Check
			// duplicates before discarding jobs whose notices may be long gone.
			request.pending = make(map[string]struct{}, len(a.JobIDs))
			for _, id := range a.JobIDs {
				if assignment := r.actorAssignments[x.Actor]; assignment != nil && id == assignment.job {
					return nil, tool.Fail("invalid_arguments", fmt.Sprintf(prompts.AwaitSelf, id))
				}
				if _, duplicate := request.pending[id]; duplicate {
					return nil, tool.Fail("invalid_arguments", prompts.AwaitDuplicate)
				}
				request.pending[id] = struct{}{}
			}
			if err := r.jobs().PendingJobs(x.Actor, request.pending); err != nil {
				if errors.Is(err, jobs.ErrAwaitReadOnly) {
					return nil, tool.Fail("permission_denied", err.Error())
				}
				return nil, tool.Fail("not_found", err.Error())
			}
		}
		if a.Deadline != nil {
			request.duration = time.Duration(*a.Deadline) * time.Second
			request.timed = true
		}
		r.awaitRequests[x.Actor] = request
		return nil, nil
	})
	r.Tools.SetProjector("await", func(p tool.Projection) string {
		return p.FieldsText("wait_time_seconds")
	})
}
