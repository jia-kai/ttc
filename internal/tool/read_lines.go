package tool

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"

	"ttc/internal/prompts"
)

const (
	defaultReadLines = 200
	maxReadLines     = 2000
	maxReadBytes     = 40000
	maxLineSpecs     = 32
)

type lineSpec struct {
	Start *int `json:"start,omitempty"`
	End   *int `json:"end,omitempty"`
	Count *int `json:"count,omitempty"`
}

type lineSpan struct{ start, end int } // Both endpoints are 1-based and inclusive.

func lineSpecsSchema() map[string]any {
	return map[string]any{
		"type": "array", "minItems": 1, "maxItems": maxLineSpecs,
		"items": map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"start": IntegerRange(1, math.MaxInt),
				"end":   IntegerRange(1, math.MaxInt),
				"count": IntegerRange(1, math.MaxInt),
			},
		},
	}
}

func (a readArgs) lineSpans() ([]lineSpan, error) {
	if a.Lines == nil {
		return nil, nil
	}
	if a.Offset != nil || a.Limit != nil {
		return nil, errors.New(prompts.ToolReadLinesPagination)
	}
	if len(a.Lines) == 0 || len(a.Lines) > maxLineSpecs {
		return nil, fmt.Errorf(prompts.ToolReadLinesLength, maxLineSpecs)
	}
	spans := make([]lineSpan, len(a.Lines))
	for i, spec := range a.Lines {
		span, err := spec.span()
		if err != nil {
			return nil, fmt.Errorf(prompts.ToolReadLineSpec, i+1, err)
		}
		spans[i] = span
	}
	return spans, nil
}

func (s lineSpec) span() (lineSpan, error) {
	if s.Start == nil && s.End == nil && s.Count == nil {
		return lineSpan{}, errors.New(prompts.ToolReadLineEmpty)
	}
	start := intDefault(s.Start, 1)
	count := intDefault(s.Count, defaultReadLines)
	if start < 1 || count < 1 || (s.End != nil && *s.End < 1) {
		return lineSpan{}, errors.New(prompts.ToolReadLinePositive)
	}
	if s.End != nil {
		end := *s.End
		if s.Start == nil && s.Count != nil {
			if count > end {
				return lineSpan{}, errors.New(prompts.ToolReadLineBeforeStart)
			}
			start = end - count + 1
		}
		if end < start || (s.Count != nil && end-start+1 != count) {
			return lineSpan{}, errors.New(prompts.ToolReadLineConflict)
		}
		return lineSpan{start, end}, nil
	}
	if count-1 > math.MaxInt-start {
		if s.Count == nil {
			return lineSpan{start, math.MaxInt}, nil
		}
		return lineSpan{}, errors.New(prompts.ToolReadLineOverflow)
	}
	return lineSpan{start, start + (count - 1)}, nil
}

type lineExcerpt struct {
	StartLine  int    `json:"start_line"`
	Content    string `json:"content"`
	NextOffset *int   `json:"next_offset"`
}

// readTextSpans scans in file order, charging overlapping lines to each excerpt
// that receives them. Pending and active indices preserve request order in the
// result without revisiting skipped text for each range.
func readTextSpans(ctx context.Context, reader *bufio.Reader, path string, spans []lineSpan) (any, error) {
	excerpts := make([]lineExcerpt, len(spans))
	contents := make([]strings.Builder, len(spans))
	pending := make([]int, len(spans))
	for i, span := range spans {
		excerpts[i].StartLine = span.start
		pending[i] = i
	}
	sort.SliceStable(pending, func(i, j int) bool { return spans[pending[i]].start < spans[pending[j]].start })
	var active []int
	remaining := maxReadBytes
	truncated := false
	markTruncated := func(i, line int) {
		excerpts[i].NextOffset = &line
		truncated = true
	}
	for line := 1; len(pending)+len(active) > 0; line++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Confirm a line exists before reporting it as a continuation.
		if _, err := reader.Peek(1); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		for len(pending) > 0 && spans[pending[0]].start == line {
			active = append(active, pending[0])
			pending = pending[1:]
		}
		keep := active[:0]
		for _, i := range active {
			if remaining == 0 || line-spans[i].start == maxReadLines {
				markTruncated(i, line)
			} else {
				keep = append(keep, i)
			}
		}
		active = keep
		if len(pending)+len(active) == 0 {
			break
		}
		part, err := boundedLine(reader)
		if err != nil && err != io.EOF {
			return nil, err
		}
		if validText(part) != nil {
			return nil, Fail("unsupported_content", prompts.ToolUnrecognizedBinary)
		}
		keep = active[:0]
		for _, i := range active {
			if len(part) > remaining {
				markTruncated(i, line)
				continue
			}
			contents[i].WriteString(part)
			remaining -= len(part)
			if line < spans[i].end {
				keep = append(keep, i)
			}
		}
		active = keep
		if err == io.EOF {
			break
		}
	}
	for i := range excerpts {
		excerpts[i].Content = contents[i].String()
	}
	return map[string]any{"kind": "file", "path": path, "excerpts": excerpts, "truncated": truncated}, nil
}
