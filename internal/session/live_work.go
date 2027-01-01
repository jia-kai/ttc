package session

import (
	"context"
	"encoding/json"
	"time"

	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/render"
	"ttc/internal/tool"
)

// resetLiveWork starts a generation at construction or after stopLiveWork.
func (r *Runtime) resetLiveWork() {
	r.resetChildren()
	r.orderMu.Lock()
	r.publishedJobs = map[string]jobs.Snapshot{}
	r.lastJobReminder = map[string]time.Time{}
	r.publishedTimers = map[string]wakeup{}
	r.publishedChildren = map[string]tool.ChildView{}
	r.actorAssignments = map[string]*childAssignment{}
	r.actorSignals = map[string]chan struct{}{}
	r.awaiting = map[string]bool{}
	r.awaitRequests = map[string]awaitRequest{}
	r.orderError = nil
	r.notifications = runtimeNoticeBacklog{}
	r.mainOutput = deliveredOutput{}
	r.steers = nil
	r.coordinator.mainAdmission = mainClosed
	r.orderMu.Unlock()

	r.mu.Lock()
	r.fatalCompaction = ""
	r.firstAfterLoad = false
	r.mainContext = contextCursor{}
	r.mainInput = llm.Request{}
	r.prefixTurn = ""
	r.prefixSession, r.prefixTip = "", 0
	r.generation++
	id, persisted := r.current, r.persisted
	r.mu.Unlock()

	r.namingCtx, r.namingCancel = context.WithCancel(r.ctx)
	r.namingDone = nil
	r.Tools = tool.NewRegistry()
	manager := jobs.New(r.ctx, r.recordJobCompletion)
	if persisted {
		r.bindJobSequence(manager, id)
	}
	manager.OnState = r.publishJob
	w := newWakeups(r.ctx, r.publishTimer)
	w.release = manager.ReleaseOwned
	r.mu.Lock()
	r.timers = w
	r.mu.Unlock()
	r.questions.mu.Lock()
	r.questions.pending = nil
	r.questions.mu.Unlock()
	r.registerTools(manager)
	r.jobManager.Store(manager)
}

// Capture a stable lineage member before admitting jobs. Compaction keeps
// that membership; allocation must not acquire runtime locks under jobs.mu.
func (r *Runtime) bindJobSequence(manager *jobs.Manager, id string) {
	manager.NextSequence = func() (uint64, error) {
		return r.Store.NextJobSequence(r.ctx, id)
	}
}

func (r *Runtime) registerTools(manager *jobs.Manager) {
	tool.AddFiles(r.Tools, r.Workspace)
	tool.AddShell(r.Tools, manager, r.Workspace, r)
	tool.AddTmuxRunReattach(r.Tools, manager, r.Workspace)
	tool.AddTmuxRun(r.Tools, manager, r.Workspace)
	tool.AddTmuxRunStop(r.Tools, r.Workspace)
	tool.AddWeb(r.Tools, httpClient(), r.searchConfig)
	tool.AddSkills(r.Tools, r.Skills)
	tool.AddSubscriptionQuota(r.Tools, r.subscriptionQuota)
	r.addWakeupTools()
	r.addAwaitTool()
	r.addQuestionTool()
	r.addSubagentTool()
	r.addConversationExportTool()
	// Definitions copies values, but Parameters still aliases registry storage.
	// Freeze defaults only after constructing real handlers against fresh live
	// managers. Preparation reuses this snapshot, not a customized active registry.
	r.defaultTools = r.Tools.Definitions()
	for i := range r.defaultTools {
		r.defaultTools[i].Parameters = append(json.RawMessage(nil), r.defaultTools[i].Parameters...)
	}
}

// jobs loads the generation's manager. Read-only calls may see a retiring
// manager; job mutations must already belong to that generation's work.
func (r *Runtime) jobs() *jobs.Manager { return r.jobManager.Load() }

func (r *Runtime) recordJobCompletion(v jobs.Snapshot) {
	result, _ := json.Marshal(v)
	// Summary identity is independent of inspection customization.
	args, _ := json.Marshal(map[string]string{"label": v.Label})
	md := render.Tool(v.Kind, args, result)
	md.Detail = r.JobDetail(v.ID, "")
	r.orderMu.Lock()
	sessionID := r.Current()
	entry, e := r.Store.Append(sessionID, "", v.Owner, "status", "", false, map[string]any{"type": "job_completion", "job": v, "markdown": md})
	// Child assignments and asides have their own result delivery. Cleanup
	// retains diagnostics without scheduling another model turn.
	if e == nil && v.CancellationReason != "runtime_cleanup" && v.Kind != "subagent" && v.Kind != "btw" && r.ctx.Err() == nil {
		e = r.queueActorNotificationLocked(v.Owner, jobExitContent(v))
		if seen := r.actorOutputLocked(v.Owner); e == nil && seen != nil {
			seen.rememberExit(v)
		}
	}
	r.completeAwaitJobLocked(v)
	r.orderMu.Unlock()
	if e != nil {
		r.emit(Event{Kind: "status", Text: "Job completion history failed: " + e.Error(), SessionID: sessionID})
		return
	}
	r.emit(Event{Kind: "job", Text: md.Summary, EntryID: entry, SessionID: sessionID, Actor: v.Owner})
	if v.Kind == "btw" && v.Status != "cancelled" {
		r.emit(Event{Kind: "btw_result", Text: md.Detail, EntryID: entry, SessionID: sessionID})
	}
}
