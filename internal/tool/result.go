package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"ttc/internal/prompts"
)

func resultFields(value any) (map[string]json.RawMessage, error) {
	// Merge into the default success object so an explicit ok takes precedence.
	fields := map[string]json.RawMessage{"ok": json.RawMessage(`true`)}
	if value != nil {
		b, err := json.Marshal(value)
		if err == nil {
			err = json.Unmarshal(b, &fields)
		}
		if err != nil {
			return nil, Fail("execution_failed", err.Error())
		}
	}
	return fields, nil
}

func executionError(err error) *Error {
	var failure *Error
	if errors.As(err, &failure) {
		return failure
	}
	code := "execution_failed"
	switch {
	case strings.Contains(err.Error(), "no such file"):
		code = "not_found"
	case errors.Is(err, context.DeadlineExceeded):
		code = "timeout"
	case errors.Is(err, context.Canceled):
		code = "cancelled"
	}
	return Fail(code, err.Error())
}

func failureFields(failure *Error) map[string]json.RawMessage {
	b, err := json.Marshal(failure)
	if err != nil {
		b, _ = json.Marshal(Fail("execution_failed", prompts.ToolResultEncodingFailed))
	}
	return map[string]json.RawMessage{"ok": json.RawMessage(`false`), "error": b}
}

func marshalResult(fields map[string]json.RawMessage, warnings []InputWarning) ([]byte, error) {
	if len(warnings) > 0 {
		if fields == nil {
			fields = map[string]json.RawMessage{}
		}
		b, err := json.Marshal(warnings)
		if err != nil {
			return nil, err
		}
		fields["warnings"] = b
	}
	return json.Marshal(fields)
}
