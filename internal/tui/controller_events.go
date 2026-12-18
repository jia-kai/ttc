package tui

import (
	"fmt"
	"strings"
	"time"

	"ttc/internal/llm"
	"ttc/internal/render"
	"ttc/internal/session"

	"github.com/gdamore/tcell/v3"
)

func (c *frontendController) prepare() (bool, error) {
	if generation := c.frontend.Runtime.Generation(); generation != c.generation {
		if c.cancelAttachment != nil {
			// Keep ownership until the event loop drains completion; a replacement
			// cannot race the canceled worker or its shutdown join.
			c.cancelAttachment()
		}
		c.generation = generation
		c.activity = turnActivity{}
		c.question = nil
		c.retainedQuestion = nil
		c.deferredQuestionID = ""
		c.questionReopenRequest = 0
		c.composerQuestionID = ""
		c.questionRow = -1
	}
	c.syncQuestionState(c.frontend.Runtime.PendingQuestion())
	if !c.frontend.Plain && !c.fullscreen && !c.editing && !c.draft.pasting && c.modal.empty() && c.question == nil && len(c.pendingBTW) > 0 {
		event := c.pendingBTW[0]
		c.pendingBTW = c.pendingBTW[1:]
		if event.Generation == c.frontend.Runtime.Generation() {
			c.modal.generation = event.Generation
			c.modal.window = &Window{Title: "/btw · read-only answer", Text: event.Text, Markdown: true}
		}
	}
	if c.deferredQuestionID != "" && !c.fullscreen && !c.editing && !c.draft.pasting && c.modal.empty() {
		id := c.deferredQuestionID
		c.deferredQuestionID = ""
		if form := c.frontend.Runtime.PendingQuestion(); form != nil && form.ID == id && !form.Dismissed {
			c.showQuestion(form)
		}
	}
	if c.ended {
		return true, nil
	}
	c.draft.completion = nil
	if c.screen != nil && c.modal.empty() && c.question == nil && !c.fullscreen && !c.editing {
		q, active := completionAt(c.draft, c.frontend.Runtime.Workspace.Root, c.generation)
		if q != c.completion.result.query {
			c.completion.reset(q, false, c.completer)
		}
		if active && !c.completion.dismissed {
			c.draft.completion = c.completion
		}
	} else if c.completion != nil && !c.completion.dismissed && c.completion.result.query.marker != 0 {
		c.completion.reset(completionQuery{}, false, c.completer)
	}
	return false, nil
}

func (c *frontendController) handleRenderResult(result renderReply) {
	if result.source {
		if c.modal.loading != nil && c.modal.loading.key == result.key && c.modal.loading.generation == c.frontend.Runtime.Generation() {
			load := c.modal.loading
			load.cancel()
			if result.err != nil {
				c.modal.window.Text = "Image preview failed: " + result.err.Error()
			} else {
				c.modal.preview = newImagePreview(load.source, result.pixels, load.entryID > 0 && c.frontend.Runtime.ImageClickPending(load.source.id), c.renderer.cellWidth, c.renderer.cellHeight)
				c.attributeWindow(&c.modal.preview.Window, load.actor)
				if load.entryID > 0 {
					inspection, err := c.history.ReadInspection(c.ctx, load.entryID)
					c.modal.preview.detailText = inspection.Text
					if err != nil {
						c.modal.preview.detailText = "Inspection failed: " + err.Error()
					} else {
						c.modal.preview.Window.offerToolModelText(load.entryID, inspection.Kind)
					}
				}
				c.modal.window = &c.modal.preview.Window
			}
			c.modal.loading = nil
		}
	} else {
		if c.renderer.accept(result) {
			c.view.invalidate()
			failure := result.err
			if result.backend == "" {
				failure = c.renderer.ready[result.key].err
			}
			if failure != nil {
				c.view.append(line{text: "Warning: math/image rendering failed: " + render.Clean(failure.Error()), system: true})
			}
		}
	}
}

func (c *frontendController) handleAttachmentResult(result attachmentResult) {
	c.attaching = false
	if c.cancelAttachment == nil {
		return // Ctrl+C discarded this snapshot, even if it had already finished.
	}
	c.cancelAttachment()
	c.cancelAttachment = nil
	if result.generation == c.frontend.Runtime.Generation() {
		if result.err != nil {
			c.add("Attachment failed: "+result.err.Error(), 0)
		} else {
			c.attachments = append(c.attachments, result.attachment)
			c.add("Attached · "+result.attachment.Path, 0)
		}
	}
}

