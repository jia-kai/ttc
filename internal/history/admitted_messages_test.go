package history

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"ttc/internal/llm"
)

func TestAdmissionReturnsTypedCommittedMessages(t *testing.T) {
	s, saved, turn, _ := historyFixture(t)
	finish := ChildFinish{Type: "child_turn_finished", ChildID: "main/child_receipt", Answer: "Bounded child answer"}
	source, err := s.Append(saved.ID, "", finish.ChildID, "status", "", false, finish)
	if err != nil {
		t.Fatal(err)
	}
	notice := llm.Message{Type: llm.TypeRuntimeNotification, EventSeq: source,
		Content: `{"type":"child_turn_finished","child_id":"main/child_receipt","output_omitted":true,"runtime_owned_field":9007199254740993}`}
	authored := "Change this behavior"
	steer := llm.Message{Type: llm.TypeUserInput, InputSource: "queue", Content: authored + "\nExpanded attachment", UserText: &authored}
	admitted, err := s.AdmitRequest(RequestAdmission{SessionID: saved.ID, TurnID: turn, Actor: "main", Selection: saved.Model,
		Notices: []llm.Message{notice}, Steers: []llm.Message{steer}})
	if err != nil {
		t.Fatal(err)
	}
	if len(admitted.NoticeEntries) != 1 || len(admitted.SteerEntries) != 1 {
		t.Fatal(admitted)
	}
	if got := admitted.NoticeEntries[0]; !reflect.DeepEqual(got.Message, notice) || got.ChildCompletion == nil || got.ChildCompletion.Answer != finish.Answer || got.ChildCompletion.ChildID != finish.ChildID {
		t.Fatalf("notice receipt lost canonical or source-backed presentation data: %+v", got)
	}
	expectedSteer := steer
	expectedSteer.InputSource = "steer"
	if got := admitted.SteerEntries[0]; !reflect.DeepEqual(got.Message, expectedSteer) || got.Message.DisplayText() != authored || got.ChildCompletion != nil {
		t.Fatalf("steer receipt differs from the admitted human input: %+v", got)
	}
	for _, committed := range append(admitted.NoticeEntries, admitted.SteerEntries...) {
		entry, err := s.Entry(committed.EntryID)
		if err != nil {
			t.Fatal(err)
		}
		var message llm.Message
		if err := json.Unmarshal(entry.Content, &message); err != nil {
			t.Fatal(err)
		}
		if committed.EntryID <= source || committed.CreatedMS <= 0 || entry.CreatedMS != committed.CreatedMS || !reflect.DeepEqual(message, committed.Message) {
			t.Fatalf("receipt differs from committed evidence: %+v / %+v", committed, entry)
		}
	}
	// Receipts own decoded canonical values, not aliases of caller-owned fields.
	authored = "caller changed after admission"
	if admitted.SteerEntries[0].Message.DisplayText() != "Change this behavior" || steer.InputSource != "queue" {
		t.Fatal("admission mutated its input or returned caller-owned message fields")
	}
}

func TestAsideAdmissionOrdersContextBeforeQuestion(t *testing.T) {
	s, saved, turn, _ := historyFixture(t)
	const actor = "main/btw_test"
	guidance := llm.Message{Type: llm.TypeRuntimeInstruction, Content: "Aside guidance"}
	first, err := s.AppendMessage(saved.ID, turn, actor, guidance)
	if err != nil {
		t.Fatal(err)
	}
	baseline := llm.Message{Type: llm.TypeRuntimeContext, Content: "Aside context"}
	question := llm.Message{Type: llm.TypeUserInput, InputSource: "btw", Content: "Explain this"}
	admitted, err := s.AdmitRequest(RequestAdmission{SessionID: saved.ID, TurnID: turn, Actor: actor, Selection: saved.Model,
		ChildInput: []llm.Message{guidance}, Context: &baseline, AsideQuestion: &question})
	if err != nil || admitted.AsideEntry == nil {
		t.Fatal(admitted, err)
	}
	entry, err := s.Entry(admitted.AsideEntry.EntryID)
	if err != nil || entry.Parent != admitted.ContextEntry || entry.Actor != actor || entry.Visible {
		t.Fatal(entry, err)
	}
	contextEntry, err := s.Entry(admitted.ContextEntry)
	if err != nil || contextEntry.Parent != first.EntryID {
		t.Fatal(contextEntry, err)
	}
	baseline.RequestID = admitted.RequestID
	question.InputTimeMS = entry.CreatedMS
	if !reflect.DeepEqual(admitted.Messages, []llm.Message{guidance, baseline, question}) {
		t.Fatalf("admission differs from stored order: %+v", admitted.Messages)
	}
}

