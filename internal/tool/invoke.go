package tool

import (
	"context"
	"encoding/json"
	"fmt"

	"ttc/internal/prompts"
	"ttc/internal/render"
)

// Invoke returns exact execution records, including oversized output and native
// file references. It does not persist or replay calls; the runtime owns bounded
// model delivery separately from this execution evidence.
func (r *Registry) Invoke(ctx context.Context, x Execution, name string, args json.RawMessage) Record {
	value, warnings, err := r.runCall(ctx, x, name, args)
	output, ok := value.(Output)
	if !ok {
		output.Value = value
	}
	return r.buildRecord(name, args, output, warnings, err)
}

func (r *Registry) runCall(ctx context.Context, x Execution, name string, args json.RawMessage) (any, []InputWarning, error) {
	t, ok := r.tools[name]
	if !ok {
		return nil, nil, Fail("unknown_tool", fmt.Sprintf(prompts.ToolUnknown, name))
	}
	call, err := t.DecodeCall(1, args)
	var warnings []InputWarning
	if call != nil {
		warnings = call.InputWarnings()
	}
	if err != nil {
		return nil, warnings, Fail("invalid_input", err.Error())
	}
	value, err := call.Run(ctx, x)
	return value, warnings, err
}

func (r *Registry) buildRecord(name string, args json.RawMessage, output Output, warnings []InputWarning, err error) Record {
	file, presented := output.Value.(fileResult)
	if presented {
		output.Value = file.value
	}
	var fields map[string]json.RawMessage
	if err == nil {
		fields, err = resultFields(output.Value)
	}
	if err != nil {
		fields = failureFields(executionError(err))
		output.Files = nil
	}
	result, err := marshalResult(fields, warnings)
	if err != nil {
		fields = failureFields(Fail("execution_failed", prompts.ToolResultEncodingFailed))
		result, _ = json.Marshal(fields)
		output.Files = nil
	}
	md := render.Tool(name, args, result)
	if presented {
		md.Summary += file.summary
		md.Detail = file.detail + md.Detail
	}
	record := Record{Name: name, Arguments: args, Result: result, Markdown: md, Files: output.Files}
	if string(fields["ok"]) == "true" {
		record.JobReceipt = output.JobReceipt
	}
	r.projectRecord(&record, output.Value, fields)
	return record
}
