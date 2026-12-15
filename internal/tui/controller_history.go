package tui

import (
	"fmt"
	"strings"
	"time"
	"ttc/internal/history"
	"ttc/internal/render"
	"ttc/internal/session"
)

func (c *frontendController) add(text string, id int64) {
	c.view.append(line{text: text, id: id})
	if c.frontend.Plain {
		fmt.Fprintln(c.frontend.Output, render.Clean(text))
	}
}

func (c *frontendController) nameForActor(actor string) string {
	if actor == "" || actor == "main" {
		return ""
	}
	if name, found := c.names[actor]; found {
		return name
	}
	loaded, err := c.history.SubagentNames(c.ctx, c.frontend.Runtime.Current())
	if err != nil {
		c.add("Subagent names failed: "+err.Error(), 0)
	}
	for id, name := range loaded {
		c.names[id] = name
	}
	name := c.names[actor]
	c.names[actor] = name // Cache unnamed asides too; never query per chunk or frame.
	return name
}

func (c *frontendController) attribute(item line, actor string) line {
	item.actor, item.subagentName = actor, c.nameForActor(actor)
	item.compactResponse = item.speaker != "" && (strings.HasPrefix(actor, "main/child_") || item.subagentName != "")
	return item
}

func (c *frontendController) attributeWindow(window *Window, actor string) {
	window.actor, window.subagentName = actor, c.nameForActor(actor)
}

func (c *frontendController) sourceWindow(window *Window, actor string) {
	c.attributeWindow(window, actor)
	name := window.subagentName
	if actor == "" || actor == "main" {
		name = "Main agent"
	} else if name == "" {
		name = actor
	}
	window.SourceAgent = name
}

func (c *frontendController) plainActor(actor, text string) string {
	if name := c.nameForActor(actor); name != "" {
		return render.SubagentBadge(actor, name, 64, false) + " " + render.Clean(text)
	}
	return render.Clean(text)
}

func (c *frontendController) addActor(item line, actor string) {
	c.view.append(c.attribute(item, actor))
	if c.frontend.Plain {
		text := item.text
		if item.brief && !item.markdown {
			text = render.ResponsePrefix(text)
		}
		fmt.Fprintln(c.frontend.Output, c.plainActor(actor, text))
	}
}

// inspectionShowsSource applies the same provenance policy to small and paged records.
func inspectionShowsSource(kind, eventType string) bool {
	return kind == "tool_call" || kind == "tool_result" || eventType == "job_completion" || eventType == "presentation_stream" || eventType == "output_item"
}

func (c *frontendController) inspectSaved(id int64) {
	c.inspectTarget(id, 0)
}

