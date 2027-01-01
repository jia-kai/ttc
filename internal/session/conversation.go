package session

import (
	"context"
	"encoding/json"

	"ttc/internal/agentid"
	"ttc/internal/llm"
)

// restoreConversation reconstructs only model input. The cursor is historical
// comparison state; it grants no authority and does not repopulate live work.
func (r *Runtime) restoreConversation(ctx context.Context, session, actor string, after int64) ([]llm.Message, contextCursor, error) {
	messages, start, err := r.Store.RestoreConversation(ctx, session, actor, after)
	if err != nil {
		return nil, contextCursor{}, err
	}
	cursor, err := restoreContextCursor(ctx, actor, messages[start:])
	return messages, cursor, err
}

func restoreContextCursor(ctx context.Context, actor string, messages []llm.Message) (contextCursor, error) {
	var snapshot *runtimeContext
	for _, message := range messages {
		if message.Type != llm.TypeRuntimeContext {
			continue
		}
		var envelope struct {
			Type string          `json:"type"`
			Set  json.RawMessage `json:"set"`
		}
		data := []byte(message.Content)
		if err := json.Unmarshal(data, &envelope); err != nil {
			// Legacy contexts without structured snapshots remain in the
			// conversation but require a fresh baseline on next admission.
			snapshot = nil
			continue
		}
		switch envelope.Type {
		case "runtime_context":
			snapshot = new(runtimeContext)
		case "runtime_context_update":
			if snapshot == nil {
				continue
			}
			// Decode into the prior value: omitted fields (including those
			// inside project) persist; present lists replace their old values.
			data = envelope.Set
		default:
			snapshot = nil
			continue
		}
		if err := json.Unmarshal(data, snapshot); err != nil {
			return contextCursor{}, err
		}
		if snapshot.Project == nil || snapshot.Actor != agentid.Public(actor) {
			snapshot = nil
		}
	}
	return contextCursor{snapshot: snapshot}, ctx.Err()
}
