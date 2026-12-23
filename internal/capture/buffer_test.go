package capture

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestRingWrapEOFCursorsAndEviction(t *testing.T) {
	p := NewPool(32)
	b := p.NewBuffer(12)
	b.Write([]byte("old\none\n"))
	b.Write([]byte("two\nthree\n"))
	for cursor, want := range map[string]string{"": "e\ntwo\nthree\n", "eof:-1:lines": "three\n", "eof:-2:lines": "two\nthree\n", "eof:-6:bytes": "three\n", "0": "e\ntwo\nthree\n"} {
		page, err := b.Read(cursor, 32)
		if err != nil || page.Output != want || !page.Truncated || page.NextCursor != 18 {
			t.Fatalf("%s: %+v %v", cursor, page, err)
		}
	}
	page, _ := b.Read("eof:-1:lines", 32)
	if page.Start != 12 || page.Line != 4 {
		t.Fatal(page)
	}
	other := p.NewBuffer(16)
	other.Write([]byte(strings.Repeat("x", 16)))
	third := p.NewBuffer(16)
	third.Write([]byte(strings.Repeat("z", 16)))
	page, _ = b.Read("", 32)
	if page.Output != "" || !page.Truncated {
		t.Fatal("oldest ring was not evicted", page)
	}
	used, limit := p.Stats()
	if used > limit || used != 32 {
		t.Fatal(used, limit)
	}
	p.Clear()
	used, _ = p.Stats()
	if used != 0 {
		t.Fatal("runtime retained allocation after close")
	}
}

func TestPoolReleaseAndClear(t *testing.T) {
	p := NewPool(33)
	check := func(wantBytes, wantRings int) {
		t.Helper()
		used, limit := p.Stats()
		if used != wantBytes || limit != 33 || p.allocated.Len() != wantRings {
			t.Fatalf("pool: %d/%d bytes, %d rings; want %d/33 bytes, %d rings", used, limit, p.allocated.Len(), wantBytes, wantRings)
		}
	}
	a, b, empty := p.NewBuffer(64), p.NewBuffer(8), p.NewBuffer(1)
	empty.Write(nil)
	check(0, 0)
	a.Write([]byte("\x1b[31mred\x1b[0m"))
	b.Write([]byte("b"))
	check(24, 2)
	empty.Release()
	empty.Release()
	a.Release()
	a.Release()
	check(8, 1)
	p.Clear()
	p.Clear()
	check(0, 0)
	p.NewBuffer(16).Write([]byte("new"))
	b.Release()
	a.Release()
	check(16, 1)
	if page, err := b.Read("", 8); err != nil || !page.Truncated || page.Output != "" || page.Start != 1 {
		t.Fatal(page, err)
	}
	if page, err := a.ReadView("", 16, true); err != nil || page.Truncated || page.Output != "red" || !a.Equals("\x1b[31mred\x1b[0m") {
		t.Fatal(page, err)
	}
}

func TestBufferEqualsOriginalBytes(t *testing.T) {
	b := NewPool(8).NewBuffer(4)
	if !b.Equals("") || b.Equals("x") {
		t.Fatal("empty stream mismatch")
	}
	b.Write([]byte("a\x00"))
	b.Write([]byte("\xffb"))
	if !b.Equals("a\x00\xffb") || b.Equals("a\x00\xffc") || b.Equals("a\x00") {
		t.Fatal("expected an exact raw byte match only")
	}
	b.Write([]byte("c"))
	if b.Equals("\x00\xffbc") || b.Equals("a\x00\xffbc") {
		t.Fatal("wrapped stream matched after prefix loss")
	}
}

func TestPoolLeastRecentlyWritten(t *testing.T) {
	p := NewPool(12)
	a, b, c, d := p.NewBuffer(4), p.NewBuffer(4), p.NewBuffer(4), p.NewBuffer(4)
	a.Write([]byte("a"))
	b.Write([]byte("b"))
	c.Write([]byte("c"))
	a.Write([]byte("!")) // Refresh without growing. Reads and empty writes must not refresh b.
	b.Tail(1, 4)
	b.Write(nil)
	d.Write([]byte("d"))
	if !a.Equals("a!") || b.Equals("") || b.Equals("b") || !c.Equals("c") || !d.Equals("d") {
		t.Fatal("expected only b to be evicted")
	}
	b.Write([]byte("B"))
	if b.Tail(1, 4) != "B" || b.Equals("B") || c.Equals("c") || !a.Equals("a!") || !d.Equals("d") {
		t.Fatal("reallocating b should evict c without losing b's truncation state")
	}
}

func TestPoolGrowthReservesOldAndNewRings(t *testing.T) {
	p := NewPool(16384)
	a, b, c, d := p.NewBuffer(8192), p.NewBuffer(4096), p.NewBuffer(4096), p.NewBuffer(4096)
	a.Write([]byte("a"))
	b.Write([]byte("b"))
	c.Write([]byte("c"))
	d.Write([]byte("d"))
	more := strings.Repeat("x", 4096)
	a.Write([]byte(more)) // The old 4096 bytes still count while allocating 8192.
	if !a.Equals("a"+more) || b.Equals("b") || c.Equals("c") || !d.Equals("d") {
		t.Fatal("growth should evict b and c, not the growing writer or d")
	}
	if used, limit := p.Stats(); used != 12288 || limit != 16384 {
		t.Fatal(used, limit)
	}
}

