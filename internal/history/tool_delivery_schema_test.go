package history

// resetToSchema15 restores the pre-delivery layout for downgrade fixtures.
const resetToSchema15 = `
 DROP TABLE request_audit_links;
 DROP TRIGGER immutable_result;
 ALTER TABLE tool_calls DROP COLUMN delivery_json;
 CREATE TRIGGER immutable_result BEFORE UPDATE OF result_json ON tool_calls
 WHEN OLD.result_json IS NOT NULL AND NEW.result_json IS NOT OLD.result_json
 BEGIN SELECT RAISE(ABORT,'delivered tool result is immutable'); END;
`
