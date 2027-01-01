package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"ttc/internal/capture"
	"ttc/internal/lsp"
	"ttc/internal/prompts"
)

// ExecutionTimeout is the default process deadline for ordinary shells.
const ExecutionTimeout = time.Hour

// ShellOptions configures a runtime-owned /bin/sh command.
type ShellOptions struct {
	Ticket     *Ticket // Optional pre-reserved capacity. Nil tries immediately.
	Command    string
	Workdir    string
	RecordDir  string        // If nonempty, create this directory for raw streams and completion metadata.
	Timeout    time.Duration // Execution deadline independent of foreground waiting; zero disables it.
	Strict     bool          // Enable errexit and nounset, not pipefail.
	Background bool
	// LSP implies background execution and disallows recording. The stdio
	// client owns stdin and stdout; only stderr is available for inspection.
	LSP    bool
	Output capture.OutputOptions // Preview selection, independent of retained job_read data.
	// Label is whitespace-normalized and bounded to 80 code points. Blank
	// labels default to "Shell command" or "Language server" for LSP.
	Label string
}

// LaunchShell starts a dedicated process group with closed stdin except for LSP.
// Foreground launches reserve their original result for WaitForeground before
// the process becomes visible to concurrent promotion or completion.
func (m *Manager) LaunchShell(owner string, options ShellOptions) (Launch, error) {
	ticket, err := m.launchTicket(owner, options.Ticket)
	if err != nil {
		return Launch{}, err
	}
	defer ticket.Release()
	j, err := m.prepareShell(owner, options, ticket)
	if err != nil {
		return Launch{}, err
	}
	record, err := m.startShell(j, options, ticket)
	if err != nil {
		j.cancel()
		defer m.releaseShell(owner, j)
		j.stdout.Release()
		j.stderr.Release()
		m.mu.Lock()
		ticket.claim.finishLocked(err)
		m.dispatchLocked()
		m.mu.Unlock()
		if record != nil {
			err = errors.Join(fmt.Errorf(prompts.RunLogLaunchFailure, record.dir, err), record.launchFailed(j.view, err))
		}
		return Launch{}, err
	}
	m.mu.Lock()
	m.registerWorkerLocked(j, ticket)
	initial := cloneSnapshot(j.view)
	m.mu.Unlock()
	if m.OnState != nil {
		m.OnState(initial)
	}
	go m.superviseShell(owner, j, record)
	return Launch{m, j}, nil
}

func (m *Manager) releaseShell(owner string, j *job) {
	close(j.published)
	m.ReleaseOwned(owner, j.published)
}

