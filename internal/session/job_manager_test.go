package session

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"ttc/internal/jobs"
)

func startTaskID(m *jobs.Manager, owner string, options jobs.TaskOptions, run func(context.Context, io.Writer, io.Writer) (jobs.TaskResult, error)) (string, error) {
	return launchID(m.StartTask(owner, options, run))
}

func TestJobManagerReadDuringSessionReset(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Old session")
	old := r.jobs()
	id, err := startTaskID(old, "main", jobs.TaskOptions{Kind: "shell", Label: "retiring job"}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
		<-ctx.Done()
		return jobs.TaskResult{}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}

	// The frame can read the current manager without first seeing the
	// coordinator's busy update. Don't order this read with the reset.
	read := make(chan *jobs.Manager, 1)
	go func() { read <- r.jobs() }()
	_, err = r.Command("/new")
	observed := <-read
	if err != nil {
		t.Fatal(err)
	}
	current := r.jobs()
	if current == nil || current == old || len(current.Metadata("main")) != 0 {
		t.Fatal("session reset did not install a fresh job manager")
	}
	if observed != old && observed != current {
		t.Fatal("concurrent lookup returned neither the old nor the new job manager")
	}
	if _, err := old.View("main", id); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("retired manager still exposes the old job: %v", err)
	}
}

func TestJobInspectionDuringCoordinatedSwitch(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Old session")
	c := startCoordinator(t, r, ControlEffects{})
	closing, release := make(chan struct{}), make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	id, err := startTaskID(r.jobs(), "main", jobs.TaskOptions{Kind: "shell", Label: "retiring job"}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
		<-ctx.Done()
		close(closing)
		<-release
		return jobs.TaskResult{}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	requestID := coordinatorSubmit(t, c, Request{Kind: RequestCommand, Command: "/new"})
	select {
	case <-closing:
	case <-time.After(5 * time.Second):
		t.Fatal("session switch did not start retiring its jobs")
	}
	// No frontend updates are drained until after inspection. The new session
	// cannot settle yet, but readers can inspect the retiring manager directly.
	if live := r.LiveJobs(); len(live) != 1 || live[0].ID != id {
		t.Fatalf("retiring manager returned unexpected jobs: %+v", live)
	}
	if view, err := r.InspectJob(id, ""); err != nil || view.Actor != "main" {
		t.Fatalf("retiring job was not inspectable: %+v, %v", view, err)
	}
	close(release)
	released = true
	if res := coordinatorResult(t, c, requestID); res.Err != nil {
		t.Fatal(res.Err)
	}
	if _, err := r.InspectJob(id, ""); !errors.Is(err, jobs.ErrNotFound) || len(r.LiveJobs()) != 0 {
		t.Fatalf("retired job is still visible after the switch: %v", err)
	}
}
