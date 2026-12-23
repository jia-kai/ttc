package history

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"ttc/internal/llm"
	"ttc/internal/render"
)

func TestRequestAdmissionCutoffInputAndRollback(t *testing.T) {
	s, v, turn, _ := historyFixture(t)
	source, err := s.Append(v.ID, turn, "main", "status", "", false, map[string]any{"type": "job_exit", "job_id": "done"})
	if err != nil {
		t.Fatal(err)
	}
	notice := llm.Message{Type: llm.TypeRuntimeNotification, Content: `{"type":"job_exit","job_id":"done"}`, EventSeq: source}
	cm := &llm.Message{Type: llm.TypeRuntimeContext, Content: `{"type":"runtime_context"}`}
	before, err := s.Session(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	var countBefore int
	if err := s.db.QueryRow("SELECT count(*) FROM model_requests").Scan(&countBefore); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_admission BEFORE INSERT ON model_requests BEGIN SELECT RAISE(ABORT,'forced admission failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main", Selection: v.Model, Context: cm, Notices: []llm.Message{notice}}); err == nil {
		t.Fatal("forced failure succeeded")
	}
	after, err := s.Session(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	var countAfter int
	if err := s.db.QueryRow("SELECT count(*) FROM model_requests").Scan(&countAfter); err != nil {
		t.Fatal(err)
	}
	if before.EntryTip != after.EntryTip || countBefore != countAfter {
		t.Fatal("admission rollback changed committed history", before, after, countBefore, countAfter)
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_admission"); err != nil {
		t.Fatal(err)
	}
	admitted, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main", Selection: v.Model, Context: cm, Notices: []llm.Message{notice}})
	if err != nil {
		t.Fatal(err)
	}
	if admitted.Cutoff != source || admitted.ContextEntry <= admitted.Cutoff || len(admitted.NoticeEntries) != 1 || admitted.NoticeEntries[0].EntryID <= admitted.Cutoff {
		t.Fatal(admitted)
	}
	var input, ack string
	var cutoff int64
	if err := s.db.QueryRow("SELECT event_cutoff,input_json,delivered_events_json FROM model_requests WHERE id=?", admitted.RequestID).Scan(&cutoff, &input, &ack); err != nil {
		t.Fatal(err)
	}
	var metadata requestInputMetadata
	var delivered []int64
	if err := json.Unmarshal([]byte(input), &metadata); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(ack), &delivered); err != nil {
		t.Fatal(err)
	}
	if cutoff != source || metadata.Version != 1 || metadata.MessageCount != len(admitted.Messages) || len(input) > 128 || !reflect.DeepEqual(delivered, []int64{source}) {
		t.Fatal(cutoff, metadata, delivered)
	}
	messages := admitted.Messages
	last := messages[len(messages)-1]
	if last.RequestID != admitted.RequestID || messages[len(messages)-2].EventSeq != source {
		t.Fatal(messages)
	}
	// Events committed after admission cannot mutate its metadata or frozen input.
	if _, err := s.Append(v.ID, turn, "main", "status", "", false, map[string]any{"type": "later"}); err != nil {
		t.Fatal(err)
	}
	var reread string
	if err := s.db.QueryRow("SELECT input_json FROM model_requests WHERE id=?", admitted.RequestID).Scan(&reread); err != nil || reread != input {
		t.Fatal(reread, err)
	}
}

func TestRequestInputMetadataStaysBoundedForMainAndChildReplay(t *testing.T) {
	s, v, turn, _ := historyFixture(t)
	item := json.RawMessage(`{"type":"reasoning","encrypted_content":"` + strings.Repeat("A", 1<<20) + `"}`)
	reply := llm.Message{Type: llm.TypeAssistant, State: &llm.ReplayState{Provider: v.Model.Provider, Model: v.Model.Model.RequestID(), Version: 1, Items: []json.RawMessage{item}}}
	if _, err := s.Append(v.ID, turn, "main", "message", "assistant", true, reply); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []string{"main", "main/child_metadata"} {
		var prefix []llm.Message
		actorTurn := turn
		if actor != "main" {
			prefix = []llm.Message{{Type: llm.TypeUserInput, Content: "Frozen parent context"}, reply}
			var err error
			actorTurn, err = s.BeginChildTurn(v.ID, actor, v.Model)
			if err != nil {
				t.Fatal(err)
			}
		}
		admitted, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: actorTurn, Actor: actor, Selection: v.Model, ChildInput: prefix})
		if err != nil {
			t.Fatal(actor, err)
		}
		last := admitted.Messages[len(admitted.Messages)-1]
		if last.State == nil || len(last.State.Items) != 1 || string(last.State.Items[0]) != string(item) {
			t.Fatal("bounded metadata changed replay", actor)
		}
		var input string
		if err := s.db.QueryRow("SELECT input_json FROM model_requests WHERE id=?", admitted.RequestID).Scan(&input); err != nil {
			t.Fatal(err)
		}
		var metadata requestInputMetadata
		if err := json.Unmarshal([]byte(input), &metadata); err != nil || metadata.Version != 1 || metadata.MessageCount != len(admitted.Messages) || len(input) > 128 {
			t.Fatal("request copied full input", actor, len(input), metadata, err)
		}
	}
}

