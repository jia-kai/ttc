// Package watchrun records externally owned, noninteractive Linux commands.
// Observers only read records: they never signal or adopt the workload.
package watchrun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"ttc/internal/prompts"
	"ttc/internal/runlog"
)

// DrainTimeout sets the pipe-reader deadline after the direct command exits.
// At expiry the wrapper closes its read ends and marks output incomplete, but
// joins copying workers; blocked sink writes can delay finalization beyond this
// duration. The known command status is preserved; descendants are not adopted
// or killed by this deadline.
const DrainTimeout = 5 * time.Second

const escalatedStopIdentityVersion = 2

// Identity is written once before launching a workload. Linux boot and process
// start identities prevent PID reuse from being mistaken for a live wrapper.
type Identity struct {
	Version   int      `json:"version"`
	ID        string   `json:"id"`
	PID       int      `json:"pid"`
	Start     string   `json:"start_ticks"`
	Boot      string   `json:"boot_id"`
	Command   []string `json:"command"`
	StartedAt string   `json:"started_at"`
}

// Completion is published atomically after command wait and output copying finish.
// Pipe readers have a deadline, but blocked sink writes can delay publication.
// Error denotes wrapper/logging failure or incomplete drain, not a nonzero
// command exit. ExitCode preserves the known direct command status even on error.
type Completion struct {
	ID         string `json:"id"`
	ExitCode   int    `json:"exit_code"`
	Signal     string `json:"signal,omitempty"`
	Error      string `json:"error,omitempty"`
	FinishedAt string `json:"finished_at"`
}

func processIdentity(pid int) (start, state string, err error) {
	fields, err := readProcessStat(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", "", err
	}
	return fields[19], fields[0], nil
}

func readProcessStat(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// comm is parenthesized and may itself contain spaces and parentheses.
	end := strings.LastIndexByte(string(b), ')')
	if end < 0 {
		return nil, errors.New(prompts.WatchInvalidProcessStat)
	}
	fields := strings.Fields(string(b[end+1:]))
	if len(fields) < 20 {
		return nil, errors.New(prompts.WatchShortProcessStat)
	}
	return fields, nil
}

// processGone reports whether a /proc/<pid>/stat lookup lost its process.
// Opening the path after reaping can fail with ENOENT; reading an already
// opened stat file after reaping can instead fail with ESRCH.
func processGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// Run creates recordDir exclusively, inherits stdin, and tees the exact command's
// output. It returns the command's shell-style exit status and wrapper failures.
// Launch this wrapper independently (for example in tmux) to outlive TTC.
func Run(recordDir string, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(argv) == 0 {
		return 1, errors.New("watch-run requires a command after --.")
	}
	start, _, err := processIdentity(os.Getpid())
	if err != nil {
		return 1, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return 1, err
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return 1, fmt.Errorf("generate watch-run identity: %w", err)
	}
	id := Identity{Version: escalatedStopIdentityVersion, ID: hex.EncodeToString(token[:]), PID: os.Getpid(), Start: start, Boot: strings.TrimSpace(string(boot)), Command: argv, StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	record, err := runlog.Create(recordDir)
	if err != nil {
		return 1, fmt.Errorf("create unique record directory: %w", err)
	}
	// Once the identity is published, a stop request may arrive immediately.
	// Queue it until the child starts instead of taking the default action.
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, stopRequestSignal)
	defer signal.Stop(signals)
	if err = runlog.AtomicJSON(recordDir, "identity.json", id); err != nil {
		return 1, errors.Join(err, record.Finish())
	}
	c := Completion{ID: id.ID, ExitCode: 1}
	out, errout := record.Writers(stdout, stderr)
	code, runErr := execute(argv, stdin, out, errout, signals, &c, func() error {
		return runlog.AtomicJSON(recordDir, stopAcknowledgementFile, id.ID)
	})
	runErr = errors.Join(runErr, record.Finish())
	c.ExitCode = code
	c.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if runErr != nil {
		c.Error = runErr.Error()
	}
	if err = runlog.AtomicJSON(recordDir, runlog.CompletionFile, c); err != nil {
		return 1, errors.Join(runErr, fmt.Errorf("publish watch-run completion: %w", err))
	}
	return code, runErr
}

func execute(argv []string, stdin io.Reader, stdout, stderr io.Writer, signals <-chan os.Signal, c *Completion, acknowledgeStop func() error) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = stdin
	pipes, err := runlog.AttachPipes(cmd)
	if err != nil {
		return 1, err
	}
	cmd.WaitDelay = DrainTimeout
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	// Linux Pdeathsig tracks the creating OS thread, not merely the Go process.
	// Keep that thread alive through Wait (including drain). Go's Linux fork/exec
	// also checks the parent PID after installing Pdeathsig to close the fork race.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err = cmd.Start(); err != nil {
		pipes.Close()
		return 1, err
	}
	pipes.Start(stdout, stderr)
	done := make(chan error, 1)
	joined := make(chan error, 1)
	drainUntil := make(chan time.Time, 1)
	go func() {
		joined <- superviseGroup(cmd.Process.Pid, signals, done, drainUntil, acknowledgeStop)
	}()
	// Keep the leader's PID reserved until forwarding stops. cmd.Wait can
	// reap the child before returning (for example, while draining stdin).
	var exited unix.Siginfo
	var waitErr error
	for {
		waitErr = unix.Waitid(unix.P_PID, cmd.Process.Pid, &exited, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(waitErr, syscall.EINTR) {
			break
		}
	}
	if waitErr != nil {
		// No WNOWAIT result means we cannot assert that the PID is reserved.
		done <- waitErr
	}
	// Keep supervision active while draining: the leader may have exited but
	// left children in its group holding output pipes open.
	drainErr := pipes.DrainWithExtension(DrainTimeout, drainUntil)
	if waitErr == nil {
		close(done)
	}
	stopErr := <-joined
	err = cmd.Wait()
	code := 1
	if state := cmd.ProcessState; state != nil {
		code = state.ExitCode()
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			c.Signal = ws.Signal().String()
			code = 128 + int(ws.Signal())
		}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = nil
	}
	return code, errors.Join(waitErr, stopErr, err, drainErr)
}

