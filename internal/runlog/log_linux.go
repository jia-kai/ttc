// Package runlog stores raw stdout, stderr and completion records independently
// of the command runner's ownership and cancellation policy.
package runlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"ttc/internal/prompts"
)

const (
	// Stdout and Stderr are names of the raw append-only stream files.
	Stdout = "stdout"
	Stderr = "stderr"
	// CompletionFile is the terminal record, published after stream finalization.
	CompletionFile = "completion.json"
	// MetadataLimit caps the on-disk JSON record size in bytes.
	MetadataLimit = 64 << 10
)

// Recorder owns the two raw stream files in an exclusively created directory.
// Each stream has one serial writer; the streams can be written concurrently.
// The caller must join the writers before calling Finish.
type Recorder struct {
	stdout, stderr *stream
}

// Create creates dir (whose parent must already exist) and both raw files with
// private permissions. It never opens or overwrites existing records.
func Create(dir string) (*Recorder, error) {
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	out, err := createStream(dir, Stdout)
	if err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	errout, err := createStream(dir, Stderr)
	if err != nil {
		_ = out.file.Close()
		_ = os.Remove(out.file.Name())
		_ = os.Remove(dir)
		return nil, err
	}
	return &Recorder{stdout: out, stderr: errout}, nil
}

// Writers tees raw bytes to disk and to optional live sinks. A write failure is
// remembered for Finish, not returned to the pipe reader: the process must not
// block on a full pipe merely because one sink failed.
func (r *Recorder) Writers(stdout, stderr io.Writer) (io.Writer, io.Writer) {
	r.stdout.live, r.stderr.live = stdout, stderr
	return r.stdout, r.stderr
}

// Finish syncs and closes both streams and returns recording or live-sink errors.
func (r *Recorder) Finish() error {
	return errors.Join(r.stdout.finish(), r.stderr.finish())
}

type stream struct {
	file    *os.File
	live    io.Writer
	written int64
	fileErr error
	liveErr error
}

func createStream(dir, name string) (*stream, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	return &stream{file: f}, nil
}

func (s *stream) Write(p []byte) (int, error) {
	// Stop writing to a failed file so its contents remain a contiguous prefix
	// of the original stream. Continue draining, including to the live sink.
	if s.fileErr == nil {
		n, err := s.file.Write(p)
		s.written += int64(n)
		s.fileErr = err
	}
	if s.live != nil && s.liveErr == nil {
		n, err := s.live.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		s.liveErr = err
	}
	return len(p), nil
}

func (s *stream) finish() error {
	return errors.Join(s.fileErr, s.checkFile(), s.file.Sync(), s.file.Close(), s.liveErr)
}

func (s *stream) checkFile() error {
	info, err := s.file.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(s.file.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) || current.Size() != s.written {
		return fmt.Errorf(prompts.RunLogChanged, s.file.Name())
	}
	return nil
}

// AtomicJSON syncs a bounded metadata record and publishes it with one rename.
func AtomicJSON(dir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data)+1 > MetadataLimit {
		return errors.New(prompts.RunLogMetadataTooLarge)
	}
	f, err := os.CreateTemp(dir, ".record-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(append(data, '\n'))
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

// OpenRegular opens a record without following a final symlink or blocking on a
// FIFO. The caller owns the returned descriptor.
func OpenRegular(path string) (*os.File, error) {
	f, _, err := openRegular(path)
	return f, err
}

func openRegular(path string) (*os.File, os.FileInfo, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: %s", path, prompts.RunLogNonregularFile)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}
