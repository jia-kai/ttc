package llm

import (
	"context"
	"errors"
	"testing"
)

type prefixFixture struct{ body NativeSequence }

func (*prefixFixture) Provider() string                 { return "fixture" }
func (p *prefixFixture) NativeSequence() NativeSequence { return p.body }

func TestLivePrefixRequiresExplicitReset(t *testing.T) {
	ctx := context.Background()
	var prefix LivePrefix
	req := Request{ConversationID: "live", System: "instructions", Messages: []Message{{Type: TypeUserInput, Content: "first", Files: []BinaryFile{{Path: "/first.png"}}}}}
	var got PreparedInput
	calls := 0
	estimate := func(ctx context.Context, input Request) (InputEstimate, error) {
		calls++
		got = input.Prefix
		var prior NativeSequence
		if got != nil {
			prior = got.NativeSequence()
		}
		body, err := AppendNativeSequence(ctx, struct{}{}, "items", prior, nil)
		return InputEstimate{Prepared: &prefixFixture{body}}, err
	}
	first, _, prefix, err := prefix.Prepare(ctx, req, estimate)
	if err != nil || got != nil || first.Prepared == nil {
		t.Fatalf("initial preparation: %v, prefix: %v", err, got)
	}
	req.Messages[0].EventSeq++ // Not part of model input.
	req.Messages = append(req.Messages, Message{Type: TypeAssistant, Content: "second"})
	second, _, _, err := prefix.Prepare(ctx, req, estimate)
	if err != nil || got != first.Prepared || second.Prefix != nil || second.Prepared == first.Prepared {
		t.Fatalf("extension: %v, prefix: %v", err, got)
	}
	// Preparing a candidate leaves the admitted value alone until installed.
	truncated := req
	truncated.Messages = truncated.Messages[:1]
	if _, _, _, err := prefix.Prepare(ctx, truncated, estimate); err != nil || got != first.Prepared {
		t.Fatalf("discarded candidate advanced prefix: %v", err)
	}
	changedKey, fork := req, req
	changedKey.CacheKey = "different"
	fork.ConversationID, fork.CacheKey = "aside", req.ProviderCacheKey()
	for _, input := range []Request{changedKey, fork} {
		if _, _, _, err := prefix.Prepare(ctx, input, estimate); err == nil {
			t.Fatal("prefix accepted a different conversation or cache key")
		}
	}
	invalid := []Request{{ConversationID: "live", System: req.System}, req, req}
	invalid[1].System += "!"
	req.Messages[0].Files[0].Path = "/different.png"
	before := calls
	for _, input := range invalid {
		if _, _, _, err := prefix.Prepare(ctx, input, estimate); err == nil {
			t.Fatal("divergent prefix was accepted")
		}
	}
	if calls != before {
		t.Fatal("backend called with divergent input")
	}
	req.Messages[0].Files[0].Path = "/first.png"
	// A backend that ignores the prior handle must not be allowed to send a
	// freshly encoded sequence, even if it presents matching canonical input.
	if _, _, _, err := prefix.Prepare(ctx, req, func(ctx context.Context, _ Request) (InputEstimate, error) {
		body, err := AppendNativeSequence(ctx, struct{}{}, "items", NativeSequence{}, nil)
		return InputEstimate{Prepared: &prefixFixture{body}}, err
	}); err == nil {
		t.Fatal("native backend silently rebuilt the prefix")
	}
	prefix.Reset()
	if _, _, _, err := prefix.Prepare(ctx, req, estimate); err != nil || got != nil {
		t.Fatalf("explicit rebuild: %v, prefix: %v", err, got)
	}
}

func TestLivePrefixValidatesCanonicalBackends(t *testing.T) {
	ctx := context.Background()
	var prefix LivePrefix
	calls := 0
	estimate := func(context.Context, Request) (InputEstimate, error) {
		calls++
		return InputEstimate{Input: 1}, nil
	}
	req := Request{Messages: []Message{{Type: TypeUserInput, Content: "original"}}}
	_, _, prefix, err := prefix.Prepare(ctx, req, estimate)
	if err != nil {
		t.Fatal(err)
	}
	req.Messages[0].Content = "changed"
	if _, _, _, err := prefix.Prepare(ctx, req, estimate); err == nil || calls != 1 {
		t.Fatalf("changed input reached canonical backend: calls=%d error=%v", calls, err)
	}
	req.Messages[0].Content = "original"
	want := errors.New("failed estimation")
	if _, _, _, err := prefix.Prepare(ctx, req, func(context.Context, Request) (InputEstimate, error) {
		return InputEstimate{}, want
	}); !errors.Is(err, want) {
		t.Fatalf("lost preparation error: %v", err)
	}
}
