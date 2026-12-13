package capture

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMalformedPrefixDoesNotConsumeFollowingTextOrEscape(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		start int
		want  string
	}{
		{"\xe2\x1b]0;hello\aabc", 3, "abc"},
		{"\xe2ABCD", 1, "ABCD"},
		{"\xf0\x9f\x99\x82\x1b[31mred", 6, "red"},
	} {
		// Cross a checkpoint and split every multibyte token across writes.
		prefix := strings.Repeat("a", cleanCheckpointBytes-1)
		raw := prefix + tc.raw
		cursor := strconv.Itoa(len(prefix) + tc.start)
		b := NewPool(16384).NewBuffer(8192)
		for _, v := range []byte(raw) {
			b.Write([]byte{v})
		}
		page, err := b.ReadView(cursor, 64, true)
		if err != nil || page.Output != tc.want {
			t.Fatalf("memory %q: %+v, %v", tc.raw, page, err)
		}
		f, err := OpenFile(fileFixture(t, raw))
		if err != nil {
			t.Fatal(err)
		}
		file, err := f.ReadView(t.Context(), cursor, 64, true)
		f.Close()
		if err != nil || file.Output != tc.want || !slices.Equal(file.Parts, page.Parts) {
			t.Fatalf("file %q: %+v, %v", tc.raw, file, err)
		}
	}
}

func TestCleanParts(t *testing.T) {
	for _, tc := range []struct {
		raw, output string
		parts       []Part
	}{
		{"世\x1b[31m🙂\x1b[0m\x1b[m\nhi", "世🙂\nhi", []Part{
			{TextPart, 0, 3, 0, 3}, {ANSIPart, 3, 8, 3, 3}, {TextPart, 8, 12, 3, 7},
			{ANSIPart, 12, 19, 7, 7}, {TextPart, 19, 22, 7, 10},
		}},
		{"\x1b]0;a\nb\a", "", []Part{{ANSIPart, 0, 8, 0, 0}}},
		{"ok\nabc\rx\nend", "ok\nxbc\nend", []Part{
			{TextPart, 0, 3, 0, 3}, {OpaquePart, 3, 9, 3, 7}, {TextPart, 9, 12, 7, 10},
		}},
		{"a\bB\n", "B\n", []Part{{OpaquePart, 0, 4, 0, 2}}},
		{"abc\x1b[2K", "", []Part{{OpaquePart, 0, 7, 0, 0}}},
		{"a\xff\xfe\x80b\x00\t", "a?\u0080b\x00\t", []Part{
			{TextPart, 0, 1, 0, 1}, {OpaquePart, 1, 4, 1, 4}, {TextPart, 4, 5, 4, 5},
			{OpaquePart, 5, 6, 5, 6}, {TextPart, 6, 7, 6, 7},
		}},
	} {
		b := NewPool(128).NewBuffer(64)
		b.Write([]byte(tc.raw))
		page, err := b.ReadView("", 64, true)
		if err != nil || page.Output != tc.output || !slices.Equal(page.Parts, tc.parts) {
			t.Errorf("%q: %+v, %v; want %q, %+v", tc.raw, page, err, tc.output, tc.parts)
		}
	}
}

func TestSelectionPartGaps(t *testing.T) {
	const raw = "lost\x1b[31m世---🙂\x1b[0m"
	pool := NewPool(128)
	b, empty := pool.NewBuffer(len(raw)-4), pool.NewBuffer(64)
	b.Write([]byte(raw))
	s, _ := SelectOutput(b, empty, OutputOptions{Bytes: 16})
	want := []Part{{ANSIPart, 4, 9, 0, 0}, {TextPart, 9, 12, 0, 3}, {TextPart, 15, 19, 3, 7}, {ANSIPart, 19, 23, 7, 7}}
	if s.Output != "世🙂" || !slices.Equal(s.Parts, want) {
		t.Fatal(s)
	}
	data, err := json.Marshal(s)
	if err != nil || string(data) != `{"total_bytes":23,"omitted_bytes":7,"lost_prefix_bytes":4,"head_bytes":8,"tail_bytes":8}` {
		t.Fatalf("metadata: %s, %v", data, err)
	}
	off := false
	s, _ = SelectOutput(b, empty, OutputOptions{Bytes: 16, StripANSI: &off})
	if s.Output != raw[4:12]+raw[15:] || !slices.Equal(s.Parts, []Part{{TextPart, 4, 12, 0, 8}, {TextPart, 15, 23, 8, 16}}) {
		t.Fatal(s)
	}
}

func TestCleanPartsAtReplayBoundaries(t *testing.T) {
	b := NewPool(128).NewBuffer(64)
	b.Write([]byte("ab\x1b[31m世\x1b[0m"))
	// Both edges fall inside ANSI sequences. The replay prefix must not
	// appear in the map and a partial suffix must still consume source.
	page, err := b.ReadView("4", 8, true)
	want := []Part{{ANSIPart, 4, 7, 0, 0}, {TextPart, 7, 10, 0, 3}, {ANSIPart, 10, 12, 3, 3}}
	if err != nil || page.Output != "世" || !slices.Equal(page.Parts, want) {
		t.Fatal(page, err)
	}
}

func TestRawPartsAcrossInvalidJoin(t *testing.T) {
	for _, raw := range []string{"a\xff---\xfeb", "a\xf0\x9f---\x99\x82b"} {
		pool := NewPool(128)
		b, empty := pool.NewBuffer(64), pool.NewBuffer(64)
		b.Write([]byte(raw))
		off := false
		s, _ := SelectOutput(b, empty, OutputOptions{Bytes: len(raw) - 3, StripANSI: &off})
		if s.Output != strings.ToValidUTF8(strings.ReplaceAll(raw, "---", ""), "?") || len(s.Parts) != 2 || s.Parts[0].Kind != OpaquePart || s.Parts[1].Kind != OpaquePart || !utf8.ValidString(s.Output[:s.Parts[0].End]) {
			t.Fatal(s)
		}
	}
}

func TestFragmentedPartsStayBounded(t *testing.T) {
	const prefix = "\x1b[0m世"
	raw := strings.Repeat(prefix, maxWindowParts) + "\nend"
	b := NewPool(len(raw) * 2).NewBuffer(len(raw))
	b.Write([]byte(raw))
	page, err := b.ReadView("", len(raw), true)
	if err != nil || page.Output != strings.Repeat("世", maxWindowParts)+"\nend" || len(page.Parts) > maxWindowParts {
		t.Fatalf("%d parts, %d bytes, %v", len(page.Parts), len(page.Output), err)
	}
	last := page.Parts[len(page.Parts)-1]
	if last.Kind != OpaquePart || last.End != len(page.Output) || last.SourceEnd != int64(len(raw)) {
		t.Fatal(last)
	}
}