func TestTailCursorAcrossLineCheckpoints(t *testing.T) {
	// A newline exactly at a checkpoint, then several checkpoints with
	// identical counts. Wrap the ring mid-line, dropping earlier checkpoints.
	const step = cleanCheckpointBytes
	raw := strings.Repeat("x\n", step/2) + strings.Repeat("a", step-1) + "\n" +
		strings.Repeat("b", 3*step) + "\n\n\xff界\nlast"
	capacity := len(raw) - step - 7
	b := NewPool(2 * capacity).NewBuffer(capacity)
	b.Write([]byte(raw[:capacity]))
	b.Write([]byte(raw[capacity:]))
	for _, suffix := range []string{"", "\n"} {
		b.Write([]byte(suffix))
		raw += suffix
		base := len(raw) - capacity
		for n := 0; n <= 7; n++ {
			start := len(raw)
			if n > 0 {
				start = base + tailLineStart([]byte(raw[base:]), n)
			}
			line := strings.Count(raw[:start], "\n") + 1
			page, err := b.Read("eof:-"+strconv.Itoa(n)+":lines", capacity)
			if err != nil || page.Start != int64(start) || page.Line != int64(line) || !page.Truncated || page.Output != raw[start:] || page.NextCursor != int64(len(raw)) {
				t.Fatalf("suffix=%q n=%d: start=%d line=%d, want start=%d line=%d; %v", suffix, n, page.Start, page.Line, start, line, err)
			}
		}
	}
}

func TestTailAndPageBoundaries(t *testing.T) {
	b := NewPool(8192).NewBuffer(4096)
	b.Write([]byte("one\ntwo\nthree"))
	if b.Tail(2, 1024) != "two\nthree" || b.Tail(10, 4) != "hree" {
		t.Fatal(b.Tail(2, 1024), b.Tail(10, 4))
	}
	b.Write([]byte("\n界界"))
	if got := b.Tail(10, 4); got != "界" || !utf8.ValidString(got) {
		t.Fatal(got)
	}
	if _, err := b.Read("eof:-6:bytes", 1); err == nil {
		t.Fatal("small UTF-8 page silently failed to advance")
	}
	for _, cursor := range []string{"-1", "1000", "eof:1:lines", "eof:-1:words", "eof:-9223372036854775808:bytes"} {
		if _, err := b.Read(cursor, 16); err == nil {
			t.Fatal("accepted", cursor)
		}
	}
	bad := NewPool(32).NewBuffer(16)
	bad.Write([]byte{0x80, '\n', 'x', '\n'})
	page, _ := bad.Read("", 16)
	if page.Output != "\x80\nx\n" || len(bad.Tail(10, 4)) > 4 {
		t.Fatal(page)
	}
}

func TestReadViewsShareSourceBytesAndPreserveCursors(t *testing.T) {
	for _, tc := range []struct {
		out, err         string
		limit            int
		wantOut, wantErr string
	}{
		{"abcdef", "123456", 5, "abc", "12"},
		{"a", "123456", 5, "a", "1234"},
		{"abcdef", "1", 5, "abcd", "1"},
		{"", "123", 1, "", "1"},
		{"abc", "123", 1, "a", ""},
		{"界", "1234", 4, "", "1234"},
		{"界", "1", 4, "界", "1"},
	} {
		pool := NewPool(128)
		stdout, stderr := pool.NewBuffer(64), pool.NewBuffer(64)
		stdout.Write([]byte(tc.out))
		stderr.Write([]byte(tc.err))
		pages, err := ReadViews(stdout, stderr, "", tc.limit, false)
		if err != nil || pages[0].Output != tc.wantOut || pages[1].Output != tc.wantErr {
			t.Fatalf("%+v: %+v, %v", tc, pages, err)
		}
		for i, stream := range []*Buffer{stdout, stderr} {
			more, err := stream.Read(strconv.FormatInt(pages[i].NextCursor, 10), 64)
			if err != nil || pages[i].Output+more.Output != []string{tc.out, tc.err}[i] {
				t.Fatalf("%+v: %+v, %+v, %v", tc, pages[i], more, err)
			}
		}
	}
	pool := NewPool(128)
	stdout, stderr := pool.NewBuffer(4), pool.NewBuffer(64)
	stdout.Write([]byte("dropped\nlast"))
	stderr.Write([]byte("\x1b[31mred"))
	pages, err := ReadViews(stdout, stderr, "eof:-1:lines", 12, true)
	if err != nil || !pages[0].Truncated || pages[0].Start != 8 || pages[0].Output != "last" || pages[1].Truncated || pages[1].NextCursor != 8 || pages[1].Output != "red" {
		t.Fatal(pages, err)
	}
	if !slices.Equal(pages[0].Parts, []Part{{TextPart, 8, 12, 0, 4}}) || !slices.Equal(pages[1].Parts, []Part{{ANSIPart, 0, 5, 0, 0}, {TextPart, 5, 8, 0, 3}}) || pages[0].Lines != nil || pages[1].Lines != nil {
		t.Fatal(pages)
	}
	single, err := stderr.ReadView("", 8, true)
	if err != nil || !slices.Equal(single.Parts, pages[1].Parts) || len(single.Lines) != 1 || single.Lines[0].Text != "red" {
		t.Fatal(single, err)
	}
}

