package tui

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"ttc/internal/historytest"

	"github.com/gdamore/tcell/v3"
	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
	"ttc/internal/session"
)

// cancelInputProvider gates the first response while the UI modifies pending
// inputs and records the exact frozen request received at each admission.
type cancelInputProvider struct {
	llm.Script
	requests chan llm.Request
	release  chan struct{}
	first    bool
}

func (p *cancelInputProvider) Stream(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
	select {
	case p.requests <- req:
	case <-ctx.Done():
		return ctx.Err()
	}
	if !p.first {
		p.first = true
		select {
		case <-p.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return p.Script.Stream(ctx, req, emit)
}

func cancelTestRequest(t *testing.T, p *cancelInputProvider) llm.Request {
	t.Helper()
	select {
	case req := <-p.requests:
		return req
	case <-time.After(3 * time.Second):
		t.Fatal("request did not start")
		return llm.Request{}
	}
}

func newCancelInputUI(t *testing.T, responses []llm.ScriptResponse) (*questionTestUI, *cancelInputProvider) {
	t.Helper()
	p := &cancelInputProvider{Script: llm.Script{Responses: responses}, requests: make(chan llm.Request, 8), release: make(chan struct{})}
	u := newQuestionTestUIWithSetup(t, p, nil, func(r *session.Runtime) {
		selection := r.CurrentSelection()
		selection.Model.ID = "cancel-image-fixture"
		selection.Model.Images = true
		if err := r.RequestModel(selection); err != nil {
			t.Fatal(err)
		}
	})
	u.typeText("initial")
	u.key(tcell.KeyEnter)
	cancelTestRequest(t, p)
	// Enter targets the last rendered operation, not the provider's state.
	// Wait for the active turn to be visible before submitting pending inputs.
	u.wait(t, "Working · ")
	return u, p
}

func pasteCancelInput(u *questionTestUI, text string) {
	u.screen.EventQ() <- tcell.NewEventPaste(true)
	for _, r := range text {
		switch r {
		case '\n':
			u.key(tcell.KeyEnter)
		case '\t':
			u.key(tcell.KeyTab)
		default:
			u.screen.EventQ() <- tcell.NewEventKey(tcell.KeyRune, string(r), 0)
		}
	}
	u.screen.EventQ() <- tcell.NewEventPaste(false)
}

func recallSteerKey(u *questionTestUI) {
	u.screen.EventQ() <- tcell.NewEventKey(tcell.KeyUp, "", tcell.ModCtrl)
}

func recallSteerCommand(u *questionTestUI) {
	u.typeText("/cancel-steer")
	u.key(tcell.KeyEnter)
}

func TestCancelSteerRequiresEmptyComposer(t *testing.T) {
	const warning = "Clear the draft and attachments before recalling a steer"
	for _, tc := range []struct {
		name                string
		draft               string
		attached, attaching bool
	}{
		{name: "text", draft: "unfinished draft"},
		{name: "whitespace", draft: "  "},
		{name: "attachment", attached: true},
		{name: "preparing attachment", attaching: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := coordinatorFrontendFixture(t)
			c.draft.set(tc.draft)
			c.attaching = tc.attaching
			var want []contextbuild.Attachment
			if tc.attached {
				want = []contextbuild.Attachment{{Path: "draft.txt", Kind: "text", Text: "draft snapshot"}}
				c.attachments = append(c.attachments, want...)
			}
			c.handleComposerKey(tcell.NewEventKey(tcell.KeyUp, "", tcell.ModCtrl))
			c.submitCommand("/cancel-steer")
			if len(c.view.lines) != 2 || c.view.lines[0].text != warning || c.view.lines[1].text != warning {
				t.Fatal("expected a warning for both recall paths", c.view.lines)
			}
			if c.recallingSteer || c.draft.text != tc.draft || !reflect.DeepEqual(c.attachments, want) || c.attaching != tc.attaching {
				t.Fatal("recall disturbed the composer", c.draft.text, c.attachments, c.attaching)
			}
		})
	}
}

func TestCancelSteerRefusesConcurrentRecall(t *testing.T) {
	c := coordinatorFrontendFixture(t)
	// The unstarted coordinator would reject a duplicate request and clear
	// the in-flight flag. Neither path should reach it until the result arrives.
	c.coordinator = c.frontend.Runtime.Coordinator()
	c.recallingSteer = true
	c.handleComposerKey(tcell.NewEventKey(tcell.KeyUp, "", tcell.ModCtrl))
	c.submitCommand("/cancel-steer")
	if !c.recallingSteer {
		t.Fatal("duplicate recall displaced the outstanding request")
	}
	if err := c.handleUpdate(session.Update{Result: &session.OperationResult{Kind: session.RequestCancelSteer}}); err != nil {
		t.Fatal(err)
	}
	if c.recallingSteer {
		t.Fatal("completed recall still blocks new requests")
	}
}

func TestClearDraftDiscardsAttachmentsBeforeRecall(t *testing.T) {
	c := coordinatorFrontendFixture(t)
	c.attachments = []contextbuild.Attachment{{Path: "old.txt"}}
	ctx, cancel := context.WithCancel(context.Background())
	c.attaching, c.cancelAttachment = true, cancel
	if next, handled := c.handleGlobalKey(tcell.NewEventKey(tcell.KeyCtrlC, "", 0)); !handled || next.ready || ctx.Err() == nil {
		t.Fatal("Ctrl+C should clear attachments rather than quit")
	}
	c.handleAttachmentResult(attachmentResult{generation: c.generation, attachment: contextbuild.Attachment{Path: "late.txt"}})
	if c.hasDraft() {
		t.Fatal("cleared attachment returned to composer", c.attachments)
	}
}

func TestCancelSteerRestoresFullTextAndAttachmentSnapshots(t *testing.T) {
	for name, recall := range map[string]func(*questionTestUI){"Ctrl+Up": recallSteerKey, "/cancel-steer": recallSteerCommand} {
		t.Run(name, func(t *testing.T) {
			u, p := newCancelInputUI(t, []llm.ScriptResponse{{Text: "Initial settled."}, {Text: "Restored settled."}})
			pasteCancelInput(u, "older pending input")
			u.key(tcell.KeyEnter)
			u.wait(t, "Steer · older pending input")
			textPath := filepath.Join(u.runtime.Workspace.Root, "snapshot.txt")
			dirPath := filepath.Join(u.runtime.Workspace.Root, "directory")
			imagePath := filepath.Join(u.runtime.Workspace.Root, "image.png")
			if err := os.WriteFile(textPath, []byte("original snapshot"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dirPath, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dirPath, "original.txt"), []byte("entry"), 0600); err != nil {
				t.Fatal(err)
			}
			image, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(imagePath, image, 0600); err != nil {
				t.Fatal(err)
			}
			var snapshots []contextbuild.Attachment
			for _, path := range []string{textPath, dirPath, imagePath} {
				a, err := contextbuild.Snapshot(context.Background(), path, (llm.ModelSpec{Images: true}).BinaryFileTypes())
				if err != nil {
					t.Fatal(err)
				}
				snapshots = append(snapshots, a)
				u.typeText("/attach " + path)
				u.key(tcell.KeyEnter)
				u.wait(t, fmt.Sprintf("%d attachments", len(snapshots)))
			}
			const suffix = "\n\tλ final line  "
			original := "  original " + strings.Repeat("long text ", 24) + suffix
			pasteCancelInput(u, original)
			u.screen.EventQ() <- tcell.NewEventKey(tcell.KeyEnter, "", tcell.ModAlt)
			u.wait(t, "Steer · original")
			for _, path := range []string{textPath, dirPath, imagePath} {
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			}
			recall(u)
			frame := u.wait(t, "Cancelled pending input")
			if !strings.Contains(frame, "λ final line") || !strings.Contains(frame, "3 attachments") {
				t.Fatal("composer did not restore complete input", frame)
			}
			// Resubmit without reattaching: removed paths cannot be read again.
			u.key(tcell.KeyEnter)
			u.wait(t, "Steer · original")
			close(p.release)
			u.wait(t, "Restored settled.")
			u.wait(t, "Turn complete")
			req := cancelTestRequest(t, p)
			want := (contextbuild.Input{Text: original, Attachments: snapshots}).Message()
			got := latestHumanInput(req)
			want.InputSource = "steer"
			want.InputTimeMS = originalInputCommitTime(t, u, want.Content)
			if !reflect.DeepEqual(got, want) {
				b, _ := json.Marshal(got)
				t.Fatalf("restored input changed: %s\nwant %#v", b, want)
			}
			foundOlder := false
			for _, m := range req.Messages {
				foundOlder = foundOlder || m.Content == "older pending input" && m.InputSource == "steer"
			}
			if !foundOlder {
				t.Fatal("older steer was not preserved")
			}
		})
	}
}

func originalInputCommitTime(t *testing.T, u *questionTestUI, content string) int64 {
	t.Helper()
	var count int
	var committed int64
	if err := historytest.DB(t, u.runtime.Store).QueryRow(`SELECT count(*),coalesce(min(created_ms),0) FROM entries
		WHERE kind='message' AND role='user' AND model_visible=1 AND source_id IS NULL
		AND json_extract(content_json,'$.type')='user_input'
		AND json_extract(content_json,'$.content')=?`, content).Scan(&count, &committed); err != nil || count != 1 || committed <= 0 {
		t.Fatal("expected one original committed input", count, committed, err)
	}
	return committed
}

func latestHumanInput(req llm.Request) llm.Message {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Type == llm.TypeUserInput {
			// Ordinary admission assertions use semantic identity, not user-role
			// shortcuts. Compaction tests inspect retained transport separately.
			return req.Messages[i]
		}
	}
	return llm.Message{}
}