func (c *frontendController) handleEditorResult(result operationResult) error {
	c.editing = false
	if err := c.screen.Resume(); err != nil {
		return fmt.Errorf("resume terminal after editor: %w", err)
	}
	c.editorSuspended = false
	c.screen.EnablePaste()
	c.screen.SetCursorStyle(tcell.CursorStyleBlinkingBar)
	if c.fullscreen {
		c.screen.DisableMouse()
	} else {
		c.screen.EnableMouse(tcell.MouseButtonEvents)
	}
	c.screen.Sync()
	c.dirty = true
	c.applyEditorResult(result)
	c.applyEditorResult = nil
	if c.editorRestore != "" {
		c.recallInput(joinDraft(c.draft.text, c.editorRestore))
		c.editorRestore = ""
	}
	return nil
}

func (c *frontendController) handleUpdate(update session.Update) error {
	if update.Drained {
		c.ended = true
	}
	if state := update.State; state != nil {
		if state.Generation != c.frontend.Runtime.Generation() {
			return nil
		}
		if state.OperationID != c.operationID {
			c.activity = turnActivity{}
			c.started = time.Now()
		}
		c.operationID = state.OperationID
		c.busy, c.commandBusy = state.Busy, state.CommandBusy
		c.notificationPaused = state.NotificationPaused
	}
	if event := update.Event; event != nil {
		return c.handleRuntimeEvent(*event)
	}
	if result := update.Result; result != nil {
		if result.RequestID == c.plainGateRequest {
			c.plainGateRequest = 0
		}
		if result.Kind == session.RequestCancelSteer {
			c.recallingSteer = false
		}
		if result.Restored != nil {
			c.restoreInput(*result.Restored)
			if result.Kind == session.RequestCancelSteer && !c.frontend.Plain {
				c.add("Cancelled pending input · restored to composer", 0)
			}
		}
		if result.Foreground {
			if c.operationID != 0 && result.OperationID != c.operationID {
				return nil
			}
			return c.handleOperationResult(operationResult{completion: result.Completion, text: result.Text, command: result.Command, markdown: result.Markdown, err: result.Err})
		}
		if result.Kind == session.RequestLogin {
			c.frontend.Models = nil
			if result.Err == nil {
				c.frontend.Models = result.Models
			}
		}
		if result.Kind == session.RequestEasyModel && c.modal.menu != nil {
			c.modal.menu.easy = c.frontend.Runtime.EasyModelChoice()
			c.modal.menu.update()
		}
		if result.Kind == session.RequestReopenQuestion && result.RequestID == c.questionReopenRequest {
			c.questionReopenRequest = 0
			if result.Err == nil && result.Generation == c.frontend.Runtime.Generation() {
				form := c.frontend.Runtime.PendingQuestion()
				c.syncQuestionState(form)
				if form != nil && !form.Dismissed {
					if !c.modal.empty() || c.draft.pasting || c.fullscreen || c.editing {
						c.deferredQuestionID = form.ID
					} else {
						c.showQuestion(form)
					}
				}
			}
		}
		if result.Err != nil {
			c.add("Error: "+result.Err.Error(), 0)
		} else if result.Text != "" {
			c.add(result.Text, 0)
		}
	}
	return nil
}

func (c *frontendController) handleOperationResult(result operationResult) error {
	c.activity = turnActivity{}
	if c.modal.generation != 0 && c.modal.generation != c.frontend.Runtime.Generation() {
		c.modal.clear()
	}
	if end := result.completion; end != nil {
		if err := c.handleRuntimeEvent(session.Event{Kind: "status", Generation: end.Generation, SessionID: end.SessionID, EntryID: end.EntryID, Text: end.Text}); err != nil {
			return err
		}
	}
	compaction := result.command == "/compact" || result.command == "/force-compact"
	if result.err != nil {
		c.add("Error: "+result.err.Error(), 0)
		if result.command == "" || compaction {
			c.add("Auto-wake paused after failure/interruption; pending notifications remain queued. Send a prompt, successfully /compact, /force-compact or /load, or change session/model to resume.", 0)
		}
	} else if result.command != "" {
		// Compaction already replayed its frozen cut in publication order.
		if !compaction {
			c.replayCurrent()
		}
		switch result.command {
		case "/new", "/clear", "/load", "/branch", "/undo", "/redo":
			c.syncFrame = true
		}
		if c.frontend.Plain {
			c.add(result.text, 0)
		} else {
			switch result.command {
			case "/jobs", "/timers", "/compact", "/force-compact":
				if c.modal.empty() {
					c.modal.window = &Window{Title: "Command result", Text: result.text, Markdown: result.markdown}
				}
			case "/load", "/branch":
				// The loaded conversation is the success feedback.
			default:
				c.add(result.text, 0)
			}
		}
	}
	c.focused = len(c.view.lines) - 1
	return nil
}

