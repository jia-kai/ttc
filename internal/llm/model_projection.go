package llm

import (
	"encoding/json"
	"fmt"
	"strings"

	"ttc/internal/prompts"
)

// modelPayloadReference is local to one projected message; indices are zero based
// in the order raw blocks follow its structured metadata.
type modelPayloadReference struct {
	PayloadIndex int `json:"payload_index"`
}

func rawString(fields map[string]json.RawMessage, key string) string {
	var text string
	_ = json.Unmarshal(fields[key], &text)
	return text
}

func notificationOmissions(raw json.RawMessage) ([]PayloadOmission, error) {
	// A fixed-size array would silently discard surplus JSON elements. Distinguish
	// missing or null offsets from valid zeroes before checking ranges at framing.
	var spans []struct {
		Start *int     `json:"start"`
		End   int      `json:"end"`
		Bytes []*int64 `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &spans); err != nil {
		return nil, err
	}
	omissions := make([]PayloadOmission, len(spans))
	for i, span := range spans {
		if span.Start == nil || len(span.Bytes) != 2 || span.Bytes[0] == nil || span.Bytes[1] == nil {
			return nil, fmt.Errorf(prompts.LLMInvalidModelMarker, fmt.Sprintf("omissions[%d]", i))
		}
		omissions[i] = PayloadOmission{Start: *span.Start, End: span.End, Bytes: [2]int64{*span.Bytes[0], *span.Bytes[1]}}
	}
	return omissions, nil
}

// NotificationPayloadFields lists the fields split into verbatim blocks and
// subject to the shared delivery budget. The returned array is a copy.
func NotificationPayloadFields() [7]string {
	return [...]string{"answer", "stdout", "stderr", "message", "error", "warning", "transcript_export_error"}
}

func projectNotification(fields map[string]json.RawMessage, deduplicate bool) (string, error) {
	var payloads []ModelPayload
	for _, field := range NotificationPayloadFields() {
		stream := field == "stdout" || field == "stderr"
		var omissions []PayloadOmission
		if key := field + "_omissions"; stream && fields[key] != nil {
			var err error
			omissions, err = notificationOmissions(fields[key])
			if err != nil {
				return "", fmt.Errorf("%s: %w", key, err)
			}
			delete(fields, key)
			if !deduplicate {
				omissions = nil
			}
		}
		raw := fields[field]
		var text string
		// Non-string fields, including structured errors and null, remain metadata.
		// Empty streams carry no output; keep their explicit empty scalars in
		// event metadata rather than spend framing on empty job_output blocks.
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &text) != nil || stream && text == "" {
			if len(omissions) != 0 {
				return "", fmt.Errorf(prompts.LLMInvalidModelMarker, field+"_omissions")
			}
			continue
		}
		metadata := PayloadMetadata{Kind: "runtime_notification", Type: rawString(fields, "type"), Field: field,
			ActorID: rawString(fields, "actor_id"), ChildID: rawString(fields, "child_id"), JobID: rawString(fields, "job_id")}
		if stream {
			metadata.Kind = "job_output"
			metadata.Stream = field
		}
		_ = json.Unmarshal(fields[field+"_delivery_truncated"], &metadata.DeliveryTruncated)
		_ = json.Unmarshal(fields[field+"_truncated"], &metadata.Truncated)
		fields[field], _ = json.Marshal(modelPayloadReference{len(payloads)})
		payloads = append(payloads, ModelPayload{Metadata: metadata, Text: text, Omissions: omissions})
	}
	return modelDataPayloads("runtime_notification", fields, payloads)
}

func projectRuntimeContext(kind string, fields map[string]json.RawMessage) (string, error) {
	var payloads []ModelPayload
	// Decode only the known path. Keeping other values as RawMessage preserves
	// unknown fields, explicit nulls, empty collections and number lexemes.
	if raw, ok := fields["project"]; ok && string(raw) != "null" {
		project, err := modelObject(string(raw))
		if err != nil {
			return "", err
		}
		if raw, ok := project["instructions"]; ok && string(raw) != "null" {
			var instructions []map[string]json.RawMessage
			if err := json.Unmarshal(raw, &instructions); err != nil {
				return "", err
			}
			for index, instruction := range instructions {
				raw, ok := instruction["content"]
				if !ok {
					continue
				}
				var text string
				if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &text) != nil {
					continue
				}
				i := index
				payloads = append(payloads, ModelPayload{Metadata: PayloadMetadata{Kind: "project_instruction", Scope: kind, Path: rawString(instruction, "path"), Index: &i}, Text: text})
				instruction["content"], _ = json.Marshal(modelPayloadReference{len(payloads) - 1})
			}
			project["instructions"], _ = json.Marshal(instructions)
		}
		fields["project"], _ = json.Marshal(project)
	}
	return modelDataPayloads(kind, fields, payloads)
}

func modelDataPayloads(name string, fields map[string]json.RawMessage, payloads []ModelPayload) (string, error) {
	metadata, err := modelObjectData(name, fields)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString(metadata)
	for _, payload := range payloads {
		text, err := FormatModelPayload(payload)
		if err != nil {
			return "", err
		}
		out.WriteString("\n\n")
		out.WriteString(text)
	}
	return out.String(), nil
}
