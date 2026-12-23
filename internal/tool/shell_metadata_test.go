package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ttc/internal/jobs"
)

func TestJobListByID(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	var ids []string
	for i := range 3 {
		record := invoke(t, r, w, x, req, "shell", fmt.Sprintf(`{"command":"echo %d"}`, i))
		var job jobs.Metadata
		if err := json.Unmarshal(record.Result, &job); err != nil || job.ID == "" {
			t.Fatal(string(record.Result), err)
		}
		ids = append(ids, job.ID)
	}
	for _, tc := range []struct {
		args  string
		count int
	}{
		{`{}`, 0},
		{`{"state":"all"}`, 3},
		{fmt.Sprintf(`{"job_ids":[%q],"state":"running"}`, ids[0]), 0},
		{fmt.Sprintf(`{"job_ids":[%q],"kind":"watch"}`, ids[0]), 0},
		{fmt.Sprintf(`{"job_ids":[%q,%q,%q],"details":true,"kind":"shell"}`, ids[0], ids[2], ids[0]), 2},
	} {
		record := invoke(t, r, w, x, req, "job_list", tc.args)
		var got struct {
			Jobs []jobs.Metadata `json:"jobs"`
		}
		if err := json.Unmarshal(record.Result, &got); err != nil || got.Jobs == nil || len(got.Jobs) != tc.count {
			t.Fatal(tc.args, string(record.Result), err)
		}
		if tc.count == 2 && (got.Jobs[0].Command != "echo 2" || got.Jobs[1].Command != "echo 0" || strings.Contains(record.ProjectedText(), ids[1])) {
			t.Fatal(record.ProjectedText())
		}
	}
	for _, args := range []string{`{"job_ids":[]}`, fmt.Sprintf(`{"job_ids":[%q,"missing_b","missing_a","missing_b"],"state":"running"}`, ids[0])} {
		record := invoke(t, r, w, x, req, "job_list", args)
		if !strings.Contains(string(record.Result), `"ok":false`) || strings.Contains(string(record.Result), `"jobs":`) {
			t.Fatal(string(record.Result))
		}
		if strings.Contains(args, "missing") {
			text := record.ProjectedText()
			if strings.Count(text, "missing_a") != 1 || strings.Count(text, "missing_b") != 1 || strings.Contains(text, ids[0]) {
				t.Fatal(text)
			}
		}
	}
}

func TestShellLabelAndDetailedJobList(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	invoke(t, r, w, x, req, "shell", `{"command":"printf retained-marker","label":"Quick check"}`)
	for _, details := range []bool{false, true} {
		args := `{"state":"all"}`
		if details {
			args = `{"state":"all","kind":" SHELL ","details":true}`
		}
		record := invoke(t, r, w, x, req, "job_list", args)
		result := string(record.Result)
		if !strings.Contains(result, "Quick check") || strings.Contains(result, `"stdout"`) || strings.Contains(result, "printf retained-marker") != details {
			t.Fatal(result)
		}
	}
	invalid := invoke(t, r, w, x, req, "job_list", `{"kind":"unknown"}`)
	if !strings.Contains(string(invalid.Result), `"ok":false`) {
		t.Fatal(string(invalid.Result))
	}
}
