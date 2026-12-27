package session

import (
	"encoding/json"
	"fmt"
	"strings"

	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/render"
	"ttc/internal/resultdelivery"
	"ttc/internal/tool"
)

// toolResultBudget bounds projected payloads delivered by one request's tool
// batch. It depends on the producing model's capacity, not on remaining
// conversation space. The batch owner allocates it in completion order; the
// small replacement notices are additional framing outside the budget.
type toolResultBudget struct {
	limit, used int
}

func (b *toolResultBudget) deliver(original tool.Record) (tool.Record, resultdelivery.Delivery) {
	text := original.ProjectedText()
	tokens := contextbuild.Tokens([]llm.Message{{Type: llm.TypeToolResult, Content: text, Files: original.Files}})
	if len(text) <= 64<<10 && tokens >= 0 && tokens < b.limit-b.used {
		b.used += tokens
		return original, resultdelivery.Delivery{Text: text}
	}
	message := prompts.SessionToolResultBudget
	if len(text) > 64<<10 {
		message = prompts.SessionToolResultByteLimit
	}
	// Keep stable outcome/handles independently of execution JSON and free-form
	// text. These are useful even after the scratch file disappears.
	var source map[string]json.RawMessage
	_ = json.Unmarshal(original.Result, &source)
	fields := map[string]json.RawMessage{}
	keys := []string{
		"execution_ok", "execution_error_code", "status", "exit_code", "signal",
		"job_id", "stream", "omitted_count", "list_job_id",
		"child_id", "child_turn_id", "tracked_file_count", "assignment_status", "child_state",
		"record_dir", "transcript_path", "transcript_jsonl_path", "document_id", "offset", "cursor_unit",
		"wakeup_id", "warnings",
	}
	if ok := source["ok"]; string(ok) == "true" || string(ok) == "false" {
		fields["execution_ok"] = ok
	}
	if raw := source["error"]; len(raw) > 0 {
		var failure struct{ Code string }
		if json.Unmarshal(raw, &failure) == nil && failure.Code != "" && len(failure.Code) <= 128 {
			fields["execution_error_code"], _ = json.Marshal(failure.Code)
		}
	}
	for _, key := range keys {
		limit := 1024
		if key == "warnings" {
			limit = 8192
		}
		if field := source[key]; len(field) > 0 && len(field) <= limit {
			fields[key] = field
		}
	}
	var facts []string
	if summary := (tool.Projection{Fields: fields}).FieldsText(keys...); summary != "" {
		facts = append(facts, summary)
	}
	if len(original.Files) > 0 {
		facts = append(facts, fmt.Sprintf(prompts.SessionToolResultFilesWithheld, len(original.Files)))
	}
	ref, err := resultdelivery.Save(original.ScratchText(source))
	code := "result_too_large"
	if err == nil {
		message += "\n" + fmt.Sprintf(prompts.SessionToolResultPath, ref.Path)
		fields["detail_path"], _ = json.Marshal(ref.Path)
	} else {
		code = "tool_result_unavailable"
		message = prompts.SessionToolResultUnavailable
	}
	delivery := resultdelivery.Delivery{Text: code + ": " + message, Overflow: &ref}
	if len(facts) != 0 {
		delivery.Text += "\n" + strings.Join(facts, "\n")
	}
	fields["ok"], fields["truncated"] = json.RawMessage(`false`), json.RawMessage(`true`)
	fields["error"], _ = json.Marshal(tool.Fail(code, message))
	fields["result_tokens"], _ = json.Marshal(tokens)
	fields["batch_limit_tokens"], _ = json.Marshal(b.limit)
	result, _ := json.Marshal(fields) // All fields are encoded individually or copied from valid JSON.
	delivered := original
	delivered.JobOutput = nil
	delivered.JobReceipt = nil
	delivered.Result, delivered.Files = result, nil
	delivered.Markdown = render.Tool(original.Name, original.Arguments, result)
	if err != nil {
		// Keep the underlying save error available to the user, not in replay.
		delivered.Markdown.Detail += "\n\nScratch save error:\n\n" + render.Fence(err.Error(), "")
	}
	delivered.Markdown.Detail += "\n\n" + original.Markdown.Detail
	return delivered, delivery
}
