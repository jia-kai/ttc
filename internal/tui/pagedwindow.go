package tui

import (
	"fmt"
	"strings"

	"ttc/internal/history"
	"ttc/internal/render"
)

type inspectionPages struct {
	page       history.InspectionPage
	load       func(int) (history.InspectionPage, error)
	fences     map[int]inspectionFence        // Bounded fence/partial-row hints, never cached body pages.
	structured map[int]render.StructuredState // Bounded | block and split-row hints, not body pages.
}

type inspectionFence struct {
	open, partial string
	midRow, plain bool
}

// inspectionWindow indexes already projected text once. Only the active page
// is wrapped; changing pages never reloads or decodes the provider item.
func inspectionWindow(in history.Inspection) *Window {
	const limit = history.InspectionPageChars
	if len(in.Text) > limit {
		var starts []int
		total := 0
		for i := range in.Text {
			if total%limit == 0 {
				starts = append(starts, i)
			}
			total++
		}
		if len(starts) > 1 {
			starts = append(starts, len(in.Text))
			page := func(offset int) history.InspectionPage {
				i := offset / limit
				return history.InspectionPage{ID: in.ID, Actor: in.Actor, Kind: in.Kind, Type: in.Type, Title: in.Title, System: in.System, Markdown: in.Markdown, Structured: in.Structured, Supported: true, Offset: offset, Limit: limit, Total: total, Text: in.Text[starts[i]:starts[i+1]]}
			}
			return NewPagedWindow(page(0), func(offset int) (history.InspectionPage, error) { return page(offset), nil })
		}
	}
	return &Window{Title: in.Title, Text: in.Text, System: in.System, Markdown: in.Markdown, Structured: in.Structured}
}

// NewPagedWindow displays retained history without loading or wrapping the whole
// record. Load returns one bounded Unicode-character page at the given offset.
func NewPagedWindow(page history.InspectionPage, load func(int) (history.InspectionPage, error)) *Window {
	w := &Window{Title: page.Title, Markdown: page.Markdown, System: page.System, Hint: "[ ] pages · arrows scroll · Esc closes", pages: &inspectionPages{page: page, load: load, fences: map[int]inspectionFence{0: {}}, structured: map[int]render.StructuredState{0: {}}}}
	w.setPage(page)
	return w
}

func (w *Window) setPage(page history.InspectionPage) {
	p := w.pages
	p.page = page
	w.Scroll = 0
	w.Text = page.Text
	w.Markdown = page.Markdown
	w.Structured = page.Structured
	w.structuredState = render.StructuredState{}
	if page.Structured {
		state, known := p.structured[page.Offset]
		if !known && page.Offset > 0 {
			state.MidRow = true
		}
		w.structuredState = state
		_, next := render.StructuredPage(page.Text, state, false)
		p.structured[page.Offset+page.Limit] = next
		return
	}
	if page.JSON {
		w.Text = render.Fence(page.Text, "json")
		w.Markdown = true
	} else if page.Markdown {
		fence := p.fences[page.Offset]
		next := advanceInspectionFence(page.Text, fence)
		p.fences[page.Offset+page.Limit] = next
		if fence.plain || next.plain {
			w.Markdown = false
			w.Header = "Oversized fence metadata · displaying plain text"
			return
		}
		if fence.midRow && fence.partial == "" {
			// A body-row fragment cannot open or close a fence. Display that
			// fragment literally before resuming Markdown at the next true row.
			fragment, rest, newline := strings.Cut(page.Text, "\n")
			w.Text = render.Fence(fragment, "text")
			if newline {
				if fence.open != "" {
					rest = fence.open + "\n" + rest
				}
				w.Text += "\n" + rest
			}
		} else {
			w.Text = fence.partial + w.Text
			if fence.open != "" {
				w.Text = fence.open + "\n" + w.Text
			}
		}
	}
}

// advanceInspectionFence scans only complete source rows. Partial delimiter
// rows carry across pages; ordinary body rows need only a continuation flag.
// Pathological fence metadata stays bounded and opts into literal presentation.
func advanceInspectionFence(text string, state inspectionFence) inspectionFence {
	const maxHintBytes = 64 << 10
	if state.plain {
		return state
	}
	previousOpen := state.open
	if state.midRow {
		fragment, rest, newline := strings.Cut(text, "\n")
		if state.partial != "" {
			if len(state.partial)+len(fragment) > maxHintBytes {
				return inspectionFence{plain: true}
			}
			row := state.partial + fragment
			if !newline {
				state.partial = row
				return state
			}
			state.open = continuedFence(row, state.open)
		}
		if !newline {
			return state
		}
		text = rest
	}
	state.midRow, state.partial = false, ""
	last := strings.LastIndexByte(text, '\n')
	if last >= 0 {
		state.open = continuedFence(text[:last+1], state.open)
		text = text[last+1:]
	}
	if len(state.open) > maxHintBytes {
		return inspectionFence{plain: true}
	}
	if state.open != previousOpen {
		state.open = strings.Clone(state.open)
	}
	if text != "" {
		state.midRow = true
		candidate := fenceText(text)
		digits := strings.TrimRight(candidate, ".)")
		container := candidate == "-" || candidate == "+" || candidate == "*" ||
			len(digits) > 0 && len(digits) <= 9 && strings.Trim(digits, "0123456789") == ""
		if container || candidate == "" || candidate[0] == '`' || candidate[0] == '~' {
			if len(text) > maxHintBytes {
				return inspectionFence{plain: true}
			}
			state.partial = strings.Clone(text)
		}
	}
	return state
}

func (w *Window) pageKey(key string) bool {
	if w.pages == nil || key != "[" && key != "]" {
		return false
	}
	w.movePage(key == "]")
	return true
}

// movePage commits only successfully loaded pages; explicit page keys and scroll
// continuation share offsets, error reporting, and page initialization.
func (w *Window) movePage(forward bool) bool {
	p := w.pages
	offset := p.page.Offset
	if !forward {
		offset = max(0, offset-p.page.Limit)
	} else {
		offset += p.page.Limit
	}
	if p.page.Limit <= 0 || offset == p.page.Offset || offset >= p.page.Total {
		return false
	}
	page, err := p.load(offset)
	if err != nil {
		w.Header = "Inspection failed: " + render.Clean(err.Error())
		return false
	}
	w.Header = ""
	w.setPage(page)
	return true
}

// Progress reports the current bounded page and its row-scroll position.
func (w *Window) Progress(height, width int) string {
	rows := scrollIndicator(len(w.cachedLines), height, w.Scroll, width)
	if w.pages == nil {
		return rows
	}
	p := w.pages.page
	count := max(1, (p.Total+p.Limit-1)/p.Limit)
	page := p.Offset/p.Limit + 1
	text := fmt.Sprintf("page %d/%d · %s", page, count, rows)
	if len([]rune(text)) > width {
		text = fmt.Sprintf("page %d/%d", page, count)
	}
	if len([]rune(text)) > width {
		return ""
	}
	return text
}