func (c *frontendController) handleRuntimeEvent(event session.Event) error {
	if event.Kind == session.EventModelResult {
		// The quota is account-wide, independent of the active session and actor.
		c.quota.request(c.ctx, time.Now())
		return nil
	}
	if event.Generation != c.frontend.Runtime.Generation() || event.Kind != "btw_result" && event.SessionID != "" && event.SessionID != c.frontend.Runtime.Current() {
		return nil
	}
	c.activity.observe(event, time.Now())
	switch event.Kind {
	case "stream_item":
		if event.StreamItem == nil || event.StreamItem.ID <= 0 {
			return fmt.Errorf("stream_item event is missing its saved item identity")
		}
		c.publishStream(*event.StreamItem)
	case "continuation":
		// Rebuild the committed history before rendering subsequent coding
		// events. Compaction keeps drafts, pending steers and live dialogs.
		if event.Continuation == nil || event.Continuation.Source.Tip <= 0 || event.Continuation.Source.SessionID != event.SessionID {
			return fmt.Errorf("invalid continuation replay source")
		}
		c.replay(event.Continuation.Source)
		if c.frontend.Plain && !event.Continuation.Manual {
			fmt.Fprintln(c.frontend.Output, render.Clean(event.Continuation.Text))
		}
	case "btw_result":
		if c.frontend.Plain {
			fmt.Fprintln(c.frontend.Output, render.Clean(event.Text))
		} else {
			// Older answers remain inspectable in history if the user keeps
			// a dialog open while launching many independent asides.
			if len(c.pendingBTW) == 16 {
				c.pendingBTW = c.pendingBTW[1:]
			}
			c.pendingBTW = append(c.pendingBTW, event)
		}
	case "usage":
		return nil
	case "session_name":
		saved, err := c.frontend.Runtime.CurrentSession()
		if err != nil {
			c.add("Session metadata failed: "+err.Error(), 0)
		} else {
			c.sidebar.sessionName = saved.Name
		}
		return nil
	case "tool_pending":
		c.addActor(line{text: event.Text, id: event.EntryID, action: actionExecution, inspectID: event.EntryID, callID: event.CallID, awaiting: true, system: true}, event.Actor)
	case "tool_progress":
		if index, ok := c.view.calls[event.CallID]; ok && c.view.lines[index].awaiting {
			item := c.view.lines[index]
			item.text = event.Text
			c.view.replace(index, item)
		}
	case "tool_stream_end":
		for key, index := range c.view.calls {
			if strings.HasPrefix(key, event.PendingKey) && c.view.lines[index].awaiting {
				item := c.view.lines[index]
				item.awaiting = false
				item.text = strings.Replace(item.text, "awaiting ", "Tool "+event.Text+" · ", 1)
				c.view.replace(index, item)
			}
		}
	case "image":
		if c.renderer != nil && event.Image != nil {
			if index, ok := c.view.calls[event.CallID]; ok {
				item := c.view.lines[index]
				item.image = event.Image
				c.view.replace(index, item)
			} else {
				c.view.append(c.attribute(line{text: "**image_show** · " + render.Inline(event.Image.Path), callID: event.CallID, markdown: true, brief: true, image: event.Image}, event.Actor))
			}
		}
	case "tool_update", "tool":
		item := c.attribute(line{text: event.Text, id: event.EntryID, action: actionExecution, inspectID: event.EntryID, callID: event.CallID, jobID: event.JobID, detail: event.Detail, markdown: true, brief: true, complete: event.Kind == "tool"}, event.Actor)
		if !c.view.publish(item, event.PendingKey, false) {
			break
		}
		if c.frontend.Plain {
			brief, err := render.TerminalBriefing(event.Text, 500, false)
			if err != nil {
				return fmt.Errorf("render tool briefing: %w", err)
			}
			fmt.Fprintln(c.frontend.Output, c.plainActor(event.Actor, brief))
		}
		if c.modal.window != nil && c.modal.window.CallID != "" && (c.modal.window.CallID == event.CallID || c.modal.window.CallID == event.PendingKey) {
			c.modal.window.CallID = event.CallID
			if event.Kind == "tool" {
				c.inspectExecution(event.EntryID)
			} else {
				c.modal.window.JobID, c.modal.window.Detail = event.JobID, event.Detail
				if c.modal.window.JobID == "" {
					c.modal.window.Text = event.Detail
				}
			}
		}
	case "job":
		c.view.append(c.attribute(line{text: event.Text, id: event.EntryID, action: actionExecution, inspectID: event.EntryID, markdown: true, brief: true}, event.Actor))
		if c.frontend.Plain {
			brief, err := render.TerminalBriefing(event.Text, 500, false)
			if err != nil {
				return fmt.Errorf("render job briefing: %w", err)
			}
			fmt.Fprintln(c.frontend.Output, c.plainActor(event.Actor, brief))
		}
	case "delta":
		item := directMessageLine(line{}, llm.Message{Type: llm.TypeAssistant, Content: event.Text, RequestID: event.RequestID}, nil)
		item.complete, item.markdown = false, false
		item = c.attribute(item, event.Actor)
		if c.view.publish(item, "", true) && c.frontend.Plain {
			if !item.compactResponse {
				fmt.Fprint(c.frontend.Output, event.Text)
			}
		}
	case "assistant":
		item := c.attribute(directMessageLine(line{id: event.EntryID}, llm.Message{Type: llm.TypeAssistant, Content: event.Text, RequestID: event.RequestID}, nil), event.Actor)
		index, streamed := c.view.requests[event.RequestID]
		streamed = streamed && !c.view.lines[index].complete
		if !c.view.publish(item, "", false) {
			break
		}
		if c.frontend.Plain {
			if item.compactResponse {
				fmt.Fprintln(c.frontend.Output, render.SubagentResponse(event.Actor, c.nameForActor(event.Actor), item.speaker, event.Text, 500, false))
			} else if streamed {
				fmt.Fprintln(c.frontend.Output)
			} else {
				fmt.Fprintln(c.frontend.Output, c.plainActor(event.Actor, item.speaker+" · "+event.Text))
			}
		}
		for _, output := range event.OutputItems {
			c.addActor(streamLine(output), output.Actor)
		}
		if c.graphicsWarning != "" {
			hasMath := false
			render.Math(event.Text, func(tex string, block bool) string { hasMath = true; return tex })
			if hasMath {
				c.view.append(line{text: "Warning: " + c.graphicsWarning, system: true})
				c.graphicsWarning = ""
			}
		}
	case "question":
		if event.Question == nil {
			return fmt.Errorf("question event is missing its form")
		}
		form := c.frontend.Runtime.PendingQuestion()
		c.syncQuestionState(form)
		if form == nil || form.ID != event.Question.ID {
			break // Ignore stale publication; tool intents remain inspectable.
		}
		if c.frontend.Plain {
			fmt.Fprintln(c.frontend.Output, render.Clean(event.Text))
		}
		if !c.frontend.Plain && !form.Dismissed && c.question == nil && form.ID != c.composerQuestionID {
			if !c.modal.empty() || c.draft.pasting || c.fullscreen || c.editing {
				c.deferredQuestionID = form.ID
			} else {
				c.showQuestion(form)
			}
		}
	case "question_closed":
		// Runtime state may already contain the next round. A delayed
		// closure must not clear that round's activity or dialog.
		c.syncQuestionState(c.frontend.Runtime.PendingQuestion())
	case "awaiting":
		c.addActor(line{text: event.Text, id: event.EntryID, system: true}, event.Actor)
	case "status", "wake", "resumed":
		c.addActor(line{text: event.Text, id: event.EntryID, system: true}, event.Actor)
	default:
		if event.Kind == "message" && event.MessageType.IsContextSnapshot() {
			return nil
		}
		item := line{text: event.Text, id: event.EntryID, actor: event.Actor}
		if event.Kind == "message" {
			item = directMessageLine(item, llm.Message{Type: event.MessageType, Content: event.Text, InputSource: event.InputSource, InputTimeMS: event.InputTimeMS}, event.ChildCompletion)
		}
		item = c.attribute(item, item.actor)
		c.view.append(item)
		if c.frontend.Plain {
			if item.compactResponse {
				fmt.Fprintln(c.frontend.Output, render.SubagentResponse(item.actor, item.subagentName, item.speaker, item.text, 500, false))
			} else {
				fmt.Fprintln(c.frontend.Output, c.plainActor(item.actor, item.text))
			}
		}
	}
	c.focused = len(c.view.lines) - 1
	return nil
}

