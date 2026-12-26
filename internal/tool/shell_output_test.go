package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ttc/internal/jobs"
)

func TestShellOutputArgumentsAndSelection(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	shell, _ := r.Get("shell")
	for _, args := range []string{
		`{"command":"true","output_mode":"all"}`,
	} {
		if _, err := shell.DecodeCall(1, []byte(args)); err == nil {
			t.Fatal("accepted", args)
		}
	}
	for _, args := range []string{
		`{"command":"true","output_bytes":0}`,
		`{"command":"true","output_bytes":-1}`,
		`{"command":"true","output_bytes":8193}`,
		`{"command":"true","output_mode":"head"}`,
		`{"command":"true","output_mode":"tail","output_bytes":1}`,
		`{"command":"true","output_mode":"head_tail","output_bytes":8192}`,
	} {
		if _, err := shell.DecodeCall(1, []byte(args)); err != nil {
			t.Fatal(args, err)
		}
	}
	record := invoke(t, r, w, x, req, "shell", `{"command":"printf 0123456789; printf abcdefghij >&2","output_mode":"head_tail","output_bytes":8}`)
	var result jobs.Snapshot
	if err := json.Unmarshal(record.Result, &result); err != nil || result.Stdout != "0189" || result.Stderr != "abij" || !result.Truncated || result.StdoutSelection == nil || result.StdoutSelection.OmittedBytes != 6 {
		t.Fatal(string(record.Result), err)
	}
}

func TestShellOutputBudgets(t *testing.T) {
	r, w, x, req := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	AddShell(r, m, w, nil)
	for _, tc := range []struct {
		command string
		budget  int
		want    string
		omitted int64
	}{
		{"head -c 8193 /dev/zero", 0, strings.Repeat("\x00", 8192), 1},
		{"head -c 32768 /dev/zero", 32768, strings.Repeat("\x00", 32768), 0},
		{"head -c 32769 /dev/zero | tr '\\000' x", 32768, strings.Repeat("x", 32768), 1},
	} {
		params := map[string]any{"command": tc.command}
		if tc.budget != 0 {
			params["output_bytes"] = tc.budget
		}
		args, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		record := invoke(t, r, w, x, req, "shell", string(args))
		var result jobs.Snapshot
		if err := json.Unmarshal(record.Result, &result); err != nil || result.Status != "completed" || result.Stdout != tc.want || result.StdoutSelection == nil || result.StdoutSelection.OmittedBytes != tc.omitted || result.StdoutSelection.LostPrefixBytes != 0 || result.Truncated != (tc.omitted > 0) || len(record.ProjectedText()) > 64<<10 {
			t.Fatalf("%s: stdout=%d status=%q selection=%+v: %v", tc.command, len(result.Stdout), result.Status, result.StdoutSelection, err)
		}
	}
}
