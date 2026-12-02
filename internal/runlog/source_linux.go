package runlog

import (
	"errors"
	"os"
	"sync"

	"ttc/internal/prompts"
)

// Source tracks the identity and greatest observed size of one append-only
// stream. Its zero value is ready to use and must not be copied after first use.
// Source can be shared by observers and readers; it retains no file descriptor.
type Source struct {
	mu   sync.Mutex
	last os.FileInfo
}

// Open opens the stream as a regular file and rejects replacement or shrinkage
// since the last successful open. The caller owns the descriptor; the size is
// its observed EOF in bytes.
func (s *Source) Open(path string) (*os.File, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, info, err := openRegular(path)
	if err != nil {
		return nil, 0, err
	}
	if s.last != nil {
		switch {
		case !os.SameFile(s.last, info):
			err = errors.New(prompts.RunLogReplaced)
		case info.Size() < s.last.Size():
			err = errors.New(prompts.RunLogTruncated)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, 0, &os.PathError{Op: "snapshot", Path: path, Err: err}
	}
	s.last = info
	return f, info.Size(), nil
}
