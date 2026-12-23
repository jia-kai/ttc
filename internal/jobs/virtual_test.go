package jobs

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestVirtualCancellationBeforeCommit(t *testing.T) {
	for _, kind := range []string{"grep", "list"} {
		t.Run(kind, func(t *testing.T) {
			m := New(t.Context(), nil)
			defer m.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var dir string
			c, err := m.createVirtual(ctx, "main", kind, func(_ context.Context, j *job) error {
				if kind == "grep" {
					j.stdout = m.pool.NewBuffer(1024)
					if _, err := j.stdout.Write([]byte("match")); err != nil {
						return err
					}
				} else {
					dir = t.TempDir()
					j.list = &listSnapshot{dir: dir}
					j.list.refs.Store(1)
				}
				cancel()
				return nil
			})
			if c != nil || !errors.Is(err, context.Canceled) || m.sequence != 0 || len(m.jobs) != 0 {
				t.Fatalf("cancelled result: content=%v error=%v sequence=%d jobs=%d", c, err, m.sequence, len(m.jobs))
			}
			if used, _ := m.pool.Stats(); used != 0 {
				t.Fatalf("leaked %d bytes", used)
			}
			if dir != "" {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("spool not removed: %v", err)
				}
			}
		})
	}
}
