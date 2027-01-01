package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"ttc/internal/llm"
)

func TestColdPrefixPreservesWireAndAccountingAcrossHistoryRoundTrip(t *testing.T) {
	ctx := t.Context()
	first := tokenRequest("inspect")
	first.Selection.Model.Images = true
	call := llm.ToolCall{ID: "read-1", Name: "read", Arguments: json.RawMessage(`{ "path": "a&b" }`)}
	item, err := json.Marshal(map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": string(call.Arguments)})
	if err != nil {
		t.Fatal(err)
	}
	first.Messages = append(first.Messages,
		llm.Message{Type: llm.TypeAssistant, Calls: []llm.ToolCall{call}, State: &llm.ReplayState{Provider: "openai", Model: first.Selection.Model.RequestID(), Version: replayVersion, Items: []json.RawMessage{item}}},
		llm.Message{Type: llm.TypeToolResult, CallID: call.ID, Content: "attached", Files: []llm.BinaryFile{{Path: "/old.png", MIMEType: "image/png", Bytes: 3}, {Path: "/missing.png", MIMEType: "image/png", Bytes: 3}}})
	adapter := NewAdapter(Config{ResolveBinary: func(_ context.Context, f llm.BinaryFile) (llm.BinaryPayload, error) {
		if f.Path == "/missing.png" {
			return llm.BinaryPayload{}, &llm.UnavailableBinaryFileError{File: f, Err: errors.New("gone")}
		}
		return llm.BinaryPayload{MIMEType: "image/png", Data: []byte("abc")}, nil
	}})
	_, result, warm, err := (llm.LivePrefix{}).Prepare(ctx, first, adapter.EstimateInput)
	if err != nil {
		t.Fatal(err)
	}
	meta, body := warm.Snapshot()
	restored := first
	data, err := json.Marshal(first.Messages)
	if err != nil {
		t.Fatal(err)
	}
	restored.Messages = nil
	if err := json.Unmarshal(data, &restored.Messages); err != nil {
		t.Fatal(err)
	}
	restored.Messages = append(restored.Messages, llm.Message{Type: llm.TypeUserInput, Content: "continue"})
	// Neither extension has a binary resolver; both must use the admitted items.
	adapter = &Adapter{}
	if err := adapter.RestoreEstimate(*result.Checkpoint, llm.Usage{InputTokens: 381, OutputTokens: 17}); err != nil {
		t.Fatal(err)
	}
	_, want, _, err := warm.Prepare(ctx, restored, adapter.EstimateInput)
	if err != nil {
		t.Fatal(err)
	}
	restored.CacheKey, restored.ConversationID = first.ProviderCacheKey(), "writable-fork"
	cold, err := meta.Restore(restored, func() ([]byte, error) { return body.CloneBytes(), nil })
	if err != nil || cold.Empty() {
		t.Fatal("missing cold prefix", err)
	}
	_, got, _, err := cold.Prepare(ctx, restored, adapter.EstimateInput)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Prepared.NativeSequence().CloneBytes(), want.Prepared.NativeSequence().CloneBytes()) || got.Input != want.Input || *got.Checkpoint != *want.Checkpoint {
		t.Fatal("cold continuation diverged from warm request")
	}
}

