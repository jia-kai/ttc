package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"ttc/internal/capture"
	"ttc/internal/prompts"
)

// TaskOptions sets task identity, lifecycle, and optional inspection behavior.
// A nil Inspector selects the label field and 8192-byte stdout/stderr tails.
// Background controls completion notification.
type TaskOptions struct {
	Kind, Label string
	Background  bool
	Easy        bool // Subagent creation requested easy routing, including fallback.
	Inspector   Inspector
	Output      *capture.OutputOptions // Optional model-facing source selection; nil retains compact task previews.

	Ticket       *Ticket     // Optional pre-reserved non-agent slot. Nil tries immediately.
	recordDir    string      // StartWatch retains record_dir in Snapshot for the tool JSON contract.
	recordLogs   *recordLogs // Shared by a file-backed task and its readers.
	command      string      // Exact command retained by watch tasks for explicit detail lists.
	defaultLabel string      // Automatic display label for watches; not an explicit stop identity.
}

// TaskResult carries optional observed workload exit metadata. A nil ExitCode
// means no numeric exit was observed; Signal is empty unless signaled termination
// was observed. A nonzero exit does not itself indicate worker supervision failure.
type TaskResult struct {
	ExitCode *int
	Signal   string
	// SubagentOutcome is the assignment's committed terminal state. A late
	// stop during publication must not replace it with cancellation.
	SubagentOutcome string
}

// StartTask starts an owned worker and returns a handle to its initial result.
// The worker must honor context cancellation and finish writing before returning.
// Returned exit metadata is copied and published atomically with terminal status
// and captured output. Worker errors report supervision failure, not exit status.
func (m *Manager) StartTask(owner string, options TaskOptions, run func(context.Context, io.Writer, io.Writer) (TaskResult, error)) (Launch, error) {
	var ticket *Ticket
	if !agentJob(options.Kind) {
		var err error
		ticket, err = m.launchTicket(owner, options.Ticket)
		if err != nil {
			return Launch{}, err
		}
		defer ticket.Release()
	} else if options.Ticket != nil {
		return Launch{}, errors.New(prompts.JobTicketInvalid)
	}
	return m.startTask(owner, options, ticket, run)
}

func (m *Manager) startTask(owner string, options TaskOptions, ticket *Ticket, run func(context.Context, io.Writer, io.Writer) (TaskResult, error)) (Launch, error) {
	label := compactLabel(options.Label, "")
	referenceLabel := label
	if referenceLabel == "" {
		referenceLabel = compactLabel(options.command, "")
	}
	if label == "" {
		label = compactLabel(options.defaultLabel, options.Kind)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Launch{}, errors.New(prompts.RuntimeEnded)
	}
	if ticket != nil {
		if err := ticket.validateLocked(); err != nil {
			m.mu.Unlock()
			return Launch{}, err
		}
	}
	ctx, cancel := context.WithCancel(m.ctx)
	startedAt := time.Now().UTC()
	metadata := Snapshot{
		command: options.command, Kind: options.Kind, Label: label, referenceLabel: referenceLabel,
		RecordDir: options.recordDir, Owner: owner, Status: "running", StartedAt: startedAt.Format(time.RFC3339Nano),
		Background: options.Background, Easy: options.Easy,
	}
	inspector := options.Inspector
	if inspector == nil {
		inspector = taskInspector
	}
	var output *capture.OutputOptions
	if options.Output != nil {
		normalized, err := options.Output.Normalize()
		if err != nil {
			cancel()
			m.mu.Unlock()
			return Launch{}, err
		}
		output = &normalized
	}
	j := &job{
		ctx: ctx, startedAt: startedAt, view: metadata, inspector: inspector, output: output, recordLogs: options.recordLogs,
		cancel: cancel, done: make(chan struct{}), published: make(chan struct{}),
		stdout: m.pool.NewBuffer(capture.CallLimit / 2), stderr: m.pool.NewBuffer(capture.CallLimit / 2),
	}
	// An assignment supervisor closes its resource scope from its deferred
	// completion path, so it must live outside that scope.
	var err error
	if options.Kind != "subagent" && !m.scopeLocked(owner).Register(m.cleanupCancel(j), j.published) {
		err = errors.New(prompts.RuntimeEnded)
	} else if err = m.assignIDLocked(j); err != nil && options.Kind != "subagent" {
		close(j.published)
		m.scopeLocked(owner).Release(j.published)
	}
	if err != nil {
		j.stdout.Release()
		j.stderr.Release()
		cancel()
		m.mu.Unlock()
		return Launch{}, err
	}
	m.registerWorkerLocked(j, ticket)
	recordDir := options.recordDir
	initial := cloneSnapshot(j.view)
	m.mu.Unlock()
	if m.OnState != nil {
		m.OnState(initial)
	}
	go func() {
		defer m.wg.Done()
		defer func() { close(j.published); m.ReleaseOwned(owner, j.published) }()
		result, err := run(ctx, j.stdout, j.stderr)
		var selection outputPreview
		if recordDir != "" {
			// Read only the bounded terminal preview, outside the manager lock.
			// The raw files remain authoritative for paging and searching.
			selection = j.selectRecordOutput(m.ctx, recordDir, j.recordTailOptions(capture.DefaultOutputBytes))
		}
		m.mu.Lock()
		j.recordPreview = selection
		if result.ExitCode != nil {
			code := *result.ExitCode
			j.view.ExitCode = &code
		}
		j.view.Signal = result.Signal
		switch {
		case options.Kind == "subagent" && result.SubagentOutcome != "":
			j.view.Status = result.SubagentOutcome
		case ctx.Err() != nil:
			j.view.Status = "cancelled"
		case err != nil:
			j.view.Status = "failed"
		default:
			j.view.Status = "completed"
		}
		if j.view.Status == "cancelled" {
			j.view.CancellationReason = cancellationReason(ctx, j)
		} else if err != nil {
			if recordDir != "" {
				j.view.RecordError = err.Error()
			} else {
				fmt.Fprintln(j.stderr, err)
			}
		}
		j.finishedAt = time.Now().UTC()
		j.view.FinishedAt = j.finishedAt.Format(time.RFC3339Nano)
		m.completeWorkerLocked(j, cancel)
	}()
	return Launch{m, j}, nil
}
