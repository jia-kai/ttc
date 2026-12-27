package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"ttc/internal/capture"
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

// OutputPreview is the model's accounting for one non-verbatim stream. Head
// and tail count raw bytes on either side of a retained but unshown gap.
type OutputPreview struct {
	RawBytes            int64  `json:"raw_bytes"`
	FilteredBytes       *int   `json:"filtered_bytes,omitempty"`
	ShownBytes          *int   `json:"shown_bytes,omitempty"`
	PreviewOmittedBytes int64  `json:"preview_omitted_bytes,omitempty"`
	LostPrefixBytes     int64  `json:"lost_prefix_bytes,omitempty"`
	HeadBytes           int    `json:"head_bytes,omitempty"`
	TailBytes           int    `json:"tail_bytes,omitempty"`
	CleaningError       string `json:"cleaning_error,omitempty"`
}

// ProjectOutput returns nil for an ordinary complete stream. Size is the UTF-8
// byte count before deduplication. A delivery prefix alone cannot tell us how
// much the full selected output changed during filtering.
func ProjectOutput(s *capture.Selection, size int, deliveryClipped bool) *OutputPreview {
	if s == nil || (s.OmittedBytes == 0 && s.CleaningError == "" && s.TotalBytes == int64(size)) {
		return nil
	}
	p := &OutputPreview{RawBytes: s.TotalBytes, PreviewOmittedBytes: s.OmittedBytes - s.LostPrefixBytes,
		LostPrefixBytes: s.LostPrefixBytes, CleaningError: s.CleaningError}
	if p.PreviewOmittedBytes > 0 {
		p.HeadBytes, p.TailBytes = s.HeadBytes, s.TailBytes
	}
	if !deliveryClipped && int64(size) != s.TotalBytes-s.OmittedBytes {
		p.FilteredBytes = &size
	} else {
		p.ShownBytes = &size
	}
	return p
}

func projectJobExit(fields map[string]json.RawMessage) {
	id := rawString(fields, "job_id")
	if id != "" && rawString(fields, "label") == id {
		delete(fields, "label")
	}
	// The marker describes the receipt applied on admission, not a live job
	// lookup. Require the explicit complete preview from the exit snapshot.
	delete(fields, "already_marked_read")
	if string(fields["truncated"]) != "false" {
		return
	}
	delete(fields, "truncated")
	// Reload restores undelivered notices, not their live job handles.
	if id == "" || fields["recovered_from_event_seq"] != nil || rawString(fields, "record_error") != "" {
		return
	}
	for key, raw := range fields {
		if (key == "output_omitted" || strings.HasSuffix(key, "_truncated")) && string(raw) != "false" {
			return
		}
	}
	// Match jobs.CompletionReceipt only for kinds acknowledged by preview.
	kind, status := rawString(fields, "kind"), rawString(fields, "status")
	if (kind == "shell" || kind == "watch" || kind == "lsp") &&
		(status == "completed" || status == "failed" || status == "cancelled") {
		fields["already_marked_read"] = json.RawMessage("true")
	}
}

func projectExitStream(fields map[string]json.RawMessage, stream string, size int) {
	if size == 0 {
		delete(fields, stream)
	}
	key := stream + "_selection"
	if fields[key] == nil {
		return
	}
	// Leave unfamiliar metadata intact instead of dropping unknown fields.
	var selection *capture.Selection
	decoder := json.NewDecoder(bytes.NewReader(fields[key]))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&selection) != nil || selection == nil || selection.LostPrefixBytes < 0 ||
		selection.LostPrefixBytes > selection.OmittedBytes || selection.OmittedBytes > selection.TotalBytes {
		return
	}
	if selection.Truncated() {
		fields[stream+"_truncated"] = json.RawMessage("true")
		delete(fields, "truncated")
	}
	if preview := ProjectOutput(selection, size, string(fields[stream+"_delivery_truncated"]) == "true"); preview != nil {
		fields[key], _ = json.Marshal(preview)
	} else {
		delete(fields, key)
	}
}

func projectNotification(fields map[string]json.RawMessage, forModel bool) (string, error) {
	var payloads []ModelPayload
	eventType := rawString(fields, "type")
	modelExit := forModel && eventType == "job_exit"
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
			if !forModel {
				omissions = nil
			}
		}
		raw := fields[field]
		var text string
		// Non-string fields, including structured errors and null, remain metadata.
		isText := len(raw) != 0 && raw[0] == '"' && json.Unmarshal(raw, &text) == nil
		if modelExit && stream && isText {
			projectExitStream(fields, field, len(text))
		}
		if !isText || stream && text == "" {
			if len(omissions) != 0 {
				return "", fmt.Errorf(prompts.LLMInvalidModelMarker, field+"_omissions")
			}
			continue
		}
		metadata := PayloadMetadata{Kind: "runtime_notification", Type: eventType, Field: field,
			ActorID: rawString(fields, "actor_id"), ChildID: rawString(fields, "child_id"), JobID: rawString(fields, "job_id")}
		if stream {
			metadata.Kind = "job_output"
			metadata.Stream = field
		}
		_ = json.Unmarshal(fields[field+"_delivery_truncated"], &metadata.DeliveryTruncated)
		// Exit previews already name each incomplete stream in the header.
		if !modelExit || !stream {
			_ = json.Unmarshal(fields[field+"_truncated"], &metadata.Truncated)
		}
		fields[field], _ = json.Marshal(modelPayloadReference{len(payloads)})
		payloads = append(payloads, ModelPayload{Metadata: metadata, Text: text, Omissions: omissions})
	}
	if modelExit {
		projectJobExit(fields)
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
