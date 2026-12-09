package tui

import (
	"errors"
	"strconv"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"ttc/internal/history"
)

func (w *Window) offerToolModelText(id int64, kind string) {
	if kind == "tool_result" {
		w.toolModelEntry = id
	}
}

// Match put's grapheme widths so wrapping never clips the tail of a row or
// divides a displayable emoji sequence. Escape clusters with no drawable width
// or too wide for the entire pane instead of dropping them.
func wrapModelText(text string, width int) []string {
	width = max(1, width)
	var rows []string
	for _, line := range strings.Split(literalModelText(text), "\n") {
		var row strings.Builder
		cells := 0
		appendCluster := func(cluster string, size int) {
			if cells+size > width {
				rows = append(rows, row.String())
				row.Reset()
				cells = 0
			}
			row.WriteString(cluster)
			cells += size
		}
		for line != "" {
			cluster, size := ansi.FirstGraphemeCluster(line, ansi.GraphemeWidth)
			line = line[len(cluster):]
			if size == 0 || size > width {
				quoted := strconv.QuoteToASCII(cluster)
				quoted = quoted[1 : len(quoted)-1]
				for i := range len(quoted) {
					appendCluster(quoted[i:i+1], 1)
				}
			} else {
				appendCluster(cluster, size)
			}
		}
		rows = append(rows, row.String())
	}
	return rows
}

func (c *frontendController) openToolModelText(id int64) {
	load := func(offset int) (history.InspectionPage, error) {
		page, err := c.history.InspectToolModelText(c.ctx, id, offset, history.InspectionPageChars)
		if err != nil {
			return page, err
		}
		if !page.Supported {
			return page, errors.New("no saved model text for this result")
		}
		// Legacy JSON and Markdown are payloads, not presentation instructions.
		page.Markdown, page.JSON, page.Structured = false, false, false
		return page, nil
	}
	page, err := load(0)
	var w *Window
	if err != nil {
		w = &Window{Header: "Inspection failed: " + err.Error(), Hint: "M back"}
	} else {
		w = NewPagedWindow(page, load)
		w.Hint = "M back"
		if page.Total > page.Limit {
			w.Hint += " [ ]"
		}
		c.sourceWindow(w, page.Actor)
		if page.Total == 0 {
			w.Header = "The delivered text was empty."
		}
	}
	w.Title = "Delivered model text"
	w.deliveredModelText = true
	prior := c.modal
	c.modal = modalState{window: w, parent: &prior, generation: prior.generation}
}

// literalModelText preserves source characters except for unsafe controls and
// tabs, which are displayed as visible escapes. Newlines remain row breaks.
// Escape each page independently: split sequences cannot become terminal codes.
func literalModelText(text string) string {
	var out strings.Builder
	for _, r := range text {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			quoted := strconv.QuoteRune(r)
			out.WriteString(quoted[1 : len(quoted)-1])
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}
