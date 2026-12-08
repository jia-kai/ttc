package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
)

func TestCoordinatorOwnsLifecycleAfterStart(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	c := r.Coordinator()
	ready, release := make(chan struct{}), make(chan struct{})
	r.Provider = &childProvider{stream: func(ctx context.Context, _ llm.Request, emit func(llm.StreamEvent) error) error {
		close(ready)
		select {
		case <-release:
			return emit(llm.StreamEvent{Kind: "text", Text: "Done"})
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	result := make(chan error, 1)
	input := &llm.Message{Type: llm.TypeUserInput, Content: "Standalone turn"}
	go func() { _, err := r.Run(input); result <- err }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("standalone turn did not reach inference")
	}
	if err := c.Start(ControlEffects{}); err == nil {
		t.Fatal("coordinator started during a standalone turn")
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	startCoordinator(t, r, ControlEffects{})
	sessionID := r.Current()
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"command", func() error { _, err := r.Command("/new"); return err }},
		{"load", func() error { return r.Load(sessionID) }},
		{"run", func() error { _, err := r.Run(input); return err }},
		{"prepared input", func() error {
			_, err := r.RunInput(r.PrepareInput(contextbuild.Input{Text: "Standalone ticket"}))
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); err == nil || !strings.Contains(err.Error(), "use Submit") {
				t.Fatalf("standalone entry did not reject a running coordinator: %v", err)
			}
		})
	}
	if r.Current() != sessionID {
		t.Fatal("rejected standalone operations changed the session")
	}
	id := coordinatorSubmit(t, c, Request{Kind: RequestCommand, Command: "/new"})
	if result := coordinatorResult(t, c, id); result.Err != nil || r.Current() == sessionID {
		t.Fatalf("coordinator did not switch sessions: %+v", result)
	}
}

func TestRuntimeCloseJoinsStandaloneWork(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	ready, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	r.Provider = &childProvider{stream: func(ctx context.Context, _ llm.Request, _ func(llm.StreamEvent) error) error {
		close(ready)
		<-ctx.Done()
		close(canceled)
		<-release
		return ctx.Err()
	}}
	go func() { _, _ = r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Wait for shutdown"}) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("standalone turn did not reach inference")
	}
	done := make(chan struct{}, 2)
	for range 2 {
		go func() { r.Close(); done <- struct{}{} }()
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not cancel its standalone turn")
	}
	select {
	case <-done:
		t.Fatal("runtime closed before its canceled turn could settle")
	default:
	}
	close(release)
	released = true
	for range 2 {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("runtime did not close")
		}
	}
	if err := r.Coordinator().Start(ControlEffects{}); err == nil {
		t.Fatal("coordinator started after shutdown")
	}
}

func TestStandalonePublicationSurvivesCoordinatorStart(t *testing.T) {
	r, events := runtimeFixture(t, nil)
	// Background work can reserve a publication, then wait for routing while
	// the coordinator starts. It must still reach the standalone observer.
	p := r.reservePublications(1)
	defer p.release()
	if err := r.Coordinator().Start(ControlEffects{}); err != nil {
		t.Fatal(err)
	}
	r.emitReserved(p, Event{Kind: "status", Text: "reserved before start"})
	p.flushObserver()
	select {
	case e := <-events:
		if e.Text != "reserved before start" {
			t.Fatalf("unexpected event: %+v", e)
		}
	default:
		t.Fatal("publication changed delivery mode after reservation")
	}
}

func TestRuntimeCloseCancelsLoadPreparation(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "Load source")
	source := r.Current()
	ready := make(chan struct{})
	r.Provider = &childProvider{estimate: func(ctx context.Context, _ llm.Request) (llm.InputEstimate, error) {
		close(ready)
		<-ctx.Done()
		return llm.InputEstimate{}, ctx.Err()
	}}
	loaded := make(chan error, 1)
	go func() { loaded <- r.Load(source) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("load did not reach accounting preparation")
	}
	closed := make(chan struct{})
	go func() { r.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		r.cancel() // Allow teardown even if Close stopped canceling the load.
		t.Fatal("close waited for load without canceling it")
	}
	if err := <-loaded; !errors.Is(err, context.Canceled) || r.Current() != source {
		t.Fatalf("canceled load changed the session or returned the wrong error: %v", err)
	}
}
