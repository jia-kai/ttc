package watchrun

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"ttc/internal/capture"
	"ttc/internal/prompts"
	"ttc/internal/runlog"
)

func liveFixture(t *testing.T) (string, Identity) {
	t.Helper()
	dir := t.TempDir()
	start, _, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	id := Identity{Version: 1, ID: "live", PID: os.Getpid(), Start: start, Boot: strings.TrimSpace(string(boot)), Command: []string{"test"}}
	for _, name := range []string{runlog.Stdout, runlog.Stderr} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, id
}

func requireInotify(t *testing.T, dir string, id Identity) {
	t.Helper()
	w := newEventWaiter(context.Background(), dir, id, id.Boot, observationBackup, true)
	defer w.close()
	if w.inotify < 0 {
		t.Skip("inotify unavailable")
	}
}

func publishCompletion(t *testing.T, dir string, id Identity) {
	t.Helper()
	if err := runlog.AtomicJSON(dir, runlog.CompletionFile, Completion{ID: id.ID, ExitCode: 7, FinishedAt: time.Now().Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("event did not wake observer before polling backup")
		var zero T
		return zero
	}
}

type observeResult struct {
	completion Completion
	err        error
}

// startWaitingObserver returns once the initial scan has reached the wait
// boundary. Changes made after that point must be seen through the event or
// backup path, even when they occur before the observer parks.
func startWaitingObserver(t *testing.T, ctx context.Context, dir string, id Identity, backup time.Duration, events bool) <-chan observeResult {
	t.Helper()
	ready := make(chan struct{}, 1)
	result := make(chan observeResult, 1)
	go func() {
		w := newEventWaiter(ctx, dir, id, id.Boot, backup, events)
		defer w.close()
		c, err := observe(ctx, dir, id, id.Boot, func(ctx context.Context) error {
			select {
			case ready <- struct{}{}:
			default:
			}
			return w.wait(ctx)
		}, new(runlog.Source), new(runlog.Source))
		result <- observeResult{c, err}
	}()
	select {
	case <-ready:
	case v := <-result:
		t.Fatalf("observer exited before reaching wait: %+v %v", v.completion, v.err)
	case <-time.After(2 * time.Second):
		t.Fatal("observer did not reach wait")
	}
	return result
}

func TestObserveSharesLogIdentityWithSnapshots(t *testing.T) {
	dir, id := liveFixture(t)
	var stdout, stderr capture.FileLog
	path := filepath.Join(dir, runlog.Stdout)
	_, err := observe(context.Background(), dir, id, id.Boot, func(context.Context) error {
		// The initial scan already pinned the stream, but capture has not read it.
		if err := os.Rename(path, path+".original"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := stdout.Open(path)
		if f != nil {
			defer f.Close()
		}
		if err == nil || !strings.Contains(err.Error(), prompts.RunLogReplaced) {
			t.Fatalf("snapshot accepted a replacement: %v", err)
		}
		publishCompletion(t, dir, id)
		return nil
	}, stdout.Source(), stderr.Source())
	if err == nil || !strings.Contains(err.Error(), prompts.RunLogReplaced) {
		t.Fatalf("observer accepted a replacement: %v", err)
	}
}

func TestObserveRejectsShrinkageFromSnapshotEOF(t *testing.T) {
	dir, id := liveFixture(t)
	var stdout, stderr capture.FileLog
	path := filepath.Join(dir, runlog.Stdout)
	_, err := observe(context.Background(), dir, id, id.Boot, func(context.Context) error {
		// A reader sees newly appended bytes between observer scans.
		if err := os.WriteFile(path, []byte("append"), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := stdout.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		publishCompletion(t, dir, id)
		return nil
	}, stdout.Source(), stderr.Source())
	if err == nil || !strings.Contains(err.Error(), prompts.RunLogTruncated) {
		t.Fatalf("observer accepted shrinkage: %v", err)
	}
}

func TestObserveLiveEventsMultipleWatchers(t *testing.T) {
	dir, id := liveFixture(t)
	requireInotify(t, dir, id)
	if err := os.WriteFile(filepath.Join(dir, runlog.Stdout), []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const observers = 3
	var results [observers]<-chan observeResult
	var cancelFirst context.CancelFunc
	for i := range observers {
		observerCtx, observerCancel := context.WithCancel(ctx)
		defer observerCancel()
		if i == 0 {
			// Keep one observer independently cancellable while its peers run.
			cancelFirst = observerCancel
		}
		results[i] = startWaitingObserver(t, observerCtx, dir, id, observationBackup, true)
	}
	cancelFirst()
	if err := receive(t, results[0]).err; !errors.Is(err, context.Canceled) {
		t.Fatalf("independent cancellation: %v", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, runlog.Stdout), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("live"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	publishCompletion(t, dir, id)
	for i := 1; i < observers; i++ {
		if got := receive(t, results[i]); got.err != nil || got.completion.ExitCode != 7 {
			t.Fatalf("observe completion: %+v %v", got.completion, got.err)
		}
	}
}

func TestObserveLogsAppearingAfterIdentity(t *testing.T) {
	dir, id := liveFixture(t)
	requireInotify(t, dir, id)
	path := filepath.Join(dir, runlog.Stdout)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := startWaitingObserver(t, ctx, dir, id, observationBackup, true)
	if err := os.WriteFile(path, []byte("appeared"), 0600); err != nil {
		t.Fatal(err)
	}
	publishCompletion(t, dir, id)
	if got := receive(t, result); got.err != nil || got.completion.ExitCode != 7 {
		t.Fatalf("observe completion: %+v %v", got.completion, got.err)
	}
}

func TestObserveLivePidfdDeath(t *testing.T) {
	cmd, dir, id, _ := wrapper(t)
	fd, err := unix.PidfdOpen(id.PID, 0)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Skipf("pidfd unavailable: %v", err)
	}
	_ = unix.Close(fd)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := startWaitingObserver(t, ctx, dir, id, observationBackup, true)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := receive(t, result).err; err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("live wrapper death: %v", err)
	}
}

func TestEventWaiterReadOnlyAndCancellation(t *testing.T) {
	dir, id := liveFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	w := newEventWaiter(ctx, dir, id, id.Boot, observationBackup, true)
	defer w.close()
	// Observation reads must not create an endless cycle of self-wakeups.
	if _, err := readMetadata(filepath.Join(dir, "stdout")); err != nil {
		t.Fatal(err)
	}
	for wakes := 0; ; wakes++ {
		err := w.wait(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			break
		}
		// A signal can interrupt epoll_wait. Permit bounded spurious wakes,
		// but not the continuous readiness caused by watching our own reads.
		if err != nil || wakes >= 8 {
			t.Fatalf("read generated wakeups or cancellation failed: %v", err)
		}
	}
}

func TestObserveCancellationWhileIdle(t *testing.T) {
	dir, id := liveFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := observeFresh(ctx, dir, id)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
		t.Fatalf("idle cancellation: %v after %v", err, time.Since(started))
	}
}

func TestObservePollingFallback(t *testing.T) {
	dir, id := liveFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := startWaitingObserver(t, ctx, dir, id, 80*time.Millisecond, false)
	publishCompletion(t, dir, id)
	if got := receive(t, result); got.err != nil || got.completion.ExitCode != 7 {
		t.Fatalf("observe completion: %+v %v", got.completion, got.err)
	}
}

func TestEventWaiterRejectsReusedPID(t *testing.T) {
	dir, id := liveFixture(t)
	id.Start += "0"
	w := newEventWaiter(context.Background(), dir, id, id.Boot, observationBackup, true)
	defer w.close()
	if w.pidfd >= 0 {
		t.Fatal("pidfd accepted for a different process identity")
	}
}

func TestPidfdReadinessConsumedOnce(t *testing.T) {
	cmd, dir, id, _ := wrapper(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	w := newEventWaiter(ctx, dir, id, id.Boot, observationBackup, true)
	defer w.close()
	if w.pidfd < 0 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Skip("pidfd unavailable")
	}
	// Remove inotify to isolate persistent pidfd readiness.
	w.disable(&w.inotify)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err := w.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if w.pidfd >= 0 {
		t.Fatal("terminal pidfd remained armed")
	}
	cancel()
	if err := w.wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel after death: %v", err)
	}
}

func TestEventDrainOverflowAndIgnored(t *testing.T) {
	// A nonblocking pipe supplies exact kernel event records without relying
	// on host inotify queue limits or changing global sysctls.
	var pipe [2]int
	if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pipe[1])
	w := &eventWaiter{inotify: pipe[0], pidfd: -1}
	defer w.close()
	for _, mask := range []uint32{unix.IN_Q_OVERFLOW, unix.IN_IGNORED} {
		var event [unix.SizeofInotifyEvent]byte
		binary.NativeEndian.PutUint32(event[4:], mask)
		if _, err := unix.Write(pipe[1], event[:]); err != nil {
			t.Fatal(err)
		}
		w.drainEvents()
		if mask == unix.IN_Q_OVERFLOW && w.inotify < 0 {
			t.Fatal("overflow disabled recoverable event source")
		}
	}
	if w.inotify >= 0 {
		t.Fatal("ignored watch left armed")
	}
}

func TestEventWaiterBackupWithLivePidfd(t *testing.T) {
	dir, id := liveFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	w := newEventWaiter(ctx, dir, id, id.Boot, 40*time.Millisecond, true)
	defer w.close()
	if w.pidfd < 0 {
		t.Skip("pidfd unavailable")
	}
	w.disable(&w.inotify)
	started := time.Now()
	if err := w.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < 20*time.Millisecond || elapsed > 500*time.Millisecond {
		t.Fatalf("quiet live pidfd did not use backup: %v", elapsed)
	}
	if !w.nextBackup.After(time.Now()) {
		t.Fatal("runtime-poller timeout left backup expired, causing a duplicate scan")
	}
}

func TestEventWaiterFallbackAdvancesBackup(t *testing.T) {
	w := newEventWaiter(context.Background(), "", Identity{}, "", 20*time.Millisecond, false)
	defer w.close()
	if err := w.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !w.nextBackup.After(time.Now()) {
		t.Fatal("fallback timeout left backup expired, causing a duplicate scan")
	}
	// A deadline already expired when entering wait still requests a scan
	// immediately, rather than deferring it by another backup interval.
	w.nextBackup = time.Now().Add(-time.Second)
	started := time.Now()
	if err := w.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) >= 10*time.Millisecond || !w.nextBackup.After(time.Now()) {
		t.Fatal("expired backup did not immediately advance and request a scan")
	}
}

func TestEventWaiterCancellationCleanup(t *testing.T) {
	dir, id := liveFixture(t)
	// Warm the Go runtime poller before taking the descriptor baseline.
	w := newEventWaiter(context.Background(), dir, id, id.Boot, observationBackup, true)
	w.close()
	before, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		ctx, cancel := context.WithCancel(context.Background())
		if i%2 == 0 {
			cancel() // Exercise cancellation racing waiter construction.
		}
		w := newEventWaiter(ctx, dir, id, id.Boot, observationBackup, true)
		cancel()
		if err := w.wait(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
		w.close()
	}
	after, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) > len(before) {
		t.Fatalf("descriptor leak: before=%d after=%d", len(before), len(after))
	}
}
