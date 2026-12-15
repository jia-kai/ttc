package tui

import (
	"strings"

	"ttc/internal/history"
	"ttc/internal/llm"
	"ttc/internal/messagestream"
)

// streamLine is the single live/replay projection of a persisted boundary row.
// Its actions target immutable inspection records, not its correlation identity.
func streamLine(item messagestream.Item) line {
	row := line{id: item.ID, revision: item.Revision, actor: item.Actor, text: item.Title, system: true, brief: true}
	for _, action := range item.Actions {
		if action.Target <= 0 {
			continue
		}
		if action.Kind == messagestream.Raw {
			row.rawID = action.Target
			continue
		}
		if row.action != actionNone {
			continue
		}
		switch action.Kind {
		case messagestream.Inspect:
			row.action, row.inspectID, row.inspectPart = actionInspect, action.Target, action.Part
		default:
			continue
		}
	}
	return row
}

// publishStream updates the stable request row without appending separate
// response/outcome cards. Replayed revisions fence queued older publications.
func (c *frontendController) publishStream(item messagestream.Item) {
	if c.streamRows == nil {
		c.streamRows = map[int64]int{}
	}
	row := c.attribute(streamLine(item), item.Actor)
	if index, found := c.streamRows[item.ID]; found {
		if item.Revision <= c.view.lines[index].revision {
			return
		}
		c.view.replace(index, row)
	} else {
		c.streamRows[item.ID] = len(c.view.lines)
		c.addActor(row, item.Actor)
	}
	c.refreshRequestInspection(item.ID, row.inspectID)
}

// directMessageLine offers inspection for saved notifications and compaction
// summaries, independently of provider boundary captures.
// A separately acquired child completion supplies human preview data; it never
// replaces the canonical message or becomes model input.
func directMessageLine(item line, message llm.Message, completion *history.ChildCompletionPresentation) line {
	item.speaker, item.compactResponse = "", false
	item = messageLine(item, message)
	if message.Type == llm.TypeRuntimeNotification && completion != nil {
		item.actor, item.text = completion.ChildID, completion.Answer
		item.speaker, item.compactResponse = "final answer", true
		item.system, item.brief = false, false
	}
	item.action, item.inspectID = actionNone, 0
	if (message.Type == llm.TypeRuntimeNotification || message.Type == llm.TypeCompactionContext) && item.id > 0 {
		item.action, item.inspectID = actionInspect, item.id
		if item.compactResponse {
			item.action = actionAnswer
		}
		return item
	}
	switch message.Type.Presentation() {
	case llm.PresentationInstruction, llm.PresentationContext:
		item.text = strings.TrimSuffix(item.text, " · inspect")
		if text := message.DisplayText(); text != "" {
			item.text += " · " + text
		}
	}
	return item
}