func readMetadata(path string) ([]byte, error) {
	f, err := runlog.OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, runlog.MetadataLimit+1))
	if err == nil && len(data) > runlog.MetadataLimit {
		err = errors.New(prompts.RunLogMetadataTooLarge)
	}
	return data, err
}

// ReadIdentity validates the immutable record without requiring a live wrapper.
func ReadIdentity(dir string) (Identity, error) {
	var id Identity
	b, err := readMetadata(filepath.Join(dir, "identity.json"))
	if err != nil {
		return id, err
	}
	if err = json.Unmarshal(b, &id); err != nil {
		return id, err
	}
	if (id.Version != 1 && id.Version != escalatedStopIdentityVersion) || id.ID == "" || id.PID <= 0 || id.Start == "" || id.Boot == "" || len(id.Command) == 0 {
		return id, errors.New(prompts.WatchInvalidIdentity)
	}
	return id, nil
}

type observedLog struct {
	name   string
	source *runlog.Source
	// Keep the original inode pinned so that removing and recreating the
	// pathname cannot recycle its inode number while we are observing it.
	file *os.File
}

func (log *observedLog) validate(dir string, final bool) error {
	f, _, err := log.source.Open(filepath.Join(dir, log.name))
	if errors.Is(err, os.ErrNotExist) && !final {
		return nil
	}
	if err != nil {
		return fmt.Errorf(prompts.WatchReadLog, log.name, err)
	}
	if log.file == nil {
		log.file = f
		return nil
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf(prompts.WatchReadLog, log.name, err)
	}
	return nil
}

func readCompletion(dir, id string) (Completion, bool, error) {
	b, err := readMetadata(filepath.Join(dir, runlog.CompletionFile))
	if errors.Is(err, os.ErrNotExist) {
		return Completion{}, false, nil
	}
	if err != nil {
		return Completion{}, false, err
	}
	var record struct {
		Completion
		ExitCode *int `json:"exit_code"`
	}
	if err := json.Unmarshal(b, &record); err != nil {
		return Completion{}, false, err
	}
	if record.ID != id || record.ExitCode == nil || *record.ExitCode < 0 || *record.ExitCode > 255 {
		return Completion{}, false, errors.New(prompts.WatchInvalidCompletion)
	}
	if _, err := time.Parse(time.RFC3339Nano, record.FinishedAt); err != nil {
		return Completion{}, false, errors.New(prompts.WatchInvalidCompletion)
	}
	c := record.Completion
	c.ExitCode = *record.ExitCode
	return c, true, nil
}

// Observe waits for a durable run's completion, validating log metadata on
// startup and wakeups without reading the log bytes. Logs may appear while the
// recorder is live but are required on completion. Replacements and size
// decreases between observations are rejected. A missing, stale, or zombie
// recorder without completion has an unknown outcome, never success.
// The sources must be non-nil and are shared with any readers of the same job.
func Observe(ctx context.Context, dir string, id Identity, stdout, stderr *runlog.Source) (Completion, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return Completion{}, err
	}
	bootID := strings.TrimSpace(string(boot))
	// Arm both event sources before the initial scan. Publication or log changes
	// between that scan and wait remains queued, closing the lost-wakeup race.
	waiter := newEventWaiter(ctx, dir, id, bootID, observationBackup, true)
	defer waiter.close()
	return observe(ctx, dir, id, bootID, waiter.wait, stdout, stderr)
}

func observe(ctx context.Context, dir string, id Identity, bootID string, wait func(context.Context) error, stdout, stderr *runlog.Source) (Completion, error) {
	logs := [...]observedLog{{name: runlog.Stdout, source: stdout}, {name: runlog.Stderr, source: stderr}}
	defer func() {
		for i := range logs {
			if logs[i].file != nil {
				_ = logs[i].file.Close()
			}
		}
	}()
	validateLogs := func(final bool) error {
		for i := range logs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := logs[i].validate(dir, final); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return Completion{}, err
		}
		c, finished, err := readCompletion(dir, id.ID)
		if err != nil {
			return c, err
		}
		if err := validateLogs(finished); err != nil {
			return c, err
		}
		if !finished {
			start, state, processErr := processIdentity(id.PID)
			if processErr != nil && !processGone(processErr) {
				return c, processErr
			}
			if processErr == nil && start == id.Start && bootID == id.Boot && state != "Z" && state != "X" {
				if err := wait(ctx); err != nil {
					return c, err
				}
				continue
			}
			// Publication can race the first absence check; recheck before declaring unknown.
			c, finished, err = readCompletion(dir, id.ID)
			if err != nil {
				return c, err
			}
			if !finished {
				return c, errors.New(prompts.WatchOutcomeUnknown)
			}
			if err := validateLogs(true); err != nil {
				return c, err
			}
		}
		if c.Error != "" {
			return c, errors.New(c.Error)
		}
		return c, nil
	}
}
