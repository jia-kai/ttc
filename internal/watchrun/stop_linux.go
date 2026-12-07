package watchrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"ttc/internal/prompts"
	"ttc/internal/runlog"
)

const stopAcknowledgementFile = "stop.json"

// Stop asks a verified recorder to terminate its workload group with SIGTERM,
// escalating to SIGKILL after a grace period. It returns true without signaling
// if a matching completion record exists. It does not wait for workload exit.
func Stop(ctx context.Context, dir string) (alreadyFinished bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	id, err := ReadIdentity(dir)
	if err != nil {
		return false, fmt.Errorf(prompts.WatchStopReadIdentity, err)
	}
	_, finished, err := readCompletion(dir, id.ID)
	if err != nil || finished {
		return finished, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return false, err
	}
	if id.Boot != strings.TrimSpace(string(boot)) {
		return stopAfterRecorderExit(dir, id.ID)
	}
	fd, err := unix.PidfdOpen(id.PID, 0)
	if processGone(err) {
		return stopAfterRecorderExit(dir, id.ID)
	}
	if err != nil {
		return false, fmt.Errorf(prompts.WatchStopPidFD, err)
	}
	defer unix.Close(fd)

	// Check after opening the pidfd: an old numeric PID could already have
	// been reassigned. The signal must always go through the verified fd.
	start, state, err := processIdentity(id.PID)
	if err != nil && !processGone(err) {
		return false, err
	}
	if err != nil || start != id.Start || state == "Z" || state == "X" {
		return stopAfterRecorderExit(dir, id.ID)
	}
	// Public boot/PID/start fields alone can describe an unrelated process.
	// Require the target to hold both of this run's log files open.
	if !holdsRunLogs(dir, id.PID) {
		_, finished, err := readCompletion(dir, id.ID)
		if err != nil || finished {
			return finished, err
		}
		return false, errors.New(prompts.WatchStopUnverified)
	}
	if id.Version != escalatedStopIdentityVersion {
		return false, errors.New(prompts.WatchStopLegacyRecorder)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := unix.PidfdSendSignal(fd, stopRequestSignal, nil, 0); processGone(err) {
		return stopAfterRecorderExit(dir, id.ID)
	} else if err != nil {
		return false, fmt.Errorf(prompts.WatchStopSignal, err)
	}
	return waitForStopAcknowledgement(ctx, dir, id.ID)
}

func waitForStopAcknowledgement(ctx context.Context, dir, id string) (bool, error) {
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		b, err := readMetadata(filepath.Join(dir, stopAcknowledgementFile))
		if err == nil {
			var acknowledged string
			if json.Unmarshal(b, &acknowledged) != nil || acknowledged != id {
				return false, errors.New(prompts.WatchStopInvalidAcknowledgement)
			}
			return false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		_, finished, err := readCompletion(dir, id)
		if finished || err != nil {
			return finished, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			return false, errors.New(prompts.WatchStopUnacknowledged)
		case <-tick.C:
		}
	}
}

func holdsRunLogs(dir string, pid int) bool {
	stdout, err := os.Lstat(filepath.Join(dir, runlog.Stdout))
	if err != nil || !stdout.Mode().IsRegular() {
		return false
	}
	stderr, err := os.Lstat(filepath.Join(dir, runlog.Stderr))
	if err != nil || !stderr.Mode().IsRegular() || os.SameFile(stdout, stderr) {
		return false
	}
	fds := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fds)
	if err != nil {
		return false
	}
	var hasStdout, hasStderr bool
	for _, entry := range entries {
		if info, err := os.Stat(filepath.Join(fds, entry.Name())); err == nil {
			hasStdout = hasStdout || os.SameFile(stdout, info)
			hasStderr = hasStderr || os.SameFile(stderr, info)
			if hasStdout && hasStderr {
				return true
			}
		}
	}
	return false
}

func stopAfterRecorderExit(dir, id string) (bool, error) {
	// Completion may have been published after the first absence check.
	_, finished, err := readCompletion(dir, id)
	if err != nil || finished {
		return finished, err
	}
	return false, errors.New(prompts.WatchOutcomeUnknown)
}