func (c *frontendController) inspectTarget(id int64, part int) {
	c.esc, c.viewChord = false, false
	historyView := c.modal.history
	c.modal.clear()
	c.modal.history = historyView
	c.modal.generation = c.frontend.Runtime.Generation()
	if id <= 0 {
		c.add("Inspection failed: entry ID must be positive", 0)
		return
	}
	if !c.frontend.Plain && part == 0 {
		page, err := c.history.InspectPage(c.ctx, id, 0, history.InspectionPageChars)
		if err != nil {
			c.add("Inspection failed: "+err.Error(), 0)
			return
		}
		if page.Supported && (page.Total > page.Limit || page.LargeEnvelope) {
			c.modal.window = NewPagedWindow(page, func(offset int) (history.InspectionPage, error) {
				return c.history.InspectPage(c.ctx, id, offset, history.InspectionPageChars)
			})
			if inspectionShowsSource(page.Kind, page.Type) {
				c.sourceWindow(c.modal.window, page.Actor)
			} else {
				c.attributeWindow(c.modal.window, page.Actor)
			}
			c.modal.window.offerToolModelText(id, page.Kind)
			return
		}
	}
	if c.renderer != nil && part == 0 {
		snapshot, err := c.frontend.Runtime.ImageForEntry(id)
		if err == nil && snapshot != nil {
			load, err := c.renderer.loadSource(imageSource{id: snapshot.ID, path: snapshot.Path, file: snapshot.Snapshot})
			if err != nil {
				c.add("Image preview failed: "+err.Error(), 0)
				return
			}
			c.modal.loading = &previewLoad{imageLoad: load, generation: c.frontend.Runtime.Generation(), entryID: id, actor: snapshot.Actor}
			c.modal.window = &Window{Title: "Image", Text: "Loading full image…"}
			c.attributeWindow(c.modal.window, snapshot.Actor)
			return
		}
	}
	var inspection history.Inspection
	var err error
	if part != 0 {
		inspection, err = c.history.ReadOutputInspection(c.ctx, id, part)
	} else {
		inspection, err = c.history.ReadInspection(c.ctx, id)
	}
	if err != nil {
		c.add("Error: "+err.Error(), 0)
		return
	}
	if c.frontend.Plain {
		fmt.Fprintln(c.frontend.Output, render.Clean(inspection.Text))
	} else {
		c.modal.window = inspectionWindow(inspection)
		if inspectionShowsSource(inspection.Kind, inspection.Type) {
			c.sourceWindow(c.modal.window, inspection.Actor)
		} else {
			c.attributeWindow(c.modal.window, inspection.Actor)
		}
		c.modal.window.offerToolModelText(id, inspection.Kind)
		if c.modal.window.Markdown {
			title, err := render.TerminalBriefing(c.modal.window.Title, 512, false)
			if err != nil {
				c.add("Inspection failed: "+err.Error(), 0)
				c.modal.clear()
				return
			}
			c.modal.window.Title = title
		}
		for _, item := range c.view.lines {
			if item.id == id && item.callID != "" && !item.complete {
				if strings.HasPrefix(item.callID, "stream:") {
					c.modal.window.CallID = item.callID
					c.modal.window.Markdown, c.modal.window.System = true, false
					break
				}
				// Replayed pending intents have no live detail yet; retain the
				// saved inspection instead of replacing it with an empty string.
				if item.detail == "" && item.jobID == "" {
					break
				}
				c.modal.window.Markdown, c.modal.window.System = true, false
				c.modal.window.CallID, c.modal.window.JobID, c.modal.window.Detail, c.modal.window.Text = item.callID, item.jobID, item.detail, item.detail
				if item.jobID != "" && !c.commandBusy {
					c.modal.window.Text = c.frontend.Runtime.JobDetail(item.jobID, item.detail)
				}
				break
			}
		}
	}
}

func (c *frontendController) inspect(id int64) {
	if id <= 0 {
		c.inspectSaved(id)
		return
	}
	c.esc, c.viewChord = false, false
	historyView := c.modal.history
	c.modal.clear()
	c.modal.history = historyView
	c.modal.generation = c.frontend.Runtime.Generation()
	answer, err := c.history.ReadChildAnswer(c.ctx, id)
	if err != nil {
		c.add("Child response inspection failed: "+err.Error(), 0)
		return
	}
	if answer.ResponseID == 0 {
		c.inspectSaved(id)
		return
	}
	metadata := childAnswerMetadata(answer)
	load := func(offset int) (history.InspectionPage, error) {
		page, err := c.history.InspectPage(c.ctx, answer.ResponseID, offset, history.InspectionPageChars)
		if err != nil {
			return page, err
		}
		if !page.Supported {
			return page, fmt.Errorf("saved child response %d has no readable content", answer.ResponseID)
		}
		// A saved assistant's content is Markdown, even when it happens to be
		// valid JSON. Never load its provider/native envelope or fence the body.
		page.Title, page.Markdown, page.JSON, page.System, page.Structured = "Final answer", true, false, false, false
		if offset == 0 {
			page.Text = metadata + "\n\n## Final answer\n\n" + page.Text
		}
		return page, nil
	}
	page, err := load(0)
	if err != nil {
		c.add("Child response inspection failed: "+err.Error(), 0)
		return
	}
	if c.frontend.Plain {
		for {
			fmt.Fprint(c.frontend.Output, render.Clean(page.Text))
			if page.Offset+page.Limit >= page.Total {
				fmt.Fprintln(c.frontend.Output)
				return
			}
			page, err = load(page.Offset + page.Limit)
			if err != nil {
				c.add("Child response inspection failed: "+err.Error(), 0)
				return
			}
		}
	}
	c.modal.window = NewPagedWindow(page, load)
	c.modal.window.actor, c.modal.window.subagentName = answer.ChildID, answer.Label
	c.modal.window.SourceAgent = answer.Label
	if c.modal.window.SourceAgent == "" {
		c.modal.window.SourceAgent = answer.ChildID
	}
	c.modal.window.completionEntry = id
	c.modal.window.Hint = "D completion details · [ ] pages · Esc closes"
}

