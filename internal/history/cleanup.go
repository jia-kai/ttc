package history

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const lineageRetention = 30 * 24 * time.Hour

// cleanupLocked expires whole inactive lineages and requires s.mu and exclusive
// lifetime use. Callers must refresh loaded activity before sweeping. SQL
// deletion is atomic and rechecks activity under the write transaction.
func (s *Store) cleanupLocked(ctx context.Context, now time.Time, report func(MaintenanceProgress)) (MaintenanceResult, error) {
	reportMaintenance(report, "discovery", 0, 0)
	if err := ctx.Err(); err != nil {
		return MaintenanceResult{}, err
	}
	cutoff := now.Add(-lineageRetention).UnixMilli()
	rows, err := s.db.QueryContext(ctx, "SELECT lineage_id FROM sessions GROUP BY lineage_id HAVING max(last_activity_ms)<=? ORDER BY lineage_id", cutoff)
	if err != nil {
		return MaintenanceResult{}, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return MaintenanceResult{}, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return MaintenanceResult{}, err
	}
	if len(ids) == 0 {
		return MaintenanceResult{}, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MaintenanceResult{}, err
	}
	defer tx.Rollback()
	// A sweep builds child-key indexes only once, and removes them in this same
	// transaction. A crash or failed sweep cannot leave schema additions behind.
	if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
		return MaintenanceResult{}, err
	}
	var result MaintenanceResult
	reportMaintenance(report, "candidates", 0, int64(len(ids)))
	for i, id := range ids {
		var activity sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT max(last_activity_ms) FROM sessions WHERE lineage_id=?", id).Scan(&activity); err != nil {
			return MaintenanceResult{}, err
		}
		if !activity.Valid || activity.Int64 > cutoff {
			reportMaintenance(report, "candidates", int64(i+1), int64(len(ids)))
			continue
		}
		if result.RemovedLineages == 0 {
			reportMaintenance(report, "indexes", 0, 0)
			if err := indexCleanupReferences(ctx, tx); err != nil {
				return MaintenanceResult{}, err
			}
			reportMaintenance(report, "candidates", int64(i), int64(len(ids)))
		}
		entries, err := deleteLineage(ctx, tx, id)
		if err != nil {
			return MaintenanceResult{}, fmt.Errorf("delete lineage %s history: %w", id, err)
		}
		result.RemovedEntries += entries
		result.RemovedLineages++
		reportMaintenance(report, "candidates", int64(i+1), int64(len(ids)))
	}
	if result.RemovedLineages == 0 {
		return MaintenanceResult{}, nil
	}
	reportMaintenance(report, "commit", 0, 0)
	for _, index := range cleanupReferenceIndexes {
		if _, err := tx.ExecContext(ctx, "DROP INDEX "+index.name); err != nil {
			return MaintenanceResult{}, fmt.Errorf("drop cleanup reference index: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return MaintenanceResult{}, fmt.Errorf("commit history cleanup: %w", err)
	}
	return result, nil
}

func (s *Store) refreshLoadedActivity(ctx context.Context, now time.Time, protectedSession string) error {
	if protectedSession == "" {
		return ctx.Err()
	}
	_, err := s.db.ExecContext(ctx, "UPDATE sessions SET last_activity_ms=max(last_activity_ms,?) WHERE id=?", now.UnixMilli(), protectedSession)
	if err != nil {
		return fmt.Errorf("refresh loaded history activity: %w", err)
	}
	return nil
}

func deleteLineage(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	const sessions = "SELECT id FROM sessions WHERE lineage_id=?"
	queries := []string{
		"DELETE FROM compactions WHERE continuation_id IN (" + sessions + ")",
		"DELETE FROM request_audit_links WHERE entry_id IN (SELECT id FROM entries WHERE session_id IN (" + sessions + "))",
		"DELETE FROM request_observations WHERE request_id IN (SELECT id FROM model_requests WHERE session_id IN (" + sessions + "))",
		"DELETE FROM tool_records WHERE entry_id IN (SELECT id FROM entries WHERE session_id IN (" + sessions + "))",
		"DELETE FROM file_changes WHERE session_id IN (" + sessions + ")",
		"DELETE FROM tool_calls WHERE session_id IN (" + sessions + ")",
		"DELETE FROM model_requests WHERE session_id IN (" + sessions + ")",
		"DELETE FROM entries WHERE session_id IN (" + sessions + ")",
		"DELETE FROM turns WHERE session_id IN (" + sessions + ")",
		"DELETE FROM sessions WHERE lineage_id=?",
	}
	var entries int64
	for _, query := range queries {
		result, err := tx.ExecContext(ctx, query, id)
		if err != nil {
			return 0, err
		}
		if strings.HasPrefix(query, "DELETE FROM entries ") {
			entries, err = result.RowsAffected()
			if err != nil {
				return 0, fmt.Errorf("count deleted entries: %w", err)
			}
		}
	}
	return entries, nil
}

// SQLite checks child keys for each deleted parent even with deferred checks.
// Existing compound indexes do not cover a lookup on their non-leading column.
var cleanupReferenceIndexes = [...]struct{ name, table, column string }{
	{"cleanup_session_active", "sessions", "active_entry_id"},
	{"cleanup_session_redo", "sessions", "redo_entry_id"},
	{"cleanup_session_floor", "sessions", "undo_floor_id"},
	{"cleanup_session_file", "sessions", "file_tip_id"},
	{"cleanup_session_base_session", "sessions", "base_session_id"},
	{"cleanup_session_base_entry", "sessions", "base_entry_id"},
	{"cleanup_turn_entry", "turns", "start_entry_id"},
	{"cleanup_turn_file", "turns", "start_file_tip_id"},
	{"cleanup_entry_source", "entries", "source_id"},
	{"cleanup_entry_turn", "entries", "turn_id"},
	{"cleanup_entry_request", "entries", "delivered_request_id"},
	{"cleanup_entry_main_turn", "entries", "main_turn_id"},
	{"cleanup_entry_undo_turn", "entries", "undo_owner_turn_id"},
	{"cleanup_entry_file", "entries", "file_tip_id"},
	{"cleanup_file_previous", "file_changes", "previous_id"},
	{"cleanup_compaction_source", "compactions", "source_tip_id"},
	{"cleanup_compaction_summary", "compactions", "summary_entry_id"},
	{"cleanup_request_session", "model_requests", "session_id"},
	{"cleanup_request_admission", "model_requests", "admission_entry_id"},
	{"cleanup_request_prompt", "model_requests", "system_prompt_entry_id"},
	{"cleanup_observation_admission", "request_observations", "admission_entry_id"},
	{"cleanup_observation_prompt", "request_observations", "system_prompt_entry_id"},
	{"cleanup_request_audit_tip", "request_audit_links", "audit_tip_id"},
}

func indexCleanupReferences(ctx context.Context, tx *sql.Tx) error {
	for _, index := range cleanupReferenceIndexes {
		if _, err := tx.ExecContext(ctx, "CREATE INDEX "+index.name+" ON "+index.table+"("+index.column+") WHERE "+index.column+" IS NOT NULL"); err != nil {
			return fmt.Errorf("index history references for cleanup: %w", err)
		}
	}
	return nil
}
