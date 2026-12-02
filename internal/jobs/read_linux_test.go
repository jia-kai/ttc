package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
			if err != nil || page["output"] != "red\nlast\n" || page["start_byte"] != int64(6) || page["next_cursor"] != strconv.Itoa(len(raw)) || page["truncated"] != false {
				t.Fatal(page, err)
			}
			strip := false
			page, err = m.Read(ctx, "owner", id, ReadOptions{Limit: 11, StripANSI: &strip})
			if err != nil || page["output"] != raw[:11] || page["next_cursor"] != "11" || page["truncated"] != false {
				t.Fatal(page, err)
			}
			m.mu.Lock()
			m.jobs[id].view.Status = "completed"
			m.jobs[id].view.RecordError = "disk failed"
			m.mu.Unlock()
			page, err = m.Read(ctx, "owner", id, ReadOptions{Stream: "stderr", Cursor: "eof:-4:bytes", Limit: 64})
			if err != nil || page["output"] != "ngs\n" || page["next_cursor"] != nil || page["truncated"] != false || page["record_error"] != "disk failed" {
				t.Fatal(page, err)
			}
			page, err = m.Read(ctx, "owner", id, ReadOptions{Grep: "first", Limit: 64})
			if err != nil || page["output"] != "first\n" || page["grep_origin"].(GrepOrigin).RecordError != "disk failed" || page["truncated"] != false {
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
	grepID := page["job_id"].(string)
	origin := page["grep_origin"].(GrepOrigin)
	if origin.MatchCount != 4 || origin.StartByte != 0 || origin.EndByte != int64(len(data)) || origin.Truncated || grepID == id {
		t.Fatal(origin)
	}
	if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	var result strings.Builder
	for {
		result.WriteString(page["output"].(string))
		cursor := page["next_cursor"]
		if cursor == nil {
			break
		}
		page, err = m.Read(ctx, "owner", grepID, ReadOptions{Cursor: cursor.(string), Limit: options.Limit, StripANSI: &doNotStrip})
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
