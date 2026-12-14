package tui

import (
	"testing"
	"time"
	"ttc/internal/historytest"

	"github.com/gdamore/tcell/v3"
	"ttc/internal/llm"
)

func TestAltEnterDoesNotSubmit(t *testing.T) {
	for _, ev := range []*tcell.EventKey{
		tcell.NewEventKey(tcell.KeyEnter, "", tcell.ModAlt),
		tcell.NewEventKey(tcell.KeyRune, "m", tcell.ModAlt|tcell.ModCtrl),
		tcell.NewEventKey(tcell.KeyRune, "j", tcell.ModAlt|tcell.ModCtrl),
	} {
		c := pasteTestController()
		c.draft.set("draft")
		for _, busy := range []bool{false, true} {
			c.busy = busy
			if next := c.handleKey(ev); next.ready || c.draft.text != "draft" {
				t.Fatalf("%v changed or submitted draft (busy=%v)", ev, busy)
			}
		}
	}
}

func TestEnterSendsWhenIdleAndSteersWhenBusy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		await bool
	}{
		{"enter", false},
		{"before_indefinite_await", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := llm.ScriptResponse{Prefix: "user: start", Text: "First boundary settles"}
			if tc.await {
				// Pending steers must wake await without a deadline or further input.
				first.Text = ""
				first.Calls = []llm.ToolCall{{ID: "park", Name: "await", Arguments: []byte(`{}`)}}
			}
			p := &questionTestProvider{Script: llm.Script{Responses: []llm.ScriptResponse{
				first,
				{Prefix: "user: change direction", Text: "Steering accepted"},
			}}, ready: make(chan struct{}), release: make(chan struct{})}
			u := newQuestionTestUI(t, p)
			u.typeText("start")
			u.key(tcell.KeyEnter)
			select {
			case <-p.ready:
			case <-time.After(3 * time.Second):
				t.Fatal("request did not start")
			}
			u.typeText("first steer")
			u.key(tcell.KeyEnter)
			u.wait(t, "Steer · first steer")
			u.typeText("change direction")
			u.key(tcell.KeyEnter)
			u.wait(t, "Steer · change direction")
			if count, _ := u.runtime.SteeringPreview(0); count != 2 {
				t.Fatal("wrong pending steer count", count)
			}
			var pendingEntries int
			if err := historytest.DB(t, u.runtime.Store).QueryRow(`SELECT count(*) FROM entries WHERE role='user' AND json_extract(content_json,'$.content') IN ('first steer','change direction')`).Scan(&pendingEntries); err != nil || pendingEntries != 0 {
				t.Fatal("pending inputs entered history before admission", pendingEntries, err)
			}
			close(p.release)
			u.wait(t, "Steering accepted")
			u.wait(t, "Turn complete")
			var requests, codingTurns int
			if err := historytest.DB(t, u.runtime.Store).QueryRow("SELECT count(*), count(DISTINCT turn_id) FROM model_requests WHERE purpose='coding'").Scan(&requests, &codingTurns); err != nil || requests != 2 || codingTurns != 1 {
				t.Fatal("steers did not resume the same coding turn", requests, codingTurns, err)
			}
			messages, err := u.runtime.Store.Messages(u.runtime.Current())
			if err != nil {
				t.Fatal(err)
			}
			var humans []llm.Message
			for _, m := range messages {
				if m.Type == llm.TypeUserInput {
					humans = append(humans, m)
				}
			}
			if len(humans) != 3 {
				t.Fatal("inputs lost or duplicated", humans)
			}
			for i, want := range []struct{ text, source string }{{"start", "normal"}, {"first steer", "steer"}, {"change direction", "steer"}} {
				if humans[i].Content != want.text || humans[i].InputSource != want.source {
					t.Fatal("input order or provenance changed", humans)
				}
			}
		})
	}
}
