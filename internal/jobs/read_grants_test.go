package jobs

import (
	"context"
	"errors"
	"io"
	"testing"

	"ttc/internal/lsp"
)

func TestReadGrantsAreReadOnlyAndActorScoped(t *testing.T) {
	ctx := context.Background()
	m := New(ctx, nil)
	defer m.Close()
	release := make(chan struct{})
	id, err := m.startTaskID("main", TaskOptions{Kind: "fixture"}, func(ctx context.Context, out, _ io.Writer) (TaskResult, error) {
		io.WriteString(out, "hello\n")
		select {
		case <-release:
		case <-ctx.Done():
		}
		return TaskResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	actor := "main/child_one"
	if err := m.ValidateReadGrants("main", []string{id, "missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := m.Read(ctx, actor, id, ReadOptions{Limit: 100}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	m.AddReadGrants(actor, []string{id, id})
	m.mu.Lock()
	m.jobs[id].view.command = "private command"
	m.mu.Unlock()
	for _, ids := range []map[string]struct{}{nil, {id: {}}} {
		opts := ListOptions{IDs: ids, State: "all", Details: true}
		if got, err := m.ListMetadata(actor, opts); err != nil || len(got) != 1 || got[0].ID != id || !got[0].ReadOnly || got[0].Command != "private command" {
			t.Fatal(got, err)
		}
		if got, err := m.ListMetadata("main", opts); err != nil || len(got) != 1 || got[0].ReadOnly || got[0].Command != "private command" {
			t.Fatal(got, err)
		}
	}
	if got, err := m.ListMetadata("main/child_other", ListOptions{IDs: map[string]struct{}{id: {}}, Kind: "shell"}); !errors.Is(err, ErrNotFound) || got != nil {
		t.Fatal("kind filter masked inaccessible ID", got, err)
	}
	if _, err := m.Read(ctx, actor, id, ReadOptions{Limit: 100}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Read(ctx, "main/child_other", id, ReadOptions{Limit: 100}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := m.View(actor, id); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := m.Stop(actor, id); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := m.QueryLSP(ctx, actor, id, lsp.Query{}); err == nil {
		t.Fatal("grant allowed LSP query")
	} else if e, ok := err.(*lsp.Error); !ok || e.Code != "not_found" {
		t.Fatal(err)
	}
	close(release)
	if _, err := m.Wait(ctx, "main", id, nil); err != nil {
		t.Fatal(err)
	}
	opts := ListOptions{State: "unread", Details: true, IDs: map[string]struct{}{id: {}}}
	if got, err := m.ListMetadata(actor, opts); err != nil || len(got) != 1 || !got[0].ReadOnly || !got[0].Unread || got[0].Command != "private command" {
		t.Fatal(got, err)
	}
	if err := m.MarkRead("main", opts.IDs); err != nil {
		t.Fatal(err)
	}
	if got, err := m.ListMetadata(actor, opts); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if got, err := m.ListMetadata(actor, ListOptions{State: "all"}); err != nil || len(got) != 1 || got[0].Unread {
		t.Fatal("acknowledged result should remain listed without unread", got, err)
	}
	result, err := m.Read(ctx, actor, id, ReadOptions{Limit: 100, Grep: "hello"})
	if err != nil || result.Output != "hello\n" {
		t.Fatal(result, err)
	}
	m.ClearReadGrants(actor)
	if got, err := m.ListMetadata(actor, opts); !errors.Is(err, ErrNotFound) || got != nil {
		t.Fatal("unread filter masked inaccessible ID", got, err)
	}
	if _, err := m.Read(ctx, actor, id, ReadOptions{Limit: 100}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}
