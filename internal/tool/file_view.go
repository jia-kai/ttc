package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"ttc/internal/cas"
	"ttc/internal/prompts"
	"ttc/internal/render"
	"ttc/internal/workspace"
)

// fileResult separates mutation presentation from the model-facing value.
// Diffs are captured once from immutable snapshots, never from live files.
type fileResult struct {
	value           any
	summary, detail string
}

// mutationResult preserves actual filesystem effects even when recording history
// failed. A committed ID is not evidence that a particular path was applied.
func mutationResult(ctx context.Context, blobs cas.Reader, value any, res workspace.Result, err error, patch bool) (fileResult, error) {
	if err != nil {
		applied, remaining := []string{}, []string{}
		for _, change := range res.Changes {
			if change.Applied {
				applied = append(applied, change.Path)
			} else {
				remaining = append(remaining, change.Path)
			}
		}
		if len(applied) != 0 {
			code := "execution_failed"
			if errors.Is(err, context.Canceled) {
				code = "cancelled"
			}
			if errors.Is(err, context.DeadlineExceeded) {
				code = "timeout"
			}
			if patch {
				code = "partial_patch"
			}
			details := map[string]any{
				"applied": applied, "remaining": remaining,
				"history_recorded": res.HistoryRecorded,
				"undoable":         res.HistoryRecorded,
				"retry_safe":       false,
			}
			message := fmt.Sprintf(prompts.ToolAppliedMutation, err)
			if res.HistoryRecorded {
				details["change_id"] = res.ChangeID
			} else {
				message += prompts.ToolMutationHistoryMissing
			}
			err = &Error{Code: code, Message: message, Details: details}
		}
	}
	return presentFiles(ctx, blobs, value, res.Changes), err
}

type diffCapture struct {
	buffer    bytes.Buffer // Do not embed: promoted ReadFrom would bypass Write's budget through io.Copy.
	remaining *int         // Shared byte budget for every changed path in one tool call.
	truncated bool
}

func (w *diffCapture) Write(p []byte) (int, error) {
	n := min(len(p), *w.remaining)
	w.buffer.Write(p[:n])
	*w.remaining -= n
	w.truncated = w.truncated || n < len(p)
	return len(p), nil // Drain discarded output until the process exits or times out.
}

// runDiff passes verified bytes to GNU diff without publishing a temporary
// file. The first input comes from stdin and the second from an inherited fd.
func runDiff(ctx context.Context, before, after []byte, output io.Writer, options ...string) error {
	fd, err := unix.MemfdCreate("ttc-diff", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), "ttc-diff")
	defer file.Close()
	if _, err := file.WriteAt(after, 0); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "diff", append(options, "--", "-", "/proc/self/fd/3")...)
	cmd.ExtraFiles = []*os.File{file}
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin, cmd.Stdout = bytes.NewReader(before), output
	cmd.WaitDelay = 100 * time.Millisecond
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		return err
	}
	return nil
}

func mutationDiff(ctx context.Context, blobs cas.Reader, change workspace.PathChange, path string, output io.Writer) error {
	before, err := change.Before.ReadSnapshot(blobs, workspace.MaxFileBytes)
	if err != nil {
		return err
	}
	after, err := change.After.ReadSnapshot(blobs, workspace.MaxFileBytes)
	if err != nil {
		return err
	}
	return runDiff(ctx, before, after, output, "-u", "--label", path, "--label", path)
}

func presentFiles(ctx context.Context, blobs cas.Reader, value any, changes []workspace.PathChange) fileResult {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	remaining := 256 << 10
	var detail strings.Builder
	var preview []string
	for _, change := range changes {
		if !change.Applied {
			continue
		}
		path := render.Clean(change.Path)
		detail.WriteString("### " + render.EscapeInline(path) + "\n\n")
		diff := ""
		note := ""
		if remaining == 0 || ctx.Err() != nil {
			note = prompts.ToolDiffBudgetExhausted
		} else {
			capture := &diffCapture{remaining: &remaining}
			if err := mutationDiff(ctx, blobs, change, path, capture); err != nil {
				note = prompts.ToolDiffUnavailable + err.Error()
			} else {
				diff = render.Clean(capture.buffer.String())
				if capture.truncated {
					note = prompts.ToolDiffTruncated
				}
			}
		}
		if diff == "" && note == "" {
			note = prompts.ToolDiffNoChanges
			if !change.Before.Exists && change.After.Exists {
				note = prompts.ToolDiffCreatedEmpty
			} else if change.Before.Exists && !change.After.Exists {
				note = prompts.ToolDiffDeletedEmpty
			}
		}
		if diff != "" {
			detail.WriteString(render.Fence(diff, "diff") + "\n")
		}
		if note != "" {
			detail.WriteString(render.EscapeInline(note) + "\n\n")
		}
		if len(preview) < 6 {
			preview = append(preview, shortDiffLine(path))
			for _, line := range strings.Split(diff, "\n") {
				if len(preview) == 6 {
					break
				}
				if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
					preview = append(preview, shortDiffLine(line))
				}
			}
			if note != "" && len(preview) < 6 {
				preview = append(preview, shortDiffLine(note))
			}
		}
	}
	result := fileResult{value: value, detail: detail.String()}
	if len(preview) != 0 {
		result.summary = "\n\n" + render.Fence(strings.Join(preview, "\n"), "diff")
	}
	return result
}

func shortDiffLine(text string) string {
	runes := []rune(render.Clean(text))
	if len(runes) > 120 {
		return string(runes[:120]) + "…"
	}
	return strings.ReplaceAll(strings.ReplaceAll(string(runes), "\n", " "), "\t", " ")
}
