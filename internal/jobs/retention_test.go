package jobs

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"ttc/internal/capture"
)

// Check IDs in launch order, independently of the order jobs finish.
func checkJobSequence(t *testing.T) func(string, error) string {
	t.Helper()
	var prefix string
	var next uint64
	return func(id string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		sep := strings.LastIndexByte(id, '-')
		if !strings.HasPrefix(id, "j-") || sep <= len("j-") {
			t.Fatalf("invalid job ID %q", id)
		}
		seq, err := strconv.ParseUint(id[sep+1:], 16, 64)
		if err != nil {
			t.Fatalf("invalid job sequence in %q: %v", id, err)
		}
		if prefix == "" {
			prefix, next = id[:sep], seq
		}
		if id[:sep] != prefix || seq != next {
			t.Fatalf("job ID %q: want runtime prefix %q and sequence %x", id, prefix, next)
		}
		next++
		return id
	}
}

func holdJob(ctx context.Context, _, _ io.Writer) (TaskResult, error) {
	<-ctx.Done()
	return TaskResult{}, ctx.Err()
}

func checkEvicted(t *testing.T, id string, err error) {
	t.Helper()
	if !errors.Is(err, ErrNotFound) || !strings.Contains(strings.ToLower(err.Error()), "evicted") || !strings.Contains(err.Error(), id) {
		t.Fatalf("lookup evicted %s: %v", id, err)
	}
}

func TestCompleteCleanedPreviewAcknowledged(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	launch, err := m.LaunchShell("main", ShellOptions{Command: `printf '\033[31mred\033[0m'`})
	if err != nil {
		t.Fatal(err)
	}
	view, err := launch.Wait(t.Context(), nil)
	if err != nil || view.Stdout != "red" || view.Truncated {
		t.Fatal(view, err)
	}
	m.Acknowledge("main", CompletionReceipt(view.ID, view.Status, view.Truncated, nil))
	m.mu.Lock()
	defer m.mu.Unlock()
	if !launch.j.result.read {
		t.Fatal("complete cleaned preview still unread")
	}
}

func TestSharedJobCapacity(t *testing.T) {
	dir, _ := watchFixture(t, false)
	m := New(t.Context(), nil)
	defer m.Close()
	start := checkJobSequence(t)
	output := capture.OutputOptions{}
	start(launchID(m.LaunchShell("main", ShellOptions{Command: "exec sleep 600", Workdir: dir, Strict: true, Background: true, Output: output})))
	// A process that fails to launch must consume neither a slot nor a sequence number.
	if id, err := launchID(m.LaunchShell("main", ShellOptions{Command: "true", Workdir: dir + "/missing", Strict: true, Background: true, Output: output})); err == nil || id != "" {
		t.Fatalf("launch in nonexistent directory = (%q, %v)", id, err)
	}
	start(launchID(m.StartWatch("main/child_a", dir, "", output, nil)))
	start(launchID(m.LaunchShell("main/child_b", ShellOptions{Command: "exec sleep 600", Workdir: dir, Strict: true, LSP: true, Output: output})))
	fixture := TaskOptions{Kind: "fixture", Background: true}
	var last string
	for range 29 {
		last = start(m.startTaskID("main/child_a", fixture, holdJob))
	}
	if got := len(m.Live()); got != 32 {
		t.Fatalf("running jobs = %d, want 32", got)
	}
	reject := func(id string, err error) {
		t.Helper()
		if id != "" || !errors.Is(err, ErrCapacity) {
			t.Fatalf("launch at capacity = (%q, %v), want no ID and ErrCapacity", id, err)
		}
	}
	reject(m.startTaskID("main/child_c", fixture, holdJob))
	reject(launchID(m.LaunchShell("main", ShellOptions{Command: "true", Workdir: dir, Strict: true, Background: true, Output: output})))
	reject(launchID(m.StartWatch("main", dir, "", output, nil)))
	reject(launchID(m.LaunchShell("main", ShellOptions{Command: "true", Workdir: dir, Strict: true, LSP: true, Output: output})))
	for _, kind := range []string{"subagent", "btw"} {
		start(m.startTaskID("main/child_b", TaskOptions{Kind: kind, Background: true}, holdJob))
	}
	if _, err := m.Stop("main", last); err != nil {
		t.Fatal(err)
	}
	// Neither the two agents nor the retained cancellation consume the free slot.
	start(m.startTaskID("main", fixture, holdJob))
	reject(m.startTaskID("main", fixture, holdJob))
}

