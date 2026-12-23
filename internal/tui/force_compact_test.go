package tui

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
	"ttc/internal/session"
)

func compactTestController() *frontendController {
	return &frontendController{
		frontend: &Frontend{Runtime: &session.Runtime{}},
		ctx:      context.Background(),
		view:     newTranscript(), sidebar: newSidebar(),
		draft: newComposer("preserved draft"), notificationPaused: true,
		attachments: []contextbuild.Attachment{{Path: "draft.txt"}},
	}
}

func TestManualCompactionReplaysOnlyFrozenHandoff(t *testing.T) {
	for _, command := range []string{"/compact", "/force-compact"} {
		for _, plain := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/plain=%t", command, plain), func(t *testing.T) {
				var output strings.Builder
				provider := &llm.Script{Responses: []llm.ScriptResponse{
					{Text: strings.Repeat("Completed research. ", 1000)}, // Exceed the retained suffix.
					{Text: "Manual summary"}, {Text: "Late response"},
				}}
				c := newAsyncTestController(t, provider, func(f *Frontend) {
					f.Output = &output
					if _, err := f.Runtime.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Seed history"}); err != nil {
						t.Fatal(err)
					}
				})
				c.frontend.Plain = plain
				output.Reset()
				r := c.frontend.Runtime
				// Delay the frontend until a full later turn is already durable.
				var buffered []session.Update
				for _, request := range []session.Request{
					{Kind: session.RequestCommand, Command: command},
					{Kind: session.RequestInput, Input: contextbuild.Input{Text: "Late prompt"}},
				} {
					request.Generation = r.Generation()
					if _, err := r.Coordinator().Submit(request); err != nil {
						t.Fatal(err)
					}
					var result *session.OperationResult
					for result == nil || !result.Foreground {
						select {
						case update := <-c.updates:
							buffered = append(buffered, update)
							result = update.Result
							if result != nil && result.Err != nil {
								t.Fatal(result.Err)
							}
						case <-time.After(3 * time.Second):
							t.Fatal("missing result", request.Kind)
						}
					}
				}
				const transient = "Live progress before settlement"
				for _, update := range buffered {
					if err := c.handleUpdate(update); err != nil {
						t.Fatal(err)
					}
					if event := update.Event; event != nil && event.Kind == "continuation" {
						if !c.busy || c.modal.window != nil || strings.Contains(output.String(), "## Compacted") {
							t.Fatal("presented command result before settlement")
						}
						// A non-persisted live row would be lost to a second replay.
						if err := c.handleRuntimeEvent(session.Event{Kind: "status", SessionID: r.Current(), Generation: r.Generation(), Text: transient}); err != nil {
							t.Fatal(err)
						}
					}
				}
				var transcript strings.Builder
				for _, row := range c.view.lines {
					fmt.Fprintln(&transcript, row.text)
				}
				for _, text := range []string{transient, "Late prompt", "Late response"} {
					if strings.Count(transcript.String(), text) != 1 || plain && strings.Count(output.String(), text) != 1 {
						t.Fatalf("lost or duplicated %q: transcript=%q plain=%q", text, transcript.String(), output.String())
					}
				}
				if plain {
					if strings.Count(output.String(), "## Compacted") != 1 || c.modal.window != nil {
						t.Fatal("expected one plain summary", output.String())
					}
				} else if w := c.modal.window; w == nil || !w.Markdown || !strings.Contains(w.Text, "Manual summary") {
					t.Fatal("missing command summary", w)
				}
			})
		}
	}
}

func TestUndoAfterCompactionRestoresPreviewAndInspectableSummary(t *testing.T) {
	c := newAsyncTestController(t, &llm.Script{Responses: []llm.ScriptResponse{
		{Text: strings.Repeat("Prior work. ", 2000)}, {Text: "Saved findings"}, {Text: "Later reply"},
	}}, nil)
	for _, text := range []string{"Earlier task", "/compact", "Later task", "/undo"} {
		c.submit(frontendSubmission{ready: true, text: text})
		for {
			result := nextControllerUpdate(t, c).Result
			if result == nil {
				continue
			}
			if result.Err != nil {
				t.Fatal(text, result.Err)
			}
			if result.Foreground {
				break
			}
		}
	}
	var preview, summary bool
	for _, row := range c.view.lines {
		if strings.Contains(row.text, "Later") || row.revision != 0 {
			t.Fatal("undo leaked discarded work or audit", row)
		}
		if strings.Contains(row.text, "Earlier task") {
			preview = row.human && !row.brief && !summary
		}
		if strings.Contains(row.text, "Compaction context") {
			summary = row.action == actionInspect && row.inspectID > 0
		}
	}
	if !preview || !summary {
		t.Fatal("missing ordered preview and inspectable summary", c.view.lines)
	}
}

