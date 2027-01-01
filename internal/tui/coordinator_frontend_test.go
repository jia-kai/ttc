package tui

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v3"
	contextbuild "ttc/internal/context"
	"ttc/internal/history"
	"ttc/internal/llm"
	"ttc/internal/session"
	"ttc/internal/skills"
	"ttc/internal/tool"
	"ttc/internal/workspace"
)

func coordinatorFrontendFixture(t *testing.T) *frontendController {
	t.Helper()
	store, err := history.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	w, err := workspace.Open(t.TempDir(), store)
	if err != nil {
		t.Fatal(err)
	}
	r, err := session.New(context.Background(), store, w, &llm.Script{}, llm.Selection{Provider: "script", Model: llm.ScriptModel(), Variant: "none"}, session.StartupOptions{DisableAutoName: true}, &skills.Catalog{}, tool.WebSearchConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return &frontendController{frontend: &Frontend{Runtime: r, Output: io.Discard}, view: newTranscript(), draft: newComposer(""), completion: &completionMenu{}, observedGeneration: r.Generation(), generation: r.Generation()}
}

func TestCoordinatorLateRestorePreservesNewerDraftAndAttachments(t *testing.T) {
	c := coordinatorFrontendFixture(t)
	c.draft.set("newer typing")
	c.attachments = []contextbuild.Attachment{{Path: "new.txt", Kind: "text", Text: "new snapshot"}}
	returned := contextbuild.Input{Text: "old rejected input", Attachments: []contextbuild.Attachment{{Path: "old.txt", Kind: "text", Text: "old immutable snapshot"}}}
	if err := c.handleUpdate(session.Update{Result: &session.OperationResult{Kind: session.RequestInput, Restored: &returned}}); err != nil {
		t.Fatal(err)
	}
	if c.draft.text != "newer typing\n\nold rejected input" {
		t.Fatal("late rejection overwrote newer draft", c.draft.text)
	}
	if len(c.attachments) != 2 || c.attachments[0].Text != "new snapshot" || c.attachments[1].Text != "old immutable snapshot" {
		t.Fatal("late rejection replaced attachment ownership", c.attachments)
	}
}

func TestCoordinatorEnterCapturesRenderedIdentityNotUnseenProjection(t *testing.T) {
	c := coordinatorFrontendFixture(t)
	c.operationID = 23 // Received but not drawn.
	c.observedOperationID = 11
	c.draft.set("guidance for displayed turn")
	next := c.handleComposerKey(tcell.NewEventKey(tcell.KeyEnter, "", 0))
	if !next.ready || next.operationID != 11 || next.generation != c.observedGeneration {
		t.Fatal("Enter retargeted an unseen execution", next)
	}
	c.operationID = 24
	c.busy = true
	c.observedOperationID = 0
	c.draft.set("displayed idle input")
	next = c.handleComposerKey(tcell.NewEventKey(tcell.KeyEnter, "", 0))
	if !next.ready || next.operationID != 0 {
		t.Fatal("unseen busy state converted idle input to steering", next)
	}
}

func TestCoordinatorOldControlResultCannotClearReplacementProjection(t *testing.T) {
	c := coordinatorFrontendFixture(t)
	c.operationID = 29
	c.busy = true
	if err := c.handleUpdate(session.Update{Result: &session.OperationResult{OperationID: 11, Generation: c.generation, Kind: session.RequestReconnect, Text: "Connections reset"}}); err != nil {
		t.Fatal(err)
	}
	if !c.busy || c.operationID != 29 {
		t.Fatal("old result cleared newer execution projection", c.busy, c.operationID)
	}
	if !strings.Contains(c.view.lines[len(c.view.lines)-1].text, "Connections reset") {
		t.Fatal("control result was not projected")
	}
}

func TestCoordinatorSteerRecallPreservesEditsMadeInFlight(t *testing.T) {
	c := coordinatorFrontendFixture(t)
	c.recallingSteer = true
	c.draft.insert("new typing")
	c.attachments = []contextbuild.Attachment{{Path: "new.txt", Text: "new snapshot"}}
	original := contextbuild.Input{Text: "original steer", Attachments: []contextbuild.Attachment{{Path: "old.txt", Text: "original snapshot"}}}
	if err := c.handleUpdate(session.Update{Result: &session.OperationResult{Kind: session.RequestCancelSteer, Restored: &original}}); err != nil {
		t.Fatal(err)
	}
	if c.recallingSteer || c.draft.text != "new typing\n\noriginal steer" || len(c.attachments) != 2 || c.attachments[0].Text != "new snapshot" || c.attachments[1].Text != "original snapshot" {
		t.Fatal("steer recall lost edits", c.draft.text, c.attachments)
	}
}

func TestRestoreDuringExternalEditor(t *testing.T) {
	for _, tc := range []struct {
		kind session.RequestKind
		err  error
		want string
	}{
		{session.RequestCancelSteer, nil, "edited\n\nreturned"},
		{session.RequestInput, errors.New("failed"), "original\n\nreturned"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			c := newPickerFocusController(t, func(f *Frontend) {
				f.EditInput = func(context.Context, string) (string, error) { return "edited", tc.err }
			})
			c.draft.set("original")
			c.startEditor()
			returned := contextbuild.Input{Text: "returned", Attachments: []contextbuild.Attachment{{Path: "notes"}}}
			if err := c.handleUpdate(session.Update{Result: &session.OperationResult{Kind: tc.kind, Restored: &returned}}); err != nil {
				t.Fatal(err)
			}
			select {
			case result := <-c.editorDone:
				if err := c.handleEditorResult(result); err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("editor did not finish")
			}
			if c.draft.text != tc.want || len(c.attachments) != 1 || c.attachments[0].Path != "notes" {
				t.Fatal("editor lost returned input", c.draft.text, c.attachments)
			}
		})
	}
}

