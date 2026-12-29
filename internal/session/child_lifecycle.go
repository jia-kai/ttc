package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"ttc/internal/history"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/render"
	"ttc/internal/tool"
)

// codingChild retains one isolated context. coordinator.childMu protects its fields;
// assignment's admission queue has its own orderMu discipline. Only the running
// worker advances the transcript, cursor and live prefix until handing them back
// for a possible persistent follow-up.
type codingChild struct {
	id, label, state, turn, job string
	selection                   llm.Selection
	easy                        bool // Creation-time routing request, including fallback.
	tools                       *tool.Registry
	messages                    []llm.Message
	cursor                      contextCursor
	prefix                      llm.LivePrefix
	closing                     bool
	assignment                  *childAssignment
	lastAnswer                  string // Last nonempty assistant text across persistent assignments, bounded like parent delivery.
	lastResult                  int64
	lastTruncated               bool
}

type childAssignment struct {
	executionID uint64                 // Coordinator lifecycle; retained context never reuses an execution identity.
	inspection  *childPromptInspection // Assignment-local atomic UI snapshot; never used for admission or model input.
	// orderMu protects the admission queue and terminal admission gate.
	parentNotifications int // Successful durable intermediate sends; bounded for the entire assignment, never replenished by delivery.

	accepting         bool
	queued            []llm.Message
	initialReadGrants []string
	queuedReadGrants  map[int64][]string
	runtimeNotices    runtimeNoticeBacklog // Durable sources, shared ordering and admission with main.
	output            deliveredOutput      // Only this assignment's model-visible job output.
	queuedTokens      int                  // Conservative wire-token estimate, including event envelopes.
	queueTokenLimit   int                  // Bounded by the model's reserved next-turn input headroom.
	turn, job         string
	finish, result    int64 // coordinator.childMu guards updates; each assignment retains distinct output refs.
	answer            string
	truncated         bool
	persistent        bool                // Retain context after this assignment, independent of foreground/background execution.
	background        bool                // Deliver the answer only through its completion notification.
	completion        history.ChildFinish // Terminal handoff metadata, including a local completion-publication failure.
	pending           *llm.Message        // Full emitted output until its assistant entry commits; export on local storage failure.
	inheritedAnswer   bool                // No newer assistant text has replaced the previous assignment's last reply.
}

// childAnswer returns a bounded final-answer prefix without retaining the backing
// storage of a large response. Full text stays in its committed entry or failure transcript.
func childAnswer(text string) (string, bool) {
	n := min(len(text), history.MaxChildAnswerBytes)
	if n < len(text) {
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
	}
	return strings.Clone(text[:n]), n < len(text)
}

func (r *Runtime) resetChildren() {
	r.coordinator.childMu.Lock()
	r.coordinator.children = map[string]*codingChild{}
	r.coordinator.childMu.Unlock()
}

// view snapshots the context and its latest assignment under coordinator.childMu.
func (child *codingChild) view() tool.ChildView {
	status := "running"
	if child.assignment != nil && child.assignment.completion.Outcome != "" {
		status = child.assignment.completion.Outcome
	}
	return tool.ChildView{ID: child.id, Label: child.label, Easy: child.easy, ChildState: child.state, AssignmentStatus: status, TurnID: child.turn, JobID: child.job}
}

// Expose the child's own lifecycle but not the parent's display label.
func childViewFor(actor string, view tool.ChildView) (tool.ChildView, bool) {
	if actor == "main" {
		return view, true
	}
	view.Label = ""
	return view, actor == view.ID
}

