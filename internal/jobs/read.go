package jobs

import (
	"context"
	"errors"
	"fmt"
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

// Only main can distinguish an expired output handle from an unknown ID.
type evictedOutput string

func (id evictedOutput) Error() string { return fmt.Sprintf(prompts.JobOutputEvicted, string(id)) }
func (evictedOutput) Unwrap() error    { return ErrNotFound }

// On success the caller must defer j.removeListSnapshot to release any spool
// pin after opening and reading the requested streams outside the manager lock.
func (m *Manager) readSourceLocked(owner, id, stream string) (*content, readSource, error) {
	j := m.acquireContentLocked(owner, id)
	if j == nil {
		if m.evictedLocked(owner, id) {
			return nil, readSource{}, evictedOutput(id)
		}
		return nil, readSource{}, ErrNotFound
	}
	protocol := j.kind == "lsp"
	if stream == "" {
		stream = "stdout"
		if protocol {
			stream = "stderr"
		}
	}
	if protocol && stream != "stderr" {
		return nil, readSource{}, &lsp.Error{Code: "invalid_input", Message: prompts.JobLSPProtocolStdout}
	}
	return j, j.readSource(stream), nil
}

func (j *content) readSource(stream string) readSource {
	s := readSource{stream: stream, buffer: j.stdout}
	if stream == "stderr" {
		s.buffer = j.stderr
	}
	if j.dir != "" {
		s.path = filepath.Join(j.dir, stream)
		s.log = j.logs.stream(stream)
	} else if j.entry == nil {
		s.buffer.Touch()
	}
	return s
}

// Validate checks paging and filtering options before accessing the source job.
func (o ReadOptions) Validate() error {
	switch {
	case o.Stream != "" && o.Stream != "stdout" && o.Stream != "stderr" && o.Stream != "both":
		return errors.New(prompts.JobInvalidStream)
	case o.TailLines != nil && *o.TailLines < 0:
		return errors.New(prompts.JobInvalidTailLines)
	case o.TailLines != nil && (o.Cursor != "" || o.Grep != ""):
		return errors.New(prompts.JobTailLinesConflict)
	case o.Stream == "both" && (o.Cursor != "" || o.Grep != ""):
		return errors.New(prompts.JobBothConflict)
	case o.Grep != "" && o.Cursor != "":
		return errors.New(prompts.JobGrepCursor)
	case o.Limit < 1:
		return errors.New(prompts.CapturePositiveReadLimit)
	}
	return nil
}

// ReadResult embeds the selected page for a single stream. For stream "both",
// only Stdout and Stderr carry pages.
type ReadResult struct {
	JobID  string `json:"job_id"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Stream string `json:"stream"`
	*ReadPage
	Stdout             *ReadPage   `json:"stdout,omitempty"`
	Stderr             *ReadPage   `json:"stderr,omitempty"`
	ExitCode           *int        `json:"exit_code,omitempty"`
	CancellationReason string      `json:"cancellation_reason,omitempty"`
	RecordError        string      `json:"record_error,omitempty"`
	GrepOrigin         *GrepOrigin `json:"grep_origin,omitempty"`
	// The wire format combines source and first-page loss. Preserve the
	// latter separately so the model can distinguish the two streams.
	GrepPageTruncated bool   `json:"-"`
	finishedSource    string // Set only on the initial grep read of a finished source.
}

// ReadPage presents a stream range. StartByte and NextCursor refer to raw
// source bytes, even when ANSI cleaning changes the output length.
type ReadPage struct {
	Output     string         `json:"output"`
	StartByte  int64          `json:"start_byte"`
	NextCursor *int64         `json:"next_cursor"` // Nil at EOF of a finished job.
	TotalBytes int64          `json:"total_bytes"` // Observed raw stream size, including discarded bytes.
	HasMore    bool           `json:"has_more"`    // More bytes were available at read time.
	Truncated  bool           `json:"truncated"`
	Parts      []capture.Part `json:"-"` // In-process mapping from output to source bytes.
}

// Read pages one stream or both under a shared source-byte limit. With both,
// each page is nested under its stream name and has an independent cursor.
func (m *Manager) Read(ctx context.Context, owner, id string, options ReadOptions) (*ReadResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := options.Validate(); err != nil {
		return nil, err
	}
	if options.Grep != "" {
		return m.grep(ctx, owner, id, options)
	}
	cursor := options.Cursor
	if options.TailLines != nil {
		cursor = "eof:" + strconv.Itoa(-*options.TailLines) + ":lines"
	}
	stream := options.Stream
	both := stream == "both"
	if both {
		stream = "stdout" // Enforce ordinary LSP stdout restrictions.
	}
	m.mu.Lock()
	j, source, err := m.readSourceLocked(owner, id, stream)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	defer j.removeListSnapshot()
	strip := capture.StripEnabled(options.StripANSI)
	var pages [2]capture.Page
	if source.log == nil {
		if both {
			if j.entry == nil {
				j.stderr.Touch()
			}
			pages, err = capture.ReadViews(j.stdout, j.stderr, cursor, options.Limit, strip)
		} else {
			pages[0], err = source.buffer.ReadView(cursor, options.Limit, strip)
		}
		m.mu.Unlock()
	} else {
		var stderr readSource
		if both {
			stderr = j.readSource("stderr")
		}
		m.mu.Unlock()
		file, openErr := source.log.Open(source.path)
		if openErr != nil {
			return nil, openErr
		}
		defer file.Close()
		if both {
			other, openErr := stderr.log.Open(stderr.path)
			if openErr != nil {
				return nil, openErr
			}
			defer other.Close()
			pages, err = capture.ReadFileViews(ctx, file, other, cursor, options.Limit, strip)
		} else {
			pages[0], err = file.ReadView(ctx, cursor, options.Limit, strip)
		}
	}
	if err != nil {
		return nil, err
	}
	return j.readResult(options, source.stream, pages), nil
}

func (j *content) readResult(options ReadOptions, stream string, pages [2]capture.Page) *ReadResult {
	out := &ReadResult{
		JobID: j.id, Kind: j.kind, Status: j.status, Stream: stream,
		CancellationReason: j.cancellationReason, RecordError: j.recordError,
	}
	if j.exitCode != nil {
		out.ExitCode = new(*j.exitCode)
	}
	if j.grep != nil {
		out.GrepOrigin = new(*j.grep)
		out.GrepPageTruncated = pages[0].Truncated
		pages[0].Truncated = pages[0].Truncated || j.grep.Truncated
	}
	readPage := func(page capture.Page) *ReadPage {
		p := &ReadPage{
			Output: page.Output, StartByte: page.Start, Truncated: page.Truncated, Parts: page.Parts,
			TotalBytes: page.End, HasMore: page.NextCursor < page.End,
		}
		if j.status == "running" || p.HasMore {
			p.NextCursor = new(page.NextCursor)
		}
		return p
	}
	if options.Stream == "both" {
		out.Stream = "both"
		out.Stdout, out.Stderr = readPage(pages[0]), readPage(pages[1])
	} else {
		out.ReadPage = readPage(pages[0])
	}
	return out
}
