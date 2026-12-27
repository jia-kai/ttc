package tool

import (
	"encoding/json"
	"strings"
)

// Projection exposes the original Go result for typed formatters and its exact
// structured fields for shared formatting and heterogeneous result variants.
// Value is nil when an already encoded result is finalized later.
type Projection struct {
	Value      any
	Fields     map[string]json.RawMessage
	jobOutput  *[]JobOutput // Populated only by successful job output projections.
	hasReceipt bool         // Delivery will acknowledge this result, unless withheld.
}

// FieldsText prints selected fields in order, omitting absent and null fields.
// Single-line strings are unquoted, while structured values retain JSON syntax.
// Use a separate text block for substantial free-form content.
func (p Projection) FieldsText(keys ...string) string {
	return p.joinFields("\n", keys...)
}

func (p Projection) joinFields(separator string, keys ...string) string {
	var b strings.Builder
	for _, key := range keys {
		raw := p.Fields[key]
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		value := string(raw)
		if raw[0] == '"' {
			var text string
			if json.Unmarshal(raw, &text) == nil && !strings.ContainsAny(text, "\r\n\x00") {
				value = text
			}
		}
		if b.Len() != 0 {
			b.WriteString(separator)
		}
		b.WriteString(key)
		b.WriteString(": ")
		b.WriteString(value)
	}
	return b.String()
}

// SetProjector selects the model-facing projection independently of the stored
// result and terminal presentation. Register it during catalog setup.
func (r *Registry) SetProjector(name string, project func(Projection) string) {
	if _, ok := r.tools[name]; !ok || project == nil || r.projectors[name] != nil {
		panic("invalid tool projector registration: " + name)
	}
	r.projectors[name] = project
}

// ProjectRecord recomputes the model text after a deferred result is finalized,
// or projects a synthetic failure that did not go through tool execution.
func (r *Registry) ProjectRecord(record *Record) {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(record.Result, &fields)
	r.projectRecord(record, nil, fields)
}

// ProjectedText returns the live model projection or the default exact JSON text.
func (r Record) ProjectedText() string {
	if r.ModelText != nil {
		return *r.ModelText
	}
	return string(r.Result)
}

// ScratchText returns the withheld projection using the already decoded result
// fields. Scratch storage never acknowledges a job. Rebuild shell previews
// without the receipt rather than editing arbitrary command output.
func (r Record) ScratchText(fields map[string]json.RawMessage) string {
	if r.Name == "shell" && r.JobReceipt != nil {
		p := Projection{Fields: fields}
		return p.finishText(projectShell(p))
	}
	return r.ProjectedText()
}

func (r *Registry) projectRecord(record *Record, value any, fields map[string]json.RawMessage) {
	record.ModelText = nil
	record.JobOutput = nil
	p := Projection{Value: value, Fields: fields, jobOutput: &record.JobOutput, hasReceipt: record.JobReceipt != nil}
	project := r.projectors[record.Name]
	var text string
	if string(fields["ok"]) == "false" {
		var failure map[string]json.RawMessage
		if json.Unmarshal(fields["error"], &failure) == nil && len(failure["code"]) > 0 {
			text = "ok: false\n" + (Projection{Fields: failure}).FieldsText("code", "message", "details")
		} else {
			text = p.FieldsText("ok", "error")
		}
		if project != nil {
			// Deferred results can add legitimate tool-specific facts after a
			// failure, such as the time actually spent awaiting an event.
			extra := make(map[string]json.RawMessage)
			for key, value := range fields {
				if key != "ok" && key != "error" && key != "warnings" {
					extra[key] = value
				}
			}
			if len(extra) > 0 {
				if detail := project(Projection{Fields: extra}); detail != "" {
					text += "\n" + detail
				}
			}
		}
	} else if project != nil {
		text = project(p)
		if text == "" {
			text = p.FieldsText("ok")
		}
	} else {
		return
	}
	text = p.finishText(text)
	record.ModelText = &text
}

func (p Projection) finishText(text string) string {
	if warnings := p.FieldsText("warnings"); warnings != "" {
		text = warnings + "\n" + text
	}
	return strings.ToValidUTF8(text, "\uFFFD")
}
