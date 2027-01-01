package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
	"ttc/internal/historytest"

	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
)

// assertRetainedProjection compares the complete canonical replacement, not
// just human text. Canonical retained metadata supplies the frozen cut time.
func assertRetainedProjection(t *testing.T, original, got []llm.Message, selection llm.Selection) {
	t.Helper()
	canonical := append([]llm.Message(nil), original...)
	for i := range canonical {
		canonical[i].State = nil
	}
	retention, err := contextbuild.Retain(canonical, selection.Model.Budget.RecentTokensMin, selection.Model.Budget.RecentTokensMax)
	if err != nil || len(retention.Inputs) != 4 || len(got) < 2 {
		t.Fatal("invalid four-input projection", retention, got, err)
	}
	at := got[1].RetainedAtMS
	if at <= 0 {
		t.Fatal("invalid canonical retention time", got[1])
	}
	inputs, err := contextbuild.RetainedInputMessages(canonical, retention.Inputs, time.UnixMilli(at))
	if err != nil {
		t.Fatal(err)
	}
	want := append([]llm.Message{llm.NewCompactionContext("Policy handoff.")}, inputs...)
	want = append(want, canonical[retention.Start:]...)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("assembled and persisted projections differ:\ngot %#v\nwant %#v", got, want)
	}
	projected, err := contextbuild.ProjectRetainedInputs(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected) != len(got)-len(inputs)+1 {
		t.Fatal("retained projection did not combine only the retained inputs", projected)
	}
	group := sessionRetainedInputs(t, projected[1])
	if len(group) != 4 {
		t.Fatal("retained projection is not one four-input user message", projected)
	}
	for i := range group {
		input := inputs[i]
		entry := group[i]
		if entry.Content != input.Content || entry.Timestamp != fmt.Sprintf("%.2f seconds before compaction", float64(at-input.InputTimeMS)/1000) || entry.Type != map[string]string{"normal": "user_input", "queue": "queued_user_input", "steer": "user_steer", "task": "child_task", "btw": "aside_task"}[input.InputSource] {
			t.Fatal("grouped input lost chronological text or provenance", entry, input)
		}
	}
	if contextbuild.Tokens(got) != contextbuild.Tokens(projected) {
		t.Fatal("canonical and grouped replacement budgets differ")
	}
}

func TestIsolatedInputTimestampUsesCommittedEntry(t *testing.T) {
	for _, aside := range []bool{false, true} {
		t.Run(fmt.Sprint(aside), func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			seedRuntime(t, r, "main task")
			actor := "sub:timestamp"
			if aside {
				actor = "main/btw_timestamp"
			}
			var task childTask
			if aside {
				turn, err := r.Store.BeginChildTurn(r.Current(), actor, r.selection)
				if err != nil {
					t.Fatal(err)
				}
				task = childTask{actor: actor, turn: turn, prompt: "committed input", input: childModelInput(actor, r.selection, r.Tools, nil, true), tools: r.Tools, aside: true}
			} else {
				task = directAssignment(t, r, actor, "committed input")
			}
			var held *sql.Tx
			ready := make(chan struct{})
			hold := func() {
				var err error
				held, err = historytest.DB(t, r.Store).Begin()
				if err != nil {
					t.Error(err)
				}
				close(ready)
			}
			if !aside {
				hold()
			}
			r.Emit = func(event Event) {
				if aside && event.Kind == "message" && event.MessageType == llm.TypeRuntimeInstruction {
					hold()
				}
			}
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				var committed int64
				if err := historytest.DB(t, r.Store).QueryRow("SELECT created_ms FROM entries WHERE actor_id=? AND role='user' ORDER BY id LIMIT 1", task.actor).Scan(&committed); err != nil {
					return err
				}
				found := 0
				for _, message := range req.Messages {
					if message.Content == task.prompt {
						found++
						source := "task"
						if aside {
							source = "btw"
						}
						if message.Type != llm.TypeUserInput || message.InputSource != source || message.InputTimeMS != committed {
							return fmt.Errorf("isolated input provenance differs from committed entry: %#v, want %s at %d", message, source, committed)
						}
					}
				}
				if found != 1 {
					return fmt.Errorf("isolated input occurred %d times, want once", found)
				}
				if !aside {
					return emitFinish(emit, "Finished.")
				}
				return emit(llm.StreamEvent{Kind: "text", Text: "Finished."})
			}}
			done := make(chan error, 1)
			go func() { done <- runDirectAssignment(t.Context(), r, task, io.Discard) }()
			<-ready
			// Force admission to wait across several clock ticks. A pre-admission
			// timestamp is observably different from the eventual persisted one.
			time.Sleep(30 * time.Millisecond)
			if held != nil {
				if err := held.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("isolated input did not finish")
			}
		})
	}
}

