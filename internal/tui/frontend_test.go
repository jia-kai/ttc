package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"ttc/internal/history"
	"ttc/internal/llm"
	"ttc/internal/scratch"
	"ttc/internal/session"
	"ttc/internal/skills"
	"ttc/internal/tool"
	"ttc/internal/workspace"

	"github.com/gdamore/tcell/v3"
)

func TestDirectRowsDoNotOpenPayloadWindows(t *testing.T) {
	if _, err := scratch.Verify(); err != nil {
		t.Fatal(err)
	}
	store, e := history.Open(filepath.Join(t.TempDir(), "data"))
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	w, e := workspace.Open(t.TempDir(), store)
	if e != nil {
		t.Fatal(e)
	}

	selection := llm.Selection{Provider: "script", Model: llm.ScriptModel(), Variant: "none"}
	catalog, _ := skills.Discover(context.Background(), w.Root, "")
	r, e := session.New(context.Background(), store, w, &llm.Script{Responses: []llm.ScriptResponse{{Text: "Done."}}}, selection, session.StartupOptions{DisableAutoName: true}, catalog, tool.WebSearchConfig{}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	// Keep a startup notice ahead of the turn while exercising direct-row
	// mouse and keyboard navigation without granting payload inspection.
	screen := &observedScreen{Screen: newTestScreen(t), frames: make(chan string, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := Frontend{Runtime: r, Notices: []string{"Ready for input"}, Screen: screen, Output: io.Discard}
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("frontend did not stop")
		}
	}()

	latest := ""
	wait := func(needle string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case latest = <-screen.frames:
			case <-time.After(time.Millisecond):
			}
			if strings.Contains(latest, needle) {
				return
			}
		}
		t.Fatalf("screen missing %q: %s", needle, latest)
	}
	wait(selection.Model.ID + " · " + selection.Variant)
	screen.SetSize(100, 30)
	screen.EventQ() <- tcell.NewEventResize(100, 30)
	wait("Ready for input")
	for _, ch := range "hello" {
		screen.EventQ() <- tcell.NewEventKey(tcell.KeyRune, string(ch), 0)
	}
	screen.EventQ() <- tcell.NewEventKey(tcell.KeyEnter, "", 0)
	wait("Turn complete")
	if strings.Contains(latest, "You are TTC") {
		t.Fatal("system body leaked into main conversation")
	}
	if strings.Contains(latest, "System prompt") {
		t.Fatal("duplicate protocol placeholder visible", latest)
	}
	for y, row := range strings.Split(latest, "\n") {
		if strings.Contains(row, "Done.") {
			screen.EventQ() <- tcell.NewEventMouse(3, y, tcell.Button1, 0)
			break
		}
	}
	screen.EventQ() <- tcell.NewEventKey(tcell.KeyUp, "", tcell.ModAlt)
	screen.EventQ() <- tcell.NewEventKey(tcell.KeyTab, "", 0)
	for _, ch := range "still composing" {
		screen.EventQ() <- tcell.NewEventKey(tcell.KeyRune, string(ch), 0)
	}
	wait("still composing")
	if strings.Contains(latest, "Message metadata:") || strings.Contains(latest, "You are TTC") {
		t.Fatal("direct row opened payload inspector", latest)
	}
}

