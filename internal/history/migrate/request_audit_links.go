package migrate

import "database/sql"

// upgrade16 lets copied continuation checkpoints point to the predecessor's
// latest audit event. Legacy histories keep their physical links, so nothing
// needs to be backfilled.
func upgrade16(tx *sql.Tx, progress *progressReporter) error {
	if progress != nil {
		progress.start(2, "add_request_audit_links")
	}
	if _, err := tx.Exec(`CREATE TABLE request_audit_links (
    entry_id INTEGER PRIMARY KEY REFERENCES entries(id),
    audit_tip_id INTEGER NOT NULL REFERENCES entries(id),
    CHECK (audit_tip_id < entry_id)
);`); err != nil {
		return err
	}
	progress.advance(1)
	progress.phase("update_schema_version")
	return nil
}
