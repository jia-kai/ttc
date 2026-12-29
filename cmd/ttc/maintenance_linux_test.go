package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ttc/internal/history"
	"ttc/internal/historytest"
	"ttc/internal/llm"
)

func startupHistoryFixture(t *testing.T, large bool) (*history.Store, history.Session, string) {
	t.Helper()
	root, work := filepath.Join(t.TempDir(), "data"), t.TempDir()
	s, err := history.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	id := history.NewID("session")
	selection := llm.Selection{Provider: "script", Model: llm.ScriptModel(), Variant: "none"}
	turn, _, err := s.StartSession(id, work, selection, llm.Message{Type: llm.TypeUserInput, Content: "old fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
	db := historytest.DB(t, s)
	if _, err := db.Exec("UPDATE sessions SET last_activity_ms=0"); err != nil {
		t.Fatal(err)
	}
	v, err := s.Session(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if large {
		// SQLite uses its header's logical page count; sparse trailing bytes
		// exercise the production size gate without allocating 2 GiB of data.
		if err := os.Truncate(filepath.Join(root, "history.sqlite"), 2<<30); err != nil {
			t.Fatal(err)
		}
	}
	s, err = history.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, v, work
}

func TestStartupMaintenanceSmallHistoryAndLoadedProtection(t *testing.T) {
	for _, large := range []bool{false, true} {
		t.Run(map[bool]string{false: "small", true: "protected large"}[large], func(t *testing.T) {
			s, v, _ := startupHistoryFixture(t, large)
			p, out, _ := testStartupProgress(false, 80)
			var stdout bytes.Buffer
			notices, err := maintainHistory(context.Background(), s, v.ID, p, &stdout)
			want := ""
			if large {
				want = "History maintenance: removed 0 entries.\n"
			}
			if stdout.String() != want {
				t.Fatal("unexpected sweep report", stdout.String())
			}
			if err != nil || len(notices) != 1 || !strings.Contains(notices[0], "History database:") || !strings.Contains(notices[0], "~") {
				t.Fatal(notices, err)
			}
			if strings.Contains(out.String(), "discovering inactive") != large || !strings.Contains(out.String(), "collecting unused artifacts") {
				t.Fatal("unexpected startup phases", out.String())
			}
			if strings.Contains(strings.Join(notices, "\n"), "removed") {
				t.Fatal("loaded family was deleted", notices)
			}
			if saved, err := s.Session(v.ID); err != nil || saved.LastActivityMS <= 0 {
				t.Fatal("loaded family activity was not refreshed", saved, err)
			}
		})
	}
}

func TestStartupMaintenanceReportsCommittedDeletionOnClockFailure(t *testing.T) {
	s, v, _ := startupHistoryFixture(t, true)
	p, out, _ := testStartupProgress(false, 80)
	p.out = onProgress{out, "measuring history storage", func() {
		if err := os.Mkdir(filepath.Join(s.Root, "cas-gc.time"), 0700); err != nil {
			t.Fatal(err)
		}
	}}
	var stdout bytes.Buffer
	notices, err := maintainHistory(context.Background(), s, "", p, &stdout)
	if stdout.String() != "History maintenance: removed 2 entries.\n" {
		t.Fatal("committed deletion count missing from stdout", stdout.String())
	}
	if err != nil || len(notices) != 2 || !strings.Contains(notices[0], "removed conversation families: 1") || !strings.Contains(notices[1], "~0 entries") {
		t.Fatal("partial-commit warning/statistics lost", notices, err)
	}
	if !strings.Contains(out.String(), "History maintenance failed.") {
		t.Fatal("failed sweep implied success", out.String())
	}
	if _, err := s.Session(v.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("fixture SQL deletion did not commit", err)
	}
}

func TestStartupMaintenanceSkipsRecentSuccessfulCheck(t *testing.T) {
	s, v, _ := startupHistoryFixture(t, true)
	p, _, _ := testStartupProgress(false, 80)
	var stdout bytes.Buffer
	if _, err := maintainHistory(context.Background(), s, v.ID, p, &stdout); err != nil {
		t.Fatal(err)
	}
	// The first check protected this family. Make it eligible again so a second
	// sweep would delete it if startup ignored the saved weekly timestamp.
	db := historytest.DB(t, s)
	if _, err := db.Exec("UPDATE sessions SET last_activity_ms=0"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	p, progress, _ := testStartupProgress(false, 80)
	stdout.Reset()
	notices, err := maintainHistory(context.Background(), s, "", p, &stdout)
	if err != nil || len(notices) != 1 || !strings.Contains(notices[0], "History database:") {
		t.Fatal(notices, err)
	}
	if stdout.Len() != 0 || progress.Len() != 0 {
		t.Fatal("skipped maintenance reported a sweep", stdout.String(), progress.String())
	}
	if _, err := s.Session(v.ID); err != nil {
		t.Fatal("recent successful check did not prevent deletion", err)
	}
}

type failingMaintenanceWriter struct{ err error }

func (w failingMaintenanceWriter) Write([]byte) (int, error) { return 0, w.err }

func TestStartupMaintenanceReportWriteFailure(t *testing.T) {
	s, v, _ := startupHistoryFixture(t, true)
	p, _, _ := testStartupProgress(false, 80)
	writeErr := errors.New("stdout unavailable")
	_, err := maintainHistory(context.Background(), s, "", p, failingMaintenanceWriter{writeErr})
	if !errors.Is(err, writeErr) || !strings.Contains(err.Error(), "removed 2 entries") {
		t.Fatal("missing report failure or committed count", err)
	}
	if _, err := s.Session(v.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("fixture SQL deletion did not commit", err)
	}
}

type onProgress struct {
	out   *bytes.Buffer
	match string
	run   func()
}

func (w onProgress) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.match) {
		w.run()
	}
	return w.out.Write(p)
}

func TestStartupMaintenanceCancellation(t *testing.T) {
	for _, phase := range []string{"before work", "discovering", "collecting unused artifacts"} {
		t.Run(phase, func(t *testing.T) {
			s, v, _ := startupHistoryFixture(t, true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p, out, _ := testStartupProgress(false, 80)
			p.out = onProgress{out, phase, cancel}
			if phase == "before work" {
				cancel()
			}
			var stdout bytes.Buffer
			notices, err := maintainHistory(ctx, s, "", p, &stdout)
			if !errors.Is(err, context.Canceled) || len(notices) != 0 {
				t.Fatal("canceled startup continued", notices, err)
			}
			committed := phase == "collecting unused artifacts"
			if committed && stdout.String() != "History maintenance: removed 2 entries.\n" {
				t.Fatal("committed deletion missing on cancellation", stdout.String())
			}
			if phase == "discovering" && stdout.String() != "History maintenance: removed 0 entries.\n" {
				t.Fatal("rolled back deletion counted", stdout.String())
			}
			if strings.Contains(err.Error(), "removed conversation families: 1") != committed {
				t.Fatal("incorrect committed-deletion report", err)
			}
			_, savedErr := s.Session(v.ID)
			if (committed && !errors.Is(savedErr, sql.ErrNoRows)) || (!committed && savedErr != nil) {
				t.Fatal("unexpected deletion state", savedErr)
			}
			if phase == "before work" {
				if out.Len() != 0 {
					t.Fatal("canceled before startup but reported progress", out.String())
				}
			} else if !strings.Contains(out.String(), "History maintenance failed.") {
				t.Fatal("canceled operation left progress unfinished", out.String())
			}
		})
	}
}

func TestCLIMaintenanceBeforeFrontend(t *testing.T) {
	if root := os.Getenv("TTC_MAINTENANCE_HELPER_DATA"); root != "" {
		os.Args = []string{"ttc", "--plain", "--data-dir", root, "--workdir", os.Getenv("TTC_MAINTENANCE_HELPER_WORK"), "--offline-script", os.Getenv("TTC_MAINTENANCE_HELPER_SCRIPT")}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("CLI requires ripgrep")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s, v, work := startupHistoryFixture(t, true)
	root := s.Root
	script := filepath.Join(t.TempDir(), "offline.json")
	if err := os.WriteFile(script, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launch := func() (string, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "-test.run=^TestCLIMaintenanceBeforeFrontend$")
		cmd.Env = append(os.Environ(), "TTC_MAINTENANCE_HELPER_DATA="+root, "TTC_MAINTENANCE_HELPER_WORK="+work, "TTC_MAINTENANCE_HELPER_SCRIPT="+script)
		cmd.Stdin = strings.NewReader("/quit\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("CLI startup: %v\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
		}
		return stdout.String(), stderr.String()
	}
	stdout, stderr := launch()
	if !strings.Contains(stdout, "History maintenance deferred:") || !strings.Contains(stdout, "History database:") || strings.Contains(stdout+stderr, "History maintenance failed") || strings.Contains(stdout, "History maintenance: removed") {
		t.Fatal("CLI did not report deferral with statistics and no sweep", stdout, stderr)
	}
	if _, err := s.Session(v.ID); err != nil {
		t.Fatal("CLI deleted history while another process held the store open", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	stdout, stderr = launch()
	if !strings.Contains(stderr, "History maintenance complete.") || !strings.Contains(stdout, "History maintenance: removed 2 entries.\n") || strings.Index(stdout, "History maintenance: removed 2 entries.") > strings.Index(stdout, "TTC · Linux terminal agent") {
		t.Fatal("missing maintenance result before frontend", stdout, stderr)
	}
	s, err = history.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Session(v.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("immediate quit canceled startup cleanup", err)
	}
}

func TestHistoryStorageStatus(t *testing.T) {
	now := time.Unix(50*86400, 0)
	for _, tc := range []struct {
		name   string
		result history.MaintenanceResult
		want   string
	}{
		{"normal", history.MaintenanceResult{Stats: history.StorageStats{Bytes: 432327884, CASBytes: 3 << 30, Entries: 83817, OldestMS: now.Add(-12*24*time.Hour - 9*time.Hour - 36*time.Minute).UnixMilli()}}, "History database: 412.3 MiB · CAS: 3.0 GiB · ~83,817 entries · oldest 12.4 days"},
		{"empty ignores timestamp", history.MaintenanceResult{Stats: history.StorageStats{Bytes: 1024, OldestMS: 1}}, "History database: 1.0 KiB · CAS: 0.0 B · ~0 entries · oldest n/a (empty history)"},
		{"unix epoch is not empty", history.MaintenanceResult{Stats: history.StorageStats{Bytes: 2 << 30, Entries: 1}}, "History database: 2.0 GiB · CAS: 0.0 B · ~1 entry · oldest 50.0 days"},
		{"future timestamp", history.MaintenanceResult{Stats: history.StorageStats{Bytes: 42, Entries: 2, OldestMS: now.Add(time.Hour).UnixMilli()}, RemovedLineages: 2}, "History database: 42.0 B · CAS: 0.0 B · ~2 entries · oldest 0.0 days · removed 2 inactive conversation families"},
		{"one removed family", history.MaintenanceResult{Stats: history.StorageStats{}, RemovedLineages: 1}, "History database: 0.0 B · CAS: 0.0 B · ~0 entries · oldest n/a (empty history) · removed 1 inactive conversation family"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := historyStorageStatus(tc.result, now); got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
		})
	}
}
