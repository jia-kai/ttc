package jobs

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

func newShellCommand(ctx context.Context, options ShellOptions) *exec.Cmd {
	args := []string{"-c", options.Command}
	if options.Strict {
		args = []string{"-eu", "-c", options.Command}
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", args...)
	cmd.Dir = options.Workdir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killShellGroup(cmd) }
	return cmd
}

func killShellGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

func shellSignal(state *os.ProcessState) string {
	if ws, ok := state.Sys().(syscall.WaitStatus); ok {
		return ws.Signal().String()
	}
	return ""
}