func TestPlainInputSteersAndRecallNeverLeaksAttachments(t *testing.T) {
	var output strings.Builder
	p := &helpTestProvider{requests: make(chan llm.Request, 4), release: make(chan struct{})}
	c := newAsyncTestController(t, p, func(f *Frontend) {
		f.Input = strings.NewReader("start\nsteer\n/cancel-steer\nother\n")
		f.Output = &output
	})
	// Drain exactly one line at a time through the normal stdin gate. An
	// already buffered second line must see the first line's active turn.
	for _, line := range []string{"start", "steer", "/cancel-steer", "other"} {
		if line == "steer" {
			c.attachments = []contextbuild.Attachment{{Path: "note", Kind: "text", Text: "snapshot"}}
		}
		for {
			next, stop, err := c.receiveOne()
			if err != nil || stop {
				t.Fatal(stop, err)
			}
			if err := c.drawFrame(); err != nil {
				t.Fatal(err)
			}
			if !next.ready {
				continue
			}
			if line == "steer" {
				// The stdin gate confirms an active turn, not model request
				// admission. Hold the first request in flight so neither steer
				// can be admitted before we recall it.
				helpTestRequest(t, p, "start")
			}
			if next.text != line || c.submit(next) {
				t.Fatal("unexpected plain submission", next)
			}
			break
		}
	}
	for c.plainGateRequest != 0 {
		nextControllerUpdate(t, c)
	}
	if !strings.Contains(output.String(), "Returned input: steer") || !strings.Contains(output.String(), "Reattach before resending: note") || c.hasDraft() {
		t.Fatal("plain recall must return input to stdout, not the hidden composer", output.String())
	}
	last, err := c.frontend.Runtime.CancelSteer()
	if err != nil || last.Text != "other" || len(last.Attachments) != 0 {
		t.Fatal("plain steer reused cancelled attachments", last, err)
	}
}
