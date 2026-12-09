package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gdamore/tcell/v3"

	"ttc/internal/graphics"
	"ttc/internal/history"
	"ttc/internal/historytest"
	"ttc/internal/llm"
	"ttc/internal/session"
	"ttc/internal/tool"
)

type toolModelHistory struct {
	*inspectorHistory
	text        []rune
	unavailable bool
	reads       [][3]int64
}

func (h *toolModelHistory) InspectToolModelText(_ context.Context, id int64, offset, limit int) (history.InspectionPage, error) {
	h.reads = append(h.reads, [3]int64{id, int64(offset), int64(limit)})
	return history.InspectionPage{
		ID: id, Offset: offset, Limit: limit, Total: len(h.text), Supported: h.text != nil,
		Actor: "main", Kind: "tool_result", Text: string(h.text[offset:min(len(h.text), offset+limit)]),
		JSON: true, ToolTextUnavailable: h.unavailable,
	}, nil
}

func (*toolModelHistory) ReadChildAnswer(context.Context, int64) (history.ChildAnswer, error) {
	return history.ChildAnswer{}, nil
}

func TestToolModelInspectorPagesLiteralTextAndRestoresDetails(t *testing.T) {
	const first = `{"key":  false}`
	const second = "![literal](x.png) $x^2$ **bold**\n\t\x1b[2J\u202e界"
	const limit = history.InspectionPageChars
	h := &toolModelHistory{
		inspectorHistory: &inspectorHistory{page: history.InspectionPage{
			Supported: true, Kind: "tool_result", Actor: "main", Title: strings.Repeat("long title ", 20),
			Text: strings.Repeat("Human detail\n", 30), LargeEnvelope: true,
		}},
		text:        []rune(first + "\n" + strings.Repeat("x", limit-len(first)-1) + second),
		unavailable: true,
	}
	s := newTestScreen(t)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Fini()
	s.SetSize(44, 14)
	c := inspectionController(h)
	c.screen = s
	c.openRow(line{inspectID: 42, action: actionExecution})
	details := c.modal.window
	details.Scroll = 7
	drawWindow(s, details)
	if got := screenText(s); !strings.Contains(got, "M model text") || len(h.reads) != 0 {
		t.Fatalf("default detail window lacks a lazy switch: reads=%v\n%s", h.reads, got)
	}
	key := func(text string) { c.handleModalKey(tcell.NewEventKey(tcell.KeyRune, text, 0)) }
	key("m")
	model := c.modal.window
	drawWindow(s, model)
	frame := screenText(s)
	for _, want := range []string{"Delivered model text", "M back [ ]", "page 1/2", "Overflow file unavailable now", first} {
		if !strings.Contains(frame, want) {
			t.Fatalf("missing %q from model page:\n%s", want, frame)
		}
	}
	s.SetSize(27, 14)
	drawWindow(s, model)
	if frame := screenText(s); !strings.Contains(frame, "M back [ ]") || !strings.Contains(frame, "File unavailable now") {
		t.Fatalf("narrow view hid the keys or availability warning:\n%s", frame)
	}
	s.SetSize(44, 14)
	key("]")
	drawWindow(s, model)
	frame = screenText(s)
	for _, want := range []string{"page 2/2", "Overflow file unavailable now", "![literal](x.png) $x^2$ **bold**", `\t\x1b[2J\u202e界`} {
		if !strings.Contains(frame, want) {
			t.Fatalf("missing %q from model page:\n%s", want, frame)
		}
	}
	if model.Text != second || model.Markdown || model.Structured || len(model.assets) != 0 || model.pages.page.Total != limit+utf8.RuneCountInString(second) {
		t.Fatal("model page was transformed before rendering")
	}
	key("[")
	c.handleModalKey(tcell.NewEventKey(tcell.KeyRune, "M", tcell.ModShift))
	if c.modal.window != details || details.Scroll != 7 || !reflect.DeepEqual(h.reads, [][3]int64{{42, 0, limit}, {42, limit, limit}, {42, 0, limit}}) {
		t.Fatalf("switch lost viewport or mispaged: detail scroll=%d reads=%v", details.Scroll, h.reads)
	}
}

func TestToolModelInspectorShowsMissingTextAndKeepsOtherInspectorsDistinct(t *testing.T) {
	h := &toolModelHistory{inspectorHistory: &inspectorHistory{
		inspection: history.Inspection{Kind: "tool_result", Text: "saved human details"},
	}}
	c := inspectionController(h)
	c.inspectSaved(10)
	details := c.modal.window
	c.handleModalKey(tcell.NewEventKey(tcell.KeyRune, "m", 0))
	if w := c.modal.window; w == details || w.pages != nil || !strings.Contains(w.Header, "no saved model text") {
		t.Fatal("missing model text did not retain a clear path back to details", w)
	}
	c.handleModalKey(tcell.NewEventKey(tcell.KeyEscape, "", 0))
	if c.modal.window != details {
		t.Fatal("Esc did not restore details")
	}
	for _, kind := range []string{"tool_call", "status"} {
		h.inspection.Kind = kind
		c.openRow(line{id: 9, inspectID: 10, rawID: 2, action: actionInspect})
		w := c.modal.window
		if w.toolModelEntry != 0 || w.boundaryRaw != 2 || len(h.reads) != 1 {
			t.Fatal("alternate tool text action leaked into another inspector", w, h.reads)
		}
	}
}

