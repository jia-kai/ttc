package history

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ttc/internal/llm"
	"ttc/internal/privatefile"
	"ttc/internal/render"
)

func ageLineage(t *testing.T, s *Store, lineage string, at time.Time) {
	t.Helper()
	if _, err := s.db.Exec("UPDATE sessions SET last_activity_ms=? WHERE lineage_id=?", at.UnixMilli(), lineage); err != nil {
		t.Fatal(err)
	}
}

func retainedContinuation(t *testing.T, s *Store, v Session) Session {
	t.Helper()
	saved, err := s.Session(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := s.Session(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.continueFixture(v.ID, llm.NewCompactionContext("Saved research handoff."), cut.EntryTip, saved.EntryTip, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func TestCleanupDeletesWholeLineageAndPreservesUserState(t *testing.T) {
	s, v, turn, req := historyFixture(t)
	call := llm.ToolCall{ID: "write", Name: "write", Arguments: []byte(`{"path":"result.txt","content":"result"}`)}
	_, calls, err := s.Assistant(v.ID, turn, "main", req, llm.Message{Type: llm.TypeAssistant, Calls: []llm.ToolCall{call}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitChange(v.ID, calls[0], []string{"result.txt"}, true); err != nil {
		t.Fatal(err)
	}
	result := []byte(`{"path":"result.txt","ok":true}`)
	if _, err := s.CallResult(v.ID, turn, "main", calls[0], result, nil, map[string]string{"name": "write"}, render.Tool("write", call.Arguments, result), true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordSystemPrompt(v.ID, turn, "main", req, "Exact instructions."); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRequest(req, RequestCompletion{Status: "completed", Attempts: []RequestAttempt{{Status: "completed", Usage: &llm.Usage{InputTokens: 100}}}}); err != nil {
		t.Fatal(err)
	}
	childRequest, err := s.StartRequest(v.ID, turn, "main/child", "compaction", v.Model)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestMessages(v.ID, turn, "compaction", childRequest, []llm.Message{{Type: llm.TypeAssistant, Content: "Child output"}}); err != nil {
		t.Fatal(err)
	}
	for _, category := range []string{"snapshots", "images", "attachments", "details"} {
		if _, err := s.Artifact(v.ID, category, []byte("retained bytes")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	next := retainedContinuation(t, s, v)
	// Exercise both entry references independently of which continuation
	// checkpoints currently need an explicit audit link.
	if _, err := s.db.Exec(`INSERT INTO request_audit_links(entry_id,audit_tip_id)
		SELECT max(id),min(id) FROM entries WHERE session_id=?`, v.ID); err != nil {
		t.Fatal(err)
	}
	other, _ := startHistorySession(t, s, t.TempDir(), v.Model, "Keep recent work")
	now := time.Now()
	ageLineage(t, s, v.LineageID, now.Add(-lineageRetention))
	credential := filepath.Join(s.Root, "openai-auth.json")
	if err := os.WriteFile(credential, []byte("credentials stay"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSelection(v.Model); err != nil {
		t.Fatal(err)
	}
	removed, err := s.maintain(context.Background(), now, other.ID, 1, nil)
	if err != nil || removed.RemovedLineages != 1 {
		t.Fatal(removed, err)
	}
	for _, id := range []string{v.ID, next.ID} {
		if _, err := s.Session(id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("expired session survived", id, err)
		}
	}
	for _, table := range []string{"tool_records", "file_changes", "tool_calls", "compactions", "request_observations", "request_audit_links"} {
		var count int
		if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatal(table, count, err)
		}
	}
	for _, table := range []string{"entries", "turns", "model_requests"} {
		var count int
		if err := s.db.QueryRow("SELECT count(*) FROM "+table+" WHERE session_id IN (?,?)", v.ID, next.ID).Scan(&count); err != nil || count != 0 {
			t.Fatal(table, count, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(s.Root, "lineages", v.LineageID)); !os.IsNotExist(err) {
		t.Fatal("expired assets survived", err)
	}
	if b, err := os.ReadFile(credential); err != nil || string(b) != "credentials stay" {
		t.Fatal("credentials removed", string(b), err)
	}
	if choice, err := s.LastSelection("script"); err != nil || choice == nil {
		t.Fatal("model preferences removed", choice, err)
	}
	var workspace string
	if err := s.db.QueryRow("SELECT path FROM workspaces WHERE id=?", v.WorkspaceID).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("dangling lineage references")
	}
}

func TestCleanupProtectsLoadedLineage(t *testing.T) {
	s, v, turn, _ := historyFixture(t)
	if err := s.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	retainedContinuation(t, s, v)
	now := time.Now()
	ageLineage(t, s, v.LineageID, now.Add(-31*24*time.Hour))
	if removed, err := s.maintain(context.Background(), now, v.ID, 1, nil); err != nil || removed.RemovedLineages != 0 {
		t.Fatal("loaded predecessor did not protect descendants", removed, err)
	}
	now = now.Add(historyMaintenanceInterval)
	ageLineage(t, s, v.LineageID, now.Add(-31*24*time.Hour))
	if removed, err := s.maintain(context.Background(), now, "unsaved-session", 1, nil); err != nil || removed.RemovedLineages != 1 {
		t.Fatal(removed, err)
	}
}

func TestCleanupUsesLatestActivityAcrossContinuations(t *testing.T) {
	s, v, turn, _ := historyFixture(t)
	if err := s.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	next := retainedContinuation(t, s, v)
	now := time.Now()
	ageLineage(t, s, v.LineageID, now.Add(-31*24*time.Hour))
	if _, err := s.db.Exec("UPDATE sessions SET last_activity_ms=? WHERE id=?", now.Add(-29*24*time.Hour).UnixMilli(), next.ID); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.maintain(context.Background(), now, "", 1, nil); err != nil || removed.RemovedLineages != 0 {
		t.Fatal("recent continuation lost its predecessor", removed, err)
	}
}

func TestCleanupSQLRollbackAndRecentActivityProtection(t *testing.T) {
	s, v, _, _ := historyFixture(t)
	now := time.Now()
	ageLineage(t, s, v.LineageID, now.Add(-31*24*time.Hour))
	if _, err := s.db.Exec("CREATE TRIGGER reject_cleanup BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT,'controlled cleanup failure'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.maintain(context.Background(), now, "", 1, nil); err == nil || !strings.Contains(err.Error(), "controlled cleanup failure") {
		t.Fatal("SQL deletion failure hidden", err)
	}
	if _, err := s.Session(v.ID); err != nil {
		t.Fatal("failed transaction lost history", err)
	}
	if _, err := s.db.Exec("DROP TRIGGER reject_cleanup"); err != nil {
		t.Fatal(err)
	}
	ageLineage(t, s, v.LineageID, now)
	if removed, err := s.maintain(context.Background(), now, "", 1, nil); err != nil || removed.RemovedLineages != 0 {
		t.Fatal("cleanup deleted recently used history", removed, err)
	}
	now = now.Add(historyMaintenanceInterval)
	ageLineage(t, s, v.LineageID, now.Add(-31*24*time.Hour))
	if removed, err := s.maintain(context.Background(), now, "", 1, nil); err != nil || removed.RemovedLineages != 1 {
		t.Fatal(removed, err)
	}
}

func TestCleanupNeverFollowsManagedSymlinks(t *testing.T) {
	for _, location := range []string{"lineages", "lineage", "nested"} {
		t.Run(location, func(t *testing.T) {
			s, v, _, _ := historyFixture(t)
			outside := t.TempDir()
			sentinel := filepath.Join(outside, "sentinel")
			if err := os.WriteFile(sentinel, []byte("keep outside bytes"), 0600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(s.Root, location)
			if location == "lineage" || location == "nested" {
				if err := privatefile.PrivateDir(filepath.Join(s.Root, "lineages")); err != nil {
					t.Fatal(err)
				}
				link = filepath.Join(s.Root, "lineages", v.LineageID)
				if location == "nested" {
					if err := privatefile.PrivateDir(link); err != nil {
						t.Fatal(err)
					}
					link = filepath.Join(link, "snapshot-link")
				}
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			ageLineage(t, s, v.LineageID, now.Add(-31*24*time.Hour))
			removed, err := s.maintain(context.Background(), now, "", 1, nil)
			if location == "lineages" {
				if err == nil || removed.RemovedLineages != 0 {
					t.Fatal("followed managed parent symlink", removed, err)
				}
			} else if err != nil || removed.RemovedLineages != 1 {
				t.Fatal("failed to unlink symlink itself", removed, err)
			}
			if b, err := os.ReadFile(sentinel); err != nil || string(b) != "keep outside bytes" {
				t.Fatal("outside tree changed", string(b), err)
			}
		})
	}
}

func TestCleanupHonorsCancellation(t *testing.T) {
	s, v, _, _ := historyFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.maintain(ctx, time.Now(), "", 1, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Session(v.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupRejectsLineagePathTraversal(t *testing.T) {
	s, v, _, _ := historyFixture(t)
	now := time.Now()
	if _, err := s.db.Exec("UPDATE sessions SET lineage_id='../outside',last_activity_ms=? WHERE id=?", now.Add(-31*24*time.Hour).UnixMilli(), v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.maintain(context.Background(), now, "", 1, nil); err == nil || !strings.Contains(err.Error(), "invalid retention lineage") {
		t.Fatal("unsafe lineage path accepted", err)
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM sessions WHERE id=?", v.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("unsafe lineage altered SQL history", count, err)
	}
}
