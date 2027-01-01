package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"ttc/internal/history"
	"ttc/internal/llm"
)

// preparedSession contains activation state derived from validated history.
// Store.Load freezes the source boundary before restoring the main prefix.
// Installing it needs no storage I/O; joining old
// work can still publish source-owned completions.
type preparedSession struct {
	agents      []history.AgentRecord
	session     history.Session
	selection   llm.Selection
	notices     runtimeNoticeBacklog
	accounting  preparedAccounting
	switchEntry int64
	switchText  string
}

// sessionOpenMode distinguishes runtime attachment from an explicit independent
// continuation. It describes ownership, not how history is physically stored.
type sessionOpenMode uint8

const (
	attachSession sessionOpenMode = iota
	forkSession
)

// prepareSession either attaches an already persisted target (New's contract),
// or forks an explicit load. All fallible operations precede live teardown.
func (r *Runtime) prepareSession(id string, mode sessionOpenMode) (preparedSession, error) {
	v, err := r.Store.Session(id)
	if err != nil {
		return preparedSession{}, err
	}
	if v.WorkspaceID != "" {
		path, err := r.Store.WorkspacePath(r.ctx, v.WorkspaceID)
		if err != nil {
			return preparedSession{}, err
		}
		if path != r.Workspace.Root {
			return preparedSession{}, errors.New("session belongs to another workspace")
		}
	}
	if mode == forkSession {
		v, err = r.Store.Load(id)
		if err != nil {
			return preparedSession{}, err
		}
	}
	target := preparedSession{session: v, selection: r.CurrentSelection()}
	target.agents, err = r.Store.AgentRecords(r.ctx, v.EntryTip)
	if err != nil {
		return preparedSession{}, fmt.Errorf("load agent directory: %w", err)
	}
	if v.ReadOnly {
		target.selection = v.Model
	}
	pending, err := r.Store.PendingRecoveryNotifications(r.ctx, v.ID)
	if err != nil {
		return preparedSession{}, fmt.Errorf("read recovered notifications: %w", err)
	}
	for _, event := range pending {
		var kind noticeKind
		if err := json.Unmarshal(event.Body, &kind); err != nil {
			return preparedSession{}, fmt.Errorf("read recovered notification: %w", err)
		}
		if err := target.notices.enqueue(event.EventSeq, kind); err != nil {
			return preparedSession{}, fmt.Errorf("queue recovered notification: %w", err)
		}
	}
	target.accounting, err = r.prepareAccounting(v.ID, target.selection)
	if err != nil {
		return preparedSession{}, err
	}
	if mode == forkSession && !v.ReadOnly && (v.Model.Provider != target.selection.Provider || v.Model.Model.ID != target.selection.Model.ID || v.Model.Variant != target.selection.Variant) {
		target.switchText = fmt.Sprintf("Model switched · %s · %s", target.selection.Model.ID, target.selection.Variant)
		target.switchEntry, err = r.Store.SwitchModel(v.ID, "", v.Model, target.selection, target.switchText)
		if err != nil {
			return preparedSession{}, err
		}
	}
	if err := r.Store.RefreshLoadedActivity(r.ctx, time.Now(), v.ID); err != nil {
		return preparedSession{}, err
	}
	return target, nil
}

func (r *Runtime) stopLiveWork() {
	r.stopNaming()
	r.jobs().Close()
	r.timers.close()
}

func (r *Runtime) activateSession(target preparedSession) {
	r.stopLiveWork()
	r.resetLiveWork()
	r.installSession(target)
	if target.switchEntry != 0 {
		r.emit(Event{Kind: "status", Text: target.switchText, EntryID: target.switchEntry, SessionID: target.session.ID})
	}
}

// installSession is shared by initial attachment and an explicit activation.
// Its caller owns foreground exclusion and has already initialized live work.
func (r *Runtime) installSession(target preparedSession) {
	r.bindJobSequence(r.jobs(), target.session.ID)
	r.mu.Lock()
	r.current = target.session.ID
	r.mainCacheKey = target.accounting.cacheKey
	r.persisted = true
	r.selection = target.selection
	r.firstAfterLoad = !target.session.ReadOnly
	r.mainContext = target.accounting.cursor
	r.mainPrefix = target.accounting.prefix
	r.mu.Unlock()
	r.replaceAccounting(target.accounting)
	r.orderMu.Lock()
	r.notifications = target.notices
	r.orderMu.Unlock()
	r.installAgents(target.agents)
}

// Load activates a stored conversation in standalone mode, forking writable
// sessions and attaching archived ones. Use StartupOptions.LoadSession for CLI
// startup or submit /load to a running coordinator. Failed preparation leaves
// the current runtime unchanged.
func (r *Runtime) Load(id string) error {
	finish, err := r.coordinator.beginStandalone()
	if err != nil {
		return err
	}
	defer finish()
	r.runMu.Lock()
	defer r.runMu.Unlock()
	if err := r.coordinator.checkOpen(); err != nil {
		return err
	}
	_, err = r.load(id)
	return err
}

func (r *Runtime) load(id string) (history.Session, error) {
	target, err := r.prepareSession(id, forkSession)
	if err != nil {
		return history.Session{}, err
	}
	r.activateSession(target)
	return target.session, nil
}
