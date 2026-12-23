package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"ttc/internal/capture"
)

func TestListOverflowFrozenPages(t *testing.T) {
	ctx := t.Context()
	m := New(ctx, nil)
	defer m.Close()
	const actor = "main/child_a"
	live, err := m.startTaskID(actor, TaskOptions{Kind: "shell"}, holdJob)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range 66 {
		owner, command := actor, "echo ordinary"
		switch i {
		case 0:
			owner, command = "main", "private command"
		case 1:
			command = strings.Repeat("你好\n", 12000)
		}
		id, err := m.startTaskID(owner, TaskOptions{Kind: "shell", command: command}, func(context.Context, io.Writer, io.Writer) (TaskResult, error) {
			return TaskResult{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Wait(ctx, owner, id, nil); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	m.AddReadGrants(actor, ids[:1])
	opts := ListOptions{State: "all", Details: true}
	want, err := m.ListMetadata(actor, opts)
	if err != nil || len(want) != 67 || !want[65].ReadOnly || want[65].Command != "private command" || len(want[64].Command) < 65536 {
		t.Fatal("unexpected detailed list", len(want), err)
	}
	first, err := m.ListJobs(ctx, actor, opts)
	if err != nil || first.OmittedCount != 2 || first.ListJobID == "" || len(first.Jobs) != 65 || !reflect.DeepEqual(first.Jobs[:64], want[:64]) || first.Jobs[64].ID != live {
		t.Fatal("wrong inline page", first.OmittedCount, len(first.Jobs), err)
	}
	if _, err := m.Read(ctx, "main/child_b", first.ListJobID, ReadOptions{Limit: 100}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sibling read: %v", err)
	}
	explicit, err := m.ListJobs(ctx, actor, ListOptions{State: "unread", IDs: map[string]struct{}{first.ListJobID: {}}})
	if err != nil || len(explicit.Jobs) != 1 || explicit.Jobs[0].Kind != "list" || explicit.Jobs[0].RecordDir != "" {
		t.Fatal("explicit snapshot lookup", explicit, err)
	}
	if _, err := m.Stop(actor, live); err != nil {
		t.Fatal(err)
	}
	second, err := m.ListJobs(ctx, actor, ListOptions{State: "all"})
	if err != nil || second.OmittedCount != 3 || second.ListJobID == first.ListJobID {
		t.Fatal("recursive or reused listing", second.OmittedCount, err)
	}
	page, err := m.Read(ctx, actor, second.ListJobID, ReadOptions{Stream: "both", Limit: 65536})
	if err != nil || page.Stderr.Output != "" || page.Stdout.NextCursor != nil || strings.Contains(page.Stdout.Output, `"command"`) || strings.Contains(page.Stdout.Output, first.ListJobID) {
		t.Fatal("unexpected routine listing", err)
	}
	if err := m.MarkRead(actor, map[string]struct{}{live: {}}); err != nil {
		t.Fatal(err)
	}
	unread, err := m.ListJobs(ctx, actor, ListOptions{State: "unread"})
	if err != nil || len(unread.Jobs) != 64 || unread.OmittedCount != 2 || unread.ListJobID == "" || unread.omittedUnreadAssignments != nil {
		t.Fatal("unexpected unread page", unread.OmittedCount, len(unread.Jobs), err)
	}
	if err := m.MarkRead(actor, map[string]struct{}{ids[1]: {}, ids[2]: {}}); err != nil {
		t.Fatal(err)
	}
	remaining, err := m.ListJobs(ctx, actor, ListOptions{State: "unread"})
	if err != nil || len(remaining.Jobs) != 64 || remaining.ListJobID != "" || remaining.Jobs[63].ID != ids[0] {
		t.Fatal("unread snapshot affected next listing", len(remaining.Jobs), err)
	}
	frozen, err := m.Read(ctx, actor, unread.ListJobID, ReadOptions{Limit: 65536})
	if err != nil || strings.Count(frozen.Output, `"unread":true`) != 66 || !strings.Contains(frozen.Output, `"job_id":"`+ids[1]+`"`) {
		t.Fatal("unread rows changed after acknowledgement", err)
	}
	var text strings.Builder
	for cursor := ""; ; {
		page, err := m.Read(ctx, actor, first.ListJobID, ReadOptions{Cursor: cursor, Limit: 4096})
		if err != nil || page.Kind != "list" || page.Stream != "stdout" || page.Truncated || page.StartByte != int64(text.Len()) {
			t.Fatalf("read cursor %q: %v", cursor, err)
		}
		text.WriteString(page.Output)
		if page.NextCursor == nil {
			break
		}
		next := strconv.FormatInt(*page.NextCursor, 10)
		if next == cursor || page.Output == "" {
			t.Fatalf("cursor stalled at %q", cursor)
		}
		cursor = next
	}
	lines := strings.Split(strings.TrimSuffix(text.String(), "\n"), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d JSON lines, want %d", len(lines), len(want))
	}
	for i, line := range lines {
		var row Metadata
		if err := json.Unmarshal([]byte(line), &row); err != nil || !reflect.DeepEqual(row, want[i]) {
			t.Fatalf("snapshot row %d changed: %v", i, err)
		}
	}
}

func TestListSnapshotRetention(t *testing.T) {
	m := New(t.Context(), nil)
	defer m.Close()
	m.pool = capture.NewPool(contentTestLimit)
	id, err := m.listSnapshot(t.Context(), "main", []Metadata{{ID: "needle"}, {ID: "large", Command: strings.Repeat("x", 2*contentTestLimit)}})
	if err != nil {
		t.Fatal(err)
	}
	dir := m.jobs[id].list.dir
	expireLaunch(t, m, id)
	if used, _ := m.pool.Stats(); used < 2*capture.FileIndexCharge || used >= 16<<10 {
		t.Fatalf("list used %d bytes, want only a file reference", used)
	}
	page, err := m.Read(t.Context(), "main", id, ReadOptions{Grep: "needle", Limit: 4096})
	if err != nil || page.GrepOrigin == nil || page.GrepOrigin.MatchCount != 1 {
		t.Fatalf("search listing: %+v, %v", page, err)
	}
	page, err = m.Read(t.Context(), "main", id, ReadOptions{Limit: 4096})
	if err != nil || page.NextCursor == nil || !strings.Contains(page.Output, "needle") {
		t.Fatalf("read cached snapshot: %+v, %v", page, err)
	}
	fillContentPool(t, m)
	checkContentLost(t, m, "main", id)
	m.content.cleanup.Wait()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("evicted snapshot spool still present: %v", err)
	}
}

func TestListSnapshotCleanup(t *testing.T) {
	m := New(t.Context(), nil)
	id, err := m.listSnapshot(t.Context(), "main", []Metadata{{ID: "match"}})
	if err != nil {
		m.Close()
		t.Fatal(err)
	}
	expireLaunch(t, m, id)
	// Hold a pin at the same point as a concurrent read paused before Open.
	m.mu.Lock()
	j, source, err := m.readSourceLocked("main", id, "stdout")
	m.mu.Unlock()
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(source.path)
	j.removeListSnapshot()
	if err != nil || !strings.Contains(string(data), "match") {
		t.Fatalf("lost pinned listing: %v", err)
	}
	if _, err := os.Stat(j.list.dir); !os.IsNotExist(err) {
		t.Fatalf("listing spool survived last reader: %v", err)
	}
}
