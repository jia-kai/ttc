package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"ttc/internal/jobs"
	"ttc/internal/tool"
)

func retentionTask(ctx context.Context, _, _ io.Writer) (jobs.TaskResult, error) {
	<-ctx.Done()
	return jobs.TaskResult{}, ctx.Err()
}

// Stop joins publication, so each call establishes a definite finish order.
func stopRetentionTask(t *testing.T, r *Runtime, id string) {
	t.Helper()
	if v, err := r.jobs().Stop("main", id); err != nil || v.Status != "cancelled" {
		t.Fatalf("stop %s: status %q, err %v", id, v.Status, err)
	}
	if err := r.jobs().MarkRead("main", map[string]struct{}{id: {}}); err != nil {
		t.Fatal(err)
	}
}

func TestJobRetentionRunningSlotsSharedAcrossActors(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "running slots")
	for range 31 {
		awaitGroupTask(t, r, "main", false)
	}
	childJob, _ := awaitGroupTask(t, r, "main/child_worker", true)
	if _, err := r.jobs().StartTask("main/child_worker", jobs.TaskOptions{Kind: "subagent"}, retentionTask); err != nil {
		t.Fatalf("subagent rejected at non-agent capacity: %v", err)
	}
	start := func() error {
		_, err := r.jobs().StartTask("main", jobs.TaskOptions{Kind: "shell"}, retentionTask)
		return err
	}
	if err := start(); err == nil {
		t.Fatal("accepted a 33rd running non-agent job")
	}
	stopRetentionTask(t, r, childJob)
	if err := start(); err != nil {
		t.Fatalf("child completion did not free a shared slot: %v", err)
	}
	if n := len(r.LiveJobs()); n != 33 {
		t.Fatalf("got %d live jobs, want 32 non-agents and one subagent", n)
	}
}

func TestJobRetentionPublishedStatusAndEvictedSelection(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	seedRuntime(t, r, "finished inventory")
	// The first job started is the last to finish. Its completion should
	// displace the oldest finished handle, even across owners and kinds.
	last, _ := awaitGroupTask(t, r, "main", false)
	oldest, err := startTaskID(r.jobs(), "main/child_worker", jobs.TaskOptions{Kind: "subagent"}, retentionTask)
	if err != nil {
		t.Fatal(err)
	}
	stopRetentionTask(t, r, oldest)
	for range 63 {
		id, _ := awaitGroupTask(t, r, "main", false)
		stopRetentionTask(t, r, id)
	}
	r.orderMu.Lock()
	n, lastStatus := len(r.publishedJobs), r.publishedJobs[last].Status
	r.orderMu.Unlock()
	if n != 1 || lastStatus != "running" {
		t.Fatalf("want only running job published: published=%d live=%q", n, lastStatus)
	}
	if _, err := r.jobs().View("main", oldest); err != nil {
		t.Fatalf("lost job with only 63 newer completions: %v", err)
	}
	stopRetentionTask(t, r, last)
	r.orderMu.Lock()
	n = len(r.publishedJobs)
	r.orderMu.Unlock()
	if n != 0 {
		t.Errorf("after all jobs finished: published=%d, want 0", n)
	}
	metadata := r.JobMetadata()
	if len(metadata) != 64 {
		t.Errorf("got %d job handles, want 64", len(metadata))
	}
	for _, job := range metadata {
		if job.ID == oldest || job.Status != "cancelled" {
			t.Errorf("unexpected retained job %s with status %q", job.ID, job.Status)
		}
	}

	const unknown = "job_missing"
	query := fmt.Sprintf(`{"job_ids":[%q,%q,%q]}`, last, oldest, unknown)
	listing := r.Tools.Invoke(t.Context(), tool.Execution{Actor: "main"}, "job_list", []byte(query))
	wait := awaitGroupBatch(t, r, "main", fmt.Sprintf(`{"job_ids":[%q,%q,%q],"deadline_seconds":0}`, last, oldest, unknown), nil)
	for name, result := range map[string]string{"job_list": string(listing.Result), "await": wait} {
		var response struct {
			OK    bool        `json:"ok"`
			Error *tool.Error `json:"error"`
		}
		if err := json.Unmarshal([]byte(result), &response); err != nil || response.OK || response.Error == nil {
			t.Errorf("%s should reject evicted %s, got %s", name, oldest, result)
			continue
		}
		msg := response.Error.Message
		missing, evicted, ok := strings.Cut(msg, "evicted")
		if !ok || !strings.Contains(missing, unknown) || !strings.Contains(evicted, oldest) || strings.Contains(msg, last) {
			t.Errorf("%s should distinguish unknown %s from evicted %s, got %q", name, unknown, oldest, msg)
		}
	}
	assertGroupRejected(t, wait)
}

func TestJobRetentionGroupCountsCompletionAfterEviction(t *testing.T) {
	r, events := runtimeFixture(t, nil)
	seedRuntime(t, r, "group wait across eviction")
	first, _ := awaitGroupTask(t, r, "main", false)
	second, _ := awaitGroupTask(t, r, "main", false)
	args := fmt.Sprintf(`{"job_ids":[%q,%q]}`, first, second)
	result := awaitGroupBatch(t, r, "main", args, func() {
		waitForAwait(t, events, "main")
		stopRetentionTask(t, r, first)
		// Foreground jobs do not produce unrelated wakeup notices.
		for range 64 {
			id, _ := awaitGroupTask(t, r, "main", false)
			stopRetentionTask(t, r, id)
		}
		if _, err := r.jobs().View("main", first); err == nil || !strings.Contains(err.Error(), "evicted") {
			t.Errorf("first job should have been evicted before second finished: %v", err)
		}
		r.orderMu.Lock()
		_, stale := r.publishedJobs[first]
		early := !r.awaiting["main"] || r.awaitPendingLocked("main")
		r.orderMu.Unlock()
		if stale || early {
			t.Errorf("before second completion: first still published=%t, resumed early=%t", stale, early)
		}
		stopRetentionTask(t, r, second)
	})
	assertAwaitResult(t, result, true)
}