func assertOnlyInitialInput(t *testing.T, u *questionTestUI) {
	t.Helper()
	for _, query := range []string{
		"SELECT count(*) FROM model_requests",
		"SELECT count(*) FROM entries WHERE role='user' AND model_visible=1",
		"SELECT count(*) FROM turns",
	} {
		var count int
		if err := historytest.DB(t, u.runtime.Store).QueryRow(query).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s: got %d, want 1 (error: %v)", query, count, err)
		}
	}
	if count, _ := u.runtime.SteeringPreview(0); count != 0 {
		t.Fatalf("%d steers still pending", count)
	}
}

func TestCancelSteerLIFOLeavesNoHistoryOrCheckpoints(t *testing.T) {
	u, p := newCancelInputUI(t, []llm.ScriptResponse{{Text: "Only initial settles."}})
	for _, text := range []string{"oldest pending", "newest pending"} {
		u.typeText(text)
		u.key(tcell.KeyEnter)
		u.wait(t, "Steer · "+text)
	}
	recallSteerKey(u)
	u.wait(t, "> newest pending")
	u.key(tcell.KeyCtrlC)
	recallSteerCommand(u)
	u.wait(t, "> oldest pending")
	u.key(tcell.KeyCtrlC)
	recallSteerKey(u)
	u.wait(t, "no pending steering instruction to cancel")
	close(p.release)
	u.wait(t, "Turn complete")
	// An idle local command also must not start inference.
	recallSteerCommand(u)
	u.wait(t, "no pending steering instruction to cancel")
	assertOnlyInitialInput(t, u)
}

