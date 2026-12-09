package history

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"ttc/internal/llm"
	"ttc/internal/render"
	"ttc/internal/resultdelivery"
)

type toolDeliveryExport struct {
	Entry           Entry
	DeliveredResult json.RawMessage          `json:"delivered_result"`
	ToolRecord      json.RawMessage          `json:"tool_record"`
	Delivery        *resultdelivery.Delivery `json:"delivery"`
}

func toolDeliveryExports(t *testing.T, data []byte) map[int64]toolDeliveryExport {
	t.Helper()
	rows := map[int64]toolDeliveryExport{}
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte{'\n'}) {
		var row toolDeliveryExport
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatal(err)
		}
		rows[row.Entry.ID] = row
	}
	return rows
}

func TestToolDeliveryPersistsExactTextAcrossSurfaces(t *testing.T) {
	s, v, turn, req := historyFixture(t)
	ct := context.Background()
	_, calls, err := s.Assistant(v.ID, turn, "main", req, llm.Message{Type: llm.TypeAssistant, Calls: []llm.ToolCall{{ID: "one", Name: "read", Arguments: json.RawMessage(`{}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	cut, err := s.Session(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	const literal = "  ## Literal\r\n\x00λ🙂\t<raw>\x1b\n\n"
	const structured = `{"ok":true,"content":"structured evidence"}`
	const record = `{"result":"execution evidence"}`
	id, err := s.CallResult(v.ID, turn, "main", calls[0], json.RawMessage(structured), nil, json.RawMessage(record), render.Markdown{Summary: "Original summary", Detail: "Original detail"}, true, resultdelivery.Delivery{Text: literal})
	if err != nil {
		t.Fatal(err)
	}
	var assembled strings.Builder
	total := utf8.RuneCountInString(literal)
	for off := 0; off <= total+7; off += 3 {
		page, err := s.InspectToolModelText(ct, id, off, 3)
		if err != nil || !page.Supported || page.Offset != off || page.Limit != 3 || page.Actor != "main" || page.Kind != "tool_result" || page.Total != total || page.Markdown || page.JSON || page.ToolTextUnavailable {
			t.Fatalf("invalid page: %+v, %v", page, err)
		}
		assembled.WriteString(page.Text)
	}
	if assembled.String() != literal {
		t.Fatalf("inspection got %q, want %q", assembled.String(), literal)
	}
	for _, fork := range []bool{false, true} {
		session := v.ID
		if fork {
			loaded, err := s.Load(v.ID)
			if err != nil {
				t.Fatal(err)
			}
			session = loaded.ID
		}
		messages, err := s.Messages(session)
		if err != nil || messages[len(messages)-1].CallID != "one" || messages[len(messages)-1].Content != literal {
			t.Fatalf("fork=%v replay: %+v, %v", fork, messages, err)
		}
	}
	for _, tip := range []int64{cut.EntryTip, id} {
		exact, err := s.TranscriptJSONL(v.ID, tip)
		if err != nil {
			t.Fatal(err)
		}
		rows := toolDeliveryExports(t, exact)
		if intent := rows[cut.EntryTip]; intent.Entry.Kind != "tool_call" || intent.Delivery != nil || len(intent.DeliveredResult) != 0 {
			t.Fatalf("intent acquired a delivery: %+v", intent)
		}
		row, ok := rows[id]
		if (tip == id) != ok || ok && (row.Delivery == nil || row.Delivery.Text != literal || row.Delivery.Overflow != nil || string(row.DeliveredResult) != structured || string(row.ToolRecord) != record) {
			t.Fatalf("cut %d: invalid export row: %+v", tip, row)
		}
	}
	if _, err := s.CallResult(v.ID, turn, "main", calls[0], json.RawMessage(structured), nil, nil, render.Markdown{}, true, resultdelivery.Delivery{Text: "replacement"}); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("changed a committed delivery: %v", err)
	}
}

func TestLegacyToolDeliveryRemainsVerbatimAfterUpgrade(t *testing.T) {
	s, v, turn, req := historyFixture(t)
	const exactJSON = "   {\"z\": 4, \"n\": \"\\u03bb\", \"z\": 5}\r\n "
	cases := []struct {
		name, actor string
		visible     bool
		id          int64
	}{
		{name: "visible main", actor: "main", visible: true},
		{name: "hidden main", actor: "main"},
		{name: "isolated child", actor: "main/child"},
		{name: "isolated aside", actor: "main/btw_legacy"},
	}
	for i := range cases {
		tc := &cases[i]
		call, err := s.CallIntent(v.ID, turn, tc.actor, req, llm.ToolCall{ID: tc.name, Name: "read", Arguments: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		tc.id, err = s.CallResult(v.ID, turn, tc.actor, call, json.RawMessage(exactJSON), nil, nil, render.Markdown{}, tc.visible)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(schema15ToolCalls + "PRAGMA user_version=15"); err != nil {
		t.Fatal(err)
	}
	root := s.Root
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	messages, err := upgraded.Messages(v.ID)
	if err != nil || len(messages) == 0 || messages[len(messages)-1].Content != exactJSON {
		t.Fatalf("legacy replay: %+v, %v", messages, err)
	}
	for _, msg := range messages {
		if msg.Type == llm.TypeToolResult && msg.CallID != cases[0].name {
			t.Fatalf("hidden tool result leaked into main replay: %+v", msg)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.visible || tc.actor != "main"
			page, err := upgraded.InspectToolModelText(context.Background(), tc.id, 0, 100)
			if err != nil || page.Actor != tc.actor || page.ToolTextUnavailable || page.Supported != want || want && page.Text != exactJSON || !want && page.Text != "" {
				t.Fatalf("legacy page: %+v, %v", page, err)
			}
			data, err := upgraded.ActorTranscriptJSONL(v.ID, tc.actor, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			row := toolDeliveryExports(t, data)[tc.id]
			if !json.Valid(row.DeliveredResult) || (row.Delivery != nil) != want || want && row.Delivery.Text != exactJSON {
				t.Fatalf("legacy export: %+v", row)
			}
		})
	}
}

func TestToolDeliveryInspectionAndExportRespectSelection(t *testing.T) {
	s, v, turn, req := historyFixture(t)
	var resultIDs []int64
	for idx, tc := range []struct {
		actor   string
		visible bool
		deliver []resultdelivery.Delivery
	}{
		{"main", false, []resultdelivery.Delivery{{Text: "not delivered to main"}}},
		{"main/child", false, []resultdelivery.Delivery{{Text: "delivered to child only"}}},
		{"main", true, []resultdelivery.Delivery{{Text: ""}}},
	} {
		call, err := s.CallIntent(v.ID, turn, tc.actor, req, llm.ToolCall{ID: fmt.Sprint(idx), Name: "read", Arguments: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.CallResult(v.ID, turn, tc.actor, call, json.RawMessage(`{"ok":true}`), nil, nil, render.Markdown{}, tc.visible, tc.deliver...)
		if err != nil {
			t.Fatal(err)
		}
		resultIDs = append(resultIDs, id)
		page, err := s.InspectToolModelText(context.Background(), id, 0, 100)
		want := idx != 0
		if err != nil || page.Supported != want || want && page.Text != tc.deliver[0].Text || !want && page.Text != "" {
			t.Fatalf("invalid inspection for %s: %+v, %v", tc.actor, page, err)
		}
	}
	for _, actor := range []string{"main", "main/child"} {
		data, err := s.ActorTranscriptJSONL(v.ID, actor, resultIDs[2])
		if err != nil {
			t.Fatal(err)
		}
		rows := toolDeliveryExports(t, data)
		if actor == "main" {
			if rows[resultIDs[0]].Delivery != nil || rows[resultIDs[1]].Entry.ID != 0 || rows[resultIDs[2]].Delivery == nil || rows[resultIDs[2]].Delivery.Text != "" {
				t.Fatalf("invalid main export: %+v", rows)
			}
		} else if rows[resultIDs[1]].Delivery == nil || rows[resultIDs[1]].Delivery.Text != "delivered to child only" {
			t.Fatalf("invalid child export: %+v", rows)
		}
	}
}

func TestToolOverflowReplayStableAfterCorruptionAndRemoval(t *testing.T) {
	s, v, turn, req := historyFixture(t)
	ctx := context.Background()
	_, calls, err := s.Assistant(v.ID, turn, "main", req, llm.Message{Type: llm.TypeAssistant, Calls: []llm.ToolCall{{ID: "overflow", Name: "read", Arguments: json.RawMessage(`{}`)}}})
	if err != nil {
		t.Fatal(err)
	}
	// Previously, scratch names used the durable call ID instead of an opaque
	// digest. M must still verify an existing old reference rather than rewrite it.
	payload := []byte(calls[0] + strings.Repeat("overflow!", 10000))
	ref, err := resultdelivery.Save(string(payload))
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(filepath.Dir(ref.Path), "res-"+calls[0])
	if err := os.Rename(ref.Path, legacyPath); err != nil {
		_ = os.Remove(ref.Path)
		t.Fatal(err)
	}
	ref.Path = legacyPath
	t.Cleanup(func() { _ = os.Remove(ref.Path) })
	delivery := resultdelivery.Delivery{Text: "original notice for " + ref.Path, Overflow: &ref}
	id, err := s.CallResult(v.ID, turn, "main", calls[0], json.RawMessage(`{"oversize":true}`), nil, nil, render.Markdown{}, true, delivery)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := s.Load(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []struct {
		name   string
		change func() error
	}{
		{name: "available"},
		{name: "corrupt", change: func() error {
			payload[0] ^= 1 // Same byte count; only digest verification detects this.
			return os.WriteFile(ref.Path, payload, 0600)
		}},
		{name: "missing", change: func() error { return os.Remove(ref.Path) }},
	} {
		t.Run(state.name, func(t *testing.T) {
			if state.change != nil {
				if err := state.change(); err != nil {
					t.Fatal(err)
				}
			}
			assertReplay := func(surface string, messages []llm.Message, err error) {
				t.Helper()
				if err != nil || len(messages) == 0 || messages[len(messages)-1].Content != delivery.Text {
					t.Fatalf("%s replay: %+v, %v", surface, messages, err)
				}
			}
			messages, err := s.Messages(v.ID)
			assertReplay("current", messages, err)
			messages, err = s.MessagesAt(loaded.ID, loaded.EntryTip)
			assertReplay("loaded cut", messages, err)
			view, err := s.ReadCompaction(ctx, v.ID)
			assertReplay("compaction", view.Messages(), err)
			admitted, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main", Selection: v.Model})
			assertReplay("admission", admitted.Messages, err)
			page, err := s.InspectToolModelText(ctx, id, 0, InspectionPageChars)
			if err != nil || !page.Supported || page.ToolTextUnavailable != (state.change != nil) || page.Text != delivery.Text {
				t.Fatalf("original model text page: %+v, %v", page, err)
			}
			data, err := s.TranscriptJSONL(v.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			row := toolDeliveryExports(t, data)[id]
			if row.Delivery == nil || row.Delivery.Text != delivery.Text || row.Delivery.Overflow == nil || *row.Delivery.Overflow != ref {
				t.Fatalf("overflow export: %+v", row)
			}
		})
	}
}

func TestAdmissionAcknowledgesStructuredChildFinishOnly(t *testing.T) {
	s, v, turn, req := historyFixture(t)
	finish, err := s.Append(v.ID, turn, "main/child", "status", "", false, map[string]string{"type": "child_turn_finished"})
	if err != nil {
		t.Fatal(err)
	}
	ignored, err := s.Append(v.ID, turn, "main/child", "status", "", false, map[string]string{"type": "child_turn_finished"})
	if err != nil {
		t.Fatal(err)
	}
	for idx, tc := range []struct {
		name, delivered, text string
	}{
		{"subagent", fmt.Sprintf(`{"finish_event_seq":%d}`, finish), "Child completed the task."},
		{"subagent", `{"oversize":true}`, fmt.Sprintf(`{"finish_event_seq":%d}`, ignored)},
		{"read", fmt.Sprintf(`{"finish_event_seq":%d}`, ignored), "ordinary tool output"},
	} {
		call, err := s.CallIntent(v.ID, turn, "main", req, llm.ToolCall{ID: fmt.Sprint(idx), Name: tc.name, Arguments: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.CallResult(v.ID, turn, "main", call, json.RawMessage(tc.delivered), nil, nil, render.Markdown{}, true, resultdelivery.Delivery{Text: tc.text}); err != nil {
			t.Fatal(err)
		}
	}
	admit, err := s.AdmitRequest(RequestAdmission{SessionID: v.ID, TurnID: turn, Actor: "main", Selection: v.Model})
	if err != nil {
		t.Fatal(err)
	}
	var ack, noAck sql.NullInt64
	if err := s.db.QueryRow("SELECT delivered_request_id FROM entries WHERE id=?", finish).Scan(&ack); err != nil || !ack.Valid || ack.Int64 != admit.RequestID {
		t.Fatalf("missing structured acknowledgment: %v, %v", ack, err)
	}
	if err := s.db.QueryRow("SELECT delivered_request_id FROM entries WHERE id=?", ignored).Scan(&noAck); err != nil || noAck.Valid {
		t.Fatalf("false acknowledgment from prose or unrelated tool: %v, %v", noAck, err)
	}
}
