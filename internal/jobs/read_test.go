package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"ttc/internal/capture"
)

func recordedReadFixture(t *testing.T, m *Manager, kind, status, stdout, stderr string) (id, dir string) {
	t.Helper()
	dir = t.TempDir()
	for name, raw := range map[string]string{"stdout": stdout, "stderr": stderr} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	id = "source"
	done := make(chan struct{})
	close(done)
	// Tiny, unrelated ring contents prove neither regular reads nor grep rely on
	// the live capture/observer having copied the record.
	ring := m.pool.NewBuffer(4)
	_, _ = ring.Write([]byte("evicted"))
	m.jobs[id] = &job{view: Snapshot{ID: id, Kind: kind, Owner: "owner", Status: status, RecordDir: dir}, recordLogs: new(recordLogs), ctx: context.Background(), cancel: func() {}, done: done, published: done, stdout: ring, stderr: ring}
	return id, dir
}

func TestRecordedReadBothTailAndContinuation(t *testing.T) {
	ctx := context.Background()
	m := New(ctx, nil)
	defer m.Close()
	id, _ := recordedReadFixture(t, m, "watch", "running", "old\na\n", "before\n\x1b[31mxyz\n")
	for _, lines := range []int{0, 1, 5} {
		for _, stream := range []string{"stdout", "stderr"} {
			page, err := m.Read(ctx, "owner", id, ReadOptions{Stream: stream, TailLines: &lines, Limit: 32})
			if err != nil {
				t.Fatal(err)
			}
			want, err := m.Read(ctx, "owner", id, ReadOptions{Stream: stream, Cursor: "eof:-" + strconv.Itoa(lines) + ":lines", Limit: 32})
			if err != nil || !reflect.DeepEqual(page, want) {
				t.Fatal(page, want, err)
			}
		}
	}
	options := ReadOptions{Stream: "both", Limit: 9, TailLines: new(1)}
	if _, err := m.Read(ctx, "other", id, options); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	m.AddReadGrants("other", []string{id})
	page, err := m.Read(ctx, "other", id, options)
	if err != nil || page.ReadPage != nil || page.Stdout == nil || page.Stderr == nil {
		t.Fatal(page, err)
	}
	wantParts := []capture.Part{
		{Kind: capture.ANSIPart, SourceStart: 7, SourceEnd: 12},
		{Kind: capture.TextPart, SourceStart: 12, SourceEnd: 14, End: 2},
	}
	if !reflect.DeepEqual(page.Stderr.Parts, wantParts) {
		t.Fatalf("stderr mapping: %+v", page.Stderr.Parts)
	}
	data, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"job_id": id, "kind": "watch", "status": "running", "stream": "both",
		"stdout": map[string]any{"start_byte": 4.0, "output": "a\n", "next_cursor": 6.0, "total_bytes": 6.0, "has_more": false, "truncated": false},
		"stderr": map[string]any{"start_byte": 7.0, "output": "xy", "next_cursor": 14.0, "total_bytes": 16.0, "has_more": true, "truncated": false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected read JSON: %s", data)
	}
	more, err := m.Read(ctx, "other", id, ReadOptions{Stream: "stderr", Cursor: strconv.FormatInt(*page.Stderr.NextCursor, 10), Limit: 9})
	if err != nil || more.Output != "z\n" || more.NextCursor == nil || *more.NextCursor != 16 || more.HasMore {
		t.Fatal(more, err)
	}
	options.TailLines = new(0)
	page, err = m.Read(ctx, "other", id, options)
	if err != nil || page.Stdout.NextCursor == nil || *page.Stdout.NextCursor != 6 || page.Stderr.NextCursor == nil || *page.Stderr.NextCursor != 16 {
		t.Fatal(page, err)
	}
}