func TestFinishedJobRetention(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir, _ := watchFixture(t, true)
	m := New(ctx, nil)
	defer m.Close()
	start := checkJobSequence(t)
	var finished []string
	acknowledge := func(id string) {
		if err := m.MarkRead("main", map[string]struct{}{id: {}}); err != nil {
			t.Fatal(err)
		}
		finished = append(finished, id)
	}
	finish := func(id string) {
		t.Helper()
		view, err := m.Wait(ctx, "main", id, nil)
		if err != nil || view.Status != "completed" {
			t.Fatalf("wait for %s: status %q, error %v", id, view.Status, err)
		}
		acknowledge(id)
	}
	stop := func(id string) {
		t.Helper()
		view, err := m.Stop("main", id)
		if err != nil || view.Status != "cancelled" {
			t.Fatalf("stop %s: status %q, error %v", id, view.Status, err)
		}
		acknowledge(id)
	}
	task := func(kind string) {
		t.Helper()
		finish(start(m.startTaskID("main/child_a", TaskOptions{Kind: kind, Background: true}, func(context.Context, io.Writer, io.Writer) (TaskResult, error) {
			return TaskResult{}, nil
		})))
	}
	// The oldest launch stays live until after the first eviction.
	live := start(m.startTaskID("main", TaskOptions{Kind: "fixture", Background: true}, holdJob))
	output := capture.OutputOptions{}
	source := start(launchID(m.LaunchShell("main", ShellOptions{Command: "echo match; echo diagnostic >&2", Workdir: dir, Strict: true, Background: true, Output: output})))
	finish(source)
	stop(start(launchID(m.LaunchShell("main/child_b", ShellOptions{Command: "exec sleep 600", Workdir: dir, Strict: true, LSP: true, Output: output}))))
	finish(start(launchID(m.StartWatch("main", dir, "", output, nil))))
	task("subagent")
	task("btw")
	for len(finished) < 64 {
		task("fixture")
	}
	checkWindow := func() {
		t.Helper()
		for _, id := range finished[:len(finished)-64] {
			_, err := m.View("main", id)
			checkEvicted(t, id, err)
		}
		for _, id := range finished[len(finished)-64:] {
			if _, err := m.View("main", id); err != nil {
				t.Fatalf("missing retained job %s: %v", id, err)
			}
		}
	}
	checkWindow()
	const reader = "main/reader"
	m.AddReadGrants(reader, []string{source, live})
	// A second delivery may commit after the source metadata expires.
	pending := []string{source}
	if err := m.ValidateReadGrants("main", pending); err != nil {
		t.Fatal(err)
	}
	// Publishing the grep must evict its own source, not invalidate the result.
	page, err := m.Read(ctx, reader, source, ReadOptions{Limit: 100, Grep: "match"})
	if err != nil || page.Output != "match\n" {
		t.Fatalf("grep: %+v, %v", page, err)
	}
	// The reader controls its own grep result even though the source was granted.
	m.Acknowledge(reader, page.Receipt())
	finished = append(finished, start(page.JobID, nil))
	checkWindow()
	checkEvicted(t, source, m.ValidateReadGrants("main", []string{source}))
	const late = "main/late"
	if _, err := m.Read(ctx, late, source, ReadOptions{Limit: 100}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read before delivery: %v", err)
	}
	m.AddReadGrants(late, pending)
	for _, actor := range []string{"main", reader, late} {
		page, err := m.Read(ctx, actor, source, ReadOptions{Stream: "both", Limit: 100})
		if err != nil || page.Stdout.Output != "match\n" || page.Stderr.Output != "diagnostic\n" {
			t.Fatalf("%s read after metadata eviction: %+v, %v", actor, page, err)
		}
	}
	m.ClearReadGrants(late)
	if _, err := m.Read(ctx, late, source, ReadOptions{Limit: 100}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read after grant revocation: %v", err)
	}
	if _, err := m.Read(ctx, reader, live, ReadOptions{Limit: 100}); err != nil {
		t.Fatalf("lost live grant: %v", err)
	}
	stop(live)
	checkWindow()
	for range 64 {
		task("fixture")
	}
	checkWindow()
	grep, err := m.Read(ctx, reader, source, ReadOptions{Grep: "match", Limit: 100})
	if err != nil || grep.Output != "match\n" || grep.GrepOrigin == nil || grep.GrepOrigin.SourceJobID != source {
		t.Fatalf("granted grep after metadata eviction: %+v, %v", grep, err)
	}
}

