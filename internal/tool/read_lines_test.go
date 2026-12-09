package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func intp(v int) *int { return &v }

func TestLineSpecSpans(t *testing.T) {
	tests := []struct {
		name string
		spec lineSpec
		want lineSpan
	}{
		{"start defaults to 200", lineSpec{Start: intp(7)}, lineSpan{7, 206}},
		{"end starts at one", lineSpec{End: intp(5)}, lineSpan{1, 5}},
		{"count starts at one", lineSpec{Count: intp(3)}, lineSpan{1, 3}},
		{"start and count", lineSpec{Start: intp(4), Count: intp(3)}, lineSpan{4, 6}},
		{"start and end", lineSpec{Start: intp(4), End: intp(6)}, lineSpan{4, 6}},
		{"consistent all three", lineSpec{Start: intp(4), End: intp(6), Count: intp(3)}, lineSpan{4, 6}},
		{"end and count", lineSpec{End: intp(8), Count: intp(3)}, lineSpan{6, 8}},
		{"max start defaults safely", lineSpec{Start: intp(int(^uint(0) >> 1))}, lineSpan{int(^uint(0) >> 1), int(^uint(0) >> 1)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.spec.span()
			if err != nil || got != tt.want {
				t.Fatalf("span() = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestLineSpecRejectsInvalidSpecs(t *testing.T) {
	max := int(^uint(0) >> 1)
	tests := []struct {
		name string
		spec lineSpec
	}{
		{"empty", lineSpec{}},
		{"zero start", lineSpec{Start: intp(0)}},
		{"zero end", lineSpec{End: intp(0)}},
		{"zero count", lineSpec{Count: intp(0)}},
		{"reversed", lineSpec{Start: intp(4), End: intp(3)}},
		{"inconsistent all three", lineSpec{Start: intp(4), End: intp(7), Count: intp(3)}},
		{"end before count start", lineSpec{End: intp(2), Count: intp(3)}},
		{"overflow", lineSpec{Start: intp(max), Count: intp(2)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := tt.spec.span(); err == nil {
				t.Fatalf("span() = %+v; want error", got)
			}
		})
	}
}

func TestLineSpansRejectPaginationAndInvalidList(t *testing.T) {
	for _, args := range []readArgs{
		{Lines: []lineSpec{}},
		{Lines: make([]lineSpec, maxLineSpecs+1)},
		{Lines: []lineSpec{{Start: intp(1)}}, Offset: intp(1)},
		{Lines: []lineSpec{{Start: intp(1)}}, Limit: intp(1)},
	} {
		if _, err := args.lineSpans(); err == nil {
			t.Fatalf("lineSpans accepted %+v", args)
		}
	}
}

func TestReadTextSpansKeepsRegistryOrderAndOverlap(t *testing.T) {
	spans := []lineSpan{{3, 4}, {1, 2}, {2, 3}}
	value, err := readTextSpans(context.Background(), bufio.NewReader(strings.NewReader("one\ntwo\nthree\nfour\n")), "sample.txt", spans)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Excerpts  []lineExcerpt `json:"excerpts"`
		Truncated bool          `json:"truncated"`
	}
	data, _ := json.Marshal(value)
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := []lineExcerpt{{StartLine: 3, Content: "three\nfour\n"}, {StartLine: 1, Content: "one\ntwo\n"}, {StartLine: 2, Content: "two\nthree\n"}}
	if len(got.Excerpts) != len(want) || got.Truncated {
		t.Fatalf("result = %s", data)
	}
	for i := range want {
		if got.Excerpts[i].StartLine != want[i].StartLine || got.Excerpts[i].Content != want[i].Content || got.Excerpts[i].NextOffset != nil {
			t.Fatalf("excerpt %d = %+v; want %+v", i, got.Excerpts[i], want[i])
		}
	}
}

func TestReadTextSpansEOFAndLineLimitContinuation(t *testing.T) {
	t.Run("range past EOF", func(t *testing.T) {
		value, err := readTextSpans(context.Background(), bufio.NewReader(strings.NewReader("a\nb\n")), "x", []lineSpan{{4, 5}})
		if err != nil {
			t.Fatal(err)
		}
		got := value.(map[string]any)["excerpts"].([]lineExcerpt)[0]
		if got.Content != "" || got.NextOffset != nil {
			t.Fatalf("excerpt = %+v", got)
		}
	})
	t.Run("ends at EOF", func(t *testing.T) {
		value, err := readTextSpans(context.Background(), bufio.NewReader(strings.NewReader("a\nb")), "x", []lineSpan{{1, 3}})
		if err != nil {
			t.Fatal(err)
		}
		got := value.(map[string]any)["excerpts"].([]lineExcerpt)[0]
		if got.Content != "a\nb" || got.NextOffset != nil {
			t.Fatalf("excerpt = %+v", got)
		}
	})
	t.Run("2000 line cap", func(t *testing.T) {
		value, err := readTextSpans(context.Background(), bufio.NewReader(strings.NewReader(strings.Repeat("x\n", maxReadLines+1))), "x", []lineSpan{{1, maxReadLines + 1}})
		if err != nil {
			t.Fatal(err)
		}
		got := value.(map[string]any)["excerpts"].([]lineExcerpt)[0]
		if strings.Count(got.Content, "\n") != maxReadLines || got.NextOffset == nil || *got.NextOffset != maxReadLines+1 {
			t.Fatalf("got %d lines, continuation %v", strings.Count(got.Content, "\n"), got.NextOffset)
		}
	})
}

func TestReadTextSpansSharedByteLimitContinuesEachExcerpt(t *testing.T) {
	// Disjoint ranges ensure output bytes are charged once per excerpt and the
	// global budget stops the later requested range at the first omitted line.
	first := strings.Repeat("a", maxReadBytes-3) + "\n"
	text := first + "b\nc\n"
	value, err := readTextSpans(context.Background(), bufio.NewReader(strings.NewReader(text)), "x", []lineSpan{{1, 1}, {2, 3}})
	if err != nil {
		t.Fatal(err)
	}
	got := value.(map[string]any)["excerpts"].([]lineExcerpt)
	if len(got) != 2 || got[0].Content != first || got[1].Content != "b\n" || got[1].NextOffset == nil || *got[1].NextOffset != 3 {
		t.Fatalf("excerpts = first %d bytes, second %q next %v", len(got[0].Content), got[1].Content, got[1].NextOffset)
	}
}

func TestReadLinesRegistryBehaviorAndRejections(t *testing.T) {
	r, w, x, req := toolFixture(t)
	path := filepath.Join(w.Root, "lines.txt")
	if err := os.WriteFile(path, []byte("a\nb\nc\nd\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := invoke(t, r, w, x, req, "read", `{"path":"lines.txt","lines":[{"start":3,"count":2},{"end":2}]}`)
	ok(t, rec)
	var got struct {
		Excerpts []lineExcerpt `json:"excerpts"`
	}
	if err := json.Unmarshal(rec.Result, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Excerpts) != 2 || got.Excerpts[0].StartLine != 3 || got.Excerpts[0].Content != "c\nd\n" || got.Excerpts[1].StartLine != 1 || got.Excerpts[1].Content != "a\nb\n" {
		t.Fatalf("excerpts = %+v", got.Excerpts)
	}
	for _, args := range []string{
		`{"path":"lines.txt","offset":1,"lines":[{"start":1}]}`,
		`{"path":"lines.txt","lines":[{"start":3,"end":5,"count":2}]}`,
	} {
		var result struct {
			OK bool `json:"ok"`
		}
		rec = invoke(t, r, w, x, req, "read", args)
		_ = json.Unmarshal(rec.Result, &result)
		if result.OK {
			t.Errorf("read accepted %s", args)
		}
	}
	if err := os.Mkdir(filepath.Join(w.Root, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	rec = invoke(t, r, w, x, req, "read", `{"path":"dir","lines":[{"start":1}]}`)
	var result struct {
		OK bool `json:"ok"`
	}
	_ = json.Unmarshal(rec.Result, &result)
	if result.OK {
		t.Fatal("read accepted a directory for line specs")
	}
	if err := os.WriteFile(filepath.Join(w.Root, "binary.bin"), []byte{0, 1, 2}, 0600); err != nil {
		t.Fatal(err)
	}
	rec = invoke(t, r, w, x, req, "read", `{"path":"binary.bin","lines":[{"start":1}]}`)
	_ = json.Unmarshal(rec.Result, &result)
	if result.OK {
		t.Fatal("read accepted binary content for line specs")
	}
	// A recognized but malformed binary signature must be classified before
	// UTF-8 line validation and produce the explicit text-only rejection.
	if err := os.WriteFile(filepath.Join(w.Root, "bad.png"), []byte("\x89PNG\r\n\x1a\nmalformed"), 0600); err != nil {
		t.Fatal(err)
	}
	rec = invoke(t, r, w, x, req, "read", `{"path":"bad.png","lines":[{"start":1}]}`)
	if !strings.Contains(string(rec.Result), `"ok":false`) || !strings.Contains(string(rec.Result), `"message":"lines is only supported for UTF-8 text files"`) {
		t.Fatalf("malformed recognized binary did not get text-only error: %s", rec.Result)
	}
	// Preserve the existing line-oriented offset/limit contract.
	rec = invoke(t, r, w, x, req, "read", `{"path":"lines.txt","offset":2,"limit":1}`)
	ok(t, rec)
	var legacy struct {
		Content string `json:"content"`
		Start   int    `json:"start_line"`
		Next    int    `json:"next_offset"`
	}
	if err := json.Unmarshal(rec.Result, &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Content != "b\n" || legacy.Start != 2 || legacy.Next != 3 {
		t.Fatalf("legacy page = %+v (%s)", legacy, rec.Result)
	}
}

func TestReadLinesObservationAllowsFullRewriteAfterOtherActorWrite(t *testing.T) {
	r, w, main, req := toolFixture(t)
	child := main
	child.Actor = "main/child"
	ok(t, invoke(t, r, w, main, req, "write", `{"path":"shared","content":"one\ntwo\nthree\nfour\n"}`))
	ok(t, invoke(t, r, w, child, req, "edit", `{"path":"shared","old_text":"two","new_text":"changed"}`))
	ok(t, invoke(t, r, w, main, req, "read", `{"path":"shared","lines":[{"start":1,"end":1},{"start":4,"end":4}]}`))
	// A successful selected-range read observes the complete file snapshot,
	// qualifying the reader for a full rewrite after another actor's change.
	ok(t, invoke(t, r, w, main, req, "write", `{"path":"shared","content":"rewritten\n"}`))
}
