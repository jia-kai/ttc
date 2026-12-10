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
	requests := make(chan []json.RawMessage, 3)
	client := mockHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct{ Input []json.RawMessage }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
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
	} {
		if i == 1 {
			if _, err := r.Command("/redo"); err == nil {
				t.Fatal("redo unexpectedly succeeded")
			}
		}
		if i == 2 {
			selection.Model.ID += "-replacement"
			if err := r.RequestModel(selection); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.Run(&input); err != nil {
			t.Fatal(err)
		}
		if want := 1 + i/2; calls != want {
			t.Fatalf("request %d re-resolved old attachment: got %d resolutions, want %d", i+1, calls, want)
		}
	}
	old, extended, rebuilt := <-requests, <-requests, <-requests
	if len(extended) <= len(old) {
		t.Fatal("second request didn't extend the prefix")
	}
	for i := range old {
		if !bytes.Equal(old[i], extended[i]) {
			t.Fatalf("second request changed input item %d", i)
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