func TestRecordedReadUsesFileAndReadGrants(t *testing.T) {
	for _, kind := range []string{"watch", "shell"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			m := New(ctx, nil)
			defer m.Close()
			raw := "first\n\x1b[31mred\x1b[0m\nlast\n"
			id, dir := recordedReadFixture(t, m, kind, "running", raw, "warnings\n")
			if _, err := m.Read(ctx, "other", id, ReadOptions{Limit: 8}); !errors.Is(err, ErrNotFound) {
				t.Fatal("unauthorized read", err)
			}
			m.AddReadGrants("other", []string{id})
			page, err := m.Read(ctx, "other", id, ReadOptions{Cursor: "eof:-2:lines", Limit: len(raw)})
			if err != nil || page.Output != "red\nlast\n" || page.StartByte != 6 || page.NextCursor == nil || *page.NextCursor != int64(len(raw)) || page.Truncated {
				t.Fatal(page, err)
			}
			strip := false
			page, err = m.Read(ctx, "owner", id, ReadOptions{Limit: 11, StripANSI: &strip})
			if err != nil || page.Output != raw[:11] || page.NextCursor == nil || *page.NextCursor != 11 || page.Truncated {
				t.Fatal(page, err)
			}
			m.mu.Lock()
			m.jobs[id].view.Status = "completed"
			m.jobs[id].view.RecordError = "disk failed"
			m.mu.Unlock()
			page, err = m.Read(ctx, "owner", id, ReadOptions{Stream: "stderr", Cursor: "eof:-4:bytes", Limit: 64})
			if err != nil || page.Output != "ngs\n" || page.NextCursor != nil || page.Truncated || page.RecordError != "disk failed" {
				t.Fatal(page, err)
			}
			page, err = m.Read(ctx, "owner", id, ReadOptions{Grep: "first", Limit: 64})
			if err != nil || page.Output != "first\n" || page.GrepOrigin.RecordError != "disk failed" || page.Truncated {
				t.Fatal(page, err)
			}
			if err := os.Remove(filepath.Join(dir, "stderr")); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Read(ctx, "owner", id, ReadOptions{Stream: "stderr", Limit: 64}); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("expected missing file error", err)
			}
		})
	}
}

func TestRecordedGrepWholeRawFileAndVirtualPagination(t *testing.T) {
	ctx := context.Background()
	m := New(ctx, nil)
	defer m.Close()
	long := "open" + strings.Repeat("x", 2*grepChunkBytes) + "close\n"
	match := "\x1b[31mword\x1b[0m\n"
	data := "old\n" + strings.Repeat("new\n", grepChunkBytes) + long + match + "last"
	id, dir := recordedReadFixture(t, m, "watch", "running", data, "")
	doNotStrip := false
	options := ReadOptions{Grep: "^old$|^open.*close$|\\x1b\\[31m|^last$", Limit: 4096, StripANSI: &doNotStrip}
	page, err := m.Read(ctx, "owner", id, options)
	if err != nil {
		t.Fatal(err)
	}
	grepID := page.JobID
	origin := page.GrepOrigin
	if origin.MatchCount != 4 || origin.StartByte != 0 || origin.EndByte != int64(len(data)) || origin.Truncated || grepID == id {
		t.Fatal(origin)
	}
	if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	var result strings.Builder
	for {
		result.WriteString(page.Output)
		cursor := page.NextCursor
		if cursor == nil {
			break
		}
		page, err = m.Read(ctx, "owner", grepID, ReadOptions{Cursor: strconv.FormatInt(*cursor, 10), Limit: options.Limit, StripANSI: &doNotStrip})
		if err != nil {
			t.Fatal(err)
		}
	}
	if want := "old\n" + long + match + "last"; result.String() != want {
		t.Fatalf("got %d bytes, want %d", result.Len(), len(want))
	}
}

func TestFileGrepExcludesAppendsAfterSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout")
	if err := os.WriteFile(path, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := capture.OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	appendTo, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appendTo.WriteString("\nsecond\n"); err != nil {
		t.Fatal(err)
	}
	if err := appendTo.Close(); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	count, err := scanFileGrep(context.Background(), file, regexp.MustCompile("^first$|^second$"), &out)
	if err != nil || count != 1 || out.String() != "first" {
		t.Fatal(count, out.String(), err)
	}
}