func TestAdmissionRuntimeInstruction(t *testing.T) {
	for _, actor := range []string{"main", "main/child"} {
		t.Run(actor, func(t *testing.T) {
			s, saved, turn, _ := historyFixture(t)
			prefix, err := s.Messages(saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			context := llm.Message{Type: llm.TypeRuntimeContext, Content: "snapshot"}
			instruction := llm.Message{Type: llm.TypeRuntimeInstruction, Content: "job retention"}
			input := RequestAdmission{SessionID: saved.ID, TurnID: turn, Actor: actor, Selection: saved.Model, Context: &context, Instruction: &instruction}
			if actor != "main" {
				input.TurnID, err = s.BeginChildTurn(saved.ID, actor, saved.Model)
				if err != nil {
					t.Fatal(err)
				}
				prefix = []llm.Message{{Type: llm.TypeUserInput, Content: "child assignment"}}
				input.ChildInput = prefix
			}
			admitted, err := s.AdmitRequest(input)
			if err != nil {
				t.Fatal(err)
			}
			if context.RequestID != 0 || instruction.RequestID != 0 || admitted.RequestID == 0 {
				t.Fatal("request identity not confined to admission")
			}
			context.RequestID, instruction.RequestID = admitted.RequestID, admitted.RequestID
			want := append(prefix, context, instruction)
			if !reflect.DeepEqual(admitted.Messages, want) {
				t.Fatalf("input: got %+v, want %+v", admitted.Messages, want)
			}
			status, err := s.Entry(admitted.EntryTip)
			if err != nil {
				t.Fatal(err)
			}
			entry, err := s.Entry(status.Parent)
			if err != nil || entry.Parent != admitted.ContextEntry || entry.Actor != actor || entry.TurnID != input.TurnID || entry.Role != "developer" || entry.Visible != (actor == "main") {
				t.Fatal("unexpected instruction evidence", entry, err)
			}
			stored, err := s.ReadCommittedMessage(t.Context(), entry.ID)
			if err != nil || !reflect.DeepEqual(stored.Message, instruction) {
				t.Fatal("stored instruction", stored, err)
			}
			main, err := s.MessagesAt(saved.ID, admitted.EntryTip)
			if err != nil || actor == "main" && !reflect.DeepEqual(main, want) || actor != "main" && len(main) != 1 {
				t.Fatal("main replay", main, err)
			}
		})
	}
}

func TestAdmissionInstructionIsNotPendingRecovery(t *testing.T) {
	s, saved, turn, _ := historyFixture(t)
	input := RequestAdmission{SessionID: saved.ID, TurnID: turn, Actor: "main", Selection: saved.Model}
	for _, invalid := range []llm.Message{{Type: llm.TypeRuntimeInstruction}, {Type: llm.TypeRuntimeContext, Content: "snapshot"}} {
		input.Instruction = &invalid
		if _, err := s.AdmitRequest(input); err == nil {
			t.Fatal("accepted invalid instruction", invalid)
		}
	}
	input.Instruction = &llm.Message{Type: llm.TypeRuntimeInstruction, Content: "job retention"}
	admitted, err := s.AdmitRequest(input)
	if err != nil || admitted.ContextEntry != 0 || len(admitted.Messages) != 2 {
		t.Fatal(admitted, err)
	}
	warning := llm.Message{Type: llm.TypeRuntimeInstruction, RequestID: admitted.RequestID, Content: "recovery warning"}
	committed, added, err := s.EnsureRecoveryInstruction(saved.ID, turn, "main", warning)
	if err != nil || !added {
		t.Fatal("ordinary instruction suppressed recovery", err)
	}
	next, err := s.continueFixture(saved.ID, llm.NewCompactionContext("summary"), committed.EntryID, committed.EntryID+1, nil, time.Now(), &warning)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := s.Messages(next.ID)
	if err != nil || len(messages) != 2 || !reflect.DeepEqual(messages[1], warning) {
		t.Fatal("expected only recovery after summary", messages, err)
	}
}

func TestAdmissionRollbackReturnsNoMessageReceipts(t *testing.T) {
	s, saved, turn, _ := historyFixture(t)
	source, err := s.Append(saved.ID, "", "main", "status", "", false, map[string]string{"type": "runtime_owned_event"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_receipt_admission BEFORE UPDATE OF input_json ON model_requests BEGIN SELECT RAISE(ABORT,'forced admission failure'); END`); err != nil {
		t.Fatal(err)
	}
	admitted, err := s.AdmitRequest(RequestAdmission{SessionID: saved.ID, TurnID: turn, Actor: "main", Selection: saved.Model,
		Instruction: &llm.Message{Type: llm.TypeRuntimeInstruction, Content: "uncommitted instruction"},
		Notices:     []llm.Message{{Type: llm.TypeRuntimeNotification, EventSeq: source, Content: `{"type":"runtime_owned_event"}`}},
		Steers:      []llm.Message{{Type: llm.TypeUserInput, Content: "Uncommitted steer"}}})
	if err == nil || !reflect.DeepEqual(admitted, Admission{}) {
		t.Fatal("rolled-back identities escaped admission", admitted, err)
	}
	if current, err := s.Session(saved.ID); err != nil || current.EntryTip != source {
		t.Fatal("rolled-back admission changed history", current, err)
	}
}
