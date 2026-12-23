package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ttc/internal/capture"
)

const contentTestLimit = 256 << 10

// Two fresh half-pool writes displace every previous entry, even a single
// file reference. Keep the first allocation resident during the second write.
func fillContentPool(t *testing.T, m *Manager) {
	t.Helper()
	data := make([]byte, contentTestLimit/2)
	for range 2 {
		b := m.pool.NewBuffer(len(data))
		defer b.Release()
		if _, err := b.Write(data); err != nil {
			t.Fatal(err)
		}
	}
}

func checkContentLost(t *testing.T, m *Manager, actor, id string) {
	t.Helper()
	for _, pattern := range []string{"", "needle"} {
		_, err := m.Read(t.Context(), actor, id, ReadOptions{Limit: 64, Grep: pattern})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("read %s by %s after content eviction (grep %q): %v", id, actor, pattern, err)
		}
		if actor == "main" {
			checkEvicted(t, id, err)
			if strings.Contains(err.Error(), "job_read") {
				t.Fatal("retry suggested after cache miss", err)
			}
		} else if err != ErrNotFound {
			t.Fatal("child learned an inaccessible job existed", err)
		}
	}
}

func TestContentReadTouchesLRU(t *testing.T) {
	for _, tc := range []struct{ name, pattern string }{{"page", ""}, {"grep", "needle"}} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(t.Context(), nil)
			defer m.Close()
			m.pool = capture.NewPool(contentTestLimit)
			text := "needle\n" + strings.Repeat("x", 80<<10)
			first := grepFixture(t, m, "main", text)
			const reader = "main/reader"
			m.AddReadGrants(reader, []string{first})
			expireLaunch(t, m, first)
			second := grepFixture(t, m, "main", text)
			page, err := m.Read(t.Context(), reader, first, ReadOptions{Grep: tc.pattern, Limit: 7})
			if err != nil || page.Output != "needle\n" {
				t.Fatalf("touch expired job: %+v, %v", page, err)
			}
			// The two 80 KiB captures fit, but a half-pool write forces one out.
			// The newer, still-listed job should go first, not the one just read.
			grepFixture(t, m, "main", strings.Repeat("z", contentTestLimit/2))
			if _, err := m.View("main", second); err != nil {
				t.Fatal(err)
			}
			page, err = m.Read(t.Context(), "main", second, ReadOptions{Limit: 7})
			if err != nil || !page.Truncated || page.Output != "" || page.TotalBytes != int64(len(text)) || page.HasMore || page.NextCursor != nil {
				t.Fatalf("listed job with evicted bytes: %+v, %v", page, err)
			}
			// Losing metadata must not resurrect an already lost stream as empty.
			expireLaunch(t, m, second)
			checkContentLost(t, m, "main", second)
			page, err = m.Read(t.Context(), "main", first, ReadOptions{Cursor: "7", Limit: 3})
			if err != nil || page.Output != "xxx" {
				t.Fatalf("lost recently read content: %+v, %v", page, err)
			}
			fillContentPool(t, m)
			checkContentLost(t, m, "main", first)
			checkContentLost(t, m, reader, first)
		})
	}
}

func TestContentRecordedShell(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "record")
	// Check after both cache eviction and manager shutdown.
	t.Cleanup(func() {
		if info, err := os.Stat(filepath.Join(dir, "stdout")); err != nil || info.Size() != 524288+7 {
			t.Errorf("lost user record: %v, %v", info, err)
		}
	})
	m := New(t.Context(), nil)
	defer m.Close()
	m.pool = capture.NewPool(contentTestLimit)
	launch, err := m.LaunchShell("main", ShellOptions{
		Command: `printf 'needle\n'; head -c 524288 /dev/zero; printf diagnostic >&2`,
		Workdir: root, RecordDir: dir, Strict: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := launch.Wait(t.Context(), nil); err != nil || result.Status != "completed" || result.RecordError != "" {
		t.Fatalf("record: status %q, record error %q, wait error %v", result.Status, result.RecordError, err)
	}
	id := launch.ID()
	expireLaunch(t, m, id)
	if used, _ := m.pool.Stats(); used < 2*capture.FileIndexCharge || used >= 16<<10 {
		t.Fatalf("record used %d bytes, want only a file reference", used)
	}
	page, err := m.Read(t.Context(), "main", id, ReadOptions{Stream: "both", Limit: 64})
	if err != nil || !strings.HasPrefix(page.Stdout.Output, "needle\n") || page.Stderr.Output != "diagnostic" {
		t.Fatalf("record after metadata eviction: %+v, %v", page, err)
	}
	fillContentPool(t, m)
	checkContentLost(t, m, "main", id)
}