// Metadata belongs to the inspected assignment, never the current reused child.
// Keep it separate from both the transcript preview and the answer's Markdown.
func childAnswerMetadata(answer history.ChildAnswer) string {
	value := func(text string) string {
		if text == "" {
			return "unavailable"
		}
		return render.Inline(text)
	}
	flag := func(v *bool) string {
		if v == nil {
			return "unavailable"
		}
		return fmt.Sprint(*v)
	}
	timestamp := func(ms *int64) string {
		if ms == nil {
			return "unavailable"
		}
		return time.UnixMilli(*ms).UTC().Format(time.RFC3339Nano)
	}
	elapsed := "unavailable"
	if answer.ElapsedMS != nil {
		elapsed = (time.Duration(*answer.ElapsedMS) * time.Millisecond).String()
	}
	model := answer.Model
	if answer.Provider != "" {
		model = answer.Provider + "/" + model
	}
	if answer.Variant != "" {
		model += " · " + answer.Variant
	}
	return fmt.Sprintf("## Agent details\n\n- **Agent ID:** %s\n- **Label:** %s\n- **Assignment turn:** %s\n- **Job ID:** %s\n- **Elapsed:** %s\n- **Started:** %s\n- **Finished:** %s\n- **Easy:** %s\n- **Outcome:** %s\n- **Persistent:** %s\n- **Model:** %s\n- **Saved answer entry:** %d",
		value(answer.ChildID), value(answer.Label), value(answer.TurnID), value(answer.JobID), elapsed,
		timestamp(answer.StartedMS), timestamp(answer.FinishedMS), flag(answer.Easy), value(answer.Outcome), flag(answer.Persistent), value(model), answer.ResponseID)
}

// openRow dispatches only the interaction explicitly offered by a transcript row.
func (c *frontendController) openRow(item line) {
	switch item.action {
	case actionAnswer:
		c.inspect(item.inspectID)
	case actionInspect:
		c.inspectTarget(item.inspectID, item.inspectPart)
		if c.modal.window != nil && item.revision > 0 {
			c.modal.requestHeader = item.id
		}
		if c.modal.window != nil && item.rawID > 0 {
			c.modal.window.Title = requestWindowTitle(c.modal.window.Title)
			c.modal.window.boundaryRaw = item.rawID
			c.modal.window.Hint = "E expand · R raw · [ ] pages"
		}
	case actionExecution:
		c.inspectExecution(item.inspectID)
	case actionQuestion:
		if form := c.frontend.Runtime.PendingQuestion(); form != nil && form.ID == item.questionID {
			c.openQuestions(item.questionID)
		} else if item.inspectID != 0 {
			c.inspectSaved(item.inspectID)
		}
	}
}

func (c *frontendController) inspectExecution(id int64) {
	c.inspect(id)
	if c.modal.window != nil {
		c.modal.window.Title = "Execution details · " + c.modal.window.Title
	}
}