func (m *Manager) prepareShell(owner string, options ShellOptions, ticket *Ticket) (*job, error) {
	if options.LSP && options.RecordDir != "" {
		return nil, errors.New(prompts.ToolShellRecordProtocol)
	}
	previewOptions, err := options.Output.Normalize()
	if err != nil {
		return nil, err
	}
	if options.Timeout < 0 {
		return nil, errors.New(prompts.JobTimeoutNonnegative)
	}
	label := compactLabel(options.Label, "")
	referenceLabel := label
	if label == "" {
		referenceLabel = compactLabel(options.Command, "")
		label = prompts.JobLabelShell
		if options.LSP {
			label = prompts.JobLabelLSP
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ticket.validateLocked(); err != nil {
		return nil, err
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if options.Timeout > 0 {
		ctx, cancel = context.WithTimeout(m.ctx, options.Timeout)
	} else {
		ctx, cancel = context.WithCancel(m.ctx)
	}
	cmd := newShellCommand(ctx, options)
	cmd.WaitDelay = time.Second
	startedAt := time.Now().UTC()
	j := &job{
		startedAt: startedAt, cmd: cmd, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), promoted: make(chan struct{}), published: make(chan struct{}),
		inspector: commandInspector, output: &previewOptions,
		view: Snapshot{
			command: options.Command, Kind: "shell", Owner: owner, Label: label, referenceLabel: referenceLabel,
			Status: "running", StartedAt: startedAt.Format(time.RFC3339Nano),
			Background: options.Background || options.LSP, RecordDir: options.RecordDir,
		},
	}
	if options.Timeout > 0 {
		seconds := options.Timeout.Seconds()
		j.view.TimeoutSeconds = &seconds
	}
	j.foregroundResultPending = !j.view.Background
	if !m.scopeLocked(owner).Register(m.cleanupCancel(j), j.published) {
		cancel()
		return nil, errors.New(prompts.RuntimeEnded)
	}
	// Claim the ticket exclusively across blocking filesystem and process
	// setup. The scope now joins this launch even if shutdown races Start.
	ticket.claim.starting = true
	return j, nil
}

// startShell returns the record even on failure so the caller can publish
// launch errors after releasing capacity.
func (m *Manager) startShell(j *job, options ShellOptions, ticket *Ticket) (*shellRecord, error) {
	j.stdout, j.stderr = m.pool.NewBuffer(capture.CallLimit/2), m.pool.NewBuffer(capture.CallLimit/2)
	cmd := j.cmd
	cmd.Stdout, cmd.Stderr = j.stdout, j.stderr
	var record *shellRecord
	var err error
	if options.RecordDir != "" {
		record, err = prepareShellRecord(cmd, j)
		if err != nil {
			return record, err
		}
	}
	var reader, input, output, writer *os.File
	if options.LSP {
		reader, input, err = os.Pipe()
		if err == nil {
			output, writer, err = os.Pipe()
		}
		if err != nil {
			if input != nil {
				_ = reader.Close()
				_ = input.Close()
			}
			return nil, fmt.Errorf(prompts.JobLSPPipeFailure, err)
		}
		cmd.Stdin, cmd.Stdout = reader, writer
		j.view.Kind = "lsp"
	}
	// The final cancellation check is the launch commitment point. From
	// here the manager, not the requesting call, owns process cancellation.
	m.mu.Lock()
	err = ticket.claim.invalidLocked()
	m.mu.Unlock()
	if err == nil {
		err = cmd.Start()
	}
	if err == nil {
		// Failed spawns consume no IDs. If registration fails, reap the
		// process before releasing its slot, pipes, or output buffers.
		m.mu.Lock()
		err = m.assignIDLocked(j)
		m.mu.Unlock()
		if err != nil {
			j.cancel()
			_ = killShellGroup(cmd)
			_ = cmd.Wait()
		}
	}
	if options.LSP {
		// Release the child ends even if cancellation prevented Start.
		_ = reader.Close()
		_ = writer.Close()
	}
	if err != nil {
		if input != nil {
			_ = input.Close()
			_ = output.Close()
		}
		return record, err
	}
	if record != nil {
		record.start()
	}
	if options.LSP {
		j.client = lsp.New(j.ctx, options.Workdir, input, output)
	}
	return record, nil
}

func (m *Manager) superviseShell(owner string, j *job, record *shellRecord) {
	defer m.wg.Done()
	defer m.releaseShell(owner, j)
	cmd := j.cmd
	waitErr := cmd.Wait()
	var recordErr error
	if record != nil {
		recordErr = record.pipes.Drain(cmd.WaitDelay)
	}
	// Kill lingering descendants even if the group leader exits first.
	_ = killShellGroup(cmd)
	if j.client != nil {
		j.client.Close()
	}
	m.mu.Lock()
	final := j.view
	final.Status = "completed"
	var exit *exec.ExitError
	if j.ctx.Err() != nil {
		final.Status = "cancelled"
		final.CancellationReason = cancellationReason(j.ctx, j)
	} else if waitErr != nil && !errors.As(waitErr, &exit) {
		final.Status = "failed"
		if record != nil {
			recordErr = errors.Join(recordErr, waitErr)
		} else {
			fmt.Fprintf(j.stderr, prompts.JobSupervisionFailure, waitErr)
			if errors.Is(waitErr, exec.ErrWaitDelay) {
				io.WriteString(j.stderr, prompts.JobDescendantPipes)
			}
		}
	}
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		if code >= 0 {
			final.ExitCode = &code
		} else {
			final.Signal = shellSignal(cmd.ProcessState)
		}
	}
	finishedAt := time.Now().UTC()
	final.FinishedAt = finishedAt.Format(time.RFC3339Nano)
	if record != nil {
		// Don't publish a terminal status before the completion record. Avoid
		// disk I/O under the manager lock; foreground promotion may still race.
		m.mu.Unlock()
		recordErr = errors.Join(recordErr, record.recorder.Finish())
		final.RecordError = record.publish(final, recordErr)
		selection := j.selectRecordOutput(m.ctx, record.dir, *j.output)
		m.mu.Lock()
		j.recordPreview = selection
		final.Background, final.Promoted, final.ForegroundWaitSeconds = j.view.Background, j.view.Promoted, j.view.ForegroundWaitSeconds
	}
	j.view = final
	j.finishedAt = finishedAt
	m.completeWorkerLocked(j, j.cancel)
}

// QueryLSP performs a bounded read-only query on an actor-visible running server.
// The caller owns the query deadline; cancellation preserves the background job.
func (m *Manager) QueryLSP(ctx context.Context, owner, id string, query lsp.Query) (map[string]any, error) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok || !allowed(owner, j.view.Owner) {
		m.mu.Unlock()
		return nil, &lsp.Error{Code: "not_found", Message: prompts.JobLSPNotFound}
	}
	if j.view.Kind != "lsp" {
		m.mu.Unlock()
		return nil, &lsp.Error{Code: "invalid_input", Message: prompts.JobNotLSPServer}
	}
	if j.view.Status != "running" || j.client == nil {
		m.mu.Unlock()
		return nil, &lsp.Error{Code: "job_not_running", Message: prompts.JobLSPExited}
	}
	client := j.client
	m.mu.Unlock()
	return client.Query(ctx, query)
}