func TestToolModelInspectorWrapsGraphemesWithoutClipping(t *testing.T) {
	s := newTestScreen(t)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Fini()
	s.SetSize(32, 12) // An inspector body of 26 cells.
	for _, grapheme := range []string{"❤️", "👩‍💻", "é"} {
		w := &Window{Text: strings.Repeat("x", 24) + grapheme + "z", deliveredModelText: true}
		drawWindow(s, w)
		if frame := screenText(s); !strings.Contains(frame, grapheme) || !strings.Contains(frame, "z") {
			t.Fatalf("clipped %q or its trailing text:\n%s", grapheme, frame)
		}
	}
	if got := strings.Join(wrapModelText("❤️z", 1), ""); got != `\u2764\ufe0fz` {
		t.Fatalf("a one-cell pane lost a too-wide grapheme: %q", got)
	}
}

func TestToolModelInspectorReturnsToImageDetails(t *testing.T) {
	for _, exit := range []struct {
		name string
		key  tcell.Key
		text string
	}{{"M", tcell.KeyRune, "M"}, {"Esc", tcell.KeyEscape, ""}} {
		t.Run(exit.name, func(t *testing.T) {
			h := &toolModelHistory{text: []rune("model image message")}
			c := inspectionController(h)
			c.renderer = &imageRenderer{graphics: &graphics.Kitty{}, cellWidth: 8, cellHeight: 16}
			preview := &imagePreview{pending: true, detailText: "Image metadata", cellWidth: 8, cellHeight: 16}
			preview.Window.offerToolModelText(40, "tool_result")
			c.modal = modalState{preview: preview, window: &preview.Window}
			key := func(text string) { c.handleModalKey(tcell.NewEventKey(tcell.KeyRune, text, 0)) }
			key("i")
			details := preview.details
			if details == nil || details.toolModelEntry != 40 {
				t.Fatal("saved image details lost the model text action", details)
			}
			key("m")
			if c.modal.preview != nil || c.modal.window.Text != "model image message" {
				t.Fatal("model text did not replace the interactive image preview", c.modal.window)
			}
			// Kitty reports new cell metrics while the active modal is text-only.
			changed, warning := c.renderer.updateCellDimensions(tcell.WindowSize{Width: 80, Height: 30, PixelWidth: 880, PixelHeight: 630})
			if !changed || warning != "" {
				t.Fatalf("cell metrics did not change: %v, %q", changed, warning)
			}
			c.handleModalKey(tcell.NewEventKey(exit.key, exit.text, 0))
			if c.modal.preview != preview || preview.details != details || !preview.pending {
				t.Fatal("returning from model text discarded or confirmed the image")
			}
			if preview.cellWidth != 11 || preview.cellHeight != 21 {
				t.Fatalf("restored preview still uses %d×%d pixel cells, want 11×21", preview.cellWidth, preview.cellHeight)
			}
		})
	}
}

func TestDeliveredModelInspectorOpensOnLiveAndReplayedToolRows(t *testing.T) {
	const delivered = `{"model":  "**only literally**"}`
	p := &llm.Script{Responses: []llm.ScriptResponse{
		{Calls: []llm.ToolCall{{ID: "inspect", Name: "shell", Arguments: json.RawMessage(`{"command":"fixture"}`)}}},
		{Text: "Completed fixture."},
	}}
	u := newQuestionTestUIWithSetup(t, p, nil, func(r *session.Runtime) {
		r.Tools = tool.NewRegistry()
		type args struct {
			Command string `json:"command"`
		}
		tool.Register(r.Tools, "shell", "fixture tool", map[string]any{"command": tool.Property("string")}, []string{"command"}, func(a args) error {
			return nil
		}, func(context.Context, tool.Execution, args) (any, error) {
			return map[string]any{"status": "completed", "stdout": "human detail fixture"}, nil
		})
		r.Tools.SetProjector("shell", func(tool.Projection) string { return delivered })
	})
	u.typeText("Inspect the fixture")
	u.key(tcell.KeyEnter)
	frame := u.wait(t, "Turn complete")
	var id int64
	if err := historytest.DB(t, u.runtime.Store).QueryRow("SELECT entry_id FROM tool_records").Scan(&id); err != nil {
		t.Fatal(err)
	}
	click := func(frame string) {
		t.Helper()
		for y, row := range strings.Split(frame, "\n") {
			if strings.Contains(row, "shell") && strings.Contains(row, "fixture") {
				u.screen.EventQ() <- tcell.NewEventMouse(3, y, tcell.Button1, 0)
				return
			}
		}
		t.Fatalf("tool row not found:\n%s", frame)
	}
	check := func() {
		t.Helper()
		if frame := u.wait(t, "M model text"); !strings.Contains(frame, "human detail fixture") {
			t.Fatalf("default inspector no longer presents human details:\n%s", frame)
		}
		u.typeText("m")
		frame := u.wait(t, delivered)
		if !strings.Contains(frame, "Delivered model text") {
			t.Fatalf("model text not distinct from human detail:\n%s", frame)
		}
		u.typeText("m")
		u.wait(t, "M model text")
		u.key(tcell.KeyEscape)
	}
	click(frame)
	check()
	u.typeText(fmt.Sprintf("/inspect %d", id))
	u.key(tcell.KeyEnter)
	check()
	if err := u.runtime.Store.RenameSession(u.runtime.Current(), "Replayed model fixture"); err != nil {
		t.Fatal(err)
	}
	u.typeText("/load " + u.runtime.Current())
	u.key(tcell.KeyEnter)
	click(u.wait(t, "Replayed model fixture"))
	check()
}