// A terminal outcome closes the attempt; retries have a new header. Raw
// captures stay pinned even while the readable request is still running.
func (c *frontendController) followingRequest() int64 {
	w := c.modal.window
	if w == nil || c.modal.raw != nil || w.pages == nil || w.pages.page.BoundaryTerminal {
		return 0
	}
	return c.modal.requestHeader
}

// refreshRequestInspection keeps an open readable request in sync as native
// response items complete. Raw captures are immutable and are not refreshed.
func (c *frontendController) refreshRequestInspection(header, target int64) {
	w := c.modal.window
	if header <= 0 || c.followingRequest() != header || target <= 0 || target == w.pages.page.ID {
		return
	}
	expanded := c.modal.expanded
	page, err := c.requestInspectionPage(target, expanded, w.pages.page.Offset)
	if err != nil {
		w.Header = "Inspection refresh failed: " + render.Clean(err.Error())
		return
	}
	scroll := w.Scroll
	w.pages.load = func(offset int) (history.InspectionPage, error) {
		return c.requestInspectionPage(target, expanded, offset)
	}
	// A new revision may insert readable response text before its JSON tail.
	// Syntax hints from the old page offsets no longer identify the same source.
	w.pages.fences = map[int]inspectionFence{0: {}}
	w.pages.structured = map[int]render.StructuredState{0: {}}
	w.setPage(page)
	w.Title, w.boundaryRaw = requestWindowTitle(page.Title), target
	w.Header = ""
	w.Scroll = scroll
}

func (c *frontendController) requestInspectionPage(id int64, expanded bool, offset int) (history.InspectionPage, error) {
	if expanded {
		return c.history.BoundaryExpandedPage(c.ctx, id, offset, history.InspectionPageChars)
	}
	return c.history.InspectPage(c.ctx, id, offset, history.InspectionPageChars)
}

func (c *frontendController) toggleRequestExpansion() {
	old := c.modal.window
	if old == nil || old.boundaryRaw == 0 || c.modal.raw != nil {
		return
	}
	id, expanded := old.boundaryRaw, !c.modal.expanded
	page, err := c.requestInspectionPage(id, expanded, 0)
	if err != nil {
		old.Header = "Inspection failed: " + render.Clean(err.Error())
		return
	}
	w := NewPagedWindow(page, func(offset int) (history.InspectionPage, error) {
		return c.requestInspectionPage(id, expanded, offset)
	})
	w.Title = requestWindowTitle(page.Title)
	w.boundaryRaw = id
	mode := "expand"
	if expanded {
		mode = "compact"
	}
	w.Hint = "E " + mode + " · R raw · [ ] pages"
	c.modal.window, c.modal.expanded = w, expanded
	c.sourceWindow(w, page.Actor)
}

// The row already carries attempt/state. Keep the inspector heading short
// enough that its action hints remain visible in a narrow terminal pane.
func requestWindowTitle(title string) string {
	prefix, suffix, found := strings.Cut(title, " · attempt ")
	if !found {
		return title
	}
	attempt, _, _ := strings.Cut(suffix, " · ")
	if attempt == "1" {
		return prefix
	}
	return prefix + " · attempt " + attempt
}

func (c *frontendController) openBoundaryRaw(id int64) {
	c.modal.raw = &rawBoundaryState{header: id}
	c.navigateBoundaryRaw(0)
}

func (c *frontendController) navigateBoundaryRaw(delta int) {
	state := c.modal.raw
	if state == nil {
		return
	}
	captures, err := c.history.BoundaryCaptures(c.ctx, state.header)
	if err != nil || len(captures) == 0 {
		if err == nil {
			err = fmt.Errorf("request has no captured payloads")
		}
		c.add("Raw boundary inspection failed: "+err.Error(), 0)
		return
	}
	index := 0
	for i, capture := range captures {
		if capture.ID == state.capture {
			index = i
			break
		}
	}
	index = max(0, min(len(captures)-1, index+delta))
	id := captures[index].ID
	page, err := c.history.BoundaryRawPage(c.ctx, id, 0, history.InspectionPageChars)
	if err != nil {
		c.add("Raw boundary inspection failed: "+err.Error(), 0)
		return
	}
	c.modal.window = NewPagedWindow(page, func(offset int) (history.InspectionPage, error) {
		return c.history.BoundaryRawPage(c.ctx, id, offset, history.InspectionPageChars)
	})
	requestTitle, _, _ := strings.Cut(page.Title, " · attempt ")
	c.modal.window.Title = "Exact raw JSON · " + requestTitle + " · " + captures[index].Label
	c.modal.window.Hint = fmt.Sprintf("%d/%d · N/P capture · [ ] pages", index+1, len(captures))
	state.capture = id
	c.sourceWindow(c.modal.window, page.Actor)
}

