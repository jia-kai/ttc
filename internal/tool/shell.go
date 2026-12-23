package tool

import (
	"context"
	"errors"
	"time"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/prompts"
	"ttc/internal/workspace"
)

// AddShell exposes managed commands and owner-scoped live handles. A nil child
// controller leaves standalone shell registries without reusable child contexts.
func AddShell(r *Registry, m *jobs.Manager, w *workspace.Manager, children ChildController) {
	addShellCommand(r, m, w)
	addJobList(r, m, children)
	addJobMarkRead(r, m)
	addJobRead(r, m)
	addJobStop(r, m, children)
	addLSP(r, m, w)
}

type shellArgs struct {
	Label          string `json:"label,omitempty"`
	Command        string `json:"command"`
	Workdir        string `json:"workdir,omitempty"`
	RecordDir      string `json:"record_dir,omitempty"`
	Timeout        *int   `json:"timeout_seconds,omitempty"`
	CapacityWait   *int   `json:"wait_capacity_seconds,omitempty"`
	ForegroundWait *int   `json:"max_fg_wait_seconds,omitempty"`
	Background     bool   `json:"background,omitempty"`
	Protocol       string `json:"protocol,omitempty"`
	Strict         *bool  `json:"strict,omitempty"` // Nil enables set -eu; false disables it.
	OutputMode     string `json:"output_mode,omitempty"`
	OutputBytes    *int   `json:"output_bytes,omitempty"`
	StripANSI      *bool  `json:"strip_ansi,omitempty"`
}

func addShellCommand(r *Registry, m *jobs.Manager, w *workspace.Manager) {
	Register(r, "shell", prompts.ToolDescription("shell"), map[string]any{
		"command": Property("string"), "label": Property("string"), "workdir": Property("string"), "record_dir": Property("string"),
		"timeout_seconds": Property("integer"), "max_fg_wait_seconds": Property("integer"), "wait_capacity_seconds": IntegerRange(0, 86400),
		"background": Property("boolean"), "protocol": Property("string", "lsp"), "strict": Property("boolean"),
		"output_mode": Property("string", "head", "tail", "head_tail"), "output_bytes": IntegerRange(1, capture.MaxOutputBytes), "strip_ansi": Property("boolean"),
	}, []string{"command"}, validateShell, func(ctx context.Context, x Execution, a shellArgs) (any, error) {
		return runShell(ctx, x, a, m, w)
	}, normalizeShell)
	r.SetProjector("shell", projectShell)
}

func normalizeShell(a *shellArgs) []InputWarning {
	warnings := NormalizeEnum("protocol", &a.Protocol, "lsp")
	warnings = append(warnings, NormalizeEnum("output_mode", &a.OutputMode, "head", "tail", "head_tail")...)
	if a.Protocol == "lsp" && !a.Background {
		warnings = append(warnings, AdjustedInput("background", false, true)...)
		a.Background = true
	}
	if a.Background && a.ForegroundWait != nil {
		warnings = append(warnings, AdjustedInput("max_fg_wait_seconds", *a.ForegroundWait, nil)...)
		a.ForegroundWait = nil
	} else if a.ForegroundWait != nil {
		warnings = append(warnings, ClipInteger("max_fg_wait_seconds", a.ForegroundWait, 0, 86400)...)
	}
	warnings = append(warnings, NormalizeTimeoutSeconds(a.Timeout, 86400)...)
	return warnings
}

func validateShell(a shellArgs) error {
	if err := Required("command", a.Command); err != nil {
		return err
	}
	if a.Protocol != "" && a.Protocol != "lsp" {
		return errors.New(prompts.ToolShellProtocol)
	}
	if a.Protocol == "lsp" && a.RecordDir != "" {
		return errors.New(prompts.ToolShellRecordProtocol)
	}
	_, err := (capture.OutputOptions{Mode: a.OutputMode}).Normalize()
	return err
}

func capacityWait(seconds *int) time.Duration {
	if seconds == nil {
		return jobs.DefaultCapacityWait
	}
	return time.Duration(*seconds) * time.Second
}

func (a shellArgs) options(w *workspace.Manager) jobs.ShellOptions {
	dir := w.Root
	if a.Workdir != "" {
		dir = w.Path(a.Workdir)
	}
	timeout := jobs.ExecutionTimeout
	if a.Protocol == "lsp" {
		timeout = 0
	}
	if a.Timeout != nil {
		timeout = time.Duration(*a.Timeout) * time.Second
	}
	var recordDir string
	mode := a.OutputMode
	if a.RecordDir != "" {
		recordDir = w.Path(a.RecordDir)
		if mode == "" {
			mode = "tail"
		}
	}
	output := capture.OutputOptions{Mode: mode, Bytes: intDefault(a.OutputBytes, capture.DefaultOutputBytes), StripANSI: a.StripANSI}
	return jobs.ShellOptions{
		Command: a.Command, Workdir: dir, RecordDir: recordDir, Timeout: timeout,
		Strict: a.Strict == nil || *a.Strict, Background: a.Background, LSP: a.Protocol == "lsp",
		Output: output, Label: a.Label,
	}
}

func runShell(ctx context.Context, x Execution, a shellArgs, m *jobs.Manager, w *workspace.Manager) (any, error) {
	opts := a.options(w)
	wait := time.Duration(intDefault(a.ForegroundWait, 10)) * time.Second
	ticket, err := m.Reserve(ctx, x.Actor, capacityWait(a.CapacityWait))
	if err != nil {
		return nil, jobToolError(err)
	}
	defer ticket.Release()
	opts.Ticket = ticket
	launch, err := m.LaunchShell(x.Actor, opts)
	if err != nil {
		return nil, jobToolError(err)
	}
	if a.Background {
		return launch.Snapshot(), nil
	}
	v, err := launch.WaitForeground(ctx, wait, func(v jobs.Snapshot) {
		if x.Update != nil {
			x.Update(v)
		}
	})
	out := Output{Value: v}
	if !v.Background {
		out.JobReceipt = jobs.CompletionReceipt(v.ID, v.Status, v.Truncated, nil)
	}
	return out, jobToolError(err)
}
