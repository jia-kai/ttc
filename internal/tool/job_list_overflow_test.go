package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"ttc/internal/jobs"
)

func TestJobListOverflowProjection(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	var ids []string
	for range 65 {
		launch, err := m.StartTask(x.Actor, jobs.TaskOptions{Kind: "shell"}, func(context.Context, io.Writer, io.Writer) (jobs.TaskResult, error) {
			return jobs.TaskResult{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := launch.Wait(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, launch.ID())
	}
	for _, count := range []int{64, 65} {
		args, err := json.Marshal(map[string]any{"job_ids": ids[:count]})
		if err != nil {
			t.Fatal(err)
		}
		record := invoke(t, r, w, x, req, "job_list", string(args))
		var got struct {
			Jobs    []jobs.Metadata `json:"jobs"`
			Omitted int             `json:"omitted_count"`
			ID      string          `json:"list_job_id"`
		}
		if err := json.Unmarshal(record.Result, &got); err != nil || len(got.Jobs) != 64 || got.Omitted != count-64 {
			t.Fatalf("count %d: jobs %d omitted %d err %v", count, len(got.Jobs), got.Omitted, err)
		}
		if count == 64 {
			if strings.Contains(string(record.Result), "list_job_id") || strings.Contains(string(record.Result), "omitted_count") {
				t.Fatal("overflow fields present on complete listing")
			}
			continue
		}
		text := record.ProjectedText()
		if got.ID == "" || !strings.Contains(text, "list_job_id: "+got.ID) || !strings.Contains(text, "omitted_count: 1") {
			t.Fatal("missing model-visible continuation", text)
		}
		read := invoke(t, r, w, x, req, "job_read", fmt.Sprintf(`{"job_id":%q,"limit_bytes":65536}`, got.ID))
		var page jobs.ReadResult
		if err := json.Unmarshal(read.Result, &page); err != nil || page.Kind != "list" || !strings.Contains(page.Output, ids[0]) || strings.Count(page.Output, "\n") != 65 {
			t.Fatal("incomplete overflow listing", err)
		}
	}
}
