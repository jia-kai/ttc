package jobs

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func launchID(launch Launch, err error) (string, error) {
	return launch.ID(), err
}

// Fill the entire retention window after the target has finished, before its
// launching call or registered waiter gets to take the result.
func expireLaunch(t *testing.T, m *Manager, id string) {
	t.Helper()
	if err := m.MarkRead("main", map[string]struct{}{id: {}}); err != nil {
		t.Fatal(err)
	}
	for range recentCompletions {
		next, err := m.StartTask("main", TaskOptions{Kind: "fixture"}, func(context.Context, io.Writer, io.Writer) (TaskResult, error) {
			return TaskResult{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := next.Wait(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Wait(t.Context(), "main", id, nil); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), id) {
		t.Fatalf("new wait for evicted job %s: %v", id, err)
	}
}

func TestShellLaunchSurvivesEviction(t *testing.T) {
	for _, mode := range []string{"foreground", "promoted", "background"} {
		t.Run(mode, func(t *testing.T) {
			m := New(t.Context(), nil)
			defer m.Close()
			m.OnState = func(v Snapshot) {
				if mode == "promoted" && v.Kind == "shell" && v.Status == "running" {
					if _, err := m.Promote("main", v.ID); err != nil {
						t.Error(err)
					}
				}
			}
			launch, err := m.LaunchShell("main", ShellOptions{
				Command: "printf result; exit 7", Workdir: t.TempDir(), Timeout: time.Second, Strict: true, Background: mode == "background",
			})
			if err != nil {
				t.Fatal(err)
			}
			m.wg.Wait()
			id := launch.ID()
			expireLaunch(t, m, id)
			if _, err := m.Promote("main", id); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), id) {
				t.Fatalf("promote evicted %s: %v", id, err)
			}
			var v Snapshot
			if mode == "background" {
				v = launch.Snapshot()
			} else {
				v, err = launch.WaitForeground(t.Context(), time.Second, nil)
			}
			if err != nil || v.ID != id || v.Stdout != "result" {
				t.Fatal(v, err)
			}
			if mode == "promoted" {
				if !v.Promoted || v.Status != "running" || v.ExitCode != nil {
					t.Fatal("lost promotion handoff", v)
				}
			} else if v.Status != "completed" || v.ExitCode == nil || *v.ExitCode != 7 {
				t.Fatal("lost terminal result", v)
			}
		})
	}
}

func TestTaskLaunchAndRegisteredWaitSurviveEviction(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	finish := make(chan struct{})
	launch, err := m.StartTask("main/child", TaskOptions{Kind: "subagent"}, func(ctx context.Context, stdout, _ io.Writer) (TaskResult, error) {
		select {
		case <-finish:
			_, err := io.WriteString(stdout, "answer")
			return TaskResult{}, err
		case <-ctx.Done():
			return TaskResult{}, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	id := launch.ID()
	v, err := m.Wait(t.Context(), "main", id, func(Snapshot) {
		close(finish)
		m.wg.Wait()
		expireLaunch(t, m, id)
	})
	if err != nil || v.Status != "completed" || v.Stdout != "answer" || v.ID != id {
		t.Fatal("registered wait", v, err)
	}
	v, err = launch.Wait(t.Context(), nil)
	if err != nil || v.Status != "completed" || v.Stdout != "answer" || v.ID != id {
		t.Fatal("launch wait", v, err)
	}
}
