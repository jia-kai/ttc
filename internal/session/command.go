package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"ttc/internal/history"
)

// Command executes a standalone command before Coordinator.Start. Help is
// read-only and available in either mode. Use Coordinator.Submit for commands
// on a running coordinator.
func (r *Runtime) Command(text string) (string, error) {
	if strings.TrimSpace(text) == "/help" {
		return Help(), nil
	}
	finish, err := r.coordinator.beginStandalone()
	if err != nil {
		return "", err
	}
	defer finish()
	return r.runCommand(text)
}

func (r *Runtime) runCommand(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "/help" {
		return Help(), nil
	}
	r.runMu.Lock()
	defer r.runMu.Unlock()
	if err := r.coordinator.checkOpen(); err != nil {
		return "", err
	}
	finish := r.coordinator.enterMain()
	defer finish()
	parts := strings.SplitN(text, " ", 2)
	switch parts[0] {
	case "/new", "/clear", "/load", "/undo", "/redo", "/branch":
		defer func() { r.refreshLoadedActivity(r.ctx, time.Now()) }()
	}
	switch parts[0] {
	case "/undo", "/redo", "/branch", "/compact", "/force-compact":
		if err := r.checkContext(true); err != nil {
			return "", err
		}
	}
	arg := ""
	if len(parts) == 2 {
		arg = strings.TrimSpace(parts[1])
	}
	r.mu.Lock()
	persisted := r.persisted
	r.mu.Unlock()
	if !persisted {
		switch parts[0] {
		case "/undo", "/redo", "/branch", "/compact", "/force-compact", "/export", "/rename":
			return "", errors.New("session is empty; send a message first")
		}
	}
	switch parts[0] {
	case "/new", "/clear":
		r.stopLiveWork()
		r.mu.Lock()
		r.current = history.NewID("session")
		r.persisted = false
		r.mainPrefix.Reset()
		if parts[0] == "/new" {
			// Workers have joined, so no response from the old run can arrive
			// after its counters are cleared. Other session changes keep totals.
			r.totals = UsageTotals{}
		}
		r.mu.Unlock()
		r.resetLiveWork()
		r.replaceAccounting(preparedAccounting{})
		return "New session · " + r.Current(), nil
	case "/load":
		v, err := r.load(arg)
		if err != nil {
			return "", err
		}
		return "Loaded · " + v.Name, nil
	case "/undo", "/redo":
		r.stopLiveWork()
		r.resetLiveWork()
		r.replaceAccounting(preparedAccounting{})
		var target history.RestorePlan
		var e error
		if parts[0] == "/undo" {
			target, e = r.Store.PlanUndo(r.Current())
		} else {
			target, e = r.Store.PlanRedo(r.Current())
		}
		if e != nil {
			return "", e
		}
		e = r.Workspace.Restore(r.ctx, target)
		if e == nil {
			r.resetMainPrefix()
		}
		return strings.TrimPrefix(parts[0], "/") + " completed", e
	case "/branch":
		id, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || id < 0 {
			return "", errors.New("usage: /branch <entry-ID>")
		}
		return "", r.restoreBranch(id)
	case "/export":
		if arg == "" {
			return "", errors.New("usage: /export <new-path>")
		}
		return "Exported · " + arg, r.Store.Export(r.Current(), arg)
	case "/rename":
		if arg == "" {
			return "", errors.New("usage: /rename <title>")
		}
		sessionID := r.Current()
		if err := r.Store.RenameSession(sessionID, arg); err != nil {
			return "", err
		}
		r.emit(Event{Kind: "session_name", Text: arg, SessionID: sessionID})
		return "", nil
	case "/sessions":
		list, e := r.Store.Sessions(r.Workspace.Root)
		if e != nil {
			return "", e
		}
		var b strings.Builder
		for _, v := range list {
			fmt.Fprintf(&b, "%s · %s · read_only=%t\n", v.ID, v.Name, v.ReadOnly)
		}
		return b.String(), nil
	case "/history":
		tree, err := r.History()
		if err != nil {
			return "", err
		}
		b, err := json.MarshalIndent(tree, "", "  ")
		return string(b), err
	case "/jobs":
		b, err := json.MarshalIndent(r.jobs().ListPreviews("main"), "", "  ")
		return string(b), err
	case "/timers":
		b, _ := json.MarshalIndent(r.timers.list(), "", "  ")
		return string(b), nil
	case "/compact", "/force-compact":
		return r.compact(arg, parts[0] == "/force-compact")
	default:
		return "", fmt.Errorf("unknown command %s", parts[0])
	}
}
