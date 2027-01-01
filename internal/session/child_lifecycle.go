package session

import (
	"context"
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
// for a possible follow-up.
type codingChild struct {
	id, state, turn, job, outcome string
	cacheKey                      string
	after                         int64 // Exclusive history cutoff of this conversation generation.
	independent                   bool
	selection                     llm.Selection
	easy                          bool // Creation-time routing request, including fallback.
	messages                      []llm.Message
	cursor                        contextCursor
	prefix                        llm.LivePrefix
	closing                       bool
	assignment                    *childAssignment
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
	result            int64 // coordinator.childMu guards updates; each assignment retains distinct output refs.
	answer            string
	truncated         bool
	completion        history.ChildFinish // Terminal handoff metadata, including a local completion-publication failure.
	pending           *llm.Message        // Full emitted output until its assistant entry commits; export on local storage failure.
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
	r.coordinator.idleCache = nil
	r.coordinator.activeChildren = 0
	r.coordinator.childMu.Unlock()
}

// view snapshots the context and its latest assignment under coordinator.childMu.
func (child *codingChild) view() tool.ChildView {
	return tool.ChildView{ID: child.id, Independent: child.independent, Easy: child.easy, ChildState: child.state, AssignmentStatus: child.outcome, TurnID: child.turn, JobID: child.job}
}

// Only running, non-independent children can discover one another. Reveal
// peer IDs, never assignment metadata or job IDs.
func childViewFor(actor string, self, view tool.ChildView) (tool.ChildView, bool) {
	if actor == "main" || actor == view.ID {
		return view, true
	}
	visible := self.ChildState == "running" && !self.Independent && view.ChildState == "running" && !view.Independent
	return tool.ChildView{ID: view.ID}, visible
}

// ChildViews returns all contexts (including cold idle ones) for root. A child
// sees its own context and the IDs of messageable siblings.
func (r *Runtime) ChildViews(actor string) []tool.ChildView {
	if actor != "main" {
		r.orderMu.Lock()
		defer r.orderMu.Unlock()
		return r.committedChildren(actor)
	}
	r.coordinator.childMu.Lock()
	defer r.coordinator.childMu.Unlock()
	out := make([]tool.ChildView, 0, len(r.coordinator.children))
	for _, child := range r.coordinator.children {
		if child.state == "starting" || child.state == "running" && child.job == "" {
			continue
		}
		out = append(out, child.view())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// StopChild cancels and joins the current assignment without deleting its agent.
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
		r.coordinator.childMu.Unlock()
		return nil, tool.Fail("not_running", prompts.ChildNotRunning)
	}
	if job == "" {
		r.coordinator.childMu.Unlock()
		return nil, tool.Fail("child_busy", prompts.ChildLaunchPending)
	}
	child.closing = true
	r.coordinator.childMu.Unlock()
	_, err := r.jobs().Stop("main", job)
	r.coordinator.childMu.Lock()
	child.closing = false
	view := child.view()
	r.coordinator.childMu.Unlock()
	return view, err
}

func (r *Runtime) finishChild(child *codingChild, task childTask, err error) error {
	defer r.coordinator.executions.finish(task.assignment.executionID)
	r.orderMu.Lock()
	task.assignment.accepting = false
	err = errors.Join(err, r.failMessagesLocked(child.id, task.assignment))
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
	if status == "completed" {
		r.jobs().MarkOwnedRead(child.id)
	}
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
	finish := history.ChildFinish{
		Type: "child_turn_finished", ChildID: child.id, TurnID: task.assignment.turn,
		JobID: task.assignment.job, Outcome: status, ContextState: "idle",
		ResultEntry: task.assignment.result, Easy: &child.easy, Independent: &child.independent,
	}
	finish.Answer, finish.Truncated = task.assignment.answer, task.assignment.truncated
	if status != "completed" {
		childFailureMetadata(&finish, transcript, exportErr)
	}
	if err != nil {
		finish.Error = err.Error()
	}
	id, commitErr := r.Store.FinishChildTurn(r.Current(), &finish)
	r.coordinator.activeChildren--
	if commitErr == nil {
		task.assignment.completion = finish
		task.assignment.pending = nil
		child.state, child.outcome = finish.ContextState, status
		child.assignment = nil
		r.coordinator.releaseContext(child)
		delete(r.publishedChildren, child.id)
		delete(r.lastJobReminder, child.id)
		commitErr = r.queueCommittedNotificationLocked(id, noticeKind{Type: finish.Type})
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
		completionErr := fmt.Errorf(prompts.ChildCompletionCommitFailure, commitErr)
		finish.Error = errors.Join(err, completionErr).Error()
		finish.ContextState = "closed"
		if finish.Outcome == "completed" {
			finish.Outcome = "failed"
			r.routeMu.RLock()
			transcript, exportErr = r.Store.ArchiveActorTranscript(r.Current(), child.id, task.assignment.pending)
			r.routeMu.RUnlock()
			childFailureMetadata(&finish, transcript, exportErr)
		}
		finish.Warning += prompts.ChildCompletionPublicationFailure
		handoffErr := fmt.Errorf("%w; %s", completionErr, finish.Warning)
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
	r.emit(Event{Kind: "wake", Actor: child.id, Text: "Child turn finished"})
	return nil
}

func childFailureMetadata(finish *history.ChildFinish, transcript history.TranscriptArchive, exportErr error) {
	if finish.Answer == "" {
		finish.Answer = prompts.ChildNoAssistantText
	}
	finish.Warning = fmt.Sprintf(prompts.ChildFailureWarning, finish.Outcome)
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
	wantID := task.actor
	if task.child != nil && task.child.cacheKey != "" {
		wantID = task.child.cacheKey
	}
	if task.actor == "" || task.input.ConversationID != wantID {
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
		var restoreActor string
		if task.aside {
			restoreActor = "main" // Fork the main admission's frozen attachment projection.
		}
		prepared, estimate, nextPrefix, e := r.prepareContinuation(ctx, restoreActor, request, prefix)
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
			NativePrefix: nextPrefix, Context: cm, Instruction: reminder, Notices: notices, ChildInput: messages, AsideQuestion: question,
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
			admitted.prefix = nextPrefix
		}
		return e
	})
	return
}
