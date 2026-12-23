package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/watchrun"
)

func TestRuntimeTerminalJobsAreNotReplayedInContext(t *testing.T) {
	zero, seven, signaled := 0, 7, 143
	for _, kind := range []string{"shell", "watch"} {
		for _, tc := range []struct {
			name   string
			status string
			code   *int
			signal string
		}{
			{"zero", "completed", &zero, ""},
			{"nonzero", "completed", &seven, ""},
			{"signal", "completed", nil, "terminated"},
			{"signal_with_code", "completed", &signaled, "terminated"},
			{"cancelled", "cancelled", &seven, "terminated"},
			{"supervision_failure", "failed", &zero, ""},
			{"supervision_failure_nonzero", "failed", &seven, ""},
			{"unknown_exit", "interrupted", nil, ""},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r, _ := runtimeFixture(t, nil)
				seedRuntime(t, r, "Observe canonical job state")
				r.publishJob(jobs.Snapshot{ID: "job", Kind: kind, Owner: "main", Status: "running"})
				_, cursor, err := r.runtimeContext(context.Background(), "main", r.selection, contextCursor{})
				if err != nil {
					t.Fatal(err)
				}
				job := jobs.Snapshot{ID: "job", Kind: kind, Owner: "main", Label: "fixture", Status: tc.status, ExitCode: tc.code, Signal: tc.signal, FinishedAt: "2026-01-01T00:00:00Z"}
				r.publishJob(job)
				m, next, err := r.runtimeContext(context.Background(), "main", r.selection, cursor)
				if err != nil || m != nil {
					t.Fatal("terminal activity emitted context", m, err)
				}
				fresh, _, err := r.runtimeContext(context.Background(), "main", r.selection, contextCursor{})
				if err != nil {
					t.Fatal(err)
				}
				var view runtimeContext
				if err := json.Unmarshal([]byte(fresh.Content), &view); err != nil || len(view.Jobs) != 0 {
					t.Fatal("terminal job retained in fresh baseline", view, err)
				}
				if m, _, err := r.runtimeContext(context.Background(), "main", r.selection, next); err != nil || m != nil {
					t.Fatal("terminal activity emitted context", m, err)
				}

			})
		}
	}
}

func TestRuntimeCommandExitStatusMatchesJobSurfaces(t *testing.T) {
	for _, kind := range []string{"shell", "watch"} {
		for _, code := range []int{0, 7} {
			t.Run(fmt.Sprintf("%s/exit_%d", kind, code), func(t *testing.T) {
				r, _ := runtimeFixture(t, nil)
				seedRuntime(t, r, "Compare job status surfaces")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, cursor, err := r.runtimeContext(ctx, "main", r.selection, contextCursor{})
				if err != nil {
					t.Fatal(err)
				}
				command := fmt.Sprintf("exit %d", code)
				var id string
				if kind == "shell" {
					id, err = launchID(r.jobs().LaunchShell("main", jobs.ShellOptions{Command: command, Workdir: r.Workspace.Root, Timeout: time.Second, Strict: true}))
				} else {
					dir := filepath.Join(r.Workspace.Root, "run")
					if _, err := watchrun.Run(dir, []string{"/bin/sh", "-c", command}, nil, io.Discard, io.Discard); err != nil {
						t.Fatal(err)
					}
					id, err = launchID(r.jobs().StartWatch("main", dir, "", capture.OutputOptions{}, nil))
				}
				if err != nil {
					t.Fatal(err)
				}
				job, err := r.jobs().Wait(ctx, "main", id, nil)
				if err != nil || job.Status != "completed" || job.ExitCode == nil || *job.ExitCode != code {
					t.Fatal("unexpected command completion", job, err)
				}
				listed := r.JobMetadata()
				if len(listed) != 1 || listed[0].Status != job.Status || !reflect.DeepEqual(listed[0].ExitCode, job.ExitCode) {
					t.Fatal("job_list disagrees with completion", listed)
				}
				page, err := r.jobs().Read(ctx, "main", id, jobs.ReadOptions{Limit: 100})
				if err != nil || page.Status != job.Status || page.ExitCode == nil || *page.ExitCode != code {
					t.Fatal("job_read disagrees with completion", page, err)
				}
				var notification struct {
					ID       string `json:"job_id"`
					Kind     string `json:"kind"`
					Label    string `json:"label"`
					Status   string `json:"status"`
					ExitCode *int   `json:"exit_code"`
				}
				if err := json.Unmarshal([]byte(jobExitContent(job)), &notification); err != nil || notification.Status != job.Status || !reflect.DeepEqual(notification.ExitCode, job.ExitCode) {
					t.Fatal("job_exit disagrees with completion", notification, err)
				}
				if notification.ID != job.ID || notification.Kind != job.Kind || notification.Label != job.ReferenceLabel() {
					t.Fatal("job_exit lost job reference metadata", notification, job)
				}
				m, _, err := r.runtimeContext(ctx, "main", r.selection, cursor)
				if err != nil || m != nil {
					t.Fatal("completion duplicated in runtime context", m, err)
				}

			})
		}
	}
}

func TestJobExitIncludesHumanReferenceAndExactID(t *testing.T) {
	for _, label := range []string{"", "Run tests"} {
		t.Run(label, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			manager := jobs.New(ctx, nil)
			defer manager.Close()
			id, err := launchID(manager.LaunchShell("main", jobs.ShellOptions{
				Command: "printf 'reference fixture'", Workdir: t.TempDir(), Timeout: time.Second, Strict: true, Background: true, Label: label,
			}))
			if err != nil {
				t.Fatal(err)
			}
			job, err := manager.Wait(ctx, "main", id, nil)
			if err != nil {
				t.Fatal(err)
			}
			var notice map[string]any
			if err := json.Unmarshal([]byte(jobExitContent(job)), &notice); err != nil {
				t.Fatal(err)
			}
			want := label
			if want == "" {
				want = "printf 'reference fixture'"
			}
			stopped, err := manager.Stop("main", id)
			if err != nil {
				t.Fatal(err)
			}
			if notice["job_id"] != id || notice["kind"] != job.Kind || notice["label"] != want || notice["label"] != stopped.ReferenceLabel() {
				t.Fatal("completion and stop disagree on job identity", notice, stopped.ReferenceLabel())
			}
		})
	}
}
