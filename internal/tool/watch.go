package tool

import (
	"context"
	"errors"
	"strings"
	"time"
	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/prompts"
	"ttc/internal/watchrun"
	"ttc/internal/workspace"
	"unicode"
	"unicode/utf8"
)

type watchArgs struct {
	CapacityWait *int   `json:"wait_capacity_seconds,omitempty"`
	RecordDir    string `json:"record_dir"`
	Label        string `json:"label,omitempty"`
	StripANSI    *bool  `json:"strip_ansi,omitempty"`
}

type tmuxWatchArgs struct {
	CapacityWait *int   `json:"wait_capacity_seconds,omitempty"`
	Command      string `json:"command"`
	Label        string `json:"label,omitempty"`
	RecordDir    string `json:"record_dir"`
	Workdir      string `json:"workdir,omitempty"`
	StripANSI    *bool  `json:"strip_ansi,omitempty"`
}

// normalizeWatchLabel bounds cosmetic text, never command or record identity.
// Both watch tools use the same UTF-8 byte budget as the tmux window label.
func normalizeWatchLabel(label *string) []InputWarning {
	original := *label
	value := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, original)
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > 64 {
		value = value[:64]
		for !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
		value = strings.TrimSpace(value)
	}
	*label = value
	if original == value {
		return nil
	}
	return AdjustedInput("label", original, value)
}

// AddTmuxRun registers durable launches in new tmux windows with local observation.
func AddTmuxRun(r *Registry, m *jobs.Manager, w *workspace.Manager) {
	addTmuxRun(r, m, w, watchrun.TmuxLauncher{}.Launch)
}

type tmuxLaunchFunc func(ctx context.Context, command, label, recordDir, workdir string) (watchrun.TmuxLaunch, error)

func addTmuxRun(r *Registry, m *jobs.Manager, w *workspace.Manager, launchRun tmuxLaunchFunc) {
	Register(r, "tmux_run", prompts.ToolDescription("tmux_run"), map[string]any{
		"command": Property("string"), "label": Property("string"), "record_dir": Property("string"), "workdir": Property("string"),
		"strip_ansi": Property("boolean"), "wait_capacity_seconds": IntegerRange(0, 86400),
	}, []string{"command", "record_dir"}, func(a tmuxWatchArgs) error {
		if err := Required("command", a.Command); err != nil {
			return err
		}
		if err := Required("record_dir", a.RecordDir); err != nil {
			return err
		}
		return nil
	}, func(ctx context.Context, x Execution, a tmuxWatchArgs) (any, error) {
		dir := w.Root
		if a.Workdir != "" {
			dir = w.Path(a.Workdir)
		}
		ticket, err := m.Reserve(ctx, x.Actor, capacityWait(a.CapacityWait))
		if err != nil {
			return nil, jobToolError(err)
		}
		defer ticket.Release()
		run, err := launchRun(ctx, a.Command, a.Label, w.Path(a.RecordDir), dir)
		result := map[string]any{"record_dir": run.RecordDir}
		if err != nil {
			result["status"] = "launch_failed"
			if run.Started {
				result["status"] = "launch_unknown"
			}
			result["error"] = err.Error()
			return result, nil
		}
		result["status"] = "launched_unobserved"
		ready, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err = watchrun.WaitReady(ready, run.RecordDir); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				result["error"] = prompts.TmuxWatchReadinessTimeout
			} else {
				result["error"] = err.Error()
			}
			return result, nil
		}
		launch, err := m.StartWatch(x.Actor, run.RecordDir, a.Label, capture.OutputOptions{StripANSI: a.StripANSI}, ticket)
		if err != nil {
			result["error"] = err.Error()
			return result, nil
		}
		result["job_id"] = launch.ID()
		result["status"] = "watching"
		result["watcher"] = launch.Snapshot()
		return result, nil
	}, func(a *tmuxWatchArgs) []InputWarning { return normalizeWatchLabel(&a.Label) })
	r.SetProjector("tmux_run", projectTmuxRun)
}

// AddTmuxRunStop registers termination of the workload identified by its records.
func AddTmuxRunStop(r *Registry, w *workspace.Manager) {
	type args struct {
		RecordDir string `json:"record_dir"`
	}
	Register(r, "tmux_run_stop", prompts.ToolDescription("tmux_run_stop"), map[string]any{"record_dir": Property("string")}, []string{"record_dir"}, func(a args) error {
		return Required("record_dir", a.RecordDir)
	}, func(ctx context.Context, _ Execution, a args) (any, error) {
		dir := w.Path(a.RecordDir)
		finished, err := watchrun.Stop(ctx, dir)
		if err != nil {
			return nil, err
		}
		status := "signal_sent"
		if finished {
			status = "already_finished"
		}
		return map[string]string{"record_dir": dir, "status": status}, nil
	})
	r.SetProjector("tmux_run_stop", projectTmuxRunStop)
}

// AddTmuxRunReattach registers observation of externally owned watch-run records. The
// resulting job supports job_read/list/stop; stopping it never kills workload.
func AddTmuxRunReattach(r *Registry, m *jobs.Manager, w *workspace.Manager) {
	Register(r, "tmux_run_reattach", prompts.ToolDescription("tmux_run_reattach"), map[string]any{
		"record_dir": Property("string"), "label": Property("string"), "strip_ansi": Property("boolean"),
		"wait_capacity_seconds": IntegerRange(0, 86400),
	}, []string{"record_dir"}, func(a watchArgs) error { return Required("record_dir", a.RecordDir) }, func(ctx context.Context, x Execution, a watchArgs) (any, error) {
		ticket, err := m.Reserve(ctx, x.Actor, capacityWait(a.CapacityWait))
		if err != nil {
			return nil, jobToolError(err)
		}
		defer ticket.Release()
		launch, err := m.StartWatch(x.Actor, w.Path(a.RecordDir), a.Label, capture.OutputOptions{StripANSI: a.StripANSI}, ticket)
		if err != nil {
			return nil, jobToolError(err)
		}
		return launch.Snapshot(), nil
	}, func(a *watchArgs) []InputWarning { return normalizeWatchLabel(&a.Label) })
	r.SetProjector("tmux_run_reattach", projectShell)
}
