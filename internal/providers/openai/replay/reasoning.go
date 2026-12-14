// Package replay decodes displayable fields of saved OpenAI Responses items.
package replay

import (
	"encoding/json"

	"ttc/internal/messagestream"
)

// Version identifies the native response replay codec.
const Version = 1

// Reasoning decodes one supported item. Unknown formats remain opaque.
func Reasoning(provider string, version int, raw json.RawMessage) (messagestream.ReasoningBlock, bool) {
	var block messagestream.ReasoningBlock
	if provider != "openai" || version != Version {
		return block, false
	}
	var item struct {
		Type      string          `json:"type"`
		Summary   []reasoningPart `json:"summary"`
		Encrypted string          `json:"encrypted_content"`
	}
	if json.Unmarshal(raw, &item) != nil || item.Type != "reasoning" {
		return block, false
	}
	block = messagestream.ReasoningBlock{Summary: reasoningText(item.Summary, "summary_text"), EncryptedBytes: len(item.Encrypted)}
	if block.EncryptedBytes == 0 {
		var plain struct {
			Content []reasoningPart `json:"content"`
		}
		if json.Unmarshal(raw, &plain) == nil {
			block.Content = reasoningText(plain.Content, "reasoning_text")
		}
	}
	return block, true
}

type reasoningPart struct{ Type, Text string }

func reasoningText(parts []reasoningPart, kind string) []string {
	var texts []string
	for _, part := range parts {
		if part.Type == kind && part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return texts
}
