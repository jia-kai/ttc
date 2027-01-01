package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"ttc/internal/history"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

var errNeedsCompaction = errors.New("request requires compaction")

// requestAdmission pairs committed metadata with its live provider preparation.
type requestAdmission struct {
	history.Admission
	input  llm.Request
	prefix llm.LivePrefix
}

// deliverNoticeEntries updates timer and job delivery state only after durable request
// admission. It runs outside orderMu because timer publishers hold timers.mu
// before entering the publication gate.
func (r *Runtime) deliverNoticeEntries(actor string, entries []history.CommittedMessage) error {
	for _, committed := range entries {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		message := committed.Message
		notice := decodeNoticeDelivery(message)
		if notice.ID != "" {
			r.timers.deliveredThrough(notice.ID, notice.Fired)
		}
		if receipt := notice.receipt(); receipt != nil {
			r.jobs().Acknowledge(actor, receipt)
		}
		r.emit(Event{Kind: "message", Actor: actor, Text: message.Content, EntryID: committed.EntryID, MessageType: message.Type, ChildCompletion: committed.ChildCompletion})
	}
	return nil
}

func (r *Runtime) queueNotificationLocked(content string) error {
	return r.queueActorNotificationLocked("main", content)
}
func (r *Runtime) publishJob(v jobs.Snapshot) {
	if r.coordinator != nil {
		r.coordinator.executions.observeJob(v)
	}
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	// Background jobs signal after queuing their notices. Foreground jobs
	// have no such callback, but a parent can still wait for a child's job.
	if v.Status != "running" {
		delete(r.publishedJobs, v.ID)
		if !v.Background {
			defer r.completeAwaitJobLocked(v)
		}
	}
	v.Stdout, v.Stderr = "", "" // Captures are inspected separately, never copied into context.
	_, err := r.Store.Append(r.Current(), "", v.Owner, "status", "", false, map[string]any{"type": "job_state", "job": v})
	if err != nil {
		r.orderError = errors.Join(r.orderError, err)
		return
	}
	if v.Status == "running" {
		v.StdoutSelection, v.StderrSelection = nil, nil
		r.publishedJobs[v.ID] = v
	}
}
func (r *Runtime) committedJobs(actor string) []jobs.Snapshot {
	// Caller owns orderMu, which also guards request admission.
	out := []jobs.Snapshot{}
	for _, v := range r.publishedJobs {
		if actor == "main" || v.Owner == actor {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// admitMain freezes delivery and live state under the same publication gate.
// A failed/oversized admission neither consumes notices nor advances cursors.
func (r *Runtime) admitMain(ctx context.Context, turn string, selection llm.Selection) (admitted requestAdmission, cm *llm.Message, err error) {
	err = r.Workspace.Admit(ctx, func() error {
		r.orderMu.Lock()
		defer r.orderMu.Unlock()
		if r.orderError != nil {
			return fmt.Errorf("runtime event persistence failed: %w", r.orderError)
		}
		var next contextCursor
		var e error
		cm, next, e = r.runtimeContextLocked(ctx, "main", selection, r.mainContext)
		if e != nil {
			return e
		}
		messages, e := r.Store.Messages(r.Current())
		if e != nil {
			return e
		}
		notices, count, e := r.notifications.batch(r.noticeProjector(&r.mainOutput), 0)
		if e != nil {
			return e
		}
		messages = append(messages, notices...)
		steers := r.steeringMessagesLocked()
		messages = append(messages, steers...)
		if cm != nil {
			messages = append(messages, *cm)
		}
		reminder := r.jobReminderLocked("main", time.Now(), notices)
		if reminder != nil {
			messages = append(messages, *reminder)
		}
		r.mu.Lock()
		prefix := r.mainPrefix
		r.mu.Unlock()
		var restoreActor string
		if r.mainContext.snapshot != nil {
			restoreActor = "main"
		}
		input, result, nextPrefix, e := r.prepareContinuation(ctx, restoreActor, r.mainModelInput(selection, messages), prefix)
		if e != nil {
			return fmt.Errorf(prompts.SessionEstimateMainInput, e)
		}
		r.mu.Lock()
		r.usage = usageFromEstimate(selection, result)
		firstAfterLoad := r.firstAfterLoad
		r.mu.Unlock()
		// Current model settings may invalidate the measured prefix. Let the
		// provider judge this first request after loading instead.
		if !firstAfterLoad && !codingInputFits(result.Input, selection.Model.Budget, false) {
			return errNeedsCompaction
		}
		admitted.Admission, e = r.Store.AdmitRequest(history.RequestAdmission{
			SessionID: r.Current(), TurnID: turn, Actor: "main", Selection: selection, EasySelection: next.easy,
			Checkpoint: result.Checkpoint, NativePrefix: nextPrefix, Context: cm, Instruction: reminder, Notices: notices, Steers: steers,
		})
		if e != nil {
			return e
		}
		// Commit assigns request IDs and steering timestamps. They are required
		// canonical metadata, but do not alter the provider's prepared native input.
		input.Messages, e = projectInputMessages(selection, admitted.Messages)
		if e != nil {
			return e
		}
		admitted.input = input
		r.mu.Lock()
		r.mainPrefix = nextPrefix
		r.firstAfterLoad = false
		r.mu.Unlock()
		r.notifications.consume(count)
		if reminder != nil {
			r.lastJobReminder["main"] = time.Now()
		}
		r.steers = nil
		r.mainContext = next
		return nil
	})
	return admitted, cm, err
}

// checkContext uses one metadata snapshot for shared usability checks. Mutation
// commands also require writability before their handlers can alter live state.
func (r *Runtime) checkContext(requireWritable bool) error {
	r.mu.Lock()
	fatal := r.fatalCompaction
	r.mu.Unlock()
	if fatal != "" {
		return fmt.Errorf(prompts.SessionUnusableAfterCompaction, fatal)
	}
	v, err := r.CurrentSession()
	if err != nil {
		return err
	}
	if v.CompactionError != "" {
		return fmt.Errorf(prompts.SessionUnusableAfterCompaction, v.CompactionError)
	}
	if requireWritable && v.ReadOnly {
		return errors.New(prompts.HistorySessionReadOnly)
	}
	return nil
}

func (r *Runtime) publishTimer(v wakeup) {
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	_, err := r.Store.Append(r.Current(), "", "main", "status", "", false, map[string]any{"type": "timer_state", "timer": v})
	if err != nil {
		r.orderError = errors.Join(r.orderError, err)
		return
	}
	old := r.publishedTimers[v.ID]
	r.publishedTimers[v.ID] = v
	if v.Fired > old.Fired {
		content, _ := json.Marshal(map[string]any{"type": "wakeup", "wakeup_id": v.ID, "message": v.Message, "fired_count": v.Fired})
		if r.queueActorNotificationLocked(v.actor, string(content)) != nil {
			return
		}
	}
}
func (r *Runtime) committedTimers() []wakeup {
	out := make([]wakeup, 0, len(r.publishedTimers))
	for _, v := range r.publishedTimers {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// queueCommittedNotification makes an existing semantic event eligible for
// parent delivery. Finish publication and the child's idle transition serialize
// under coordinator.childMu; this gate prevents a request from consuming a partial event.
// The durable source body is projected and validated at admission, not enqueue.
func (r *Runtime) queueCommittedNotification(eventID int64) error {
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	return r.queueCommittedNotificationLocked(eventID, noticeKind{})
}
func (r *Runtime) queueCommittedNotificationLocked(eventID int64, kind noticeKind) error {
	source, err := r.Store.ReadNotificationSource(eventID)
	if err != nil {
		return err
	}
	return r.enqueueMainNotificationLocked(source.EventSeq, kind)
}

// enqueueMainNotificationLocked publishes an already committed reference and
// wakeup atomically. Queue ordering/coalescing is shared with child admission.
func (r *Runtime) enqueueMainNotificationLocked(eventID int64, kind noticeKind) error {
	if err := r.notifications.enqueue(eventID, kind); err != nil {
		return err
	}
	r.signalActorLocked("main")
	return nil
}

// publishAssignment stores one generation and assignment identity before the
// worker begins. Its matching child_turn_finished is the sole terminal record.
// Caller holds childMu, so discovery cannot observe an uncommitted launch.
func (r *Runtime) publishAssignment(child *codingChild) error {
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	snapshot := history.ChildSnapshot{
		ChildID: child.id, Easy: child.easy, Independent: child.independent, ContextState: child.state,
		Outcome: child.outcome, TurnID: child.turn, JobID: child.job,
		CacheKey: child.cacheKey, After: child.after,
	}
	_, err := r.Store.RecordChildState(r.Current(), snapshot)
	if err != nil {
		r.orderError = errors.Join(r.orderError, err)
		return err
	}
	r.publishedChildren[child.id] = child.view()
	return nil
}

// committedChildren collects the running inventory at the admission cutoff.
// Idle contexts are discoverable on demand, never copied into model baselines.
func (r *Runtime) committedChildren(actor string) []tool.ChildView {
	out := []tool.ChildView{}
	self := r.publishedChildren[actor]
	for _, v := range r.publishedChildren {
		if v.ChildState != "running" {
			continue
		}
		if view, ok := childViewFor(actor, self, v); ok {
			out = append(out, view)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// eventContent applies trusted delivery identity without changing payload number
// precision. A positive recoveredFrom replaces any historical body provenance.
func eventContent(content string, id, recoveredFrom int64) string {
	var value map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &value) != nil || value == nil {
		return content
	}
	value["event_seq"] = json.RawMessage(strconv.FormatInt(id, 10))
	if recoveredFrom > 0 {
		value["recovered_from_event_seq"] = json.RawMessage(strconv.FormatInt(recoveredFrom, 10))
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return content
	}
	return string(encoded)
}
