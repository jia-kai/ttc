package jobs

import (
	"context"
	"io"
	"reflect"
	"slices"
	"testing"
	"time"

	"ttc/internal/capture"
)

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
		m.jobs[fixture.id] = &job{
			ctx:       m.ctx,
			startedAt: at,
			view:      Snapshot{ID: fixture.id, Owner: "main", Status: fixture.status, StartedAt: at.Format(time.RFC3339Nano)},
			stdout:    m.pool.NewBuffer(capture.CallLimit / 2), stderr: m.pool.NewBuffer(capture.CallLimit / 2),
			cancel: func() {}, done: done,
		}
	}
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
		if got := ids(m.Live()); !reflect.DeepEqual(got, []string{"z", "b", "c", "a"}) {
			t.Fatalf("refresh %d reordered jobs: %v", refresh, got)
		}
	}
	if got := ids(m.List("main", false)); !reflect.DeepEqual(got, []string{"a", "b", "c", "z"}) {
		t.Fatal("List no longer uses ID order", got)
	}
	if got := ids(m.Metadata("main")); !reflect.DeepEqual(got, []string{"a", "b", "c", "f", "z"}) {
		t.Fatal("Metadata no longer uses ID order", got)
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
		m.jobs[fixture.id] = &job{
			ctx: m.ctx, cancel: func() {}, done: done,
			startedAt: fixture.started, finishedAt: fixture.finished,
			view: Snapshot{ID: fixture.id, Kind: fixture.kind, Status: fixture.status, Owner: "main", StartedAt: format(fixture.started), FinishedAt: format(fixture.finished)},
		}
	}
	for _, tc := range []struct {
		kind    string
		all     bool
		wantIDs []string
	}{
		{"", false, []string{"b", "c", "r"}},
		{"", true, []string{"f", "q", "b", "c", "t", "r"}},
		{"shell", false, []string{"b", "r"}},
		{"subagent", true, []string{"c", "t"}},
	} {
		for _, details := range []bool{false, true} {
			var gotIDs []string
			for _, v := range m.ListMetadata("main", tc.kind, tc.all, details) {
				gotIDs = append(gotIDs, v.ID)
			}
			if !slices.Equal(gotIDs, tc.wantIDs) {
				t.Errorf("ListMetadata(kind=%q, all=%v, details=%v) = %v, want %v", tc.kind, tc.all, details, gotIDs, tc.wantIDs)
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
	task, err := m.StartTask("main", TaskOptions{Kind: "subagent", Label: "task", Background: true}, worker)
	if err != nil {
		t.Fatal(err)
	}
	shell, err := m.Start("main", "sleep 10", t.TempDir(), 0, true, true, capture.OutputOptions{}, "")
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
			id, err = m.Start("main", "true", t.TempDir(), 0, true, true, capture.OutputOptions{}, "")
		} else {
			id, err = m.StartTask("main", TaskOptions{Kind: "subagent", Label: "task", Background: true}, func(context.Context, io.Writer, io.Writer) (TaskResult, error) {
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
