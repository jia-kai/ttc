package jobs

import (
	"context"
	"errors"
	"testing"
)

func TestJobSequenceExcludesOtherForks(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	// Another generation already consumed 1-f, and a concurrent fork
	// allocates 12 after our second job.
	n := uint64(15)
	m.NextSequence = func() (uint64, error) {
		n++
		if n == 0x12 {
			n++
		}
		return n, nil
	}
	for range recentCompletions + 4 {
		c, err := m.createVirtual(t.Context(), "main", "list", func(_ context.Context, _ *job) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if err := m.MarkRead("main", map[string]struct{}{c.id: {}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"j-10", "j-11", "j-13", "j-14"} {
		_, err := m.View("main", id)
		checkEvicted(t, id, err)
		if _, err := m.View("sub:test", id); err != ErrNotFound {
			t.Fatalf("child learned of root job %s: %v", id, err)
		}
	}
	for _, id := range []string{"j-1", "j-f", "j-12", "j-010", "j-ff"} {
		if _, err := m.View("main", id); err != ErrNotFound {
			t.Fatalf("foreign or malformed job %s: %v", id, err)
		}
	}
}

func TestJobSequenceFailureReleasesLaunch(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	failure := errors.New("allocate failed")
	m.NextSequence = func() (uint64, error) { return 0, failure }
	if _, err := m.StartTask("sub:a", TaskOptions{Kind: "fixture"}, holdJob); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, err := m.LaunchShell("sub:a", ShellOptions{Command: "exec sleep 60"}); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, err := m.createVirtual(t.Context(), "sub:a", "grep", func(_ context.Context, _ *job) error { return nil }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	m.StopOwned("sub:a")
	if m.reserved != 0 || len(m.jobs) != 0 || m.sequence != 0 {
		t.Fatalf("after allocation failure: reserved=%d jobs=%d sequence=%d", m.reserved, len(m.jobs), m.sequence)
	}
}