// ChildViews returns current coding contexts, including idle contexts. Children
// cannot inspect sibling contexts; the main actor sees all of them.
func (r *Runtime) ChildViews(actor string) []tool.ChildView {
	r.coordinator.childMu.Lock()
	defer r.coordinator.childMu.Unlock()
	out := []tool.ChildView{}
	for _, child := range r.coordinator.children {
		if view, ok := childViewFor(actor, child.view()); ok {
			out = append(out, view)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// StopChild closes an idle context or cancels and joins its running assignment.
// Main-only ownership avoids child self-join and cross-actor cancellation.
func (r *Runtime) StopChild(ctx context.Context, actor, id string) (any, error) {
	if actor != "main" {
		return nil, tool.Fail("ownership", prompts.ChildStopOwnership)
	}
	r.coordinator.childMu.Lock()
	child := r.coordinator.children[id]
	if child == nil {
		r.coordinator.childMu.Unlock()
		return nil, tool.Fail("not_found", prompts.ChildStopUnknown)
	}
	if child.closing {
		r.coordinator.childMu.Unlock()
		return nil, tool.Fail("child_busy", prompts.ChildAlreadyClosing)
	}
	job := child.job
	if child.state == "idle" {
		child.closing = true
		r.coordinator.childMu.Unlock()
		r.jobs().StopOwned(id)
		r.coordinator.childMu.Lock()
		child.state = "closed"
		view := child.view()
		// Teardown is irreversible, even if the history write fails.
		err := r.publishChild(view)
		delete(r.coordinator.children, id)
		r.jobs().ClearReadGrants(id)
		r.coordinator.childMu.Unlock()
		if err != nil {
			return nil, err
		}
		return view, nil
	}
	if job == "" {
		r.coordinator.childMu.Unlock()
		return nil, tool.Fail("child_busy", prompts.ChildLaunchPending)
	}
	child.closing = true
	r.coordinator.childMu.Unlock()
	if _, err := r.jobs().Stop("main", job); err != nil {
		return nil, err
	}
	// Completion may have passed its cleanup decision before closing was set.
	// Join the assignment first so it cannot launch more owned jobs, then sweep.
	r.jobs().StopOwned(id)
	r.coordinator.childMu.Lock()
	delete(r.coordinator.children, id)
	r.jobs().ClearReadGrants(id)
	view := child.view()
	r.coordinator.childMu.Unlock()
	return view, nil
}

func (r *Runtime) finishChild(child *codingChild, task childTask, err error) error {
	defer r.coordinator.executions.finish(task.assignment.executionID)
	r.orderMu.Lock()
	task.assignment.accepting = false
	for _, message := range task.assignment.queued {
		if message.Type != llm.TypeChildGuidance {
			continue
		}
		body, _ := json.Marshal(map[string]any{"type": "child_steer_undelivered", "child_id": child.id, "child_turn_id": task.turn, "job_id": task.assignment.job, "message_event_seq": message.EventSeq})
		if e := r.queueNotificationLocked(string(body)); e != nil {
			err = errors.Join(err, e)
		}
	}
	task.assignment.queued = nil
	task.assignment.queuedReadGrants = nil
	task.assignment.queuedTokens = 0
	task.assignment.runtimeNotices = runtimeNoticeBacklog{}
	task.assignment.output = deliveredOutput{}
	r.orderMu.Unlock()
	status := "completed"
	if err != nil {
		status = "failed"
	}
	if task.cancelled {
		status = "cancelled"
	}
	// Persistence retains context only, never assignment-owned work. Joining
	// includes callback publication before this context can become idle/reused.
	r.jobs().StopOwned(child.id)
	r.orderMu.Lock()
	delete(r.actorAssignments, child.id)
	delete(r.awaitRequests, child.id)
	delete(r.actorSignals, child.id)
	r.orderMu.Unlock()
	var transcript history.TranscriptArchive
	var exportErr error
	if status != "completed" {
		r.routeMu.RLock()
		transcript, exportErr = r.Store.ArchiveActorTranscript(r.Current(), child.id, task.assignment.pending)
		r.routeMu.RUnlock()
	}
	r.coordinator.childMu.Lock()
	r.routeMu.RLock()
	r.orderMu.Lock()
	state := "closed"
	if status == "completed" && !child.closing && task.assignment.persistent {
		state = "idle"
	}
	finish := history.ChildFinish{Type: "child_turn_finished", ChildID: child.id, TurnID: task.assignment.turn, JobID: task.assignment.job, Outcome: status, ContextState: state, Persistent: task.assignment.persistent, ResultEntry: task.assignment.result}
	easy := child.easy
	finish.Label, finish.Easy = render.ResponsePrefix(child.label), &easy
	finish.Answer, finish.Truncated = task.assignment.answer, task.assignment.truncated
	if status != "completed" {
		childFailureMetadata(&finish, task.assignment.inheritedAnswer, transcript, exportErr)
	}
	if err != nil {
		finish.Error = err.Error()
	}
	id, commitErr := r.Store.FinishChildTurn(r.Current(), &finish)
	if commitErr == nil {
		task.assignment.finish = id
		task.assignment.completion = finish
		task.assignment.pending = nil
		child.state = finish.ContextState
		if child.state == "idle" {
			child.lastAnswer, child.lastTruncated, child.lastResult = finish.Answer, finish.Truncated, finish.ResultEntry
		} else {
			delete(r.coordinator.children, child.id)
		}
		commitErr = r.publishChildLocked(child.view())
		if commitErr == nil && task.assignment.background {
			commitErr = r.queueCommittedNotificationLocked(id, noticeKind{Type: finish.Type})
		}
	}
	if commitErr != nil {
		child.state = "closed"
		delete(r.coordinator.children, child.id)
		r.orderError = errors.Join(r.orderError, commitErr)
	}
	if child.state == "closed" {
		r.jobs().ClearReadGrants(child.id)
	}
	r.orderMu.Unlock()
	r.routeMu.RUnlock()
	r.coordinator.childMu.Unlock()
	if commitErr != nil {
		r.jobs().StopOwned(child.id)
		completionErr := fmt.Errorf(prompts.ChildCompletionCommitFailure, commitErr)
		finish.Error = errors.Join(err, completionErr).Error()
		finish.ContextState = "closed"
		if finish.Outcome == "completed" {
			finish.Outcome = "failed"
			r.routeMu.RLock()
			transcript, exportErr = r.Store.ArchiveActorTranscript(r.Current(), child.id, task.assignment.pending)
			r.routeMu.RUnlock()
			childFailureMetadata(&finish, task.assignment.inheritedAnswer, transcript, exportErr)
		}
		finish.Warning += prompts.ChildCompletionPublicationFailure
		handoffErr := fmt.Errorf("%w; %s", completionErr, finish.Warning)
		// Storage failures still abort the runtime, but the foreground caller
		// must not receive concatenated stdout or lose its investigation paths.
		r.coordinator.childMu.Lock()
		task.assignment.completion = finish
		task.assignment.pending = nil
		r.coordinator.childMu.Unlock()
		r.orderMu.Lock()
		r.orderError = errors.Join(r.orderError, handoffErr)
		r.orderMu.Unlock()
		return handoffErr
	}
	r.emit(Event{Kind: "status", Actor: child.id, EntryID: id, Text: "Assignment · " + render.Status(status)})
	if task.assignment.background {
		r.emit(Event{Kind: "wake", Actor: child.id, Text: "Child turn finished"})
	}
	return nil
}

func childFailureMetadata(finish *history.ChildFinish, inherited bool, transcript history.TranscriptArchive, exportErr error) {
	if finish.Answer == "" {
		finish.Answer = prompts.ChildNoAssistantText
	}
	finish.Warning = fmt.Sprintf(prompts.ChildFailureWarning, finish.Outcome)
	if inherited {
		finish.Warning += prompts.ChildInheritedAnswerWarning
	}
	if exportErr != nil {
		finish.TranscriptExportError = exportErr.Error()
		finish.Warning += fmt.Sprintf(prompts.ChildTranscriptExportFailure, exportErr)
	} else {
		finish.TranscriptID = transcript.MarkdownID
		finish.TranscriptJSONLID = transcript.JSONLID
		finish.TranscriptPath = transcript.Path
		finish.TranscriptJSONLPath = transcript.Path + ".jsonl"
		finish.Warning += fmt.Sprintf(prompts.ChildTranscriptReferences, finish.TranscriptPath, finish.TranscriptJSONLPath)
	}
}

// childNoticeBatchLocked projects pending guidance and runtime notices without
// consuming them. Handoff sizing cannot rely on pre-compaction reads. Caller
// owns orderMu; the count is the runtime prefix to acknowledge on admission.
func (r *Runtime) childNoticeBatchLocked(assignment *childAssignment, afterCompaction bool) ([]llm.Message, int, error) {
	if assignment == nil {
		return nil, 0, nil
	}
	notices := append([]llm.Message(nil), assignment.queued...)
	project := r.projectRuntimeNotice
	if !afterCompaction {
		project = r.noticeProjector(&assignment.output)
	}
	runtimeNotices, count, err := assignment.runtimeNotices.batch(project, assignment.queueTokenLimit)
	if err != nil {
		return nil, 0, err
	}
	notices = append(notices, runtimeNotices...)
	sort.Slice(notices, func(i, j int) bool { return notices[i].EventSeq < notices[j].EventSeq })
	return notices, count, nil
}

func (r *Runtime) admitChild(ctx context.Context, task childTask, messages []llm.Message, cursor contextCursor, prefix llm.LivePrefix) (admitted requestAdmission, next contextCursor, err error) {
	next = cursor
	if task.actor == "" || task.input.ConversationID != task.actor {
		return admitted, next, errors.New(prompts.SessionChildInputIdentity)
	}
	err = r.Workspace.Admit(ctx, func() error {
		r.orderMu.Lock()
		defer r.orderMu.Unlock()
		if r.orderError != nil {
			return r.orderError
		}
		cm, candidate, e := r.runtimeContextLocked(ctx, task.actor, task.input.Selection, cursor)
		if e != nil {
			return e
		}
		notices, runtimeCount, e := r.childNoticeBatchLocked(task.assignment, false)
		if e != nil {
			return e
		}
		input := append(append([]llm.Message(nil), messages...), notices...)
		if cm != nil {
			input = append(input, *cm)
		}
		var reminder *llm.Message
		question := task.pendingAsideQuestion()
		if question != nil {
			input = append(input, *question)
		} else if !task.aside {
			reminder = r.jobReminderLocked(task.actor, time.Now(), notices)
			if reminder != nil {
				input = append(input, *reminder)
			}
		}
		request := task.input
		request.Messages = input
		prepared, estimate, nextPrefix, e := r.prepareContinuation(ctx, request, prefix)
		if e != nil {
			return fmt.Errorf(prompts.SessionEstimateChildInput, e)
		}
		// Asides preserve the frozen history and let upstream decide capacity;
		// local estimates must not reject or compact their input.
		if !task.aside && !codingInputFits(estimate.Input, task.input.Selection.Model.Budget, false) {
			return errNeedsCompaction
		}
		admitted.Admission, e = r.Store.AdmitRequest(history.RequestAdmission{
			SessionID: r.Current(), TurnID: task.turn, Actor: task.actor, Selection: task.input.Selection,
			Context: cm, Instruction: reminder, Notices: notices, ChildInput: messages, AsideQuestion: question,
		})
		if e == nil {
			prepared.Messages, e = projectInputMessages(task.input.Selection, admitted.Messages)
			if e != nil {
				return e
			}
			admitted.input = prepared
			if reminder != nil {
				r.lastJobReminder[task.actor] = time.Now()
			}
			if task.assignment != nil {
				r.jobs().AddReadGrants(task.actor, task.assignment.initialReadGrants)
				task.assignment.initialReadGrants = nil
				for _, notice := range notices {
					r.jobs().AddReadGrants(task.actor, task.assignment.queuedReadGrants[notice.EventSeq])
				}
				task.assignment.queuedReadGrants = nil
				task.assignment.queued = nil
				task.assignment.queuedTokens = 0
				task.assignment.runtimeNotices.consume(runtimeCount)
			}
			next = candidate
			for _, notice := range admitted.Notifications {
				if err := r.enqueueMainNotificationLocked(notice.EventSeq, noticeKind{}); err != nil {
					r.orderError = errors.Join(r.orderError, err)
					return err
				}
			}
			admitted.prefix = nextPrefix
		}
		return e
	})
	return
}
