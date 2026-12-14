package history

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"ttc/internal/llm"
	"ttc/internal/messagestream"
	"ttc/internal/providers/openai/replay"
	"ttc/internal/render"
)

// OutputItems projects bounded inspection rows for saved assistant output.
// The part number addresses the original item, including skipped siblings.
func OutputItems(id int64, actor string, state *llm.ReplayState) []messagestream.Item {
	if state == nil || id <= 0 {
		return nil
	}
	var rows []messagestream.Item
	for i, raw := range state.Items {
		block, ok := replay.Reasoning(state.Provider, state.Version, raw)
		if !ok {
			continue
		}
		title := reasoningTitle(block)
		if summary := render.ResponsePrefix(strings.Join(block.Summary, " ")); summary != "" {
			title += " · " + summary
		}
		rows = append(rows, messagestream.Item{ID: id, Actor: actor, Title: title, Actions: []messagestream.Action{{Kind: messagestream.Inspect, Target: id, Part: i + 1}}})
	}
	return rows
}

func reasoningTitle(block messagestream.ReasoningBlock) string {
	chars := func(parts []string) int {
		var n int
		for _, part := range parts {
			n += utf8.RuneCountInString(part)
		}
		return n
	}
	switch {
	case block.EncryptedBytes > 0:
		return fmt.Sprintf("Reasoning · encrypted · %d B", block.EncryptedBytes)
	case len(block.Content) > 0:
		return fmt.Sprintf("Reasoning · %d chars", chars(block.Content))
	case len(block.Summary) > 0:
		return fmt.Sprintf("Reasoning · summary · %d chars", chars(block.Summary))
	default:
		return "Reasoning · content unavailable"
	}
}

// ReadOutputInspection reads a single one-based output item, never falling back
// to the surrounding assistant message or exposing the native envelope.
func (s *Store) ReadOutputInspection(ctx context.Context, id int64, part int) (Inspection, error) {
	result := Inspection{ID: id, Kind: "message", Type: "output_item"}
	if id < 1 || part < 1 {
		return result, fmt.Errorf("invalid entry #%d output item %d", id, part)
	}
	var provider string
	var version int
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT actor_id, json_extract(content_json,'$.state.provider'),
		json_extract(content_json,'$.state.version'), json_extract(content_json,?)
		FROM entries WHERE id=? AND kind='message' AND role='assistant'`,
		fmt.Sprintf("$.state.items[%d]", part-1), id).Scan(&result.Actor, &provider, &version, &raw)
	if err != nil {
		return result, fmt.Errorf("read entry #%d output item %d: %w", id, part, err)
	}
	block, ok := replay.Reasoning(provider, version, raw)
	if !ok {
		return result, fmt.Errorf("entry #%d output item %d is not inspectable", id, part)
	}
	result.Title = reasoningTitle(block)
	var sections []string
	if len(block.Summary) > 0 {
		sections = append(sections, "Summary\n"+strings.Join(block.Summary, "\n\n"))
	}
	if len(block.Content) > 0 {
		sections = append(sections, "Content\n"+strings.Join(block.Content, "\n\n"))
	}
	if len(sections) == 0 {
		sections = append(sections, "No summary or plaintext content available.")
	}
	result.Text = render.Clean(strings.Join(sections, "\n\n"))
	return result, nil
}
