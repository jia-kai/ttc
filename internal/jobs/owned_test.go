package jobs

import (
	"context"
	"io"
	"testing"
	"time"
)

func TestOwnedCleanupJoinsPublicationAndClosesRegistration(t *testing.T) {
	notifying, release := make(chan struct{}), make(chan struct{})
	m := New(context.Background(), func(Snapshot) { close(notifying); <-release })
	defer m.Close()
	m.BeginOwned("main/child")
	id, err := m.startTaskID("main/child", TaskOptions{Kind: "fixture", Background: true}, func(ctx context.Context, _, _ io.Writer) (TaskResult, error) { return TaskResult{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	<-notifying
	if _, err := m.Wait(context.Background(), "main", id, nil); err != nil {
		t.Fatal(err)
	}
	joined := make(chan struct{})
	go func() { m.StopOwned("main/child"); close(joined) }()
	select {
	case <-joined:
		t.Fatal("cleanup returned before publication finished")
	case <-time.After(10 * time.Millisecond):
	}
	close(release)
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("cleanup failed to join")
	}
	if _, err := m.StartTask("main/child", TaskOptions{Kind: "fixture"}, func(context.Context, io.Writer, io.Writer) (TaskResult, error) {
		t.Error("closed scope ran work")
		return TaskResult{}, nil
	}); err == nil {
		t.Fatal("closed scope accepted registration")
	}
}

func TestFlatActorScopes(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	for _, owner := range []string{"sub:a", "sub:a:b", "main/btw_one"} {
		if _, err := m.StartTask(owner, TaskOptions{Kind: "fixture"}, holdJob); err != nil {
			t.Fatal(err)
		}
	}
	m.StopOwned("sub:a")
	if got := m.Metadata("main"); len(got) != 3 || got[0].Status != "cancelled" || got[1].Status != "running" || got[2].Status != "running" {
		t.Fatalf("root inventory after actor cleanup: %+v", got)
	}
	if got := m.Metadata("sub:a"); len(got) != 1 || got[0].Owner != "sub:a" {
		t.Fatalf("actor inventory: %+v", got)
	}
}
