package capture

import (
	"context"
	"errors"
	"strconv"
	"unicode/utf8"

	"ttc/internal/prompts"
)

// ReadViews takes stdout and stderr pages under one pool lock. Each resolves
// cursor independently and shares limit source bytes before ANSI cleaning.
// Paired pages omit the per-line origin map (Page.Lines).
func ReadViews(stdout, stderr *Buffer, cursor string, limit int, stripANSI bool) ([2]Page, error) {
	if stdout.pool != stderr.pool {
		panic("output streams must share a capture pool")
	}
	stdout.pool.mu.Lock()
	defer stdout.pool.mu.Unlock()
	streams := [2]*Buffer{stdout, stderr}
	pages, err := sharedPages(limit, stripANSI, func(i, size int) (Page, error) {
		return streams[i].read(cursor, size)
	})
	if err == nil && stripANSI {
		for i, stream := range streams {
			if err := stream.cleanPage(&pages[i], 0); err != nil {
				return [2]Page{}, err
			}
		}
	}
	return pages, err
}

// ReadFileViews is the fixed-EOF file equivalent of ReadViews. Callers own
// the snapshots and must keep them open for the duration of the read.
func ReadFileViews(ctx context.Context, stdout, stderr *FileSnapshot, cursor string, limit int, stripANSI bool) ([2]Page, error) {
	streams := [2]*FileSnapshot{stdout, stderr}
	pages, err := sharedPages(limit, stripANSI, func(i, size int) (Page, error) {
		return streams[i].ReadView(ctx, cursor, size, false)
	})
	if err == nil && stripANSI {
		for i, stream := range streams {
			page := pages[i]
			if len(page.Output) == 0 {
				continue
			}
			pages[i], err = stream.cleanPage(ctx, page, []byte(page.Output), 0, len(page.Output))
			if err != nil {
				return [2]Page{}, err
			}
		}
	}
	return pages, err
}

// Inspect at most one full budget per stream (at least one UTF-8 rune).
// Redistribute spare bytes after rounding shares down to rune boundaries.
func sharedPages(limit int, stripANSI bool, read func(int, int) (Page, error)) ([2]Page, error) {
	var pages [2]Page
	if limit < 1 {
		return pages, errors.New(prompts.CapturePositiveReadLimit)
	}
	for i := range pages {
		page, err := read(i, max(limit, utf8.UTFMax))
		if err != nil {
			return [2]Page{}, err
		}
		pages[i] = page
	}
	fit := func(raw string, n int) int {
		return byteBoundary(func(i int) byte { return raw[i] }, len(raw), min(len(raw), n), false)
	}
	stdout, stderr := pages[0].Output, pages[1].Output
	a, b := outputBudgets(int64(len(stdout)), int64(len(stderr)), limit)
	a, b = fit(stdout, a), fit(stderr, b)
	if a+b < limit {
		a = fit(stdout, limit-b)
		b = fit(stderr, limit-a)
	}
	if a+b == 0 && (stdout != "" || stderr != "") {
		return [2]Page{}, errors.New(prompts.CaptureUTF8ReadLimit)
	}
	for i, n := range [2]int{a, b} {
		pages[i].Output = pages[i].Output[:n]
		pages[i].NextCursor = strconv.FormatInt(pages[i].Start+int64(n), 10)
		if !stripANSI {
			pages[i].mapRaw()
		}
	}
	return pages, nil
}