func TestEOFCursorOvershootReportsOnlyActualRetentionLoss(t *testing.T) {
	for _, tc := range []struct {
		name, text, want string
		capacity         int
		lost             bool
	}{
		{name: "empty", capacity: 32},
		{name: "short", text: "short\n", want: "short\n", capacity: 32},
		{name: "full", text: "short\n", want: "short\n", capacity: 6},
		{name: "unicode", text: "界\n", want: "界\n", capacity: 32},
		{name: "evicted", text: "old\nshort\n", want: "short\n", capacity: 6, lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewPool(64).NewBuffer(tc.capacity)
			b.Write([]byte(tc.text))
			for _, cursor := range []string{"", "0", "eof:-100:bytes", "eof:-100:lines", "eof:-9223372036854775807:bytes"} {
				page, err := b.Read(cursor, 100)
				if err != nil || page.Output != tc.want || page.Truncated != tc.lost || page.Start != int64(len(tc.text)-len(tc.want)) || page.End != int64(len(tc.text)) {
					t.Fatalf("cursor %q: %+v, %v", cursor, page, err)
				}
			}
		})
	}
	// A small page has more output to read, but that is not retention loss.
	b := NewPool(64).NewBuffer(32)
	b.Write([]byte("short\n"))
	page, err := b.Read("eof:-100:bytes", 2)
	if err != nil || page.Output != "sh" || page.NextCursor != 2 || page.Truncated {
		t.Fatal(page, err)
	}
	page, err = b.Read("eof:-6:bytes", 100)
	if err != nil || page.Output != "short\n" || page.Truncated {
		t.Fatal(page, err)
	}
	// Shared-pool eviction can leave a nonempty original stream with no bytes.
	pool := NewPool(16)
	evicted := pool.NewBuffer(8)
	evicted.Write([]byte("short\n"))
	pool.NewBuffer(8).Write([]byte("12345678"))
	pool.NewBuffer(8).Write([]byte("abcdefgh"))
	for _, cursor := range []string{"eof:-100:bytes", "eof:-100:lines"} {
		page, err := evicted.Read(cursor, 100)
		if err != nil || page.Output != "" || !page.Truncated || page.Start != 6 || page.End != 6 {
			t.Fatal(page, err)
		}
	}
}

func TestConcurrentSharedBudget(t *testing.T) {
	p := NewPool(256)
	var wg sync.WaitGroup
	for range 12 {
		b := p.NewBuffer(64)
		wg.Go(func() {
			for range 100 {
				b.Write([]byte("bounded output\n"))
				b.Read("eof:-1:lines", 16)
				b.Tail(10, 16)
				used, limit := p.Stats()
				if used > limit {
					t.Error(used, limit)
				}
			}
		})
	}
	wg.Wait()
	if CallLimit != 64<<20 || SharedLimit != 1<<30 {
		t.Fatal("unexpected defaults")
	}
}

func TestTailSkipsBlankLinesWithoutChangingRawOffsets(t *testing.T) {
	b := NewPool(16384).NewBuffer(8192)
	chunks := []string{"one\n\n", "two  \r", "\n", strings.Repeat(" \t\r\n", 500)}
	raw := strings.Join(chunks, "")
	for _, chunk := range chunks {
		b.Write([]byte(chunk))
	}
	if got := b.Tail(10, 1024); got != "one\n\ntwo  \r\n" {
		t.Fatalf("tail %q", got)
	}
	page, err := b.Read("", 8192)
	if err != nil || page.Output != raw || page.End != int64(len(raw)) {
		t.Fatal(page, err)
	}
	page, err = b.Read("eof:-1:lines", 128)
	if err != nil || page.Output != " \t\r\n" {
		t.Fatal("EOF cursor must keep blank lines", page, err)
	}
	b.Write([]byte("three"))
	if got := b.Tail(1, 1024); got != "three" {
		t.Fatalf("new nonblank line %q", got)
	}
	blank := NewPool(64).NewBuffer(32)
	blank.Write([]byte("\n \t\r\n"))
	if got := blank.Tail(10, 1024); got != "" {
		t.Fatalf("blank output %q", got)
	}
	blank.Write([]byte("lost\n" + strings.Repeat("\n", 40)))
	if got := blank.Tail(10, 1024); got != "" {
		t.Fatalf("evicted meaningful line returned %q", got)
	}
}
