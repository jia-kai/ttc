package history

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"ttc/internal/llm"
	"ttc/internal/messagestream"
)

func TestAuditRemainsImmutableAcrossRepeatedHandoffs(t *testing.T) {
	s, v, turn, request := historyFixture(t)
	ctx := t.Context()
	var ids []int64
	for _, direction := range []string{"request", "response", "response", "outcome"} {
		items, err := s.RecordBoundary(v.ID, turn, "main", request, "context", llm.BoundaryEvent{Direction: direction, Attempt: 1, Payload: json.RawMessage(`{}`), Inspection: testInspection(direction)})
		if err != nil {
			t.Fatal(err)
		}
		item := items[0]
		ids = append(ids, item.Revision)
		if item.ID != ids[0] {
			t.Fatal("changed header", item)
		}
		v, err = s.continueFixture(v.ID, llm.NewCompactionContext("handoff"), item.Revision, item.Revision+1, nil, time.Now(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tip := range []int64{v.EntryTip, item.Revision} {
			latest, err := s.LatestBoundaryRevision(ctx, tip, ids[0])
			if err != nil || latest != item.Revision {
				t.Fatal("revision", latest, err)
			}
		}
		got, err := s.StreamItems(ctx, v.EntryTip)
		if err != nil || !reflect.DeepEqual(got, []messagestream.Item{item}) {
			t.Fatal(got, err)
		}
		captures, err := s.BoundaryCaptures(ctx, item.Revision)
		if err != nil || len(captures) != len(ids) {
			t.Fatal(captures, err)
		}
		for i, capture := range captures {
			if capture.ID != ids[i] {
				t.Fatal("capture copied or reordered", captures)
			}
		}
		rows, err := s.savedReplay(ctx, v.ID, 0)
		if err != nil || len(rows.Rows) != 2 || !isReplayText(rows.Rows[0], llm.TypeUserInput, "hello") || rows.Rows[1].Message == nil || rows.Rows[1].Message.Type != llm.TypeCompactionContext {
			t.Fatal(rows, err)
		}
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM entries WHERE kind='status' AND json_extract(content_json,'$.type')='presentation_stream'`).Scan(&count); err != nil || count != len(ids) {
		t.Fatal("physical capture count", count, err)
	}
	if latest, err := s.LatestBoundaryRevision(ctx, ids[1], ids[0]); err != nil || latest != ids[1] {
		t.Fatal("historical revision advanced", latest, err)
	}
}

func TestCompactionAuditRespectsUndoAndFork(t *testing.T) {
	s, first, turn, _ := historyFixture(t)
	if err := s.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	// A request header is the exact pre-input checkpoint. It must remain a
	// selectable audit cut even though its row is not copied into scrollback.
	before := saveDelta(t, s, first, "", "main", "", nativeItems("before"))
	turn, input, err := s.AdmitTurn(first.ID, "user", first.Model, &llm.Message{Type: llm.TypeUserInput, Content: "undo me"})
	if err != nil {
		t.Fatal(err)
	}
	after := saveDelta(t, s, first, turn, "main", "", nativeItems("after"))
	if err := s.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	v, err := s.continueFixture(first.ID, llm.NewCompactionContext("summary"), after.ID, input, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	undo, err := s.PlanUndo(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CommitRestore(undo); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	fork, err := s.Load(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.LatestBoundaryRevision(ctx, fork.EntryTip, after.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("restored cut leaked later revision", err)
	}
	redo, err := s.PlanRedo(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CommitRestore(redo); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		session Session
		want    int64
	}{{v, after.ID}, {fork, before.ID}} {
		item := saveDelta(t, s, tc.session, "", "main", "", nativeItems("replacement"))
		base := deltaRecord(t, s, item.ID).Base
		if base == nil || base.Header != tc.want {
			t.Fatal("wrong delta base", base, tc.want)
		}
	}
}

func TestUndoPreservesEarlierRetainedInputWithoutInterveningRequest(t *testing.T) {
	s, v, turn, _ := historyFixture(t)
	if err := s.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	before := saveDelta(t, s, v, "", "main", "", nativeItems("before"))
	var inputs []int64
	for _, text := range []string{"first", "second"} {
		turn, input, err := s.AdmitTurn(v.ID, "user", v.Model, &llm.Message{Type: llm.TypeUserInput, Content: text})
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, input)
		if err := s.FinishTurn(turn, "interrupted"); err != nil {
			t.Fatal(err)
		}
	}
	cut := streamTip(t, s, v.ID)
	v, err := s.continueFixture(v.ID, llm.NewCompactionContext("summary"), cut, cut+1, inputs, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	undo, err := s.PlanUndo(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CommitRestore(undo); err != nil {
		t.Fatal(err)
	}
	replay, err := s.savedReplay(t.Context(), v.ID, 0)
	if err != nil || len(replay.Rows) != 2 || !isReplayText(replay.Rows[0], llm.TypeUserInput, "first") || replay.Rows[1].Message == nil || replay.Rows[1].Message.Type != llm.TypeCompactionContext {
		t.Fatal(replay, err)
	}
	if latest, err := s.LatestBoundaryRevision(t.Context(), undo.after.entry, before.ID); err != nil || latest != before.ID {
		t.Fatal(latest, err)
	}
}

func TestReplayManualCopiesAreNotCompactionPreviews(t *testing.T) {
	s, original, turn, _ := historyFixture(t)
	if _, err := s.AppendMessage(original.ID, turn, "main", llm.Message{Type: llm.TypeAssistant, Content: "answer"}); err != nil {
		t.Fatal(err)
	}
	for _, compact := range []bool{false, true} {
		v := original
		if compact {
			cut := streamTip(t, s, v.ID)
			var err error
			v, err = s.continueFixture(v.ID, llm.NewCompactionContext("summary"), cut, cut+1, nil, time.Now(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.AppendMessage(v.ID, turn, "main", llm.Message{Type: llm.TypeAssistant, Content: "answer"}); err != nil {
				t.Fatal(err)
			}
		}
		entries, err := s.Branch(v.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		copy, _ := insertLegacyManualCopy(t, s, v, entries)
		replay, err := s.savedReplay(t.Context(), copy.ID, 0)
		if err != nil || len(replay.Rows) != 2 {
			t.Fatal(replay, err)
		}
		if replay.Rows[0].Message == nil || (replay.Rows[0].Message.Type == llm.TypeCompactionContext) != compact || replay.Rows[1].Message == nil || replay.Rows[1].Message.Content != "answer" {
			t.Fatal("manual copy lost original transcript", replay)
		}
	}
}