func TestMainRetainedInputsPolicyAcrossCompactions(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(fmt.Sprint(automatic), func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			seedRuntime(t, r, "oldest ordinary")
			r.selection.Model.Budget.RecentTokensMin = 0
			r.selection.Model.Budget.RecentTokensMax = 700
			r.selection.Model.Budget.ContextLimit = 1 << 20
			originalIDs := map[string]int64{}
			admit := func(source, text string) {
				t.Helper()
				message := (contextbuild.Input{Text: "  " + text + "\n\tλ  ", Source: source, Attachments: []contextbuild.Attachment{
					{Kind: "text", Path: "notes.txt", Text: "immutable original\n"},
				}}).Message()
				// One native image reference is enough to catch canonical-copy loss.
				if text == "ordinary two" {
					message.Files = []llm.BinaryFile{{Path: "/snapshot/original.png", SHA256: strings.Repeat("a", 64), MIMEType: "image/png", Bytes: 8}}
				}
				var turn string
				var id int64
				var err error
				if source == "steer" {
					turn, err = r.Store.BeginTurn(r.Current(), "steer", r.selection)
					if err == nil {
						id, err = r.Store.Append(r.Current(), turn, "main", "message", "user", true, message)
					}
				} else {
					turn, id, err = r.Store.AdmitTurn(r.Current(), "user", r.selection, &message)
				}
				if err != nil {
					t.Fatal(err)
				}
				originalIDs[message.Content] = id
				if err := r.Store.FinishTurn(turn, "completed"); err != nil {
					t.Fatal(err)
				}
			}
			for _, input := range [][2]string{{"steer", "old steer"}, {"queue", "old ordinary"}, {"steer", "steer one"}, {"normal", "ordinary one"}, {"steer", "steer two"}, {"queue", "ordinary two"}} {
				admit(input[0], input[1])
			}
			appendMessage := func(message llm.Message, visible bool) {
				t.Helper()
				if _, err := r.Store.Append(r.Current(), "", "main", "message", message.Role(), visible, message); err != nil {
					t.Fatal(err)
				}
			}
			for iteration := range 2 {
				if iteration > 0 {
					admit("queue", "new ordinary")
					admit("steer", "new steer")
				}
				appendMessage(llm.Message{Type: llm.TypeAssistant, Content: strings.Repeat("completed older work ", 1200)}, true)
				appendMessage(llm.Message{Type: llm.TypeRuntimeNotification, Content: "runtime notice is not a steer"}, true)
				appendMessage(llm.Message{Type: llm.TypeAssistant, Calls: []llm.ToolCall{{ID: "a", Name: "read", Arguments: []byte(`{}`)}, {ID: "b", Name: "read", Arguments: []byte(`{}`)}}, State: &llm.ReplayState{Provider: "fixture", Model: "fixture", Version: 1, Items: []json.RawMessage{json.RawMessage(`{"native":true}`)}}}, true)
				appendMessage(llm.Message{Type: llm.TypeToolResult, CallID: "b", Content: "second result first"}, true)
				appendMessage(llm.Message{Type: llm.TypeToolResult, CallID: "a", Content: "first result second"}, true)
				appendMessage(llm.Message{Type: llm.TypeAssistant, Content: "UI-only child output"}, false)
				original, err := r.Store.Messages(r.Current())
				if err != nil {
					t.Fatal(err)
				}
				if automatic {
					fresh, _, err := r.runtimeContext(context.Background(), "main", r.selection, contextCursor{})
					if err != nil {
						t.Fatal(err)
					}
					usage := estimateUsage(r.selection, systemTemplate, r.Tools.Definitions(), append(append([]llm.Message(nil), original...), *fresh))
					r.selection.Model.Budget.ContextLimit = usage.Input + usage.Reserved - 1000
				}
				selection := r.selection
				var replacement []llm.Message
				assertImmediateOccupancy := func() {
					t.Helper()
					r.orderMu.Lock()
					pending := append(append([]llm.Message(nil), pendingMainNotices(t, r)...), r.steeringMessagesLocked()...)
					fresh, _, err := r.runtimeContextLocked(context.Background(), "main", selection, r.mainContext)
					r.orderMu.Unlock()
					if err != nil {
						t.Fatal(err)
					}
					input := append(append([]llm.Message(nil), replacement...), pending...)
					if fresh != nil {
						input = append(input, *fresh)
					}
					want := estimateUsage(selection, systemTemplate, r.Tools.Definitions(), input)
					got := r.UsageSnapshot()
					if got.Input != want.Input || got.Reserved != want.Reserved || got.Limit != want.Limit {
						t.Fatalf("budgeted assembly omitted persisted replacement/pending/context: got %+v, want %+v", got, want)
					}
					if !contextbuild.Fits(selection, systemTemplate, r.Tools.Definitions(), input, true) {
						t.Fatal("persisted replacement does not fit complete handoff budget")
					}
				}
				handoffs := 0
				r.Emit = func(event Event) {
					if event.Kind == "continuation" {
						handoffs++
						saved, err := r.CurrentSession()
						if err != nil || event.SessionID != saved.ID || event.Continuation == nil || event.Continuation.Source != saved.ReplaySource() || event.Continuation.Manual == automatic {
							t.Errorf("unexpected handoff: session=%s continuation=%+v err=%v", event.SessionID, event.Continuation, err)
						}
						replacement, err = r.Store.Messages(r.Current())
						if err != nil {
							t.Error(err)
						}
						assertImmediateOccupancy()
					}
				}
				summaries := 0
				var tailID int64
				r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
					if req.NoTools {
						summaries++
						var err error
						tailID, err = r.Store.Append(r.Current(), "", "sub:fixture", "status", "", false, map[string]string{"text": "committed invisible tail"})
						if err != nil {
							return err
						}
						if !automatic {
							r.orderMu.Lock()
							r.steers = []contextbuild.Input{{Text: "pending one"}, {Text: "pending two"}, {Text: "pending three"}}
							r.orderMu.Unlock()
						}
						return emit(llm.StreamEvent{Kind: "text", Text: "Policy handoff."})
					}
					canonical, err := r.Store.Messages(r.Current())
					if err != nil {
						return err
					}
					want, err := contextbuild.ProjectRetainedInputs(canonical)
					if err != nil || !reflect.DeepEqual(req.Messages, want) {
						return fmt.Errorf("coding delivery differs from grouped canonical projection: got %#v, want %#v, error %v", req.Messages, want, err)
					}
					return emit(llm.StreamEvent{Kind: "text", Text: "Continued."})
				}}
				if automatic {
					_, err = r.Run(nil)
				} else {
					_, err = r.Command("/compact")
					for _, text := range []string{"pending three", "pending two", "pending one"} {
						input, cancelErr := r.CancelSteer()
						if cancelErr != nil || input.Text != text {
							t.Fatal("pending state was admitted or changed during handoff", input, cancelErr)
						}
					}
				}
				if err != nil || summaries != 1 || handoffs != 1 {
					t.Fatal("compaction did not complete once", err, summaries, handoffs)
				}
				assertRetainedProjection(t, original, replacement, selection)
				entries, err := r.Store.Branch(r.Current(), 0)
				if err != nil {
					t.Fatal(err)
				}
				foundTail := false
				for _, entry := range entries {
					foundTail = foundTail || entry.EventSeq() == tailID
					if entry.Role == "user" && entry.Visible {
						var message llm.Message
						if err := json.Unmarshal(entry.Content, &message); err != nil {
							t.Fatal(err)
						}
						if !message.Type.IsRuntime() && entry.EventSeq() != originalIDs[message.Content] {
							t.Fatal("original admission identity changed", entry)
						}
					}
				}
				if !foundTail {
					t.Fatal("invisible committed tail was lost")
				}
			}
		})
	}
}

