package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"ttc/internal/prompts"
)

// PrefixBinding fingerprints provider-neutral request configuration and the
// ordered model-facing messages. It owns no caller data or attachment bytes.
type PrefixBinding struct {
	conversation string
	header       [sha256.Size]byte
	messages     [][sha256.Size]byte
}

// BindPrefix binds input after conversation-level projection. Transport toggles
// (such as disabling tools for a read-only branch) are not part of the input
// prefix. Audit-only metadata assigned at publication is not model input.
func BindPrefix(req Request) (PrefixBinding, error) {
	model := req.Selection.Model
	header := struct {
		CacheKey, System, Provider, Model, Tier, Variant string
		Images, Reasoning                                bool
		Binary                                           []BinaryFileType
		Tools                                            []ToolDefinition
	}{req.ProviderCacheKey(), req.System, req.Selection.Provider, model.RequestID(), model.ServiceTier,
		req.Selection.Variant, model.Images, model.SupportsReasoning, model.BinaryFileTypes(), req.Tools}
	encoded, err := json.Marshal(header)
	if err != nil {
		return PrefixBinding{}, fmt.Errorf(prompts.LLMPrefixBinding, err)
	}
	b := PrefixBinding{conversation: req.ConversationID, header: sha256.Sum256(encoded), messages: make([][sha256.Size]byte, len(req.Messages))}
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
			args := c.Arguments
			if message.State != nil {
				// Replay items own the exact wire arguments. History may compact
				// the redundant canonical JSON while preserving those items.
				args, err = json.Marshal(args)
				if err != nil {
					return PrefixBinding{}, fmt.Errorf(prompts.LLMPrefixBinding, err)
				}
			}
			item.Calls = append(item.Calls, call{c.ID, c.Name, string(args)})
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
	if b.conversation != next.conversation || b.header != next.header {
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
	binding    PrefixBinding
	native     PreparedInput
	checkpoint *TokenCheckpoint
}

// Empty reports whether a conversation has yet to admit a live prefix.
func (p LivePrefix) Empty() bool { return p.binding.messages == nil }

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
	return req, result, LivePrefix{binding: binding, native: result.Prepared, checkpoint: result.Checkpoint}, nil
}

// SavedPrefix binds a shared native request artifact to the canonical messages
// and effective configuration that produced it. Only the local owner may change
// across a history fork; provider affinity remains part of the digest.
type SavedPrefix struct {
	Digest     string           `json:"digest"`
	Count      int              `json:"count"`
	Start      int              `json:"start"` // Byte offset immediately after the native array's opening bracket.
	Checkpoint *TokenCheckpoint `json:"checkpoint,omitempty"`
}

func (b PrefixBinding) digest() string {
	h := sha256.New()
	h.Write(b.header[:])
	for _, item := range b.messages {
		h.Write(item[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Snapshot returns the metadata and immutable wire sequence to persist together.
// Canonical-only backends have no native snapshot.
func (p LivePrefix) Snapshot() (*SavedPrefix, NativeSequence) {
	if p.native == nil {
		return nil, NativeSequence{}
	}
	body := p.native.NativeSequence()
	return &SavedPrefix{Digest: p.binding.digest(), Count: len(p.binding.messages), Start: body.start, Checkpoint: p.checkpoint}, body
}

// RestoredInput is a read-only, prefix-only handle from historical admission.
// The adapter must validate its binding and accounting before extending it.
type RestoredInput struct {
	provider   string
	body       NativeSequence
	binding    PrefixBinding
	checkpoint *TokenCheckpoint
}

func (p *RestoredInput) Provider() string               { return p.provider }
func (p *RestoredInput) NativeSequence() NativeSequence { return p.body }

// Extension validates ownership and returns the suffix offset and saved accounting.
func (p *RestoredInput) Extension(binding PrefixBinding) (int, *TokenCheckpoint, error) {
	n, err := p.binding.Extend(binding)
	return n, p.checkpoint, err
}

// Restore loads the authenticated wire body only for a matching canonical prefix.
// A changed configuration, context cut or reset starts a fresh conversation.
// The loader transfers exclusive ownership of its bytes on success.
func (s SavedPrefix) Restore(req Request, load func() ([]byte, error)) (LivePrefix, error) {
	if s.Count < 0 || s.Start < 1 || len(s.Digest) != sha256.Size*2 {
		return LivePrefix{}, errors.New("invalid native prefix metadata")
	}
	if s.Count > len(req.Messages) {
		return LivePrefix{}, nil
	}
	req.Messages = req.Messages[:s.Count]
	b, err := BindPrefix(req)
	if err != nil || b.digest() != s.Digest {
		return LivePrefix{}, err
	}
	body, err := load()
	if err != nil {
		return LivePrefix{}, err
	}
	end := len(body) - 2
	if end < s.Start || body[s.Start-1] != '[' || body[end] != ']' || body[end+1] != '}' {
		return LivePrefix{}, errors.New("invalid native prefix array")
	}
	seq := NativeSequence{body: body, start: s.Start, end: end, identity: &nativeSequenceIdentity{}}
	native := &RestoredInput{provider: req.Selection.Provider, body: seq, binding: b, checkpoint: s.Checkpoint}
	return LivePrefix{binding: b, native: native, checkpoint: s.Checkpoint}, nil
}
