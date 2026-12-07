package watchrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"ttc/internal/runlog"
)

func requireStopPidfd(t *testing.T) {
	t.Helper()
	// Probe both syscalls so this integration test can run on kernels and in
	// sandboxes where pidfds are unavailable. Signal 0 only checks permission.
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err == nil {
		err = unix.PidfdSendSignal(fd, 0, nil, 0)
		_ = unix.Close(fd)
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		t.Skipf("pidfd signaling unavailable: %v", err)
	}
	if err != nil {
		t.Fatalf("probe pidfd signaling: %v", err)
	}
}

func TestStopVerifiedRecorder(t *testing.T) {
	t.Parallel()
	requireStopPidfd(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	root := t.TempDir()
	dir := filepath.Join(root, "record")
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWrapperHelper$")
	cmd.Env = append(os.Environ(), "TTC_WATCH_HELPER=1", "TTC_WATCH_DIR="+dir, "TTC_CHILD_PID="+filepath.Join(root, "child-pid"))
	startStopTestProcess(t, cmd)

	// Identity publication, not workload readiness, makes the recorder
	// stoppable. The recorder must handle a stop request at this boundary.
	id := waitForStopIdentity(t, ctx, dir, cmd.Process.Pid)
	requestLiveStop(t, ctx, dir)
	checkStopCompletion(t, ctx, cmd, dir, id, syscall.SIGTERM)
	if finished, err := Stop(ctx, dir); !finished || err != nil {
		t.Fatalf("Stop(completed recorder) = %t, %v; want true, nil", finished, err)
	}
}

func TestStopEscalates(t *testing.T) {
	t.Parallel()
	requireStopPidfd(t)
	for _, tc := range []struct {
		name       string
		script     string
		wantSignal syscall.Signal
	}{
		{
			name: "TERM-ignoring command",
			script: `trap '' TERM
printf 'ready\n' > "$1"
exec sleep 60`,
			wantSignal: syscall.SIGKILL,
		},
		{
			name: "TERM-ignoring descendant after leader exits",
			script: `/bin/sh -c 'trap "" TERM; printf "ready\n" > "$1"; exec sleep 60' descendant "$1" &
printf '%s %s\n' "$$" "$!" > "$2"
exec sleep 60`,
			wantSignal: syscall.SIGTERM,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			root := t.TempDir()
			dir, ready, pids := filepath.Join(root, "record"), filepath.Join(root, "ready"), filepath.Join(root, "pids")
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStopRecorderHelper$", "--", dir, tc.script, ready, pids)
			cmd.Env = append(os.Environ(), "TTC_STOP_RECORDER_HELPER=1")
			startStopTestProcess(t, cmd)
			id := waitForStopIdentity(t, ctx, dir, cmd.Process.Pid)

			descendantFD := -1
			if tc.wantSignal == syscall.SIGTERM {
				var leader, descendant int
				if _, err := fmt.Sscan(waitForStopFile(t, ctx, pids), &leader, &descendant); err != nil {
					t.Fatalf("read workload PIDs: %v", err)
				}
				group, err := unix.Getpgid(descendant)
				if err != nil || group != leader {
					t.Fatalf("descendant process group = %d, %v; want %d", group, err, leader)
				}
				descendantFD, err = unix.PidfdOpen(descendant, 0)
				if err != nil {
					t.Fatalf("open descendant pidfd: %v", err)
				}
				t.Cleanup(func() {
					_ = unix.PidfdSendSignal(descendantFD, unix.SIGKILL, nil, 0)
					_ = unix.Close(descendantFD)
				})
			}
			waitForStopFile(t, ctx, ready) // TERM is now ignored, including across exec.

			started := requestLiveStop(t, ctx, dir)
			checkStopCompletion(t, ctx, cmd, dir, id, tc.wantSignal)
			if elapsed := time.Since(started); elapsed < 4*time.Second {
				t.Fatalf("completed after %v without the expected ~5s grace period", elapsed)
			}
			if descendantFD >= 0 {
				// Pipe closure alone doesn't prove the descendant is dead. The
				// pidfd becomes readable at exit even if it hasn't been reaped.
				fds := []unix.PollFd{{Fd: int32(descendantFD), Events: unix.POLLIN}}
				if n, err := unix.Poll(fds, 1000); n != 1 || err != nil || fds[0].Revents&unix.POLLIN == 0 {
					t.Fatalf("same-group descendant did not exit after escalation: events=%#x, err=%v", fds[0].Revents, err)
				}
			}
		})
	}
}

func requestLiveStop(t *testing.T, ctx context.Context, dir string) time.Time {
	t.Helper()
	const prompt = 3 * time.Second // Below the five-second grace, above the acknowledgement budget.
	stopCtx, cancel := context.WithTimeout(ctx, prompt)
	started := time.Now()
	finished, err := Stop(stopCtx, dir)
	cancel() // Once accepted, escalation outlives the request context.
	if elapsed := time.Since(started); finished || err != nil || elapsed >= prompt {
		t.Fatalf("Stop(live recorder) = %t, %v after %v; want false, nil promptly", finished, err, elapsed)
	}
	return started
}

func TestStopRecorderHelper(t *testing.T) {
	if os.Getenv("TTC_STOP_RECORDER_HELPER") != "1" {
		return
	}
	args := os.Args[3:] // after -test.run and --
	code, err := Run(args[0], append([]string{"/bin/sh", "-c", args[1], "workload"}, args[2:]...), os.Stdin, os.Stdout, os.Stderr)
	if err != nil {
		os.Exit(99)
	}
	os.Exit(code)
}