const (
	frontendBatchEvents = 2048
	frontendBatchTime   = 4 * time.Millisecond
)

// receive waits for one event, then coalesces ready terminal/runtime work only
// during bracketed paste. Ordinary keys retain a prepare/draw between events
// (notably completion and modal updates). Other sources return to the full
// select after at most one bounded batch, even under continuous paste input.
func (c *frontendController) receive() (next frontendSubmission, stop bool, err error) {
	c.batchingEvents = true
	defer func() {
		c.flushPaste()
		c.batchingEvents = false
	}()
	next, stop, err = c.receiveOne()
	if stop || err != nil || next.ready {
		return next, stop, err
	}
	if !c.paste.active {
		return next, false, nil
	}
	// A short bounded window also coalesces decoder bursts separated by tiny
	// scheduling gaps, rather than drawing once per drained terminal buffer.
	deadline := time.Now().Add(frontendBatchTime)
	timer := time.NewTimer(frontendBatchTime)
	defer timer.Stop()
	for count := 1; c.paste.active && count < frontendBatchEvents && time.Now().Before(deadline); count++ {
		select {
		case <-c.ctx.Done():
			return c.receiveCanceled()
		case ev, ok := <-c.keys:
			next, err = c.receiveScreenEvent(ev, ok)
		case update := <-c.updates:
			c.flushPaste()
			err = c.handleUpdate(update)
		case <-timer.C:
			return next, false, nil
		}
		if err != nil || next.ready {
			return next, false, err
		}
	}
	return next, false, nil
}

