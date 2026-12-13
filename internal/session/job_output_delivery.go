package session

import (
	"cmp"
	"encoding/json"
	"slices"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

// deliveredOutput holds one actor's recent tool deliveries and pending completion
// maps under orderMu. Either can arrive first. Eviction or a context change can
// only cause ordinary repeated delivery, never suppress unseen bytes.
type deliveredOutput struct {
	views        []tool.JobOutput // Nonempty Text for deliveries, empty for exit maps.
	bytes, parts int
}

const (
	maxOutputViews    = 64
	maxDeliveredBytes = 256 << 10
	maxDeliveredParts = 8192
	minOmissionBytes  = 128 // Leave room for framing and source offsets.
)

func (r *Runtime) actorOutputLocked(actor string) *deliveredOutput {
	if actor == "main" {
		return &r.mainOutput
	}
	if a := r.actorAssignments[actor]; a != nil && a.accepting {
		return &a.output
	}
	return nil
}

func (seen *deliveredOutput) remember(view tool.JobOutput) {
	if len(view.Parts) == 0 {
		return
	}
	seen.views = append(seen.views, view)
	seen.bytes += len(view.Text)
	seen.parts += len(view.Parts)
	for len(seen.views) > maxOutputViews || seen.bytes > maxDeliveredBytes || seen.parts > maxDeliveredParts {
		seen.bytes -= len(seen.views[0].Text)
		seen.parts -= len(seen.views[0].Parts)
		seen.views[0] = tool.JobOutput{}
		seen.views = seen.views[1:]
	}
}

// The job_exit source retains its original selected text. Keep only its display
// map in memory, independent of whether or how much has been read so far.
func (seen *deliveredOutput) rememberExit(v jobs.Snapshot) {
	if s := v.StdoutSelection; s != nil {
		seen.remember(tool.JobOutput{JobID: v.ID, Stream: "stdout", Parts: s.Parts})
	}
	if s := v.StderrSelection; s != nil {
		seen.remember(tool.JobOutput{JobID: v.ID, Stream: "stderr", Parts: s.Parts})
	}
}

func (seen *deliveredOutput) annotate(message llm.Message) (llm.Message, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(message.Content), &fields); err != nil {
		return llm.Message{}, err
	}
	var job string
	if string(fields["type"]) != `"job_exit"` || json.Unmarshal(fields["job_id"], &job) != nil {
		return message, nil
	}
	changed := false
	for _, exit := range seen.views {
		if exit.Text != "" || exit.JobID != job {
			continue
		}
		// Only a UTF-8 prefix of this stream may fit the notice budget.
		if json.Unmarshal(fields[exit.Stream], &exit.Text) != nil || len(exit.Text) < minOmissionBytes {
			continue
		}
		if omissions := seen.overlaps(exit); len(omissions) != 0 {
			fields[exit.Stream+"_omissions"], _ = json.Marshal(omissions)
			changed = true
		}
	}
	if changed {
		body, err := json.Marshal(fields)
		if err != nil {
			return llm.Message{}, err
		}
		message.Content = string(body)
	}
	return message, nil
}

func (seen *deliveredOutput) overlaps(exit tool.JobOutput) []llm.PayloadOmission {
	var matches []llm.PayloadOmission
	for _, prev := range seen.views {
		if prev.Text != "" && prev.JobID == exit.JobID && prev.Stream == exit.Stream {
			matches = appendMatches(matches, exit, prev)
		}
	}
	slices.SortFunc(matches, func(a, b llm.PayloadOmission) int {
		return cmp.Compare(a.Bytes[0], b.Bytes[0])
	})
	merged := matches[:0]
	for _, m := range matches {
		if len(merged) == 0 || merged[len(merged)-1].Bytes[1] < m.Bytes[0] {
			merged = append(merged, m)
			continue
		}
		last := &merged[len(merged)-1]
		if m.Bytes[1] > last.Bytes[1] {
			last.End, last.Bytes[1] = m.End, m.Bytes[1]
		}
	}
	return slices.DeleteFunc(merged, func(m llm.PayloadOmission) bool { return m.End-m.Start < minOmissionBytes })
}

// Intersect ordered source maps in one pass. Only verbatim runs allow interior
// offsets; a shared hidden ANSI run can join neighboring matches but contributes
// no displayed bytes. Never bridge an overwrite, an unselected gap or a change
// in representation. Recheck literal bytes in case a recorded file changed.
func appendMatches(dst []llm.PayloadOmission, exit, prev tool.JobOutput) []llm.PayloadOmission {
	first := len(dst)
	a, b := exit.Parts, prev.Parts
	for len(a) > 0 && len(b) > 0 {
		x, y := a[0], b[0]
		if x.Start > len(exit.Text) {
			break
		}
		if x.SourceEnd <= y.SourceEnd {
			a = a[1:]
		}
		if x.SourceEnd >= y.SourceEnd {
			b = b[1:]
		}
		lo, hi := max(x.SourceStart, y.SourceStart), min(x.SourceEnd, y.SourceEnd)
		if lo >= hi || x.Kind != y.Kind {
			continue
		}
		start, end := x.Start, x.Start
		switch x.Kind {
		case capture.TextPart:
			start += int(lo - x.SourceStart)
			if start >= len(exit.Text) {
				continue
			}
			end = min(len(exit.Text), x.Start+int(hi-x.SourceStart))
			hi = lo + int64(end-start)
			from := y.Start + int(lo-y.SourceStart)
			if exit.Text[start:end] != prev.Text[from:from+end-start] {
				continue
			}
		case capture.ANSIPart:
			// Its display interval is empty.
		default:
			continue
		}
		if len(dst) > first && dst[len(dst)-1].Bytes[1] == lo {
			last := &dst[len(dst)-1]
			last.Bytes[1], last.End = hi, end
		} else {
			dst = append(dst, llm.PayloadOmission{Start: start, End: end, Bytes: [2]int64{lo, hi}})
		}
	}
	return dst
}
