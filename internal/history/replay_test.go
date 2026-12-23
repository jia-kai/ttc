package history

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"ttc/internal/llm"
	"ttc/internal/messagestream"
	"ttc/internal/render"
)

func (s *Store) savedReplay(ctx context.Context, id string, tip int64) (Replay, error) {
	saved, err := s.Session(id)
	if err != nil {
		return Replay{}, err
	}
	if tip != 0 {
		saved.EntryTip = tip
	}
	return s.ReplayAt(ctx, saved.ReplaySource())
}

func isReplayText(row ReplayRow, typ llm.MessageType, text string) bool {
	return !row.Brief && !row.System && row.Label == "" && row.Message != nil && row.Message.Type == typ && row.Message.DisplayText() == text
}

func TestReplayResetsAtLatestCompaction(t *testing.T) {
	s, session, turn, _ := historyFixture(t)
	recordStream(t, s, session, turn, "main", "context", `{}`)
	appendAnswer := func(session Session, actor, text string) int64 {
		t.Helper()
		id, err := s.Append(session.ID, turn, actor, "message", "assistant", true, llm.Message{Type: llm.TypeAssistant, Content: text})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	appendAnswer(session, "main", "old answer")
	cut := appendAnswer(session, "main/child_fixture", "child answer")
	recordStream(t, s, session, turn, "main", "context", `{}`)
	appendAnswer(session, "main", "tail")
	first, err := s.continueFixture(session.ID, llm.NewCompactionContext("first summary"), cut, cut, []int64{session.EntryTip}, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := s.ReplayAt(t.Context(), first.ReplaySource())
	if err != nil || len(initial.Rows) != 4 || !isReplayText(initial.Rows[0], llm.TypeUserInput, "hello") || !isReplayText(initial.Rows[1], llm.TypeAssistant, "old answer") || !isReplayText(initial.Rows[2], llm.TypeAssistant, "tail") {
		t.Fatal("missing summarized reply or post-cut tail", initial, err)
	}
	appendAnswer(first, "main", "too old")
	for _, text := range []string{"one", "two", "three", "four"} {
		appendAnswer(first, "main", text)
	}
	if _, err := s.AppendMessage(first.ID, turn, "main", llm.Message{Type: llm.TypeUserInput, Content: "question"}); err != nil {
		t.Fatal(err)
	}
	// Cross a preview query batch without consuming any preview slots.
	for range 65 {
		appendAnswer(first, "main/child_fixture", "child answer")
	}
	start := appendAnswer(first, "main", "five")
	appendAnswer(first, "main", "six")
	large := strings.Repeat("large answer\n", 5000)
	end := appendAnswer(first, "main", large)
	second, err := s.continueFixture(first.ID, llm.NewCompactionContext("second summary"), end, start, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	recordStream(t, s, second, turn, "main", "fresh", `{}`)
	second.EntryTip = appendAnswer(second, "main", "new answer")
	loaded, err := s.Load(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, saved := range []Session{second, loaded} {
		replay, err := s.savedReplay(t.Context(), saved.ID, saved.EntryTip)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range replay.Rows {
			if row.Stream != nil {
				got = append(got, "request")
				if row.ID <= end {
					t.Fatalf("stale stream identity: %+v", row.Stream)
				}
			} else if row.Message != nil {
				got = append(got, row.Message.Content)
			}
		}
		want := []string{"one", "two", "three", "four", "question", "five", "six", large, "second summary", "request", "new answer"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
		inspection, err := s.ReadInspection(t.Context(), replay.Rows[8].ID)
		if err != nil || !strings.Contains(inspection.Text, "second summary") {
			t.Fatalf("summary is not inspectable: %+v err=%v", inspection, err)
		}
	}
}

func TestReplayAtUsesFrozenSourceIncludingEmpty(t *testing.T) {
	ctx := t.Context()
	var store Store // No database, as for an unsaved session.
	if replay, err := store.ReplayAt(ctx, ReplaySource{Name: "draft"}); err != nil || replay.Name != "draft" || len(replay.Rows) != 0 {
		t.Fatal(replay, err)
	}
	s, session, _, _ := historyFixture(t)
	source := ReplaySource{SessionID: session.ID, Name: "before", Tip: session.EntryTip}
	if err := s.RenameSession(session.ID, "after"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(session.ID, "", "main", "status", "", false, map[string]string{"type": "turn_end", "text": "later"}); err != nil {
		t.Fatal(err)
	}
	replay, err := s.ReplayAt(ctx, source)
	if err != nil || replay.Name != source.Name || len(replay.Rows) != 1 || replay.Rows[0].ID != source.Tip {
		t.Fatal(replay, err)
	}
	source.Tip = 0
	if replay, err := s.ReplayAt(ctx, source); err != nil || len(replay.Rows) != 0 {
		t.Fatal("empty cut followed the live tip", replay, err)
	}
	if replay, err := s.savedReplay(ctx, session.ID, 0); err != nil || replay.Name != "after" || len(replay.Rows) != 2 {
		t.Fatal("failed to snapshot live session", replay, err)
	}
}

func TestReplayRetainedPreviewsUseAuthoredTextAndSkipAudit(t *testing.T) {
	s, fixture, _, _ := historyFixture(t)
	session := NewID("session")
	authored := "question\n" + strings.Repeat("文", 500)
	turn, start, err := s.StartSession(session, t.TempDir(), fixture.Model, llm.Message{
		Type: llm.TypeUserInput, UserText: &authored, Content: strings.Repeat("attachment", 10000),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, actor := range []string{"main", "main/child_fixture"} {
		if _, err := s.Append(session, turn, actor, "status", "", false, map[string]string{"type": "turn_end", "text": actor + "\nfinished"}); err != nil {
			t.Fatal(err)
		}
	}
	end, err := s.Append(session, turn, "main", "message", "assistant", true, llm.Message{Type: llm.TypeAssistant, Content: " \n\t"})
	if err != nil {
		t.Fatal(err)
	}
	continued, err := s.continueFixture(session, llm.NewCompactionContext("summary"), end, start, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// A legacy source-linked stream must not even reach stream decoding.
	legacy, err := s.Append(continued.ID, turn, "main", "status", "", false, map[string]string{"type": "presentation_stream", "item": "not an item"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE entries SET source_id=? WHERE id=?", end, legacy); err != nil {
		t.Fatal(err)
	}
	replay, err := s.savedReplay(t.Context(), continued.ID, 0)
	if err != nil || len(replay.Rows) != 2 || replay.Rows[1].Message == nil || replay.Rows[1].Message.Type != llm.TypeCompactionContext {
		t.Fatal(replay, err)
	}
	row := replay.Rows[0]
	if !isReplayText(row, llm.TypeUserInput, authored) {
		t.Fatalf("unexpected preview: %+v", row)
	}
}

func TestReadReplayDoesNotDuplicateMessageBodiesInLabels(t *testing.T) {
	s, session, turn, _ := historyFixture(t)
	body := strings.Repeat("Large canonical message \\\n", 8192)
	want := make(map[int64]llm.Message)
	for _, fixture := range []struct {
		kind string
		typ  llm.MessageType
	}{
		{"message", llm.TypeUserInput},
		{"message", llm.TypeAssistant},
		{"summary", llm.TypeAssistant},
	} {
		message := llm.Message{Type: fixture.typ, Content: body}
		id, err := s.Append(session.ID, turn, "main", fixture.kind, message.Role(), true, message)
		if err != nil {
			t.Fatal(err)
		}
		want[id] = message
	}
	replay, err := s.savedReplay(context.Background(), session.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range replay.Rows {
		if row.Message != nil && row.Label != "" {
			t.Fatalf("message row #%d retained an unused %d-byte label", row.ID, len(row.Label))
		}
		if message, found := want[row.ID]; found {
			if row.Message == nil || row.Message.Content != message.Content || row.Message.Type != message.Type {
				t.Fatalf("canonical message #%d changed", row.ID)
			}
			delete(want, row.ID)
		}
	}
	if len(want) != 0 {
		t.Fatalf("replay lost %d canonical messages", len(want))
	}
}

func TestReadReplayToolSupersessionStaysWithinCut(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	ctx := context.Background()
	call, err := s.CallIntent(session.ID, turn, "main", request, llm.ToolCall{ID: "provider", Name: "read", Arguments: json.RawMessage(`{"path":"fixture"}`)})
	if err != nil {
		t.Fatal(err)
	}
	cut := streamTip(t, s, session.ID)
	before, err := s.savedReplay(ctx, session.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	md := render.Markdown{Revision: 1, Summary: "Saved result", Detail: strings.Repeat("large details", 10000)}
	result, err := s.CallResult(session.ID, turn, "main", call, json.RawMessage(`{"ok":true}`), nil, nil, md, true)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := s.savedReplay(ctx, session.ID, cut)
	if err != nil || !reflect.DeepEqual(frozen, before) {
		t.Fatalf("later stored result changed frozen pending presentation: before=%+v frozen=%+v err=%v", before, frozen, err)
	}
	findTools := func(replay Replay) []ReplayRow {
		var out []ReplayRow
		for _, row := range replay.Rows {
			if row.ToolCallID != "" {
				out = append(out, row)
			}
		}
		return out
	}
	pending := findTools(frozen)
	if len(pending) != 1 || pending[0].ID != cut || pending[0].ToolCallID != call || pending[0].ToolComplete || !pending[0].Execution || !pending[0].Brief || pending[0].System || !strings.Contains(pending[0].Label, "read") || strings.Contains(pending[0].Label, "tool_call") {
		t.Fatalf("pending tool lacks typed presentation: %+v", pending)
	}
	current, err := s.savedReplay(ctx, session.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	completed := findTools(current)
	if len(completed) != 1 || completed[0].ID != result || completed[0].ToolCallID != call || !completed[0].ToolComplete || !completed[0].Execution || !completed[0].Brief || completed[0].System || completed[0].Label != md.Summary {
		t.Fatalf("selected result did not supersede intent: %+v", completed)
	}
}

func TestReadReplayOrdersStreamsAndFreezesGroupedRevisions(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	ctx := context.Background()
	save := func(direction string) messagestream.Item {
		t.Helper()
		items, err := s.RecordBoundary(session.ID, turn, "main", request, "context", llm.BoundaryEvent{
			Attempt: 1, Direction: direction, Payload: json.RawMessage(`{}`), Inspection: testInspection(direction),
		})
		if err != nil || len(items) != 1 {
			t.Fatal(items, err)
		}
		return items[0]
	}
	header := save("request")
	cut, err := s.Append(session.ID, turn, "main", "message", "assistant", true, llm.Message{Type: llm.TypeAssistant, Content: "Before response"})
	if err != nil {
		t.Fatal(err)
	}
	response := save("response")
	recordStream(t, s, session, turn, "main", "later", `{}`)
	frozen, err := s.savedReplay(ctx, session.ID, cut)
	if err != nil {
		t.Fatal(err)
	}
	var streams []messagestream.Item
	for i, row := range frozen.Rows {
		if i > 0 && frozen.Rows[i-1].ID >= row.ID {
			t.Fatalf("rows not in display order: %+v", frozen.Rows)
		}
		if row.Stream != nil {
			streams = append(streams, *row.Stream)
		}
	}
	if !reflect.DeepEqual(streams, []messagestream.Item{header}) {
		t.Fatalf("replay admitted a later header or revision: %+v", streams)
	}
	current, err := s.savedReplay(ctx, session.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	streams = nil
	for _, row := range current.Rows {
		if row.Stream != nil {
			streams = append(streams, *row.Stream)
		}
	}
	if len(streams) != 2 || !reflect.DeepEqual(streams[0], response) {
		t.Fatalf("current replay lost grouped revision or newer header: %+v", streams)
	}
}

func TestReadReplayFiltersStorageRecordsAndNormalizesInputTime(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	ctx := context.Background()
	if err := s.RenameSession(session.ID, "Replay fixture"); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []llm.MessageType{llm.TypeRuntimeContext, llm.TypeCompactionContext, llm.TypeSystemInstruction, llm.TypeDeveloperInstruction} {
		message := llm.Message{Type: typ, Content: "not a transcript row"}
		if _, err := s.Append(session.ID, turn, "main", "message", message.Role(), true, message); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Append(session.ID, turn, "main", "status", "", false, map[string]string{"type": "request_finished"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestMessages(session.ID, turn, "coding", request, []llm.Message{{Type: llm.TypeAssistant, Content: "not a transcript row"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordSystemPrompt(session.ID, turn, "main", request, "not a transcript row"); err != nil {
		t.Fatal(err)
	}
	job, err := s.Append(session.ID, turn, "main", "status", "", false, map[string]any{"type": "job_completion", "markdown": render.Markdown{Revision: 1, Summary: "Job done · inspect", Detail: "not loaded"}})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.savedReplay(ctx, session.ID, 0)
	if err != nil || replay.Name != "Replay fixture" || len(replay.Rows) != 2 {
		t.Fatalf("unexpected replay rows: %+v err=%v", replay, err)
	}
	input, completion := replay.Rows[0], replay.Rows[1]
	entry, err := s.Entry(input.ID)
	if err != nil || input.Message == nil || input.Message.Type != llm.TypeUserInput || input.Message.InputTimeMS != entry.CreatedMS {
		t.Fatalf("input admission timestamp lost: %+v err=%v", input, err)
	}
	if completion.ID != job || completion.Label != "Job done · inspect" || !completion.Execution || !completion.Brief || completion.System || completion.ToolCallID != "" {
		t.Fatalf("job completion metadata lost: %+v", completion)
	}
}

func TestReadReplayRejectsInvalidCutsAndHandlesEmptySession(t *testing.T) {
	s, session, _, _ := historyFixture(t)
	ctx := context.Background()
	other, _ := startHistorySession(t, s, t.TempDir(), session.Model, "other")
	for _, tc := range []struct {
		session string
		tip     int64
	}{{session.ID, -1}, {session.ID, other.EntryTip}, {"missing", 0}, {session.ID, 1 << 50}} {
		if _, err := s.savedReplay(ctx, tc.session, tc.tip); err == nil {
			t.Fatalf("invalid replay cut accepted: %+v", tc)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.savedReplay(canceled, session.ID, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("replay ignored cancellation: %v", err)
	}
	if _, err := s.db.Exec("UPDATE sessions SET active_entry_id=NULL WHERE id=?", session.ID); err != nil {
		t.Fatal(err)
	}
	replay, err := s.savedReplay(ctx, session.ID, 0)
	if err != nil || len(replay.Rows) != 0 {
		t.Fatalf("empty session replayed old entries: %+v err=%v", replay, err)
	}
}

func TestReplayRetainedToolSupersession(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	call, err := s.CallIntent(session.ID, turn, "main", request, llm.ToolCall{ID: "provider", Name: "read", Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	intent := streamTip(t, s, session.ID)
	complete := func(session Session) int64 {
		t.Helper()
		id, err := s.CallResult(session.ID, turn, "main", call, json.RawMessage(`{}`), nil, nil, render.Markdown{Revision: 1, Summary: "done"}, true)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	result := complete(session)
	continued, err := s.continueFixture(session.ID, llm.NewCompactionContext("summary"), result, intent, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := s.Branch(continued.ID, 0)
	if err != nil || len(entries) != 3 {
		t.Fatal(entries, err)
	}
	complete(continued)
	latest := complete(continued)
	for _, tc := range []struct{ tip, tool int64 }{{entries[1].ID, entries[1].ID}, {entries[2].ID, 0}, {latest, latest}} {
		replay, err := s.savedReplay(t.Context(), continued.ID, tc.tip)
		if err != nil {
			t.Fatal(err)
		}
		rows := replay.Rows
		if tc.tip >= entries[2].ID && len(rows) > 0 && isReplayText(rows[0], llm.TypeUserInput, "hello") {
			rows = rows[1:] // Only the complete handoff includes the predecessor preview.
		}
		if len(rows) == 0 || rows[0].ID != entries[0].ID {
			t.Fatal(replay, err)
		}
		tools := rows[1:]
		if tc.tool == 0 && len(tools) != 0 || tc.tool != 0 && (len(tools) != 1 || tools[0].ID != tc.tool || tools[0].ToolCallID != call) {
			t.Fatalf("cut %d: expected only tool #%d, got %+v", tc.tip, tc.tool, tools)
		}
	}
	if _, err := s.Append(continued.ID, turn, "main", "tool_call", "", false, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.savedReplay(t.Context(), continued.ID, 0); err == nil {
		t.Fatal("invalid tool reference accepted")
	}
}
