package jobs

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"

	"ttc/internal/capture"
	"ttc/internal/lsp"
	"ttc/internal/prompts"
)

type readSource struct {
	stream, path string
	buffer       *capture.Buffer
	log          *capture.FileLog
}

func (m *Manager) readSourceLocked(owner, id, stream string) (*job, readSource, error) {
	j, ok := m.jobs[id]
	if !ok || !m.canReadLocked(owner, j) {
		return nil, readSource{}, ErrNotFound
	}
	if stream == "" {
		stream = "stdout"
		if j.client != nil {
			stream = "stderr"
		}
	}
	if j.client != nil && stream != "stderr" {
		return nil, readSource{}, &lsp.Error{Code: "invalid_input", Message: prompts.JobLSPProtocolStdout}
	}
	s := readSource{stream: stream}
	switch stream {
	case "stdout":
		s.buffer = j.stdout
	case "stderr":
		s.buffer = j.stderr
	default:
		return nil, readSource{}, errors.New(prompts.JobInvalidStream)
	}
	if j.view.RecordDir != "" && (j.view.Kind == "shell" || j.view.Kind == "watch") {
		s.path = filepath.Join(j.view.RecordDir, stream)
		s.log = j.recordLog(stream)
	}
	return j, s, nil
}

// Read pages one named stream. EOF-relative cursors use eof:-N:bytes or eof:-N:lines.
func (m *Manager) Read(ctx context.Context, owner, id string, options ReadOptions) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Grep != "" {
		return m.grep(ctx, owner, id, options)
	}
	m.mu.Lock()
	j, source, err := m.readSourceLocked(owner, id, options.Stream)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	view := j.view
	strip := capture.StripEnabled(options.StripANSI)
	var page capture.Page
	if source.log == nil {
		page, err = source.buffer.ReadView(options.Cursor, options.Limit, strip)
		m.mu.Unlock()
	} else {
		m.mu.Unlock()
		file, openErr := source.log.Open(source.path)
		if openErr != nil {
			return nil, openErr
		}
		defer file.Close()
		page, err = file.ReadView(ctx, options.Cursor, options.Limit, strip)
	}
	if err != nil {
		return nil, err
	}
	var next any
	if page.NextCursor != strconv.FormatInt(page.End, 10) || view.Status == "running" {
		next = page.NextCursor
	}
	out := map[string]any{"job_id": id, "kind": view.Kind, "status": view.Status, "stream": source.stream, "output": page.Output, "next_cursor": next, "truncated": page.Truncated, "start_byte": page.Start}
	if view.Grep != nil {
		origin := *view.Grep
		out["grep_origin"] = origin
		out["truncated"] = page.Truncated || origin.Truncated
	}
	if view.ExitCode != nil {
		out["exit_code"] = *view.ExitCode
	}
	if view.RecordError != "" {
		out["record_error"] = view.RecordError
	}
	return out, nil
}