func waitForStopIdentity(t *testing.T, ctx context.Context, dir string, pid int) Identity {
	t.Helper()
	var id Identity
	pollStopFixture(t, ctx, "recorder identity", func() (bool, error) {
		var err error
		id, err = ReadIdentity(dir)
		return err == nil, err
	})
	if id.Version != 2 || id.PID != pid {
		t.Fatalf("recorder identity version/PID = %d/%d; want 2/%d", id.Version, id.PID, pid)
	}
	return id
}

func waitForStopFile(t *testing.T, ctx context.Context, path string) string {
	t.Helper()
	var line string
	pollStopFixture(t, ctx, filepath.Base(path), func() (bool, error) {
		b, err := os.ReadFile(path)
		line = string(b)
		return strings.HasSuffix(line, "\n"), err
	})
	return line
}

func pollStopFixture(t *testing.T, ctx context.Context, name string, ready func() (bool, error)) {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		ok, err := ready()
		if ok && err == nil {
			return
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read %s: %v", name, err)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v", name, ctx.Err())
		}
	}
}

func checkStopCompletion(t *testing.T, ctx context.Context, cmd *exec.Cmd, dir string, id Identity, wantSignal syscall.Signal) {
	t.Helper()
	wantExit := 128 + int(wantSignal)
	c, err := observeFresh(ctx, dir, id)
	if err != nil || c.Error != "" || c.ID != id.ID || c.ExitCode != wantExit || c.Signal != wantSignal.String() {
		t.Fatalf("Observe after Stop = %+v, %v; want clean completion from %s", c, err, wantSignal)
	}
	if err := cmd.Wait(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantExit {
		t.Fatalf("recorder exit = %v, %v; want status %d", cmd.ProcessState, err, wantExit)
	}
}

func TestStopLeavesProcessAlone(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wantFinished bool
	}{
		{name: "stale start ticks"},
		{name: "stale boot ID"},
		{name: "matching process without run log descriptors"},
		{name: "missing identity"},
		{name: "invalid identity"},
		{name: "invalid completion"},
		{name: "mismatched completion"},
		{name: "completed with nonzero exit", wantFinished: true},
		{name: "legacy completion", wantFinished: true},
		{name: "legacy active recorder"},
		{name: "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			holdLogs := tc.name != "matching process without run log descriptors"
			dir, id, release := stopTestTarget(t, ctx, holdLogs)
			switch tc.name {
			case "stale start ticks":
				// Simulate a reused PID that now names a different incarnation.
				id.Start = "1" + id.Start
			case "stale boot ID":
				id.Boot = "00000000-0000-4000-8000-000000000000"
			case "invalid identity":
				id.Version = 99
			case "invalid completion":
				if err := os.WriteFile(filepath.Join(dir, runlog.CompletionFile), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "mismatched completion":
				other := id
				other.ID += "-other"
				publishCompletion(t, dir, other)
			case "legacy active recorder":
				id.Version = 1
			case "completed with nonzero exit", "legacy completion":
				if tc.name == "legacy completion" {
					id.Version = 1
				}
				publishCompletion(t, dir, id)
			}
			if tc.name != "missing identity" {
				if err := runlog.AtomicJSON(dir, "identity.json", id); err != nil {
					t.Fatal(err)
				}
			}

			stopCtx := ctx
			if tc.name == "canceled" {
				var cancelStop context.CancelFunc
				stopCtx, cancelStop = context.WithCancel(ctx)
				cancelStop()
			}
			finished, err := Stop(stopCtx, dir)
			if finished != tc.wantFinished || (err == nil) != tc.wantFinished || errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Stop = %t, %v; want finished=%t and error=%t", finished, err, tc.wantFinished, !tc.wantFinished)
			}
			if tc.name == "canceled" && !errors.Is(err, context.Canceled) {
				t.Errorf("Stop with canceled context returned %v; want context.Canceled", err)
			}
			release()
		})
	}
}

func TestStopDeadRecorder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir, id, release := stopTestTarget(t, ctx, false)
	if err := runlog.AtomicJSON(dir, "identity.json", id); err != nil {
		t.Fatal(err)
	}
	release()
	if finished, err := Stop(ctx, dir); finished || err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(dead recorder without completion) = %t, %v; want false and an error", finished, err)
	}
}

func startStopTestProcess(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
}

// stopTestTarget uses a disposable child, never the test runner's PID. EOF
// releases the child normally; a clean exit proves it was not signaled
// without relying on a sleep or a racy liveness check. Holding the run logs
// makes it otherwise eligible for stop, so identity and context checks don't
// pass merely because descriptor verification refused to signal.
func stopTestTarget(t *testing.T, ctx context.Context, holdLogs bool) (string, Identity, func()) {
	t.Helper()
	dir, id := liveFixture(t)
	id.Version = 2
	cmd := exec.CommandContext(ctx, "/bin/cat")
	if holdLogs {
		openLog := func(name string) *os.File {
			file, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = file.Close() })
			return file
		}
		cmd.Stdout, cmd.Stderr = openLog(runlog.Stdout), openLog(runlog.Stderr)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close() })
	startStopTestProcess(t, cmd)
	id.PID = cmd.Process.Pid
	id.Start, _, err = processIdentity(id.PID)
	if err != nil {
		t.Fatal(err)
	}
	return dir, id, func() {
		t.Helper()
		if err := stdin.Close(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("disposable process did not exit normally after EOF: %v", err)
		}
	}
}
