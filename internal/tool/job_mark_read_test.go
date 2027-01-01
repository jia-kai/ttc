package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"ttc/internal/jobs"
)

func finishedUnreadJob(t *testing.T, m *jobs.Manager, actor, kind string) string {
	t.Helper()
	launch, err := m.StartTask(actor, jobs.TaskOptions{Kind: kind, Background: true}, func(context.Context, io.Writer, io.Writer) (jobs.TaskResult, error) {
		return jobs.TaskResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := launch.Wait(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	return launch.ID()
}

type unreadListing struct {
	Jobs     []jobs.Metadata `json:"jobs"`
	Children []ChildView     `json:"children"`
	Omitted  int             `json:"omitted_count"`
	ListID   string          `json:"list_job_id"`
}

func decodeListing(t *testing.T, rec Record) unreadListing {
	t.Helper()
	ok(t, rec)
	var got unreadListing
	if err := json.Unmarshal(rec.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got.Jobs == nil || strings.Contains(string(rec.Result), `"unread_finished"`) || strings.Contains(string(rec.Result), `"unread_omitted_count"`) {
		t.Fatal(string(rec.Result))
	}
	return got
}

func checkUnreadListing(t *testing.T, rec Record, want ...string) unreadListing {
	t.Helper()
	got := decodeListing(t, rec)
	if len(got.Jobs) != len(want) || strings.Count(rec.ProjectedText(), "*unread*") != len(want) {
		t.Fatalf("want unread jobs %v, got %s", want, rec.ProjectedText())
	}
	for i, job := range got.Jobs {
		if job.ID != want[i] || !job.Unread {
			t.Fatalf("want unread job %s, got %+v", want[i], job)
		}
	}
	return got
}

func TestJobMarkReadTransition(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	first := finishedUnreadJob(t, m, x.Actor, "shell")
	second := finishedUnreadJob(t, m, x.Actor, "shell")
	other := finishedUnreadJob(t, m, x.Actor, "watch")
	list := func(args string) Record { return invoke(t, r, w, x, req, "job_list", args) }
	for _, args := range []string{`{}`, `{"state":"running"}`} {
		checkUnreadListing(t, list(args))
	}
	const shells = `{"state":"unread","kind":"shell"}`
	checkUnreadListing(t, list(shells), second, first)
	checkUnreadListing(t, list(fmt.Sprintf(`{"state":" UNREAD ","job_ids":[%q]}`, first)), first)
	mark := func(args string, count int) {
		t.Helper()
		rec := invoke(t, r, w, x, req, "job_mark_read", args)
		ok(t, rec)
		var result struct {
			Count int `json:"marked_count"`
		}
		if err := json.Unmarshal(rec.Result, &result); err != nil || result.Count != count || !strings.Contains(rec.ProjectedText(), fmt.Sprintf("marked_count: %d", count)) {
			t.Fatal(string(rec.Result), rec.ProjectedText(), err)
		}
	}
	mark(fmt.Sprintf(`{"ids":[%q,%q]}`, second, second), 1)
	checkUnreadListing(t, list(shells), first)
	checkUnreadListing(t, list(fmt.Sprintf(`{"state":"unread","job_ids":[%q]}`, second)))
	rec := list(`{"state":"all","kind":"shell"}`)
	got := decodeListing(t, rec)
	if len(got.Jobs) != 2 || got.Jobs[0].ID != second || got.Jobs[0].Unread || got.Jobs[1].ID != first || !got.Jobs[1].Unread {
		t.Fatal(got.Jobs)
	}
	if text := rec.ProjectedText(); strings.Count(text, "*unread*") != 1 || strings.Contains(text, "unread_finished") {
		t.Fatal(text)
	}
	mark(fmt.Sprintf(`{"ids":[%q,%q,%q]}`, second, first, first), 2)
	checkUnreadListing(t, list(shells))
	checkUnreadListing(t, list(`{"state":"unread"}`), other)
	mark(`{"ids":"*"}`, 1)
	mark(`{"ids":"*"}`, 0)
	checkUnreadListing(t, list(`{"state":"unread"}`))
}

func TestJobMarkReadValidationAndPermissions(t *testing.T) {
	r, w, x, _ := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	child := x
	child.Actor = "main/child_one"
	own := finishedUnreadJob(t, m, child.Actor, "shell")
	private := finishedUnreadJob(t, m, x.Actor, "shell")
	shared := finishedUnreadJob(t, m, x.Actor, "shell")
	m.AddReadGrants(child.Actor, []string{shared})
	visible := r.Invoke(t.Context(), child, "job_list", []byte(fmt.Sprintf(`{"state":"unread","job_ids":[%q]}`, shared)))
	if got := checkUnreadListing(t, visible, shared); len(got.Jobs) != 1 || !got.Jobs[0].ReadOnly {
		t.Fatal(string(visible.Result))
	}
	running, err := m.StartTask(child.Actor, jobs.TaskOptions{Kind: "shell"}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
		<-ctx.Done()
		return jobs.TaskResult{}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{
		`{}`, `{"ids":null}`, `{"ids":[]}`, `{"ids":"job_a"}`, fmt.Sprintf(`{"ids":[%q,42]}`, own),
		`{"ids":["*"]}`, fmt.Sprintf(`{"ids":[%q,"*"]}`, own),
		fmt.Sprintf(`{"ids":[%q,%q]}`, own, running.ID()),
		fmt.Sprintf(`{"ids":[%q,%q]}`, own, shared),
		fmt.Sprintf(`{"ids":[%q,%q]}`, own, private),
		fmt.Sprintf(`{"ids":[%q,"missing_a",%q,"missing_b","missing_a"]}`, own, private),
	} {
		rec := r.Invoke(t.Context(), child, "job_mark_read", []byte(args))
		if !strings.Contains(string(rec.Result), `"ok":false`) || strings.Contains(string(rec.Result), `"marked_count"`) {
			t.Fatalf("%s: %s", args, rec.Result)
		}
		if strings.Contains(args, "missing_a") {
			for _, id := range []string{"missing_a", "missing_b", private} {
				if strings.Count(rec.ProjectedText(), id) != 1 {
					t.Fatalf("expected %s exactly once: %s", id, rec.ProjectedText())
				}
			}
		}
	}
	checkUnreadListing(t, r.Invoke(t.Context(), x, "job_list", []byte(`{"state":"unread"}`)), shared, private, own)
	ok(t, r.Invoke(t.Context(), x, "job_mark_read", []byte(fmt.Sprintf(`{"ids":[%q]}`, own))))
	checkUnreadListing(t, r.Invoke(t.Context(), x, "job_list", []byte(`{"state":"unread"}`)), shared, private)
	finishedUnreadJob(t, m, child.Actor, "shell")
	ok(t, r.Invoke(t.Context(), child, "job_mark_read", []byte(`{"ids":"*"}`)))
	checkUnreadListing(t, r.Invoke(t.Context(), x, "job_list", []byte(`{"state":"unread"}`)), shared, private)
}

func TestJobMarkReadWildcardSkipsRunningAgents(t *testing.T) {
	for _, kind := range []string{"subagent", "btw"} {
		t.Run(kind, func(t *testing.T) {
			r, w, x, _ := toolFixture(t)
			m := jobs.New(t.Context(), nil)
			defer m.Close()
			AddShell(r, m, w, nil)
			child := x
			child.Actor = "main/active"
			finish := make(chan struct{})
			assignment, err := m.StartTask(child.Actor, jobs.TaskOptions{Kind: kind}, func(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
				select {
				case <-ctx.Done():
					return jobs.TaskResult{}, ctx.Err()
				case <-finish:
					return jobs.TaskResult{}, nil
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			mark := func(actor Execution, want ...string) {
				t.Helper()
				ok(t, r.Invoke(t.Context(), actor, "job_mark_read", []byte(`{"ids":"*"}`)))
				checkUnreadListing(t, r.Invoke(t.Context(), x, "job_list", []byte(`{"state":"unread"}`)), want...)
			}
			finishedUnreadJob(t, m, x.Actor, "shell")
			finishedUnreadJob(t, m, "main/idle", "shell")
			own := finishedUnreadJob(t, m, child.Actor, "shell")
			mark(x, own)
			mark(child)
			pending := finishedUnreadJob(t, m, child.Actor, "shell")
			mark(x, pending)
			close(finish)
			if _, err := assignment.Wait(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			mark(x)
		})
	}
}

type listingChildren struct {
	ChildController
	views []ChildView
}

func (c listingChildren) ChildViews(string) []ChildView { return c.views }

func TestJobListSiblingFilters(t *testing.T) {
	r, w, x, _ := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	defer m.Close()
	x.Actor = "sub:self"
	id := finishedUnreadJob(t, m, x.Actor, "shell")
	AddShell(r, m, w, listingChildren{views: []ChildView{
		{ID: "sub:peer"},
		{ID: x.Actor, ChildState: "running", AssignmentStatus: "running"},
	}})
	for _, tc := range []struct {
		args  string
		peers bool
	}{
		{`{}`, true},
		{`{"kind":"subagent","state":"all"}`, true},
		{`{"kind":"shell"}`, false},
		{`{"state":"unread"}`, false},
		{fmt.Sprintf(`{"job_ids":[%q]}`, id), false},
	} {
		record := r.Invoke(t.Context(), x, "job_list", []byte(tc.args))
		ok(t, record)
		if text := record.ProjectedText(); strings.Contains(text, "siblings: 1  sub:peer") != tc.peers || strings.Contains(text, "child_id: sub:peer") {
			t.Fatalf("job_list(%s): %s", tc.args, text)
		}
	}
}

func TestJobListUnreadOverflow(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	defer m.Close()
	oldest := finishedUnreadJob(t, m, "main/child_one", "subagent")
	prior := finishedUnreadJob(t, m, "main/child_two", "subagent")
	ids := []string{oldest, prior}
	for range 63 {
		ids = append(ids, finishedUnreadJob(t, m, x.Actor, "shell"))
	}
	slices.Reverse(ids)
	latest := finishedUnreadJob(t, m, "main/child_two", "subagent")
	AddShell(r, m, w, listingChildren{views: []ChildView{
		{ID: "main/child_one", JobID: oldest, ChildState: "idle"},
		{ID: "main/child_two", JobID: latest, ChildState: "idle"},
	}})
	ok(t, invoke(t, r, w, x, req, "job_mark_read", fmt.Sprintf(`{"ids":[%q]}`, latest)))
	rec := invoke(t, r, w, x, req, "job_list", `{"state":"unread"}`)
	got := checkUnreadListing(t, rec, ids[:64]...)
	// A matching latest assignment still selects its child beyond the inline cutoff;
	// an unread prior assignment does not select a child whose latest job is read.
	if got.Omitted != 1 || got.ListID == "" || len(got.Children) != 1 || got.Children[0].JobID != oldest {
		t.Fatal(string(rec.Result))
	}
	if text := rec.ProjectedText(); !strings.Contains(text, "omitted_count: 1") || !strings.Contains(text, "list_job_id: "+got.ListID) {
		t.Fatal(text)
	}
	read := invoke(t, r, w, x, req, "job_read", fmt.Sprintf(`{"job_id":%q,"limit_bytes":65536}`, got.ListID))
	var page jobs.ReadResult
	if err := json.Unmarshal(read.Result, &page); err != nil || !strings.Contains(page.Output, oldest) || strings.Contains(page.Output, latest) || strings.Count(page.Output, "\n") != len(ids) {
		t.Fatal("wrong unread snapshot", err)
	}
	m.Acknowledge(x.Actor, read.JobReceipt)
	rec = invoke(t, r, w, x, req, "job_list", fmt.Sprintf(`{"state":"unread","kind":"subagent","job_ids":[%q,%q]}`, prior, latest))
	if got := checkUnreadListing(t, rec, prior); got.Children == nil || len(got.Children) != 0 {
		t.Fatal(string(rec.Result))
	}
	marked := invoke(t, r, w, x, req, "job_mark_read", `{"ids":"*"}`)
	ok(t, marked)
	if !strings.Contains(marked.ProjectedText(), "marked_count: 65") {
		t.Fatal(marked.ProjectedText())
	}
	checkUnreadListing(t, invoke(t, r, w, x, req, "job_list", `{"state":"unread"}`))
	if _, err := m.View(x.Actor, oldest); err == nil {
		t.Fatal("oldest job did not expire")
	}
}
