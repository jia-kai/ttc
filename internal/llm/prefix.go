package llm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"ttc/internal/prompts"
)

// PrefixBinding fingerprints provider-neutral request configuration and the
// ordered model-facing messages. It owns no caller data or attachment bytes.
type PrefixBinding struct {
	header   [sha256.Size]byte
	messages [][sha256.Size]byte
}

// BindPrefix binds input after conversation-level projection. Transport toggles
// (such as disabling tools for a read-only branch) are not part of the input
// prefix. Audit-only metadata assigned at publication is not model input.
func BindPrefix(req Request) (PrefixBinding, error) {
	model := req.Selection.Model
	header := struct {
		Conversation, CacheKey, System, Provider, Model, Tier, Variant string
		Images, Reasoning                                              bool
		Binary                                                         []BinaryFileType
		Tools                                                          []ToolDefinition
	}{req.ConversationID, req.ProviderCacheKey(), req.System, req.Selection.Provider, model.RequestID(), model.ServiceTier,
		req.Selection.Variant, model.Images, model.SupportsReasoning, model.BinaryFileTypes(), req.Tools}
	encoded, err := json.Marshal(header)
	if err != nil {
		return PrefixBinding{}, fmt.Errorf(prompts.LLMPrefixBinding, err)
	}
	b := PrefixBinding{header: sha256.Sum256(encoded), messages: make([][sha256.Size]byte, len(req.Messages))}
	for i, message := range ContextFor(req.Selection, req.Messages) {
		content, err := message.ModelContent()
		if err != nil {
			return PrefixBinding{}, fmt.Errorf(prompts.LLMPrefixBinding, err)
		}
		type call struct{ ID, Name, Arguments string }
		item := struct {
			Type                   MessageType
			Content, Phase, CallID string
			Calls                  []call       `json:",omitempty"`
			Files                  []BinaryFile `json:",omitempty"`
			State                  *ReplayState
		}{Type: message.Type, Content: content, Phase: message.Phase, CallID: message.CallID, Files: message.Files, State: message.State}
		for _, c := range message.Calls {
			item.Calls = append(item.Calls, call{c.ID, c.Name, string(c.Arguments)})
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			return PrefixBinding{}, fmt.Errorf(prompts.LLMPrefixBinding, err)
		}
		b.messages[i] = sha256.Sum256(encoded)
	}
	return b, nil
}

// Extend returns the start index of the new suffix or rejects any changed
// prefix. A zero binding denotes a new conversation or an explicit rebuild.
func (b PrefixBinding) Extend(next PrefixBinding) (int, error) {
	if b.messages == nil {
		return 0, nil
	}
	if b.header != next.header {
		return 0, errors.New(prompts.LLMPrefixChangedHeader)
	}
	if len(b.messages) > len(next.messages) {
		return 0, errors.New(prompts.LLMPrefixTruncated)
	}
	for i, item := range b.messages {
		if item != next.messages[i] {
			return 0, fmt.Errorf(prompts.LLMPrefixChangedMessage, i+1)
		}
	}
	return len(b.messages), nil
}

// LivePrefix owns the last admitted input of one live conversation. It is a
// value so an estimate cannot advance it until its caller commits admission.
// Its zero value starts a fresh prefix.
type LivePrefix struct {
	binding PrefixBinding
	native  PreparedInput
}

// Reset explicitly allows the next request to build a new prefix.
func (p *LivePrefix) Reset() { *p = LivePrefix{} }

// Prepare validates an extension before calling the backend, and returns a
// candidate prefix to install only after admission. Native backends that
// encode attachments or native items must return an immutable preparation;
// canonical-only backends can omit it and still receive prefix validation.
func (p LivePrefix) Prepare(ctx context.Context, req Request, estimate func(context.Context, Request) (InputEstimate, error)) (Request, InputEstimate, LivePrefix, error) {
	if err := ctx.Err(); err != nil {
		return Request{}, InputEstimate{Input: -1, Estimated: true}, LivePrefix{}, err
	}
	binding, err := BindPrefix(req)
	if err == nil {
		_, err = p.binding.Extend(binding)
	}
	if err != nil {
		return Request{}, InputEstimate{Input: -1, Estimated: true}, LivePrefix{}, err
	}
	req.Prefix, req.Prepared = p.native, nil
	result, err := estimate(ctx, req)
	if err != nil {
		return Request{}, result, LivePrefix{}, err
	}
	if p.native != nil && result.Prepared == nil {
		return Request{}, InputEstimate{Input: -1, Estimated: true}, LivePrefix{}, errors.New(prompts.LLMPrefixLostPreparation)
	}
	if result.Prepared != nil {
		if p.binding.messages != nil && p.native == nil {
			return Request{}, InputEstimate{Input: -1, Estimated: true}, LivePrefix{}, errors.New(prompts.LLMPrefixInvalidNativeExtension)
		}
		var prior NativeSequence
		if p.native != nil {
			prior = p.native.NativeSequence()
		}
		if !result.Prepared.NativeSequence().Extends(prior) {
			return Request{}, InputEstimate{Input: -1, Estimated: true}, LivePrefix{}, errors.New(prompts.LLMPrefixInvalidNativeExtension)
		}
	}
	req.Prefix, req.Prepared = nil, result.Prepared
	return req, result, LivePrefix{binding: binding, native: result.Prepared}, nil
}
