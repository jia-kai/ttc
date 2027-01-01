package session

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"ttc/internal/llm"
	"ttc/internal/providers/openai"
)

func TestMainWirePrefixFreezesAttachmentsUntilModelRebuild(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	affinity := r.Current()
	requests := make(chan []json.RawMessage, 4)
	client := mockHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Input []json.RawMessage
			Key   string `json:"prompt_cache_key"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if body.Key != affinity || req.Header.Get("session-id") != affinity {
			t.Errorf("provider affinity changed from %q: key=%q session=%q", affinity, body.Key, req.Header.Get("session-id"))
		}
		requests <- body.Input
		streamMockResponse(w, "prefix", 1, nil, "Reply")
	}))
	calls := 0
	r.Provider = openai.NewAdapter(openai.Config{
		Client: client, BaseURL: "http://mock.invalid",
		TokenSource: func(context.Context) (openai.AccessTokens, error) {
			return openai.AccessTokens{Access: "test", AccountID: "test"}, nil
		},
		ResolveBinary: func(_ context.Context, f llm.BinaryFile) (llm.BinaryPayload, error) {
			calls++
			if calls > 1 {
				return llm.BinaryPayload{}, &llm.UnavailableBinaryFileError{File: f}
			}
			return llm.BinaryPayload{MIMEType: "image/png", Data: []byte("original")}, nil
		},
	})
	model := llm.ScriptModel()
	model.Images = true
	selection := llm.Selection{Provider: "openai", Model: model, Variant: "none"}
	r.providerID, r.selection = selection.Provider, selection
	attach := llm.BinaryFile{Path: "/original.png", MIMEType: "image/png", Bytes: len("original"), SHA256: strings.Repeat("0", 64)}
	for i, input := range []llm.Message{
		{Type: llm.TypeUserInput, Content: "First", Files: []llm.BinaryFile{attach}},
		{Type: llm.TypeUserInput, Content: "Second"},
		{Type: llm.TypeUserInput, Content: "Third"},
		{Type: llm.TypeUserInput, Content: "Fourth"},
	} {
		if i == 1 {
			if _, err := r.Command("/redo"); err == nil {
				t.Fatal("redo unexpectedly succeeded")
			}
		}
		if i == 2 {
			for range 2 {
				if err := r.Load(r.Current()); err != nil {
					t.Fatal(err)
				}
			}
			if r.Current() == affinity {
				t.Fatal("load did not fork history")
			}
		}
		if i == 3 {
			selection.Model.ID += "-replacement"
			if err := r.RequestModel(selection); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.Run(&input); err != nil {
			t.Fatal(err)
		}
		if want := 1 + i/3; calls != want {
			t.Fatalf("request %d re-resolved old attachment: got %d resolutions, want %d", i+1, calls, want)
		}
	}
	old, extended, restored, rebuilt := <-requests, <-requests, <-requests, <-requests
	if len(extended) <= len(old) {
		t.Fatal("second request didn't extend the prefix")
	}
	for i := range old {
		if !bytes.Equal(old[i], extended[i]) {
			t.Fatalf("second request changed input item %d", i)
		}
	}
	if len(restored) <= len(extended) {
		t.Fatal("loaded request didn't extend the prefix")
	}
	for i := range extended {
		if !bytes.Equal(extended[i], restored[i]) {
			t.Fatalf("loaded request changed input item %d", i)
		}
	}
	has := func(items []json.RawMessage, text string) bool {
		for _, item := range items {
			if bytes.Contains(item, []byte(text)) {
				return true
			}
		}
		return false
	}
	if !has(old, "data:image/png;base64,") || has(rebuilt, "data:image/png;base64,") || !has(rebuilt, attach.SHA256) {
		t.Fatal("explicit model rebuild did not replace the now-unavailable attachment")
	}
}

func TestChildColdAdmissionUsesPersistedPrefix(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.selection.Provider = "openai"
	r.selection.Model.Images = true
	seedRuntime(t, r, "parent")
	const actor = "sub:reader"
	turn, err := r.Store.BeginChildTurn(r.Current(), actor, r.selection)
	if err != nil {
		t.Fatal(err)
	}
	child := &codingChild{id: actor, cacheKey: "child-generation", selection: r.selection, state: "idle", outcome: "completed"}
	task := childTask{actor: actor, turn: turn, child: child, input: llm.Request{
		ConversationID: child.cacheKey, Selection: r.selection, System: childSystemTemplate, Tools: childToolDefinitions(r.codingChildTools(actor)),
	}}
	message := llm.Message{Type: llm.TypeUserInput, Content: "look", InputSource: "task",
		Files: []llm.BinaryFile{{Path: "/image.png", MIMEType: "image/png", Bytes: 3, SHA256: strings.Repeat("0", 64)}}}
	if _, err := r.Store.AppendMessage(r.Current(), turn, actor, message); err != nil {
		t.Fatal(err)
	}
	r.Provider = openai.NewAdapter(openai.Config{ResolveBinary: func(context.Context, llm.BinaryFile) (llm.BinaryPayload, error) {
		return llm.BinaryPayload{MIMEType: "image/png", Data: []byte("abc")}, nil
	}})
	first, _, err := r.admitChild(t.Context(), task, []llm.Message{message}, contextCursor{}, llm.LivePrefix{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	// Discard all live preparation and resolver state, as on an idle-cache miss.
	r.Provider = &openai.Adapter{}
	r.coordinator.children[actor] = child
	resumed, err := r.prepareAssignment(t.Context(), assignmentRequest{ID: actor, Action: "resume", Assignment: "continue"}, r.selection, nil)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := r.startAssignmentMessages(resumed)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := r.admitChild(t.Context(), resumed, messages, resumed.cursor, resumed.child.prefix)
	if err != nil {
		t.Fatal(err)
	}
	before := first.input.Prepared.NativeSequence().CloneBytes()
	after := second.input.Prepared.NativeSequence().CloneBytes()
	if !bytes.HasPrefix(after, before[:len(before)-2]) || !bytes.Contains(after, []byte("data:image/png;base64,")) {
		t.Fatal("child admission did not extend the exact native prefix")
	}
}