func TestIsolatedRetainedInputsPolicyAcrossCompactions(t *testing.T) {
	for _, aside := range []bool{false, true} {
		t.Run(fmt.Sprint(aside), func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			seedRuntime(t, r, "main unchanged")
			actor := "sub:policy"
			if aside {
				actor = "main/btw_policy"
			}
			task := childTask{actor: actor, input: childModelInput(actor, r.selection, r.Tools, nil, aside), tools: r.Tools, aside: aside}
			var err error
			task.turn, err = r.Store.BeginChildTurn(r.Current(), task.actor, task.input.Selection)
			if err != nil {
				t.Fatal(err)
			}
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				return emit(llm.StreamEvent{Kind: "text", Text: "Policy handoff."})
			}}
			var messages []llm.Message
			for i, source := range []string{"task", "steer", "queue", "steer", "btw", "steer"} {
				messages = append(messages, llm.Message{Type: llm.TypeUserInput, InputSource: source, InputTimeMS: time.Now().Add(-time.Duration(10-i) * time.Minute).UnixMilli(), Content: fmt.Sprintf("original %d", i)})
			}
			for iteration := range 2 {
				messages = append(messages, llm.Message{Type: llm.TypeAssistant, Content: strings.Repeat("older work ", 3000)}, llm.Message{Type: llm.TypeAssistant, Content: "recent work"})
				if iteration == 0 {
					seedIsolatedHistory(t, r, actor, task.turn, messages)
				}
				result, _, err := r.compactChild(context.Background(), task, messages, contextCursor{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				projection := result
				if aside {
					if result[1].Content != btwInstruction {
						t.Fatal("aside policy lost")
					}
					projection = append([]llm.Message{result[0]}, result[2:]...)
				}
				assertRetainedProjection(t, messages, projection, task.input.Selection)
				messages = result
			}
		})
	}
}
