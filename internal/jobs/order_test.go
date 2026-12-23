package jobs

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"ttc/internal/capture"
)

func addOrderFixture(m *Manager, j *job) {
	m.jobs[j.view.ID] = j
	if j.view.Status == "running" {
		m.active[j.view.ID] = j
	}
}

func TestLiveStableStartOrderAndSnapshotListsKeepIDOrder(t *testing.T) {
	m := New(context.Background(), nil)
	defer m.Close()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, fixture := range []struct {
		id     string
		delta  time.Duration
		status string
	}{{"z", 0, "running"}, {"c", 100 * time.Millisecond, "running"}, {"b", 100 * time.Millisecond, "running"}, {"a", 200 * time.Millisecond, "running"}, {"f", -time.Second, "completed"}} {
		at := base.Add(fixture.delta)
		done := make(chan struct{})
		close(done)
		addOrderFixture(m, &job{
			ctx:       m.ctx,
			startedAt: at,
			view:      Snapshot{ID: fixture.id, Owner: "main", Status: fixture.status, StartedAt: at.Format(time.RFC3339Nano)},
			stdout:    m.pool.NewBuffer(capture.CallLimit / 2), stderr: m.pool.NewBuffer(capture.CallLimit / 2),
			cancel: func() {}, done: done,
		})
	}
	addOrderFixture(m, &job{view: Snapshot{ID: "hidden", Kind: "list", Status: "completed", Owner: "main"}})
	ids := func(snapshots []Snapshot) []string {
		out := make([]string, len(snapshots))
		for i, v := range snapshots {
			out[i] = v.ID
		}
		return out
	}
	for refresh := range 100 {
		m.jobs["z"].stdout.Write([]byte("output"))
		m.jobs["c"].view.Label = "refreshed label"
		if got := ids(m.Live()); !slices.Equal(got, []string{"z", "b", "c", "a"}) {
			t.Fatalf("refresh %d reordered jobs: %v", refresh, got)
		}
	}
	want := []string{"a", "b", "c", "f", "z"}
	if got := m.ListPreviews("main"); !slices.Equal(ids(got), want) || got[4].Stdout == "" {
		t.Fatal("unexpected preview inventory", got)
	}
	if got := m.Metadata("main"); !slices.Equal(ids(got), want) || got[4].Stdout != "" {
		t.Fatal("unexpected metadata inventory", got)
	}
}

func TestListMetadataNewestSchedulerChangeFirst(t *testing.T) {
	m := New(context.Background(), nil)
	defer m.Close()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	format := func(at time.Time) string {
		if at.IsZero() {
			return ""
		}
		return at.Format(time.RFC3339Nano)
	}
	for _, fixture := range []struct {
		id, kind, status  string
		started, finished time.Time
	}{
		{"r", "shell", "running", base, time.Time{}},
		{"c", "subagent", "running", base.Add(time.Nanosecond), time.Time{}},
		{"b", "shell", "running", base.Add(time.Nanosecond), time.Time{}},
		{"t", "subagent", "completed", base.Add(-time.Hour), base.Add(time.Nanosecond)},
		{"q", "shell", "cancelled", base.Add(-time.Minute), base.Add(2 * time.Nanosecond)},
		{"f", "shell", "failed", base.Add(3 * time.Nanosecond), time.Time{}},
	} {
		done := make(chan struct{})
		close(done)
		addOrderFixture(m, &job{
			ctx: m.ctx, cancel: func() {}, done: done,
			startedAt: fixture.started, finishedAt: fixture.finished,
			view: Snapshot{ID: fixture.id, Kind: fixture.kind, Status: fixture.status, Owner: "main", StartedAt: format(fixture.started), FinishedAt: format(fixture.finished)},
		})
	}
	for _, tc := range []struct {
		kind    string
		state   string
		wantIDs []string
	}{
		{"", "", []string{"b", "c", "r"}},
		{"", "all", []string{"f", "q", "b", "c", "t", "r"}},
		{"shell", "running", []string{"b", "r"}},
		{"subagent", "all", []string{"c", "t"}},
		{"", "unread", []string{"f", "q", "t"}},
		{"shell", "unread", []string{"f", "q"}},
	} {
		for _, details := range []bool{false, true} {
			var gotIDs []string
			list, err := m.ListMetadata("main", ListOptions{Kind: tc.kind, State: tc.state, Details: details})
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range list {
				gotIDs = append(gotIDs, v.ID)
			}
			if !slices.Equal(gotIDs, tc.wantIDs) {
				t.Errorf("ListMetadata(kind=%q, state=%q, details=%v) = %v, want %v", tc.kind, tc.state, details, gotIDs, tc.wantIDs)
			}
		}
	}
}

func TestLaunchTimestampRetainsPrecision(t *testing.T) {
	m := New(context.Background(), nil)
	defer m.Close()
	worker := func(ctx context.Context, _, _ io.Writer) (TaskResult, error) {
		<-ctx.Done()
		return TaskResult{}, ctx.Err()
	}
	before := time.Now().UTC()
	task, err := m.startTaskID("main", TaskOptions{Kind: "subagent", Label: "task", Background: true}, worker)
	if err != nil {
		t.Fatal(err)
	}
	shell, err := launchID(m.LaunchShell("main", ShellOptions{Command: "sleep 10", Workdir: t.TempDir(), Strict: true, Background: true}))
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range []string{task, shell} {
		j := m.jobs[id]
		at, err := time.Parse(time.RFC3339Nano, j.view.StartedAt)
		if err != nil || !at.Equal(j.startedAt) || at.Before(before) || at.After(after) {
			t.Fatalf("launch timestamp lost precision: %q, %v", j.view.StartedAt, err)
		}
	}
}

func TestCompletionTimestampRetainsPrecision(t *testing.T) {
	m := New(context.Background(), nil)
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, kind := range []string{"shell", "task"} {
		before := time.Now().UTC()
		var id string
		var err error
		if kind == "shell" {
			id, err = launchID(m.LaunchShell("main", ShellOptions{Command: "true", Workdir: t.TempDir(), Strict: true, Background: true}))
		} else {
			id, err = m.startTaskID("main", TaskOptions{Kind: "subagent", Label: "task", Background: true}, func(context.Context, io.Writer, io.Writer) (TaskResult, error) {
				return TaskResult{}, nil
			})
		}
		if err != nil {
			t.Fatal(err)
		}
		view, err := m.Wait(ctx, "main", id, nil)
		if err != nil {
			t.Fatal(err)
		}
		after := time.Now().UTC()
		finished, err := time.Parse(time.RFC3339Nano, view.FinishedAt)
		m.mu.Lock()
		stored := m.jobs[id].finishedAt
		m.mu.Unlock()
		if err != nil || !finished.Equal(stored) || finished.Before(before) || finished.After(after) {
			t.Fatalf("%s completion timestamp lost precision: %q, %v", kind, view.FinishedAt, err)
		}
	}
}