func TestNativePrefixFreezesPriorWireItems(t *testing.T) {
	type envelope struct {
		Input      []json.RawMessage `json:"input"`
		ToolChoice string            `json:"tool_choice"`
	}
	sent := make(chan envelope, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got envelope
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		sent <- got
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":123,\"output_tokens\":1}}}\n\n")
	}))
	defer server.Close()

	changed := false
	var resolved []string
	a := NewAdapter(Config{BaseURL: server.URL, TokenSource: func(context.Context) (AccessTokens, error) {
		return AccessTokens{Access: "fake", AccountID: "fake"}, nil
	}, ResolveBinary: func(_ context.Context, file llm.BinaryFile) (llm.BinaryPayload, error) {
		resolved = append(resolved, file.Path)
		if (!changed && file.Path == "/missing.png") || (changed && file.Path == "/old.png") {
			return llm.BinaryPayload{}, &llm.UnavailableBinaryFileError{File: file, Err: errors.New("gone")}
		}
		return llm.BinaryPayload{MIMEType: "image/png", Data: []byte(file.Path)}, nil
	}})
	image := func(path string) llm.BinaryFile {
		return llm.BinaryFile{Path: path, MIMEType: "image/png", Bytes: len(path)}
	}
	ctx := context.Background()
	first := tokenRequest("first", "second")
	first.Selection.Model.Images = true
	first.Tools = []llm.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
	first.Messages[0].Files = []llm.BinaryFile{image("/old.png")}
	first.Messages[1].Files = []llm.BinaryFile{image("/missing.png")}
	previous := estimated(t, a, first)
	first.Prepared = previous.Prepared
	emit := func(llm.StreamEvent) error { return nil }
	if err := a.Stream(ctx, first, emit); err != nil {
		t.Fatal(err)
	}

	changed = true
	second := first
	second.NoTools = true // A summary may reuse the prefix with tools disabled.
	second.Messages = append(append([]llm.Message(nil), first.Messages...), llm.Message{
		Type: llm.TypeUserInput, Content: "suffix", Files: []llm.BinaryFile{image("/new.png")},
	})
	second.Prefix, second.Prepared = previous.Prepared, nil
	next := estimated(t, a, second)
	if next.Checkpoint.Compatible != previous.Checkpoint.Compatible || next.Checkpoint.Exact == previous.Checkpoint.Exact ||
		!next.Estimated || next.Input != 123+next.Checkpoint.LocalInput-previous.Checkpoint.LocalInput {
		t.Fatalf("extension did not extend the previous token checkpoint: previous=%+v next=%+v", previous.Checkpoint, next)
	}
	if !next.Prepared.NativeSequence().Extends(previous.Prepared.NativeSequence()) {
		t.Fatal("extension lacks native sequence lineage")
	}
	second.Prefix, second.Prepared = nil, next.Prepared
	if err := a.Stream(ctx, second, emit); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/old.png", "/missing.png", "/new.png"}; !reflect.DeepEqual(resolved, want) {
		t.Fatalf("unexpected resolver calls: %q, want %q", resolved, want)
	}
	if len(sent) != 2 {
		t.Fatalf("got %d requests, want 2", len(sent))
	}
	firstWire, secondWire := <-sent, <-sent
	if len(firstWire.Input) != 2 || len(secondWire.Input) != 3 || firstWire.ToolChoice != "auto" || secondWire.ToolChoice != "none" {
		t.Fatalf("unexpected requests: %+v %+v", firstWire, secondWire)
	}
	for i, item := range firstWire.Input {
		if !bytes.Equal(item, secondWire.Input[i]) {
			t.Fatalf("input item %d changed: %s vs %s", i, item, secondWire.Input[i])
		}
	}
	if !bytes.Contains(firstWire.Input[0], []byte(`"type":"input_image"`)) ||
		bytes.Contains(firstWire.Input[1], []byte(`"type":"input_image"`)) || !bytes.Contains(firstWire.Input[1], []byte("gone")) {
		t.Fatalf("prior request should contain one image and one unavailable notice: %s", firstWire.Input)
	}
	if item := secondWire.Input[2]; !bytes.Contains(item, []byte(`"text":"suffix"`)) || !bytes.Contains(item, []byte(`"type":"input_image"`)) {
		t.Fatalf("unexpected appended item: %s", item)
	}

	// Without either handle, the current resolution of both old files is used.
	second.Prepared = nil
	fresh := estimated(t, a, second)
	if fresh.Checkpoint.Exact == next.Checkpoint.Exact || !fresh.Estimated ||
		!reflect.DeepEqual(resolved[3:], []string{"/old.png", "/missing.png", "/new.png"}) {
		t.Fatalf("explicit rebuild did not use current resolver: calls=%q checkpoint=%+v", resolved, fresh.Checkpoint)
	}
}

func TestNativePrefixRejectsDivergence(t *testing.T) {
	a := &Adapter{}
	base := tokenRequest("first", "second")
	base.CacheKey = "shared"
	base.Tools = []llm.ToolDefinition{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}}
	prior := estimated(t, a, base).Prepared
	for _, tc := range []struct {
		name, reason string
		edit         func(*llm.Request)
	}{
		{"rewritten", "message 1 changed", func(r *llm.Request) { r.Messages[0].Content = "edited" }},
		{"reordered", "message 1 changed", func(r *llm.Request) { r.Messages[0], r.Messages[1] = r.Messages[1], r.Messages[0] }},
		{"truncated", "truncated", func(r *llm.Request) { r.Messages = r.Messages[:1] }},
		{"model", "configuration changed", func(r *llm.Request) { r.Selection.Model.ID = "other" }},
		{"tier", "configuration changed", func(r *llm.Request) { r.Selection.Model.ServiceTier = "priority" }},
		{"effort", "configuration changed", func(r *llm.Request) { r.Selection.Variant = "high" }},
		{"system", "configuration changed", func(r *llm.Request) { r.System += "new" }},
		{"conversation", "configuration changed", func(r *llm.Request) { r.ConversationID += "new" }},
		{"cache key", "configuration changed", func(r *llm.Request) { r.CacheKey += "new" }},
		{"tools", "configuration changed", func(r *llm.Request) { r.Tools = nil }},
		{"foreign", "foreign prepared input", func(r *llm.Request) { r.Prefix = foreignPreparedInput{} }},
		{"both handles", "both prefix and prepared", func(r *llm.Request) { r.Prepared = prior }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			req.Messages = append([]llm.Message(nil), base.Messages...)
			req.Prefix = prior
			tc.edit(&req)
			got, err := a.EstimateInput(t.Context(), req)
			if err == nil || !strings.Contains(err.Error(), tc.reason) || got.Input != -1 || got.Prepared != nil || got.Checkpoint != nil {
				t.Fatalf("estimate accepted incompatible prefix: estimate=%+v, err=%v", got, err)
			}
			if err := a.Stream(t.Context(), req, func(llm.StreamEvent) error { return nil }); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("stream accepted incompatible prefix: %v", err)
			}
		})
	}
}