func (c *frontendController) replayCurrent() {
	saved, err := c.frontend.Runtime.CurrentSession()
	if err != nil {
		c.add("Session metadata failed: "+err.Error(), 0)
		return
	}
	// A session switch can change the actor namespace. Compaction preserves it.
	c.names = map[string]string{}
	c.replay(saved.ReplaySource())
}

// replay rebuilds the transcript at one frozen cut. Later publications stay live.
func (c *frontendController) replay(source history.ReplaySource) {
	c.view.reset()
	c.streamRows = map[int64]int{}
	tip := source.Tip
	replay, err := c.history.ReplayAt(c.ctx, source)
	if err != nil {
		c.add("History presentation failed: "+err.Error(), 0)
		return
	}
	c.sidebar.sessionName = replay.Name
	// A final update queued on the predecessor may have been superseded by
	// this handoff. Refresh only the open inspector, not the scrollback.
	if header := c.followingRequest(); tip > 0 && header > 0 {
		revision, err := c.history.LatestBoundaryRevision(c.ctx, tip, header)
		if err != nil {
			c.add("Inspection refresh failed: "+err.Error(), 0)
		} else {
			c.refreshRequestInspection(header, revision)
		}
	}
	// Pin outstanding interactions once at the tail, even if the original
	// tool rows are no longer in scrollback.
	var cards []session.ImageCard
	pinned := make(map[string]bool)
	if c.renderer != nil {
		cards, err = c.frontend.Runtime.PendingImages()
		if err != nil {
			c.add("Pending image display failed: "+err.Error(), 0)
		}
		for _, card := range cards {
			pinned[card.Snapshot.ID] = true
		}
	}
	for _, row := range replay.Rows {
		if pinned[row.ToolCallID] {
			continue
		}
		if row.Stream != nil {
			c.streamRows[row.ID] = len(c.view.lines)
			c.view.append(c.attribute(streamLine(*row.Stream), row.Actor))
			continue
		}
		item := c.attribute(line{text: row.Label, id: row.ID, system: row.System, brief: row.Brief}, row.Actor)
		if row.Execution {
			item.action, item.inspectID, item.markdown = actionExecution, row.ID, true
		}
		item.callID, item.complete = row.ToolCallID, row.ToolComplete
		if row.Message != nil {
			item = directMessageLine(item, *row.Message, row.ChildCompletion)
			item = c.attribute(item, item.actor)
		}
		if row.ToolComplete && c.renderer != nil {
			snapshot, err := c.frontend.Runtime.ImageForEntry(row.ID)
			if err == nil {
				item.image = snapshot
			}
		}
		c.view.append(item)
		if row.Message != nil {
			for _, output := range history.OutputItems(row.ID, row.Actor, row.Message.State) {
				c.view.append(c.attribute(streamLine(output), output.Actor))
			}
		}
	}
	for _, card := range cards {
		c.view.append(c.attribute(line{text: "**image_show** · " + render.Inline(card.Snapshot.Path), id: card.EntryID, action: actionExecution, inspectID: card.EntryID, callID: card.Snapshot.ID, markdown: true, brief: true, image: &card.Snapshot}, card.Snapshot.Actor))
	}
	c.focused = len(c.view.lines) - 1
	c.view.followTail = true
}
