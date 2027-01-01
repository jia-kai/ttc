package session

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"ttc/internal/history"
	"ttc/internal/llm"
)

func TestRestoreConversationRuntimeCursors(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "seed")
	ctx, source := t.Context(), r.Current()
	actors := []string{"main", "sub:context"}
	cursors := make(map[string]contextCursor)
	admit := func(actor string) {
		t.Helper()
		message, next, err := r.runtimeContext(ctx, actor, r.CurrentSelection(), cursors[actor])
		if err != nil || message == nil {
			t.Fatal(actor, message, err)
		}
		if _, err := r.Store.AppendMessage(source, "", actor, *message); err != nil {
			t.Fatal(err)
		}
		cursors[actor] = next
	}
	for _, actor := range actors {
		admit(actor)
	}
	path := filepath.Join(r.Workspace.Root, "AGENTS.md")
	if err := os.WriteFile(path, []byte("updated"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, actor := range actors {
		admit(actor)
	}
	if err := r.Load(source); err != nil {
		t.Fatal(err)
	}
	for _, actor := range actors {
		messages, cursor, err := r.restoreConversation(ctx, r.Current(), actor, 0)
		if err != nil || len(messages) < 2 || messages[len(messages)-1].Type != llm.TypeRuntimeContext {
			t.Fatal(actor, messages, err)
		}
		if actor == "main" && !reflect.DeepEqual(cursor.snapshot, r.mainContext.snapshot) {
			t.Fatal("loaded root cursor diverged from saved projection")
		}
		if message, _, err := r.runtimeContext(ctx, actor, r.CurrentSelection(), cursor); err != nil || message != nil {
			t.Fatal("unchanged context repeated on cold resume", actor, message, err)
		}
		cursors[actor] = cursor
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, actor := range actors {
		message, _, err := r.runtimeContext(ctx, actor, r.CurrentSelection(), cursors[actor])
		if err != nil || message == nil {
			t.Fatal(actor, message, err)
		}
		fields := runtimeFields(t, message, "runtime_context_update")
		if len(fields) != 1 || fields["project"] == nil {
			t.Fatal("expected only the project delta", actor, message)
		}
	}
}

func TestRejectedHistoryRestorePreservesIdleAgent(t *testing.T) {
	r, _ := runtimeFixture(t, []llm.ScriptResponse{
		{Calls: []llm.ToolCall{{ID: "write", Name: "write", Arguments: []byte(`{"path":"a.txt","content":"saved"}`)}}},
		{Text: "complete"},
	})
	if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "write a file"}); err != nil {
		t.Fatal(err)
	}
	const id = "sub:idle"
	turn, err := r.Store.BeginChildTurn(r.Current(), id, r.CurrentSelection())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Store.RecordChildState(r.Current(), history.ChildSnapshot{ChildID: id, ContextState: "idle", Outcome: "completed", CacheKey: "original", TurnID: turn}); err != nil {
		t.Fatal(err)
	}
	if err := r.restoreAgents(); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		child := r.coordinator.children[id]
		if child == nil || child.state != "idle" || child.cacheKey != "original" || r.mainContext.snapshot == nil {
			t.Fatal("lost idle agent or context cursor", child, r.mainContext)
		}
	}
	check()
	generation := r.Generation()
	if _, err := r.Command("/redo"); err == nil || !strings.Contains(err.Error(), "nothing to redo") || r.Generation() != generation {
		t.Fatal("unavailable redo must not tear down the live generation", err)
	}
	check()
	if err := os.WriteFile(filepath.Join(r.Workspace.Root, "a.txt"), []byte("edited outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Command("/undo"); err == nil || r.Generation() == generation {
		t.Fatal("expected conflict after joining live work", err)
	}
	check()
}