func TestSemanticCopiesAndChildUndoOwnership(t *testing.T) {
	s, v, mainTurn, _ := historyFixture(t)
	childTurn, err := s.BeginChildTurn(v.ID, "main/child", v.Model)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Append(v.ID, childTurn, "main/child", "status", "", false, map[string]any{"type": "child_finished"})
	if err != nil {
		t.Fatal(err)
	}
	original, err := s.Entry(id)
	if err != nil {
		t.Fatal(err)
	}
	if original.MainTurnID != mainTurn || original.UndoOwnerTurnID != mainTurn || original.TurnID != childTurn {
		t.Fatal(original)
	}
	copyID := id
	for range 2 {
		entry, err := s.Entry(copyID)
		if err != nil {
			t.Fatal(err)
		}
		err = s.transact(func(tx *sql.Tx) error {
			var err error
			copyID, err = appendTx(tx, v.ID, childTurn, entry.Actor, entry.Kind, entry.Role, entry.Visible, entry.Content, entry.EventSeq())
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		copy, err := s.Entry(copyID)
		if err != nil || copy.ID == id || copy.EventSeq() != id || copy.MainTurnID != original.MainTurnID || copy.UndoOwnerTurnID != original.UndoOwnerTurnID {
			t.Fatal(copy, err)
		}
	}
	if err := s.FinishTurn(mainTurn, "completed"); err != nil {
		t.Fatal(err)
	}
	async, err := s.BeginTurn(v.ID, "async", v.Model)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := s.Append(v.ID, async, "main", "status", "", false, map[string]any{"type": "async"})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := s.Entry(latest)
	if err != nil || entry.MainTurnID != async || entry.UndoOwnerTurnID != mainTurn {
		t.Fatal(entry, err)
	}
}

func TestRejectedFutureNotificationRollsBackAndChildInputStaysIsolated(t *testing.T) {
	s, v, turn, _ := historyFixture(t)
	before, err := s.Session(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	cm := &llm.Message{Type: llm.TypeRuntimeContext, Content: `{"type":"runtime_context"}`}
	_, err = s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main", Selection: v.Model, Context: cm, Notices: []llm.Message{{Type: llm.TypeUserInput, Content: "future", EventSeq: before.EntryTip + 100}}})
	if err == nil || !strings.Contains(err.Error(), "cutoff") {
		t.Fatal(err)
	}
	after, err := s.Session(v.ID)
	if err != nil || before.EntryTip != after.EntryTip {
		t.Fatal(after, err)
	}
	childTurn, err := s.BeginChildTurn(v.ID, "main/child", v.Model)
	if err != nil {
		t.Fatal(err)
	}
	prefix := []llm.Message{{Type: llm.TypeUserInput, Content: "frozen child prefix"}}
	admitted, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: childTurn, Actor: "main/child", Selection: v.Model, Context: cm, ChildInput: prefix})
	if err != nil || len(admitted.Messages) != 2 || admitted.Messages[0].Content != "frozen child prefix" {
		t.Fatal(admitted, err)
	}
	main, err := s.Messages(v.ID)
	if err != nil || len(main) != 1 || main[0].Content != "hello" {
		t.Fatal(main, err)
	}
}

func TestForegroundFinishAcknowledgmentIsOnceOnly(t *testing.T) {
	s, v, turn, _ := historyFixture(t)
	finish, err := s.Append(v.ID, turn, "main/child", "status", "", false, map[string]string{"type": "child_turn_finished"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := s.StartRequest(v.ID, turn, "main", "coding", v.Model)
	if err != nil {
		t.Fatal(err)
	}
	call, err := s.CallIntent(v.ID, turn, "main", req, llm.ToolCall{ID: "child", Name: "subagent", Arguments: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	result, _ := json.Marshal(map[string]any{"ok": true, "finish_event_seq": finish})
	if _, err = s.CallResult(v.ID, turn, "main", call, result, nil, map[string]string{}, render.Markdown{}, true); err != nil {
		t.Fatal(err)
	}
	cm := &llm.Message{Type: llm.TypeRuntimeContext, Content: `{"type":"runtime_context"}`}
	// A fast background assignment can be represented by both its immutable
	// launch result and the queued finish; it still receives one acknowledgment.
	first, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main", Selection: v.Model, Context: cm, Notices: []llm.Message{{Type: llm.TypeRuntimeNotification, Content: `{"type":"child_turn_finished"}`, EventSeq: finish}}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main", Selection: v.Model, Context: cm})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		id   int64
		want string
	}{{first.RequestID, fmt.Sprintf("[%d]", finish)}, {second.RequestID, "[]"}} {
		var ack string
		if err := s.db.QueryRow("SELECT delivered_events_json FROM model_requests WHERE id=?", test.id).Scan(&ack); err != nil || ack != test.want {
			t.Fatal(ack, test.want, err)
		}
	}
}

func TestAsideInheritsForegroundResultWithoutAcknowledgingMainFinish(t *testing.T) {
	s, v, turn, request := historyFixture(t)
	_, calls, err := s.Assistant(v.ID, turn, "main", request, llm.Message{Type: llm.TypeAssistant, Calls: []llm.ToolCall{{ID: "child", Name: "subagent", Arguments: []byte(`{}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	finish := appendRecoveryChild(t, s, v.ID)
	result := json.RawMessage(fmt.Sprintf(`{"ok":true,"finish_event_seq":%d}`, finish))
	if _, err := s.CallResult(v.ID, turn, "main", calls[0], result, nil, nil, render.Markdown{}, true); err != nil {
		t.Fatal(err)
	}
	prefix, err := s.Messages(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := prefix[len(prefix)-1]; got.Type != llm.TypeToolResult || got.ToolFinishEventSeq != finish {
		t.Fatalf("missing foreground finish in main history: %+v", got)
	}
	aside, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main/btw_test", Selection: v.Model, ChildInput: prefix,
		Context: &llm.Message{Type: llm.TypeRuntimeContext, Content: "Aside context"}, AsideQuestion: &llm.Message{Type: llm.TypeUserInput, InputSource: "btw", Content: "Explain this"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(aside.Messages) != len(prefix)+2 || !reflect.DeepEqual(aside.Messages[:len(prefix)], prefix) {
		t.Fatalf("changed inherited messages: %+v", aside.Messages)
	}
	checkDelivery := func(request int64, wantEvents string, wantOwner sql.NullInt64) {
		t.Helper()
		var events string
		var owner sql.NullInt64
		if err := s.db.QueryRow(`SELECT delivered_events_json,delivered_request_id FROM model_requests,entries WHERE model_requests.id=? AND entries.id=?`, request, finish).Scan(&events, &owner); err != nil {
			t.Fatal(err)
		}
		if events != wantEvents || owner != wantOwner {
			t.Fatalf("request %d: got events %s, owner %v; want %s, %v", request, events, owner, wantEvents, wantOwner)
		}
	}
	checkDelivery(aside.RequestID, "[]", sql.NullInt64{})
	main, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main", Selection: v.Model})
	if err != nil {
		t.Fatal(err)
	}
	checkDelivery(main.RequestID, fmt.Sprintf("[%d]", finish), sql.NullInt64{Int64: main.RequestID, Valid: true})
}

func TestLoadedContextDoesNotAcknowledgeSourceEvents(t *testing.T) {
	s, source, turn, request := historyFixture(t)
	finish, err := s.Append(source.ID, turn, "main/child", "status", "", false, map[string]string{"type": "child_turn_finished"})
	if err != nil {
		t.Fatal(err)
	}
	_, calls, err := s.Assistant(source.ID, turn, "main", request, llm.Message{Type: llm.TypeAssistant, Calls: []llm.ToolCall{{ID: "child", Name: "subagent", Arguments: []byte(`{}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(map[string]any{"ok": true, "finish_event_seq": finish})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CallResult(source.ID, turn, "main", calls[0], result, nil, map[string]string{}, render.Markdown{}, true); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.Load(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	loadedTurn, err := s.BeginTurn(loaded.ID, "user", loaded.Model)
	if err != nil {
		t.Fatal(err)
	}
	notice := llm.Message{Type: llm.TypeRuntimeNotification, Content: "finished", EventSeq: finish}
	if _, err := s.AdmitRequest(RequestAdmission{SessionID: loaded.ID, TurnID: loadedTurn, Actor: "main", Selection: loaded.Model, Notices: []llm.Message{notice}}); err == nil {
		t.Fatal("loaded runtime accepted its source's live notification")
	}
	admitted, err := s.AdmitRequest(RequestAdmission{SessionID: loaded.ID, TurnID: loadedTurn, Actor: "main", Selection: loaded.Model})
	if err != nil {
		t.Fatal(err)
	}
	var delivered sql.NullInt64
	if err := s.db.QueryRow("SELECT delivered_request_id FROM entries WHERE id=?", finish).Scan(&delivered); err != nil || delivered.Valid {
		t.Fatal("loaded history acknowledged source runtime", delivered, err)
	}
	var acknowledgments string
	if err := s.db.QueryRow("SELECT delivered_events_json FROM model_requests WHERE id=?", admitted.RequestID).Scan(&acknowledgments); err != nil || acknowledgments != "[]" {
		t.Fatal(acknowledgments, err)
	}
	// Compaction continues the original runtime and must still acknowledge its
	// retained finish event, even though the physical tool-result row is copied.
	cut, err := s.Session(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.continueFixture(source.ID, llm.NewCompactionContext("handoff"), cut.EntryTip, finish, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	original, err := s.AdmitRequest(RequestAdmission{SessionID: next.ID, TurnID: turn, Actor: "main", Selection: next.Model})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT delivered_request_id FROM entries WHERE id=?", finish).Scan(&delivered); err != nil || !delivered.Valid || delivered.Int64 != original.RequestID {
		t.Fatal("compaction lost live event ownership", delivered, err)
	}
}