func TestCancelCommandsDoNotSettleDismissedQuestions(t *testing.T) {
	u := newQuestionTestUI(t, &llm.Script{Responses: questionScript()})
	u.typeText("ask")
	u.key(tcell.KeyEnter)
	u.wait(t, "Choose a method?")
	u.key(tcell.KeyEscape)
	u.wait(t, "What would you like to do instead?")
	recallSteerCommand(u)
	u.wait(t, "no pending steering instruction to cancel")
	if form := u.runtime.PendingQuestion(); form == nil || !form.Dismissed {
		t.Fatal("local cancellation settled the dismissed question", form)
	}
	assertOnlyInitialInput(t, u)
}

func TestCancelRestoredInputDoesNotSettleDismissedQuestions(t *testing.T) {
	for name, recall := range map[string]func(*questionTestUI){"Ctrl+Up": recallSteerKey, "/cancel-steer": recallSteerCommand} {
		t.Run(name, func(t *testing.T) {
			u, p := newCancelInputUI(t, questionScript())
			u.typeText("restore rather than submit")
			u.key(tcell.KeyEnter)
			u.wait(t, "Steer · restore rather than submit")
			close(p.release)
			u.wait(t, "Choose a method?")
			u.key(tcell.KeyEscape)
			u.wait(t, "What would you like to do instead?")
			recall(u)
			u.wait(t, "> restore rather than submit")
			form := u.runtime.PendingQuestion()
			if form == nil || !form.Dismissed {
				t.Fatal("restoring pending input settled the question", form)
			}
			assertOnlyInitialInput(t, u)
		})
	}
}
