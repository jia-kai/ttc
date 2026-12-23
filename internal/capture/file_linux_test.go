package capture

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"ttc/internal/prompts"
)

func fileFixture(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdout")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCursorInsideUTF8(t *testing.T) {
	const raw = "prefix🌍\x80x"
	file, err := OpenFile(fileFixture(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	ring := NewPool(32).NewBuffer(7) // The retained range starts at offset 5.
	_, _ = io.WriteString(ring, raw)
	for name, read := range map[string]func(string, int) (Page, error){
		"ring": ring.Read,
		"file": func(cursor string, limit int) (Page, error) {
			return file.ReadView(t.Context(), cursor, limit, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for offset := 7; offset < 10; offset++ {
				_, err := read(strconv.Itoa(offset), 1)
				if want := fmt.Sprintf(prompts.CaptureUTF8Cursor, offset, 6, 10); err == nil || err.Error() != want {
					t.Fatalf("offset %d: got %v, want %s", offset, err, want)
				}
			}
			for _, cursor := range []string{"eof:-5:bytes", "10"} {
				page, err := read(cursor, 1)
				if err != nil || page.Start != 10 || page.NextCursor != 11 || page.Output != "\x80" {
					t.Fatalf("cursor %s: %+v, %v", cursor, page, err)
				}
			}
		})
	}
}

func TestFilePagesMatchRingWithoutEviction(t *testing.T) {
	for _, suffix := range []string{"", "\n"} {
		raw := "empty\n\n你好A\xff\x1b[31mred\x1b[0m\n" + strings.Repeat("x", fileReadChunk+1) + "\nlast" + suffix
		file, err := OpenFile(fileFixture(t, raw))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = file.Close() })
		ring := NewPool(2 * len(raw)).NewBuffer(len(raw))
		_, _ = io.WriteString(ring, raw)
		cursors := []string{"", "9", "17", "eof:0:bytes", "eof:0:lines", "eof:-3:bytes", "eof:-1:lines", "eof:-2:lines", "eof:-100:lines", "eof:-999999:bytes", "eof:1:bytes", "eof:-2", "eof:-2:runes", "-1", strconv.Itoa(len(raw) + 1)}
		for _, cursor := range cursors {
			for _, limit := range []int{1, 2, 3, 5, 4096, 65536} {
				for _, strip := range []bool{false, true} {
					want, wantErr := ring.ReadView(cursor, limit, strip)
					got, gotErr := file.ReadView(context.Background(), cursor, limit, strip)
					if (wantErr == nil) != (gotErr == nil) || wantErr != nil && wantErr.Error() != gotErr.Error() || got.Output != want.Output || got.NextCursor != want.NextCursor || got.Start != want.Start || got.End != want.End || got.Truncated || !slices.Equal(got.Parts, want.Parts) {
						t.Fatalf("cursor=%q limit=%d strip=%t: got [%d,%d) (%d bytes) %v; want [%d,%d) (%d bytes) %v", cursor, limit, strip, got.Start, got.NextCursor, len(got.Output), gotErr, want.Start, want.NextCursor, len(want.Output), wantErr)
					}
				}
			}
		}
	}
}