func TestSessionSwitchDrainsBackgroundCompletionEvents(t *testing.T) {
	if _, err := scratch.Verify(); err != nil {
		t.Fatal(err)
	}
	store, err := history.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	w, err := workspace.Open(t.TempDir(), store)
	if err != nil {
		t.Fatal(err)
	}

	selection := llm.Selection{Provider: "script", Model: llm.ScriptModel(), Variant: "none"}
	catalog, err := skills.Discover(context.Background(), w.Root, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	completion, release := make(chan session.Event, 1), make(chan struct{})
	r, err := session.New(ctx, store, w, &llm.Script{}, selection, session.StartupOptions{DisableAutoName: true}, catalog, tool.WebSearchConfig{}, func(event session.Event) {
		if event.Kind == "job" {
			completion <- event
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() { cancel(); r.Close() }()
	seedGatedShellFixtures(t, r, "job cancelled by switch")
	oldSession, oldGeneration := r.Current(), r.Generation()
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	output := make(chan string, 16)
	f := Frontend{Runtime: r, Input: input, Output: eventWriter{output}, Plain: true}
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("frontend did not stop")
		}
	}()
	if _, err := io.WriteString(writer, "/new\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-completion:
		if event.SessionID != oldSession || event.Generation != oldGeneration || event.EntryID == 0 || !strings.Contains(event.Text, "job cancelled by switch") {
			t.Fatalf("unexpected completion from retiring session: %+v", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session switch did not cancel background job")
	}
	// The old job's ordered update is still in flight. The frontend must drain
	// it and settle the switch without surfacing it in the replacement session.
	close(release)
	deadline := time.After(3 * time.Second)
	for {
		select {
		case text := <-output:
			if strings.Contains(text, "New session") {
				if r.Current() == oldSession || len(r.LiveJobs()) != 0 || r.HasNotifications() {
					t.Fatal("retired jobs or notifications survived the switch")
				}
				return
			}
		case <-deadline:
			t.Fatal("session switch deadlocked on a full event channel")
		}
	}
}

func shellFixtureCall(t *testing.T, label, command string, background bool) llm.ToolCall {
	t.Helper()
	args, err := json.Marshal(map[string]any{"label": label, "command": command, "background": background})
	if err != nil {
		t.Fatal(err)
	}
	return llm.ToolCall{ID: label, Name: "shell", Arguments: args}
}

// seedShellFixtures runs real shell tools before a frontend starts the
// coordinator, without advancing the test's behavioral provider script.
func seedShellFixtures(t *testing.T, r *session.Runtime, calls ...llm.ToolCall) {
	t.Helper()
	provider := r.Provider
	defer func() { r.Provider = provider }()
	r.Provider = &llm.Script{Responses: []llm.ScriptResponse{{Calls: calls}, {Text: "Shell fixtures started."}}}
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Set up shell fixtures"}); err != nil {
		t.Fatal(err)
	}
}

type gatedShellFixture struct {
	label, gate string
}

func (f gatedShellFixture) call(t *testing.T) llm.ToolCall {
	t.Helper()
	return shellFixtureCall(t, f.label, "while [ ! -f "+filepath.Base(f.gate)+" ]; do sleep 0.01; done", true)
}

func seedGatedShellFixtures(t *testing.T, r *session.Runtime, labels ...string) []gatedShellFixture {
	t.Helper()
	fixtures := make([]gatedShellFixture, len(labels))
	calls := make([]llm.ToolCall, len(labels))
	for i, label := range labels {
		gate := fmt.Sprintf(".ttc-test-release-%d", i)
		fixtures[i] = gatedShellFixture{label: label, gate: filepath.Join(r.Workspace.Root, gate)}
		calls[i] = fixtures[i].call(t)
	}
	seedShellFixtures(t, r, calls...)
	for _, fixture := range fixtures {
		fixture.runningID(t, r)
	}
	return fixtures
}

func (f gatedShellFixture) runningID(t *testing.T, r *session.Runtime) string {
	t.Helper()
	for _, job := range r.LiveJobs() {
		if job.Label == f.label && job.Kind == "shell" && job.Background {
			return job.ID
		}
	}
	t.Fatalf("shell fixture %q is not running", f.label)
	return ""
}

func (f gatedShellFixture) complete(t *testing.T, r *session.Runtime) string {
	t.Helper()
	id := f.runningID(t, r)
	if err := os.WriteFile(f.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return id
}

type eventWriter struct{ output chan<- string }

func (w eventWriter) Write(p []byte) (int, error) {
	w.output <- string(p)
	return len(p), nil
}

// testScreen uses an in-memory terminal and records cursor requests for draw assertions.
type testScreen struct {
	tcell.Screen
	term             *headlessTTY
	cursorX, cursorY int
	cursorVisible    bool
}

func newTestScreen(t *testing.T) *testScreen {
	t.Helper()
	term := newHeadlessTTY(80, 25)
	// Unit fixtures inject events directly; protocol negotiation is covered by PTYs.
	screen, err := tcell.NewTerminfoScreenFromTty(term, tcell.OptTerm("xterm"), tcell.OptColors(1<<24), tcell.OptNegotiation(false))
	if err != nil {
		t.Fatal(err)
	}
	return &testScreen{Screen: screen, term: term}
}

func (s *testScreen) SetSize(width, height int) {
	s.term.setSize(width, height)
	s.Screen.SetSize(width, height)
}

func (s *testScreen) ShowCursor(x, y int) {
	s.cursorX, s.cursorY, s.cursorVisible = x, y, x >= 0 && y >= 0
	s.Screen.ShowCursor(x, y)
}

func (s *testScreen) HideCursor() {
	s.cursorVisible = false
	s.Screen.HideCursor()
}

func screenText(s tcell.Screen) string {
	width, height := s.Size()
	var b strings.Builder
	for y := range height {
		for x := 0; x < width; {
			text, _, cells := s.Get(x, y)
			b.WriteString(text)
			x += max(1, cells)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// observedScreen snapshots frames on the frontend goroutine to avoid concurrent cell access.
type observedScreen struct {
	tcell.Screen
	frames       chan string
	mouseEnabled atomic.Bool
}

func (s *observedScreen) Show() {
	s.Screen.Show()
	select {
	case s.frames <- screenText(s.Screen):
	default:
	}
}

func (s *observedScreen) EnableMouse(flags ...tcell.MouseFlags) {
	s.Screen.EnableMouse(flags...)
	s.mouseEnabled.Store(true)
}

func (s *observedScreen) DisableMouse() {
	s.Screen.DisableMouse()
	s.mouseEnabled.Store(false)
}
