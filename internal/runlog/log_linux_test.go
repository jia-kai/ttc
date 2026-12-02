package runlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestRecorder(t *testing.T) (*Recorder, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "record")
	logger, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = logger.stdout.file.Close()
		_ = logger.stderr.file.Close()
	})
	return logger, dir
}

func TestRecorderLogFailureStillDrainsLiveSink(t *testing.T) {
	logger, _ := newTestRecorder(t)
	if err := logger.stdout.file.Close(); err != nil {
		t.Fatal(err)
	}
	var terminal bytes.Buffer
	out, _ := logger.Writers(&terminal, nil)
	for range 3 {
		if n, err := io.WriteString(out, "data"); err != nil || n != 4 {
			t.Fatalf("drain: %d %v", n, err)
		}
	}
	if !errors.Is(logger.stdout.fileErr, os.ErrClosed) {
		t.Fatalf("write failure was not remembered: %v", logger.stdout.fileErr)
	}
	if err := logger.Finish(); !errors.Is(err, os.ErrClosed) || terminal.String() != "datadatadata" {
		t.Fatalf("failed log with live sink: %v %q", err, terminal.String())
	}
}

func TestRecordPrivateAndExclusive(t *testing.T) {
	logger, dir := newTestRecorder(t)
	if _, err := Create(dir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second create: %v", err)
	}
	out, stderr := logger.Writers(nil, nil)
	for _, w := range []io.Writer{out, stderr} {
		if _, err := io.WriteString(w, "raw\x00\x1b[0m"); err != nil {
			t.Fatal(err)
		}
	}
	if err := logger.Finish(); err != nil {
		t.Fatal(err)
	}
	type completion struct {
		ExitCode int `json:"exit_code"`
	}
	want := completion{ExitCode: 7}
	if err := AtomicJSON(dir, CompletionFile, want); err != nil {
		t.Fatal(err)
	}
	// Oversized metadata must not replace an already published result.
	if err := AtomicJSON(dir, CompletionFile, strings.Repeat("x", MetadataLimit)); err == nil {
		t.Fatal("oversized metadata accepted")
	}
	for _, name := range []string{".", Stdout, Stderr, CompletionFile} {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		maxPerm := os.FileMode(0600)
		if name == "." {
			maxPerm = 0700
		}
		if perm := info.Mode().Perm(); perm&^maxPerm != 0 {
			t.Fatalf("%s permissions: %o, want at most %o", name, perm, maxPerm)
		}
		if name == "." {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if name == CompletionFile {
			var got completion
			if err := json.Unmarshal(data, &got); err != nil || got != want {
				t.Fatalf("completion: %q %v", data, err)
			}
		} else if string(data) != "raw\x00\x1b[0m" {
			t.Fatalf("%s transformed: %q", name, data)
		}
	}
}
