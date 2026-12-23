package jobs

import "ttc/internal/capture"

type outputPreview struct {
	stdout, stderr capture.Selection
}

func (p outputPreview) apply(view Snapshot) Snapshot {
	view.Stdout, view.Stderr = p.stdout.Output, p.stderr.Output
	view.StdoutSelection, view.StderrSelection = &p.stdout, &p.stderr
	view.StdoutTruncated = p.stdout.OmittedBytes > 0 || p.stdout.CleaningError != ""
	view.Truncated = view.StdoutTruncated || p.stderr.OmittedBytes > 0 || p.stderr.CleaningError != ""
	return view
}

// completionPreview transfers the recorded stream maps to the completion
// callback. Subsequent inspections need only the bounded text and counters,
// not page-to-source maps for every finished job in the session.
func completionPreview(j *job) Snapshot {
	v := preview(j)
	j.recordPreview.stdout.Parts, j.recordPreview.stderr.Parts = nil, nil
	return v
}

func preview(j *job) Snapshot {
	if j.view.RecordDir != "" {
		return j.recordPreview.apply(cloneSnapshot(j.view))
	}
	if j.output == nil {
		return compactPreview(j)
	}
	v := cloneSnapshot(j.view)
	a, b := capture.SelectOutput(j.stdout, j.stderr, *j.output)
	return outputPreview{stdout: a, stderr: b}.apply(v)
}

func compactPreview(j *job) Snapshot {
	v := cloneSnapshot(j.view)
	if v.RecordDir != "" {
		return v // The caller can acquire a file preview outside the manager lock.
	}
	strip := j.output == nil || capture.StripEnabled(j.output.StripANSI)
	tail := func(buffer *capture.Buffer, lines, limit int, selection **capture.Selection) string {
		text, err := buffer.TailView(lines, limit, strip)
		if err != nil {
			*selection = &capture.Selection{CleaningError: err.Error()}
			v.Truncated = true
		}
		return text
	}
	a, _ := j.stdout.Read("eof:0:bytes", 1)
	b, _ := j.stderr.Read("eof:0:bytes", 1)
	v.Stdout = tail(j.stdout, 10, 1024, &v.StdoutSelection)
	v.Stderr = tail(j.stderr, 10, 1024, &v.StderrSelection)
	if v.Stdout != "" && v.Stderr != "" {
		v.Stdout = tail(j.stdout, 5, 512, &v.StdoutSelection)
		v.Stderr = tail(j.stderr, 5, 512, &v.StderrSelection)
	}
	v.StdoutTruncated = a.Truncated || int64(len(v.Stdout)) < a.End || v.StdoutSelection != nil && v.StdoutSelection.CleaningError != ""
	v.Truncated = v.Truncated || v.StdoutTruncated || b.Truncated || int64(len(v.Stderr)) < b.End
	return v
}