func TestReadFileViewsCleanSelectedBytesWithReplay(t *testing.T) {
	stdout, err := OpenFile(fileFixture(t, "\x1b]0;hidden\nmore\x07word"))
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	stderr, err := OpenFile(fileFixture(t, "first\n\xff12345678"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	pages, err := ReadFileViews(t.Context(), stdout, stderr, "eof:-1:lines", 14, true)
	if err != nil || pages[0].Output != "wo" || pages[1].Output != "?123456" || pages[0].NextCursor != 18 || pages[1].NextCursor != 13 ||
		!slices.Equal(pages[0].Parts, []Part{{ANSIPart, 11, 16, 0, 0}, {TextPart, 16, 18, 0, 2}}) ||
		!slices.Equal(pages[1].Parts, []Part{{OpaquePart, 6, 7, 0, 1}, {TextPart, 7, 13, 1, 7}}) {
		t.Fatal(pages, err)
	}
	pages, err = ReadFileViews(t.Context(), stdout, stderr, "eof:-1:lines", 14, false)
	if err != nil || pages[0].Output != "more\x07wo" || pages[1].Output != "\xff123456" ||
		!slices.Equal(pages[0].Parts, []Part{{TextPart, 11, 18, 0, 7}}) ||
		!slices.Equal(pages[1].Parts, []Part{{OpaquePart, 6, 13, 0, 7}}) {
		t.Fatal(pages, err)
	}
}

func TestFileSnapshotIdentityAndEOF(t *testing.T) {
	ctx := context.Background()
	path := fileFixture(t, "one\n")
	var log FileLog
	old, err := log.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	writer, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteString("two\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	current, err := log.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	for f, want := range map[*FileSnapshot]string{old: "one\n", current: "one\ntwo\n"} {
		page, err := f.ReadView(ctx, "", 64, false)
		if err != nil || page.Output != want || page.End != int64(len(want)) {
			t.Fatal(page, err)
		}
	}
	if err := os.Truncate(path, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Open(path); err == nil {
		t.Fatal("accepted log shrink")
	}
	if _, err := current.ReadView(ctx, "", 64, false); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("expected fixed EOF to surface shrink", err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Open(path); err == nil {
		t.Fatal("accepted replaced log")
	}
	page, err := old.ReadView(ctx, "", 64, false)
	if err != nil || page.Output != "one\n" {
		t.Fatal(page, err)
	}
}

func TestFileRejectsSpecialFilesAndReportsMissing(t *testing.T) {
	regular := fileFixture(t, "target")
	dir := filepath.Dir(regular)
	symlink, fifo := filepath.Join(dir, "symlink"), filepath.Join(dir, "fifo")
	if err := os.Symlink(regular, symlink); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{fifo, dir, symlink} {
		if f, err := OpenFile(path); err == nil {
			_ = f.Close()
			t.Fatalf("opened special file %s", path)
		}
	}
	if _, err := OpenFile(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestFileOutputSelectionMatchesFullRing(t *testing.T) {
	ctx := context.Background()
	const out = "\x1b[31m世head\x1b[0m\n" + "middle output\n" + "\x1b[32m尾end\x1b[0m\n"
	const errout = "error\n"
	stdout, err := OpenFile(fileFixture(t, out))
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	stderr, err := OpenFile(fileFixture(t, errout))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	pool := NewPool(1024)
	a, b := pool.NewBuffer(512), pool.NewBuffer(512)
	_, _ = io.WriteString(a, out)
	_, _ = io.WriteString(b, errout)
	for _, mode := range []string{"head", "tail", "head_tail"} {
		for _, budget := range []int{1, 8, 16, 23, 4096} {
			for _, strip := range []bool{false, true} {
				opts := OutputOptions{Mode: mode, Bytes: budget, StripANSI: &strip}
				gotA, gotB := SelectFileOutput(ctx, stdout, stderr, opts)
				wantA, wantB := SelectOutput(a, b, opts)
				if !reflect.DeepEqual(gotA, wantA) || !reflect.DeepEqual(gotB, wantB) {
					t.Fatalf("mode=%s budget=%d strip=%t: got %+v %+v, want %+v %+v", mode, budget, strip, gotA, gotB, wantA, wantB)
				}
			}
		}
	}
	gotA, gotB := SelectFileOutput(ctx, stdout, nil, OutputOptions{Mode: "head", Bytes: 8})
	if gotA.Output != "世" || gotA.HeadBytes != 8 || gotA.TotalBytes != int64(len(out)) || gotA.OmittedBytes != int64(len(out)-8) || !reflect.DeepEqual(gotB, Selection{}) {
		t.Fatal(gotA, gotB)
	}
	if err := stdout.Close(); err != nil {
		t.Fatal(err)
	}
	gotA, _ = SelectFileOutput(ctx, stdout, nil, OutputOptions{})
	if gotA.CleaningError == "" || gotA.OmittedBytes != int64(len(out)) {
		t.Fatal(gotA)
	}
}

func TestFileBoundedCheckpointsRebuildEvictedHistory(t *testing.T) {
	ctx := context.Background()
	span := strings.Repeat("x", 2*fileCheckpoints*cleanCheckpointBytes)
	raw := span + "\x1b]0;hidden\x07ok\x1b]0;" + strings.Repeat("y", MaxCleanReplayBytes) + "\x07" + span + "end"
	f, err := OpenFile(fileFixture(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	read := func(pos, limit int, want string) {
		t.Helper()
		page, err := f.ReadView(ctx, strconv.Itoa(pos), limit, true)
		if err != nil || page.Output != want {
			t.Fatalf("read at %d: got %q, %v; want %q", pos, page.Output, err, want)
		}
	}
	read(len(raw)-3, 3, "end")
	read(len(span)+4, 9, "ok")
	cursor := strconv.Itoa(strings.IndexByte(raw, 'y') + MaxCleanReplayBytes - 1)
	if _, err := f.ReadView(ctx, cursor, 1, true); !errors.Is(err, errCleanReplay) {
		t.Fatalf("evicted long control: %v", err)
	}
	for _, idx := range []*fileIndex{f.log.latest, f.log.older} {
		if idx == nil || cap(idx.ground) > fileCheckpoints || idx.ground[0] == 0 {
			t.Fatalf("expected bounded, rolled checkpoint window: %+v", idx)
		}
	}
	read(MaxCleanReplayBytes+1, 2, "xx")
	read(len(raw)-3, 3, "end")
}

func TestFileSparseCheckpointsBackwardPaging(t *testing.T) {
	// A sparse file gives predictable (all ground) offsets through compaction.
	const size = fileSparseCheckpoints * fileSparseStride
	path := fileFixture(t, "")
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	f, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	seek := func(pos int64) {
		t.Helper()
		got, err := f.groundBefore(t.Context(), pos)
		if err != nil || got != pos-pos%cleanCheckpointBytes {
			t.Fatalf("ground before %d: %d, %v", pos, got, err)
		}
	}
	seek(size)
	latest := f.log.latest
	if latest.stride != 2*fileSparseStride || cap(latest.sparse) != fileSparseCheckpoints {
		t.Fatalf("unexpected sparse stride %d, capacity %d", latest.stride, cap(latest.sparse))
	}
	for _, pos := range []int64{size/2 + 7, size/4 + 1, size/8 - 1, size / 2, 1} {
		seek(pos)
		if start := f.log.older.ground[0]; start != pos-pos%latest.stride {
			t.Fatalf("seek %d rebuilt from %d, want nearest sparse checkpoint", pos, start)
		}
	}
	if latest.indexed != size || f.log.older.sparse != nil {
		t.Fatal("historical seek disturbed or duplicated append index")
	}

	// Include newCleanParser's fixed parameter and payload buffers.
	window := unsafe.Sizeof(*latest) + unsafe.Sizeof(*latest.lexer) + unsafe.Sizeof(*latest.lexer.p) +
		unsafe.Sizeof([32]int{}) + 1 + unsafe.Sizeof([fileCheckpoints]int64{})
	if n := 2*window + unsafe.Sizeof([fileSparseCheckpoints]int64{}); n > FileIndexCharge {
		t.Fatalf("retained index needs %d bytes, charge %d", n, FileIndexCharge)
	}
}

func TestFileExactCleanReplayAndBoundedTail(t *testing.T) {
	ctx := context.Background()
	prefix := strings.Repeat("x", 2*MaxCleanReplayBytes)
	raw := prefix + "\x1b]0;secret" + strings.Repeat("y", MaxCleanReplayBytes+10) + "\x07\x1b[31mword\x1b[0m\n\n "
	file, err := OpenFile(fileFixture(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.ReadView(ctx, strconv.Itoa(len(prefix)+30), 4, true); err != nil {
		t.Fatal(err)
	}
	cursor := strconv.Itoa(len(raw) - 25)
	if _, err := file.ReadView(ctx, cursor, 4, true); !errors.Is(err, errCleanReplay) {
		t.Fatalf("expected explicit long-control replay error, got %v", err)
	}
	page, err := file.ReadView(ctx, cursor, 4, false)
	if err != nil || page.Output != "yyyy" {
		t.Fatal(page, err)
	}
	page, err = file.ReadView(ctx, "eof:-3:bytes", 64, true)
	if err != nil || page.Output != "\n\n " {
		t.Fatal(page, err)
	}
	rawTail, err := file.TailView(ctx, 0, 3, false)
	if err != nil || rawTail != "\n\n " {
		t.Fatal(rawTail, err)
	}
	tail, err := file.TailView(ctx, 1, 14, true)
	if err != nil || tail != "word\n" {
		t.Fatal(tail, err)
	}
}
