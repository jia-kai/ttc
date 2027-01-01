package session

import (
	"errors"

	"ttc/internal/history"
)

// History snapshots all immutable branches of the current conversation. Blank,
// archived and invalid contexts remain inspectable without starting inference.
func (r *Runtime) History() (history.BranchTree, error) {
	r.mu.Lock()
	id, persisted := r.current, r.persisted
	r.mu.Unlock()
	if !persisted {
		return history.BranchTree{SessionID: id, Name: "New session", Nodes: []history.BranchNode{{Label: "Start of session", Reason: "empty session"}}}, nil
	}
	return r.Store.HistoryTree(r.ctx, id)
}

// restoreHistory preflights without disturbing live work. Joined completions
// can change history, so replan before applying file effects. After teardown
// always rebuild from the selected tip, even when the restore was rejected.
// runCommand owns foreground exclusion throughout.
func (r *Runtime) restoreHistory(plan func(string) (history.RestorePlan, error)) error {
	id := r.Current()
	if _, err := plan(id); err != nil {
		return err
	}
	r.stopLiveWork()
	r.resetLiveWork()
	target, err := plan(id)
	if err == nil {
		err = r.Workspace.Restore(r.ctx, target)
	}
	if err == nil {
		r.resetMainPrefix()
		r.replaceAccounting(preparedAccounting{})
	}
	_, cursor, cursorErr := r.restoreConversation(r.ctx, id, "main", 0)
	r.mainContext = cursor
	return errors.Join(err, cursorErr, r.restoreAgents())
}
