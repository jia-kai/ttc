package session

import (
	"context"
	"strings"
	"sync"
	"testing"

	"ttc/internal/llm"
)

func TestRequestIdentityAcrossToolBoundariesChildrenTurnsAndSessionChanges(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	script := &llm.Script{Responses: []llm.ScriptResponse{
		{Calls: []llm.ToolCall{{ID: "child", Name: "subagent", Arguments: []byte(`{"action":"new","id":"sub:inspect","assignment":"inspect"}`)}, {ID: "wait", Name: "await", Arguments: []byte(`{"deadline_seconds":10}`)}}},
		{Calls: []llm.ToolCall{{ID: "glob", Name: "glob", Arguments: []byte(`{"pattern":"*.txt"}`)}}},
		{Calls: []llm.ToolCall{finishCall("Child done")}}, {Text: "Parent done"},
		{Text: "Second turn"}, {Text: "New session"}, {Text: "Loaded session"},
	}}
	var mu sync.Mutex
	var ids []string
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		mu.Lock()
		ids = append(ids, req.ConversationID)
		mu.Unlock()
		return script.Stream(ctx, req, emit)
	}}
	original := r.Current()
	for _, prompt := range []string{"Start child", "Another turn"} {
		if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: prompt}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Command("/new"); err != nil {
		t.Fatal(err)
	}
	next := r.Current()
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "New"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Command("/load " + original); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Continue"}); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 7 || ids[0] != original || ids[3] != original || ids[4] != original || ids[5] != next || ids[6] != r.Current() || r.Current() == original || next == original {
		t.Fatal("incorrect main conversation identities", ids)
	}
	if ids[1] != ids[2] || !strings.HasPrefix(ids[1], "agent_") || ids[1] == original || ids[1] == next {
		t.Fatal("incorrect child identity", ids)
	}
}
