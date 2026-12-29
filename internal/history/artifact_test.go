package history

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ttc/internal/llm"
)

func TestCurrentHistoryRequiresArtifactDatabase(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	if _, err := s.RecordSystemPrompt(session.ID, turn, "main", request, "important"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Root, "cas.sqlite")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if opened, err := Open(s.Root); err == nil {
		opened.Close()
		t.Fatal("silently replaced missing CAS")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("missing artifact database was recreated", err)
	}
}

// Fault injection goes through a separate SQLite handle, never the CAS API.
func removeObject(t *testing.T, s *Store, id string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(s.Root, "cas.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec("DELETE FROM objects WHERE id=unhex(?)", id)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("delete object: rows=%d err=%v", n, err)
	}
}

func TestMissingInstructionFailsInspectionExportAndSweep(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	ctx := t.Context()
	id, err := s.RecordSystemPrompt(session.ID, turn, "main", request, "original instructions")
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.ReadEntryView(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	removeObject(t, s, view.Prompt.ObjectID)
	orphan, err := s.cas.Put([]byte("not referenced"))
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() error{
		"inspect": func() error { _, err := s.ReadInspection(ctx, id); return err },
		"page":    func() error { _, err := s.InspectPage(ctx, id, 0, 100); return err },
		"jsonl":   func() error { _, err := s.TranscriptJSONL(session.ID, 0); return err },
		"export":  func() error { return s.Export(session.ID, filepath.Join(t.TempDir(), "transcript.md")) },
		"sweep":   func() error { return s.collectArtifacts(ctx, nil) },
	} {
		if err := call(); err == nil {
			t.Errorf("%s succeeded despite missing snapshot", name)
		}
	}
	if _, err := s.cas.Get(orphan, 100); err != nil {
		t.Fatal("incomplete mark allowed destructive sweep", err)
	}
	if _, err := s.RecordSystemPrompt(session.ID, turn, "main", request, strings.Repeat("x", instructionSnapshotBytes+1)); err == nil {
		t.Fatal("saved instructions larger than inspection/export can read")
	}
}

func TestCollectArtifactsPreservesReachableHistory(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	id, err := s.RecordSystemPrompt(session.ID, turn, "main", request, "original instructions")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.RecordBoundary(session.ID, turn, "main", request, "context", llm.BoundaryEvent{
		Attempt: 1, Direction: "request", Payload: []byte(`{"exact":true}`), Inspection: testInspection("example"),
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.TranscriptJSONL(session.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := s.cas.Put([]byte("unpublished"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.collectArtifacts(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cas.Get(orphan, 100); err == nil {
		t.Fatal("unreferenced object survived sweep")
	}
	if got, err := s.ReadInspection(t.Context(), id); err != nil || got.Text != "original instructions" {
		t.Fatal(got, err)
	}
	if after, err := s.TranscriptJSONL(session.ID, 0); err != nil || string(after) != string(before) {
		t.Fatal("GC changed export", err)
	}
}