func (c *frontendController) receiveCanceled() (frontendSubmission, bool, error) {
	c.coordinator.Close()
	return frontendSubmission{}, true, c.ctx.Err()
}

func (c *frontendController) receiveScreenEvent(ev tcell.Event, ok bool) (frontendSubmission, error) {
	if !ok {
		c.keys = nil
		return frontendSubmission{}, nil
	}
	if failure, ok := ev.(*tcell.EventError); ok {
		return frontendSubmission{}, fmt.Errorf("terminal input: %w", failure)
	}
	if c.editing {
		return frontendSubmission{}, nil
	}
	c.dirty = true
	return c.handleScreenEvent(ev), nil
}

func (c *frontendController) receiveOne() (next frontendSubmission, stop bool, err error) {
	var plainInputs <-chan input = c.inputs
	if c.plainGateRequest != 0 {
		plainInputs = nil
	}
	select {
	case <-c.ctx.Done():
		return c.receiveCanceled()
	case _, ok := <-c.graphicsActivation:
		if !ok {
			c.graphicsActivation = nil
			c.add("Warning: tmux image recovery observer stopped.", 0)
			return next, false, nil
		}
		refreshTerminalGraphics(c.screen, c.g, c.editorSuspended)
		if !c.editorSuspended {
			c.dirty = true
		}
	case update, ok := <-c.modelUpdates:
		if !ok {
			c.modelUpdates = nil
			return next, false, nil
		}
		if update.Err != nil {
			c.add("Warning: model catalog refresh failed; retaining cached catalog: "+update.Err.Error(), 0)
		} else {
			// Replace rather than mutate: an open menu owns the old snapshot.
			// Runtime selection (including in-flight metadata) changes only on
			// an explicit selectModel request, never on refresh delivery.
			c.frontend.Models = update.Models
		}
	case result := <-c.renderResults:
		c.handleRenderResult(result)
	case result := <-c.completer.results:
		if menu := c.draft.completion; menu != nil {
			menu.receive(result)
		}
	case result := <-c.attachmentDone:
		c.handleAttachmentResult(result)
	case result := <-c.editorDone:
		if err := c.handleEditorResult(result); err != nil {
			return next, false, err
		}
	case update := <-c.updates:
		if err := c.handleUpdate(update); err != nil {
			return next, false, err
		}
	case v := <-plainInputs:
		next.text = v.text
		next.generation, next.operationID = c.observedGeneration, c.observedOperationID
		next.ready = true
	case ev, ok := <-c.keys:
		next, err = c.receiveScreenEvent(ev, ok)
		return next, false, err
	case v := <-c.workspaceUpdates:
		c.sidebar.workspace = v
	case result := <-c.quota.done:
		c.quota.finish(result)
		if summary := result.summary; summary != "" && summary != c.sidebar.quota {
			c.sidebar.quota = summary
			c.dirty = c.dirty || c.sidebar.overlay
		}
	case <-c.ticker.C:
		c.quota.start(c.ctx, time.Now())
	}
	return next, false, nil
}
