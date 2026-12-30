package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gdamore/tcell/v3"
	"ttc/internal/llm"
)

type scrollProvider struct {
	llm.Script
	release chan struct{}
}

func (p *scrollProvider) Stream(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
	var text strings.Builder
	for n := range 50 {
		fmt.Fprintf(&text, "line-%02d\n", n)
	}
	if err := emit(llm.StreamEvent{Kind: "text", Text: text.String()}); err != nil {
		return err
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return emit(llm.StreamEvent{Kind: "text", Text: "New streaming tail"})
}

func TestCtrlDAtBottomFollowsDuringActiveTurn(t *testing.T) {
	p := &scrollProvider{release: make(chan struct{})}
	u := newQuestionTestUI(t, p)
	u.typeText("stream")
	u.key(tcell.KeyEnter)
	u.wait(t, "line-49")
	u.key(tcell.KeyCtrlU)
	u.wait(t, "line-19")
	for range 30 {
		u.key(tcell.KeyCtrlD)
	}
	u.wait(t, "line-49")
	u.key(tcell.KeyCtrlD)
	u.typeText("retained draft")
	u.wait(t, "> retained draft") // Ensure the Ctrl+D key was consumed before new text.
	close(p.release)
	u.wait(t, "New streaming tail")
}

func TestCtrlShiftUPreviousAssistant(t *testing.T) {
	c := pasteTestController()
	v := c.view
	v.assistant(1, "assistant", strings.Repeat("é", 256), 1, true)
	v.append(line{human: true, text: strings.Repeat("x", 512)})
	v.assistant(2, "assistant", strings.Repeat("x", 511), 2, true)
	v.append(line{speaker: "assistant", compactResponse: true, text: strings.Repeat("x", 512)})
	v.assistant(3, "assistant", strings.Repeat("streaming\n", 2000), 0, false)
	v.viewport(80, 10)
	for i, tc := range []struct {
		key  *tcell.EventKey
		want int64
	}{
		{tcell.NewEventKeyEx(tcell.KeyRune, "u", tcell.ModCtrl|tcell.ModShift, true, 0, 1), 3},
		{tcell.NewEventKey(tcell.KeyCtrlU, "", tcell.ModShift), 1},
		{tcell.NewEventKey(tcell.KeyRune, "U", tcell.ModCtrl|tcell.ModShift), 1},
	} {
		c.handleKey(tc.key)
		top := v.viewport(80, 10)[0]
		if v.followTail || top.requestID != tc.want || !strings.Contains(top.text, "assistant") {
			t.Fatalf("jump %d: got request %d, top %q, follow=%v", i, top.requestID, top.text, v.followTail)
		}
	}
}

func TestCtrlUStaysOnStreamingRow(t *testing.T) {
	for _, tc := range []struct {
		name, line, delta string
		complete          bool
	}{
		{"blank lines", "\n", "more", false},
		{"tabs", "a\tb\n", "more", false},
		{"single-letter list", "- a\n", "- b", true},
		{"list markers", "- **item**\n", "- more", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := pasteTestController()
			v := c.view
			body := strings.Repeat(tc.line, 40)
			v.assistant(1, "assistant", body, 0, false)
			v.viewport(80, 10)
			c.handleKey(tcell.NewEventKey(tcell.KeyCtrlU, "", 0))
			v.viewport(80, 10)
			const before = 27 // Speaker, 40 lines and a trailing blank, minus 1½ pages.
			if v.firstLine != before || v.anchorSource != (before-1)*len(tc.line) {
				t.Fatalf("Ctrl+U landed on row %d, byte %d", v.firstLine, v.anchorSource)
			}
			v.assistant(1, "assistant", tc.delta, 0, false)
			v.viewport(80, 10)
			if v.followTail || v.firstLine != before {
				t.Fatalf("stream moved top row from %d to %d (total %d)", before, v.firstLine, v.total)
			}
			if tc.complete {
				v.assistant(1, "assistant", body+tc.delta, 2, true)
				v.viewport(80, 10)
				if v.firstLine != before {
					t.Fatalf("completion moved top row from %d to %d (total %d)", before, v.firstLine, v.total)
				}
			}
		})
	}
}

func TestCtrlUFullscreenRestoresRowWithinTab(t *testing.T) {
	c := pasteTestController()
	c.view.append(line{text: "\t", id: 1})
	// At one column, four rows share the tab's byte offset.
	c.view.viewport(1, 2)
	c.setFullscreen(true)
	c.copyView.viewport(1, 2)
	c.handleKey(tcell.NewEventKey(tcell.KeyCtrlU, "", 0))
	c.copyView.viewport(1, 2)
	c.view.append(line{text: "new output", id: 2})
	c.setFullscreen(false)
	c.view.viewport(1, 2)
	if c.view.followTail || c.view.firstLine != 1 {
		t.Fatalf("fullscreen scroll restored row %d, want 1", c.view.firstLine)
	}
}

func TestCtrlUTracksListItemAcrossMarkdownReflow(t *testing.T) {
	c := pasteTestController()
	v := c.view
	// Final Markdown collapses the leading blank lines, and the rendered
	// bullets and emphasis don't appear verbatim in the source.
	body := strings.Repeat("\n", 20) + strings.Repeat("- **a**\n", 40) + "- **b**"
	v.assistant(1, "assistant", body, 0, false)
	v.viewport(80, 10)
	c.handleKey(tcell.NewEventKey(tcell.KeyCtrlU, "", 0))
	v.viewport(80, 10)
	before := v.anchorSource
	v.assistant(1, "assistant", body, 2, true)
	v.viewport(80, 10)
	if v.anchorSource != before || v.firstLine != 27 {
		t.Fatalf("after completion: row %d, byte %d; want row 27, byte %d", v.firstLine, v.anchorSource, before)
	}
}
