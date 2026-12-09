package history

// schema15ToolCalls restores the old tool_calls layout for downgrade fixtures.
const schema15ToolCalls = `
 DROP TRIGGER immutable_result;
 ALTER TABLE tool_calls DROP COLUMN delivery_json;
 CREATE TRIGGER immutable_result BEFORE UPDATE OF result_json ON tool_calls
 WHEN OLD.result_json IS NOT NULL AND NEW.result_json IS NOT OLD.result_json
 BEGIN SELECT RAISE(ABORT,'delivered tool result is immutable'); END;
`