func TestCompactionCommandsUseGenericBusyGuard(t *testing.T) {
	for _, command := range []string{"/compact", "/force-compact topic"} {
		for _, commandBusy := range []bool{false, true} {
			p := &helpTestProvider{requests: make(chan llm.Request, 4), release: make(chan struct{})}
			c := newAsyncTestController(t, p, func(f *Frontend) {
				if commandBusy {
					f.Runtime.Provider = &llm.Script{Responses: []llm.ScriptResponse{{Text: "Seed answer"}}}
					if _, err := f.Runtime.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Seed history"}); err != nil {
						t.Fatal(err)
					}
					f.Runtime.Provider = p
				}
			})
			if commandBusy {
				c.submitCommand("/compact")
			} else {
				c.submit(frontendSubmission{ready: true, text: "active task"})
			}
			waitControllerState(t, c, func(state session.CoordinatorState) bool { return state.Busy && state.CommandBusy == commandBusy })
			paused := c.notificationPaused
			c.submitCommand(command)
			result := waitControllerResult(t, c, session.RequestCommand)
			if result.Err == nil || !strings.Contains(result.Err.Error(), "idle turn") || result.Foreground || !c.busy || c.commandBusy != commandBusy || c.notificationPaused != paused {
				t.Fatal("busy compaction changed scheduling or bypassed admission", command, commandBusy, result)
			}
		}
	}
}

func TestCompactionCommandSchedulingMarksMarkdownWithoutResumingEarly(t *testing.T) {
	for _, command := range []string{"/compact", "/compact topic", "/force-compact", "/force-compact topic"} {
		t.Run(command, func(t *testing.T) {
			c := newAsyncTestController(t, nil, nil)
			// A failed initial attempt establishes coordinator-owned recovery pause.
			c.submitCommand("/compact")
			waitControllerResult(t, c, session.RequestCommand)
			if c.busy || !c.notificationPaused {
				t.Fatal("terminal result preceded its matching idle/paused projection")
			}
			c.submitCommand(command)
			waitControllerState(t, c, func(state session.CoordinatorState) bool { return state.Busy && state.CommandBusy })
			if !c.notificationPaused || c.started.IsZero() {
				t.Fatal("starting asynchronous recovery resumed notifications")
			}
			result := waitControllerResult(t, c, session.RequestCommand)
			if result.Command != strings.Fields(command)[0] || !result.Markdown || result.Err == nil || !strings.Contains(result.Err.Error(), "session is empty") {
				t.Fatalf("blank-session compaction result lost routing or Markdown: %+v", result)
			}
			if c.busy || !c.notificationPaused {
				t.Fatal("failed recovery result preceded its matching idle/paused projection")
			}
		})
	}
}

func TestCompactionCommandResultsPreserveDraftAndResumeOnlyOnSuccess(t *testing.T) {
	for _, command := range []string{"/compact", "/force-compact"} {
		for _, failure := range []error{nil, errors.New("provider rejected request"), context.Canceled, context.DeadlineExceeded} {
			name := command + "/success"
			if failure != nil {
				name = command + "/" + failure.Error()
			}
			t.Run(name, func(t *testing.T) {
				c := compactTestController()
				c.busy, c.commandBusy = true, true
				// Failure must pause even when the user started from an unpaused state.
				c.notificationPaused = failure == nil
				attachments := append([]contextbuild.Attachment(nil), c.attachments...)
				if err := c.handleUpdate(session.Update{
					State:  &session.CoordinatorState{NotificationPaused: failure != nil},
					Result: &session.OperationResult{Foreground: true, Kind: session.RequestCommand, Command: command, Text: "# Context summary", Markdown: true, Err: failure},
				}); err != nil {
					t.Fatal(err)
				}
				if c.busy || c.commandBusy || c.notificationPaused != (failure != nil) {
					t.Fatal("compaction result did not clear busy state or apply recovery policy")
				}
				if !reflect.DeepEqual(c.attachments, attachments) || c.draft.text != "preserved draft" {
					t.Fatal("compaction result consumed attachments or draft")
				}
				if failure == nil {
					if c.modal.window == nil || !c.modal.window.Markdown || c.modal.window.Text != "# Context summary" || c.modal.window.Title != "Command result" {
						t.Fatal("successful compaction did not open the Markdown command popup", c.modal.window)
					}
				} else if c.modal.window != nil || len(c.view.lines) != 2 || !strings.Contains(c.view.lines[1].text, "pending notifications remain queued") {
					t.Fatal("failed compaction did not report queued-notification pause")
				}
			})
		}
	}
}

func TestForceCompactHelpExplainsNarrowExplicitAttempt(t *testing.T) {
	text, err := (&session.Runtime{}).Command("/help")
	if err != nil {
		t.Fatal(err)
	}
	var entry string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "- **/force-compact [FOCUS]**") {
			entry = line
		}
	}
	for _, required := range []string{"Explicitly attempt", "while idle", "only the summary input-size estimate guard", "provider may still reject", "retention, output limits and handoff checks remain unchanged"} {
		if !strings.Contains(entry, required) {
			t.Fatalf("force-compaction help omits %q: %s", required, entry)
		}
	}
}
