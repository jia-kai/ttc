package history

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// handoffAudit carries the selected request history across a context cut.
// A run of omitted captures needs one link to its last revision: that revision
// already reaches the whole earlier audit through its own immutable ancestry.
// Each checkpoint needs its own cut so undo excludes discarded delta bases.
type handoffAudit struct {
	inherited map[int64]int64 // Physical predecessor checkpoint -> audit revision.
	cuts      map[int64]bool  // Positions that must remain addressable even without a copied row.
	turns     map[string]restoreCursor
	pending   int64
}

func continuationAudit(tx *sql.Tx, entries []Entry, old Session, retainFrom int64, selected map[int64]bool) (*handoffAudit, error) {
	a := &handoffAudit{
		inherited: make(map[int64]int64),
		cuts:      map[int64]bool{old.EntryTip: true, old.UndoFloor: true},
		turns:     make(map[string]restoreCursor),
	}
	// Read only the physical selection. Following audit links here would make
	// the cost of each handoff depend on all prior requests.
	rows, err := tx.Query(selectedAncestry+`SELECT l.entry_id,l.audit_tip_id FROM ancestry a CROSS JOIN request_audit_links l WHERE l.entry_id=a.id`, old.EntryTip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, tip int64
		if err := rows.Scan(&id, &tip); err != nil {
			return nil, err
		}
		a.inherited[id] = tip
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	for _, e := range entries {
		if e.TurnID == "" || seen[e.TurnID] || e.ID < retainFrom && !selected[e.ID] {
			continue
		}
		seen[e.TurnID] = true
		var cursor restoreCursor
		err := tx.QueryRow(`SELECT coalesce(start_entry_id,0),coalesce(start_file_tip_id,0) FROM turns WHERE id=? AND session_id=?`, e.TurnID, old.ID).Scan(&cursor.entry, &cursor.file)
		// Inherited turns belong to the source, not the fork.
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		a.turns[e.TurnID] = cursor
		a.cuts[cursor.entry] = true
	}
	return a, nil
}

// advance processes one selected entry, oldest first. A capture never enters
// the conversation. Its link rides on the next retained row unless an exact
// restore position or the end of the branch requires a separate checkpoint.
func (a *handoffAudit) advance(e Entry, retain bool) (copyRow, checkpoint bool) {
	if tip := a.inherited[e.ID]; tip != 0 {
		a.pending = tip
	}
	if e.Kind == "status" {
		var marker struct{ Type, Purpose string }
		if json.Unmarshal(e.Content, &marker) == nil {
			switch marker.Type {
			case "presentation_stream":
				a.pending = e.ID
				retain = false
			case "request_audit_checkpoint":
				retain = false
			case "request_message":
				if !e.Visible && e.Actor == "main" && marker.Purpose == "compaction" {
					retain = false
				}
			}
		}
	}
	return retain, !retain && a.pending != 0 && a.cuts[e.ID]
}

func (a *handoffAudit) link(tx *sql.Tx, entry int64) error {
	if a.pending == 0 {
		return nil
	}
	_, err := tx.Exec("INSERT INTO request_audit_links(entry_id,audit_tip_id) VALUES(?,?)", entry, a.pending)
	a.pending = 0
	return err
}
