package jobs

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInventoryProjectionsOwnMetadata(t *testing.T) {
	s := Snapshot{
		Kind: "subagent", Owner: "child", Label: "review",
		ExitCode: new(7), Grep: &GrepOrigin{MatchCount: 3},
		TimeoutSeconds: new(10.0), ForegroundWaitSeconds: new(2.0),
	}
	view := cloneSnapshot(s)
	row := s.Metadata()
	if got := (Snapshot{Owner: "main"}).Metadata().Owner; got != "root" || row.Owner != s.Owner {
		t.Fatal("incorrect public owner", got, row.Owner)
	}
	if row.Label != "" || view.Label != "review" {
		t.Fatal("incorrect assignment labels", row.Label, view.Label)
	}
	*view.ExitCode, view.Grep.MatchCount, *view.TimeoutSeconds, *view.ForegroundWaitSeconds = 0, 0, 0, 0
	if *row.ExitCode != 7 || row.Grep.MatchCount != 3 || *row.TimeoutSeconds != 10 || *row.ForegroundWaitSeconds != 2 {
		t.Fatal("snapshot mutation changed metadata")
	}
	*row.ExitCode, row.Grep.MatchCount, *row.TimeoutSeconds, *row.ForegroundWaitSeconds = 0, 0, 0, 0
	if *s.ExitCode != 7 || s.Grep.MatchCount != 3 || *s.TimeoutSeconds != 10 || *s.ForegroundWaitSeconds != 2 {
		t.Fatal("projection mutation changed the source")
	}
}

func TestCompactLabelsAndExplicitCommandInspection(t *testing.T) {
	m := New(context.Background(), nil)
	defer m.Close()
	command := "printf 'retained output'; printf 'diagnostics' >&2"
	label := "  Check\n " + strings.Repeat("界", 100)
	id, err := launchID(m.LaunchShell("main/child", ShellOptions{Command: command, Workdir: t.TempDir(), Strict: true, Label: label}))
	if err != nil {
		t.Fatal(err)
	}
	view, err := m.Wait(context.Background(), "main", id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(view.Label) != 80 || strings.ContainsAny(view.Label, "\n\t") {
		t.Fatal(view.Label)
	}
	if view.Stdout != "retained output" {
		t.Fatal(view)
	}
	for _, details := range []bool{false, true} {
		list, err := m.ListMetadata("main", ListOptions{State: "all", Details: details})
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		data, err := json.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "retained output") != details || strings.Contains(string(data), `"stdout"`) || strings.Contains(string(data), `"stderr"`) {
			t.Fatal(string(data))
		}
		if details && list[0].Command != command {
			t.Fatal(list)
		}
	}
	if got, err := m.ListMetadata("main/unrelated", ListOptions{Kind: "shell", State: "all", Details: true}); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	inspection, err := m.Inspect(context.Background(), "main", id)
	if err != nil || inspection.Spec.Fields[0].Value != command {
		t.Fatal(inspection, err)
	}
	if got := compactLabel("", "Shell command"); got != "Shell command" {
		t.Fatal(got)
	}
}

func TestCompactLabelNormalizesControls(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"\n\t\x00\x1b\u0085", "fallback"},
		{"  check\nresults\t now  ", "check results now"},
		{"check\x1b[31m\x00results\u009b", "check [31m results"},
	} {
		if got := compactLabel(tc.input, "fallback"); got != tc.want {
			t.Errorf("compactLabel(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
