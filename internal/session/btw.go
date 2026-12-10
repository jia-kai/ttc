package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"ttc/internal/history"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/render"
)

const btwInstruction = prompts.Btw

// startBTW launches a read-only aside without interrupting the main turn. It may
// overlap a turn, but the coordinator fences admission against session changes.
// Context and model selection freeze at admission. A blank session is rejected;
// session changes and exit cancel and join the task through the job supervisor.
// Human requests reach this method through asynchronous coordinator admission.
func (r *Runtime) startBTW(question string) (string, error) {
	if err := r.checkContext(false); err != nil {
		return "", err
	}
	// Use the child lifecycle lock order. Admission may wait for a handoff, but
	// never blocks the frontend event loop or holds a lock needed by publication.
	r.coordinator.childMu.Lock()
	defer r.coordinator.childMu.Unlock()
	r.routeMu.RLock()
	defer r.routeMu.RUnlock()
	question = strings.TrimSpace(question)
	if question == "" || len(question) > 4096 || !utf8.ValidString(question) || strings.ContainsRune(question, 0) {
		return "", errors.New("/btw requires a UTF-8 question of 1–4096 bytes without NUL")
	}
	r.mu.Lock()
	persisted, active := r.persisted, r.activeCancel != nil
	input, turn := r.mainInput, r.prefixTurn
	selection := r.selection
	prefixSession, prefixTip := r.prefixSession, r.prefixTip
	sessionID := r.current
	r.mu.Unlock()
	if !persisted {
		return "", errors.New("session is empty; send a message before /btw")
	}
	saved, err := r.Store.Session(sessionID)
	if err != nil {
		return "", err
	}
	if saved.ReadOnly {
		return "", errors.New("session is read-only; load a writable session before /btw")
	}
	if saved.CompactionError != "" {
		return "", errors.New("session unusable after compaction; load or start another session before /btw")
	}
	if saved.RedoTip != 0 {
		return "", errors.New("redo is pending; use /redo before /btw, or submit a new turn to start a history branch")
	}
	if active && input.Messages == nil {
		return "", errors.New("main request is still preparing; retry /btw once it starts")
	}
	if !active {
		messages, err := r.Store.Messages(sessionID)
		if err != nil {
			return "", err
		}
		if input.Messages == nil {
			input = r.mainModelInput(selection, messages)
		} else {
			input.Selection, input.Messages = selection, messages
			input.OutputTokens = selection.Model.Budget.OutputAllowance
		}
		prefixSession, prefixTip = sessionID, saved.EntryTip
		turn = "" // Idle asides belong to the session, not a completed turn.
	}
	actor := "main/" + history.NewID("btw")
	// Fork the canonical input, not main's native preparation. The aside
	// has its own identity and starts an independent live wire prefix;
	// execution capabilities are separate from the inherited schemas.
	input.ConversationID = actor
	input.Prefix = nil
	input.Prepared = nil
	input.Messages = append([]llm.Message(nil), input.Messages...)
	tools := r.Tools
	label := []rune(strings.Join(strings.Fields(render.Clean(question)), " "))
	if len(label) > 64 {
		label = append(label[:63], '…')
	}
	task := childTask{actor: actor, turn: turn, prompt: question, input: input, tools: tools, aside: true}
	count := len(r.coordinator.children)
	manager := r.jobs()
	for _, v := range manager.Live() {
		if v.Kind == "btw" {
			count++
		}
	}
	if count >= maxChildSlots {
		return "", fmt.Errorf("all %d child slots are occupied; close an idle child with job_stop or wait for a running aside to finish", maxChildSlots)
	}
	if err := r.Store.RecordActorPrefix(sessionID, turn, actor, prefixSession, prefixTip); err != nil {
		return "", err
	}
	execution := r.coordinator.executions.begin(actor, "btw", "", r.Generation())
	id, err := manager.StartTask(task.actor, jobs.TaskOptions{
		Kind: "btw", Label: string(label), Background: true,
		Inspector: btwInspector,
	}, func(ctx context.Context, stdout, stderr io.Writer) (jobs.TaskResult, error) {
		return jobs.TaskResult{}, r.runChild(ctx, task, stdout, stderr)
	})
	if err != nil {
		r.coordinator.executions.finish(execution.ID)
	}
	return id, err
}

// btwInspector keeps the answer as Markdown and diagnostics as bounded literal
// feedback. Acquisition, common job metadata and omission notices stay shared.
func btwInspector(v jobs.Snapshot) jobs.InspectionSpec {
	return jobs.InspectionSpec{
		Title: "/btw · " + v.Label,
		Streams: []jobs.InspectionStream{
			{Name: "stdout", LimitBytes: 65536, Markdown: true},
			{Name: "stderr", Heading: "Tool feedback", LimitBytes: 65536},
		},
	}
}
