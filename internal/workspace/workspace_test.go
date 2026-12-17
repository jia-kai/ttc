package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"ttc/internal/history"
	"ttc/internal/llm"
)

func TestMutationReadsRejectShellGrownFile(t *testing.T) {
	w, saved, _, _ := fixture(t)
	path := filepath.Join(w.Root, "grown")
	if err := os.WriteFile(path, []byte("small"), 0600); err != nil {
		t.Fatal(err)
	}
	state, _, err := w.capture(saved.ID, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, MaxFileBytes+1); err != nil {
		t.Fatal(err)
	}
	if err := current(path, state); err == nil || !strings.Contains(err.Error(), "8 MiB") {
		t.Fatal("conflict check accepted oversized file", err)
	}
	if _, _, err := w.capture(saved.ID, path); err == nil || !strings.Contains(err.Error(), "8 MiB") {
		t.Fatal("snapshot accepted oversized file", err)
	}
}

func fixture(t *testing.T) (*Manager, history.Session, string, int64) {
	t.Helper()
	s, e := history.Open(filepath.Join(t.TempDir(), "data"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	root := t.TempDir()
	w, e := Open(root, s)
	if e != nil {
		t.Fatal(e)
	}
	model := llm.Selection{Model: llm.ScriptModel()}
	id := history.NewID("session")
	turn, _, e := s.StartSession(id, root, model, llm.Message{Type: llm.TypeUserInput, Content: "edit"})
	if e != nil {
		t.Fatal(e)
	}
	v, e := s.Session(id)
	if e != nil {
		t.Fatal(e)
	}
	request, e := s.StartRequest(v.ID, turn, "main", "coding", model)
	if e != nil {
		t.Fatal(e)
	}
	return w, v, turn, request
}
func intent(t *testing.T, w *Manager, v history.Session, turn string, req int64) string {
	t.Helper()
	id, e := w.Store.CallIntent(v.ID, turn, "main", req, llm.ToolCall{ID: history.NewID("p"), Name: "write", Arguments: []byte(`{"path":"x","content":"data"}`)})
	if e != nil {
		t.Fatal(e)
	}
	return id
}
func TestSerializedEditsUndoRedoAndExternalConflict(t *testing.T) {
	w, v, turn, req := fixture(t)
	ctx := context.Background()
	id := intent(t, w, v, turn, req)
	if _, e := w.Apply(ctx, v.ID, id, []Mutation{{Path: "x", Data: []byte("0")}}); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		id := intent(t, w, v, turn, req)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, e := w.Apply(ctx, v.ID, id, []Mutation{{Path: "x", MustExist: true, Transform: func(b []byte) ([]byte, error) { return append(b, '1'), nil }}}); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	data, _ := os.ReadFile(filepath.Join(w.Root, "x"))
	if len(data) != 9 {
		t.Fatal(string(data))
	}
	w.Store.FinishTurn(turn, "completed")
	w.Store.Append(v.ID, turn, "main", "status", "", false, map[string]string{"text": "done"})
	target, e := w.Store.PlanUndo(v.ID)
	if e != nil {
		t.Fatal(e)
	}
	os.WriteFile(filepath.Join(w.Root, "x"), []byte("external"), 0644)
	if e = w.Restore(ctx, target); e == nil {
		t.Fatal("overwrote external change")
	}
	os.WriteFile(filepath.Join(w.Root, "x"), data, 0644)
	if e = w.Restore(ctx, target); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(w.Root, "x")); !os.IsNotExist(e) {
		t.Fatal("undo did not restore absence")
	}
	redo, e := w.Store.PlanRedo(v.ID)
	if e != nil {
		t.Fatal(e)
	}
	if e = w.Restore(ctx, redo); e != nil {
		t.Fatal(e)
	}
	after, _ := os.ReadFile(filepath.Join(w.Root, "x"))
	if string(after) != string(data) {
		t.Fatal(string(after))
	}
}
func TestSymlinksHardlinksAndPreflightAtomicity(t *testing.T) {
	w, v, turn, req := fixture(t)
	outside := filepath.Join(t.TempDir(), "target")
	os.WriteFile(outside, []byte("safe"), 0600)
	os.Symlink(outside, filepath.Join(w.Root, "link"))
	id := intent(t, w, v, turn, req)
	if _, e := w.Apply(context.Background(), v.ID, id, []Mutation{{Path: "good", Data: []byte("x")}, {Path: "link", Data: []byte("bad")}}); e == nil {
		t.Fatal("accepted symlink")
	}
	if _, e := os.Stat(filepath.Join(w.Root, "good")); !os.IsNotExist(e) {
		t.Fatal("preflight changed good path")
	}
	os.Link(outside, filepath.Join(w.Root, "hard"))
	if _, e := w.Apply(context.Background(), v.ID, id, []Mutation{{Path: "hard", Data: []byte("bad")}}); e == nil {
		t.Fatal("accepted hardlink")
	}
}

func TestMixedWorkspaceUndoRedoAndConflict(t *testing.T) {
	w, v, turn, req := fixture(t)
	ctx := t.Context()
	inside := filepath.Join(w.Root, "inside")
	outside := filepath.Join(t.TempDir(), "outside")
	writeOutside := func(text string) {
		t.Helper()
		if err := os.WriteFile(outside, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeOutside("before")
	id := intent(t, w, v, turn, req)
	if _, err := w.Apply(ctx, v.ID, id, []Mutation{
		{Path: inside, Data: []byte("created")},
		{Path: outside, Data: []byte("after")},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	undo, err := w.Store.PlanUndo(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	writeOutside("conflict")
	if err := w.Restore(ctx, undo); err == nil {
		t.Fatal("accepted conflicting outside edit")
	}
	assertContents(t, inside, "created")
	assertContents(t, outside, "conflict")
	writeOutside("after")
	if err := w.Restore(ctx, undo); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, inside)
	assertContents(t, outside, "before")
	redo, err := w.Store.PlanRedo(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Restore(ctx, redo); err != nil {
		t.Fatal(err)
	}
	assertContents(t, inside, "created")
	assertContents(t, outside, "after")
}
