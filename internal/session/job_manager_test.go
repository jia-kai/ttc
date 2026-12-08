package session

import (
	"context"
	"errors"
	"io"
	"testing"

	"ttc/internal/jobs"
)

func TestJobManagerReadDuringSessionReset(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Old session")
	old := r.Jobs()
	id, err := old.StartTask("main", jobs.TaskOptions{Kind: "shell", Label: "retiring job"}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
		<-ctx.Done()
		return jobs.TaskResult{}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}

	// The frame can read the current manager without first seeing the
	// coordinator's busy update. Don't order this read with the reset.
	read := make(chan *jobs.Manager, 1)
	go func() { read <- r.Jobs() }()
	_, err = r.Command("/new")
	observed := <-read
	if err != nil {
		t.Fatal(err)
	}
	current := r.Jobs()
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
