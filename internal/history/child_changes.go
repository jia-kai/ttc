package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// ErrChildAssignmentNotFound reports an inaccessible or unfinished assignment.
var ErrChildAssignmentNotFound = errors.New("finished child assignment not found")

// childFileProvenance uses the assignment ID on the originating model request,
// not the shared file tip or the timestamp/actor of a tool result. Requests
// admitted before main compaction retain their turn IDs in the predecessor.
const childFileProvenance = `SELECT f.id,f.paths_json FROM model_requests q
 JOIN tool_calls c ON c.request_id=q.id
 JOIN file_changes f ON f.call_id=c.id
 WHERE q.turn_id=? AND q.actor_id=? AND c.actor_id=q.actor_id AND c.name IN ('write','edit','patch')`

func countChildTrackedFiles(tx *sql.Tx, child, turn string) (int, error) {
	var count int
	err := tx.QueryRow(`SELECT count(DISTINCT p.value->>'$.path') FROM (`+childFileProvenance+`) f,
 json_each(f.paths_json) p WHERE p.type='object' AND (p.value->'$.applied')='true'`, turn, child).Scan(&count)
	return count, err
}

// childChangeSessions follows actual continuations, not sibling/load forks that
// share the same lineage ID. Child IDs are scoped to the parent history here,
// independent of whether a runtime still has a live child or job handle.
const childChangeSessions = `WITH RECURSIVE accessible(id,predecessor_id) AS (
 SELECT id,predecessor_id FROM sessions WHERE id=?
 UNION ALL
 SELECT s.id,s.predecessor_id FROM sessions s JOIN accessible a ON s.id=a.predecessor_id
)`

// ReadChildChanges resolves a terminal assignment and visits durable file change
// records in application order. An empty turn selects the latest finished turn.
// Foreign changes between the first and last owned record are marked
// owned=false so callers can split same-path edits.
// Returns ErrChildAssignmentNotFound when the assignment is inaccessible.
func (s *Store) ReadChildChanges(ctx context.Context, session, child, turn string, visit func(owned bool, paths json.RawMessage) error) (string, error) {
	q, close, err := s.readSnapshot(ctx)
	if err != nil {
		return "", err
	}
	defer close()
	var resolved string
	const finished = `t.actor_id=? AND t.trigger='child' AND t.status IN ('completed','failed','interrupted') AND t.finished_ms IS NOT NULL`
	if turn == "" {
		err = q.QueryRow(childChangeSessions+` SELECT t.id FROM accessible a JOIN turns t ON t.session_id=a.id
 WHERE `+finished+` ORDER BY t.finished_ms DESC,t.rowid DESC LIMIT 1`, session, child).Scan(&resolved)
	} else {
		err = q.QueryRow(childChangeSessions+` SELECT t.id FROM turns t WHERE `+finished+`
 AND t.id=? AND t.session_id IN (SELECT id FROM accessible)`, session, child, turn).Scan(&resolved)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrChildAssignmentNotFound
	}
	if err != nil {
		return "", err
	}
	rows, err := q.Query(childChangeSessions+`, owned AS MATERIALIZED (`+childFileProvenance+`),
 span AS (SELECT min(id) lo,max(id) hi FROM owned)
 SELECT o.id IS NOT NULL,f.paths_json FROM span CROSS JOIN accessible a
 JOIN file_changes f ON f.session_id=a.id AND f.id BETWEEN span.lo AND span.hi
 LEFT JOIN owned o ON o.id=f.id ORDER BY f.id`, session, resolved, child)
	if err != nil {
		return resolved, err
	}
	defer rows.Close()
	for rows.Next() {
		var owned bool
		var paths json.RawMessage
		if err := rows.Scan(&owned, (*[]byte)(&paths)); err != nil {
			return resolved, err
		}
		if err := visit(owned, paths); err != nil {
			return resolved, err
		}
	}
	return resolved, rows.Err()
}