func TestUnreadOverflowRetainedChildren(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	const a, b = "main/child_a", "main/child_b"
	finish := func(owner string) string {
		t.Helper()
		c, err := m.createVirtual(t.Context(), owner, "fixture", func(context.Context, *job) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return c.id
	}
	firstA, firstB := finish(a), finish(b)
	for range recentCompletions + 32 {
		finish(a)
	}
	for range 2 {
		checks := 0
		ids := m.UnreadOverflow("main", 1, func(string) bool {
			checks++
			return true
		}, func() []*Receipt {
			t.Fatal("decoded notices with no eligible overflow")
			return nil
		})
		if len(ids) != 0 || checks > 2 {
			t.Fatalf("retained children: ids %v, %d retention checks for two owners", ids, checks)
		}
	}
	if ids := m.UnreadOverflow("main", 1, func(owner string) bool { return owner == a }, nil); len(ids) != 1 || ids[0] != firstB {
		t.Fatalf("after closing b: got %v, want [%s]", ids, firstB)
	}
	if ids := m.UnreadOverflow(a, 1, nil, nil); len(ids) != 1 || ids[0] != firstA {
		t.Fatalf("child a: got %v, want [%s]", ids, firstA)
	}
}

func TestFinishedJobRetentionDelayedAcknowledgement(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	start := checkJobSequence(t)
	finish := func() string {
		t.Helper()
		id := start(m.startTaskID("main", TaskOptions{Kind: "fixture", Background: true}, func(_ context.Context, stdout, stderr io.Writer) (TaskResult, error) {
			if _, err := io.WriteString(stderr, "diagnostic"); err != nil {
				return TaskResult{}, err
			}
			_, err := io.WriteString(stdout, "result")
			return TaskResult{}, err
		}))
		if _, err := m.Wait(t.Context(), "main", id, nil); err != nil {
			t.Fatal(err)
		}
		return id
	}
	unread, delayed, early := finish(), finish(), finish()
	if err := m.MarkRead("main", map[string]struct{}{early: {}}); err != nil {
		t.Fatal(err)
	}
	// Even unread completions advance the window, and unread older jobs
	// must not block eviction of a later acknowledged one.
	for range 64 {
		finish()
	}
	_, err := m.View("main", early)
	checkEvicted(t, early, err)
	// A grant permits a read but only the owner can release this job here.
	const reader = "main/reader"
	m.AddReadGrants(reader, []string{delayed})
	partial, err := m.Read(t.Context(), reader, delayed, ReadOptions{Stream: "stderr", Limit: 1})
	if err != nil || partial.NextCursor == nil {
		t.Fatalf("partial read: %+v, %v", partial, err)
	}
	m.Acknowledge(reader, partial.Receipt())
	page, err := m.Read(t.Context(), "main", delayed, ReadOptions{Limit: 100})
	if err != nil || page.Output != "result" {
		t.Fatalf("delayed read: %+v, %v", page, err)
	}
	if _, err := m.View("main", delayed); err != nil {
		t.Fatalf("lost job before read acknowledgement: %v", err)
	}
	m.Acknowledge("main", page.Receipt())
	_, err = m.View("main", delayed)
	checkEvicted(t, delayed, err)
	if _, err := m.View("main", unread); err != nil {
		t.Fatalf("lost unread job: %v", err)
	}

	// Only canonical IDs actually issued in this runtime can be evicted.
	other := New(t.Context(), nil)
	defer other.Close()
	if m.prefix == other.prefix {
		t.Fatalf("two runtimes share prefix %q", m.prefix)
	}
	for _, id := range []string{other.prefix + "3", m.prefix + "03", m.prefix + "0", m.prefix + "ff"} {
		if _, err := m.View("main", id); !errors.Is(err, ErrNotFound) || strings.Contains(err.Error(), "evicted") {
			t.Errorf("unissued ID %q: want unknown, got %v", id, err)
		}
	}
}
