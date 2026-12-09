package migrate

import "database/sql"

// upgrade15 adds typed deliveries. A null delivery preserves the original
// result_json text verbatim for legacy calls; no payloads are re-encoded.
func upgrade15(tx *sql.Tx, progress *progressReporter) error {
	if progress != nil {
		progress.start(2, "add_tool_delivery")
	}
	_, err := tx.Exec(`ALTER TABLE tool_calls ADD COLUMN delivery_json TEXT CHECK (delivery_json IS NULL OR (result_json IS NOT NULL AND
        json_valid(delivery_json) AND json_type(delivery_json, '$.text') IS 'text' AND
        (json_type(delivery_json, '$.overflow') IS NULL OR json_type(delivery_json, '$.overflow') IS 'object')));
DROP TRIGGER immutable_result;
CREATE TRIGGER immutable_result BEFORE UPDATE OF result_json, delivery_json ON tool_calls
WHEN OLD.result_json IS NOT NULL AND (NEW.result_json IS NOT OLD.result_json OR NEW.delivery_json IS NOT OLD.delivery_json)
BEGIN
    SELECT RAISE(ABORT, 'delivered tool result is immutable');
END;`)
	if err != nil {
		return err
	}
	progress.advance(1)
	progress.phase("update_schema_version")
	return nil
}
