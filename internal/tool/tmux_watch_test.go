package tool

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ttc/internal/jobs"
	"ttc/internal/prompts"
	"ttc/internal/runlog"
	"ttc/internal/watchrun"
)

func TestToolTmuxRecorderHelper(t *testing.T) {
	if os.Getenv("TTC_TOOL_TMUX_HELPER") != "1" {
		return
	}
	for i, a := range os.Args {
		if a == "watch-run" {
			code, err := watchrun.Run(os.Args[i+2], os.Args[i+4:], nil, os.Stdout, os.Stderr)
			if err != nil {
				os.Exit(99)
			}
			os.Exit(code)
		}
	}
	os.Exit(98)
}

func toolTmuxLauncher(t *testing.T) watchrun.TmuxLauncher {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	root := t.TempDir()
	socket := filepath.Join(root, "tmux.sock")
	out, err := exec.Command("tmux", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pid} #{session_id} #{pane_id}", "-s", "fixture", "/bin/sleep 60").CombinedOutput()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) != 3 {
		t.Fatalf("start tmux fixture: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	t.Setenv("TMUX", socket+","+fields[0]+","+strings.TrimPrefix(fields[1], "$"))
	t.Setenv("TMUX_PANE", fields[2])
	// An explicit integration run may exercise the built production executable;
	// ordinary unit tests remain self-contained through the recorder helper.
	if executable := os.Getenv("TTC_TEST_BINARY"); executable != "" {
		return watchrun.TmuxLauncher{Executable: executable}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(root, "recorder")
	if err = os.WriteFile(helper, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(exe, "'", "'\\''")+"' -test.run=^TestToolTmuxRecorderHelper$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TTC_TOOL_TMUX_HELPER", "1")
	return watchrun.TmuxLauncher{Executable: helper}
}

func TestTmuxWatchTool(t *testing.T) {
	launcher := toolTmuxLauncher(t)
	r, w, x, _ := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	addTmuxRun(r, m, w, launcher.Launch)
	AddTmuxRunReattach(r, m, w)
	tool, _ := r.Get("tmux_run")
	for _, args := range []string{`{}`, `{"command":"true"}`, `{"command":"true","record_dir":"r","unknown":1}`, `{"command":"true","record_dir":"r","wake_on_exit":false}`, `{"command":"true","record_dir":"r","timeout_seconds":1}`} {
		if _, err := tool.DecodeCall(1, []byte(args)); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := r.Invoke(ctx, x, "tmux_run", []byte(`{"command":"sleep 0.2; printf durable; exit 9","record_dir":"record","label":"checks"}`))
	var launch struct {
		OK        bool          `json:"ok"`
		Status    string        `json:"status"`
		JobID     string        `json:"job_id"`
		RecordDir string        `json:"record_dir"`
		Watcher   jobs.Snapshot `json:"watcher"`
	}
	dec := json.NewDecoder(strings.NewReader(string(rec.Result)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&launch); err != nil || !launch.OK || launch.Status != "watching" || launch.JobID == "" || launch.Watcher.Label != "checks" {
		t.Fatalf("launch %s %v", rec.Result, err)
	}
	if launch.RecordDir != filepath.Join(w.Root, "record") {
		t.Fatalf("record path %s", launch.RecordDir)
	}
	if _, err := m.Stop(x.Actor, launch.JobID); err != nil {
		t.Fatal(err)
	}
	// Watch stopping must not signal either external process. Reattach normally.
	rec = r.Invoke(ctx, x, "tmux_run_reattach", []byte(`{"record_dir":"record","wait_capacity_seconds":0}`))
	var watch jobs.Snapshot
	if err := json.Unmarshal(rec.Result, &watch); err != nil || watch.ID == "" {
		t.Fatalf("reattach %s: %v", rec.Result, err)
	}
	v, err := m.Wait(ctx, x.Actor, watch.ID, nil)
	if err != nil || v.Stdout != "durable" || v.ExitCode == nil || *v.ExitCode != 9 {
		t.Fatalf("reattached %+v %v", v, err)
	}
	rec = r.Invoke(ctx, x, "tmux_run", []byte(`{"command":"true","record_dir":"record"}`))
	if !strings.Contains(string(rec.Result), `"status":"launch_failed"`) {
		t.Fatalf("duplicate %s", rec.Result)
	}
}

func TestTmuxRunSealedActorFailsBeforeLaunch(t *testing.T) {
	r, w, x, _ := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	defer m.Close()
	m.StopOwned(x.Actor)
	addTmuxRun(r, m, w, func(context.Context, string, string, string, string) (watchrun.TmuxLaunch, error) {
		t.Fatal("sealed actor reached tmux launch")
		return watchrun.TmuxLaunch{}, nil
	})
	rec := r.Invoke(t.Context(), x, "tmux_run", []byte(`{"command":"true","record_dir":"record"}`))
	assertToolMessage(t, rec, "execution_failed", prompts.RuntimeEnded)
}

func TestTmuxWatchAttachmentFailureDoesNotRelaunch(t *testing.T) {
	launcher := toolTmuxLauncher(t)
	r, w, x, _ := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	addTmuxRun(r, m, w, func(ctx context.Context, command, label, recordDir, workdir string) (watchrun.TmuxLaunch, error) {
		run, err := launcher.Launch(ctx, command, label, recordDir, workdir)
		m.StopOwned(x.Actor) // Revoke the ticket between external launch and watcher registration.
		return run, err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := r.Invoke(ctx, x, "tmux_run", []byte(`{"command":"printf once","record_dir":"record"}`))
	if !strings.Contains(string(rec.Result), `"status":"launched_unobserved"`) {
		t.Fatalf("attachment failure %s", rec.Result)
	}
	dir := filepath.Join(w.Root, "record")
	id, err := watchrun.ReadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = watchrun.Observe(ctx, dir, id, new(runlog.Source), new(runlog.Source)); err != nil {
		t.Fatal(err)
	}
	if out, err := os.ReadFile(filepath.Join(dir, runlog.Stdout)); err != nil || string(out) != "once" {
		t.Fatalf("external run %q %v", out, err)
	}
}

func TestTmuxRunStopTool(t *testing.T) {
	launcher := toolTmuxLauncher(t)
	r, w, x, _ := toolFixture(t)
	m := jobs.New(context.Background(), nil)
	defer m.Close()
	addTmuxRun(r, m, w, launcher.Launch)
	AddTmuxRunStop(r, w)
	stop, _ := r.Get("tmux_run_stop")
	for _, input := range []string{`{}`, `{"record_dir":""}`, `{"record_dir":"record","signal":"KILL"}`} {
		if _, err := stop.DecodeCall(1, []byte(input)); err == nil {
			t.Fatalf("accepted %s", input)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	rec := r.Invoke(ctx, x, "tmux_run", []byte(`{"command":"printf ready; exec sleep 60","record_dir":"record"}`))
	var launch struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(rec.Result, &launch); err != nil || launch.JobID == "" {
		t.Fatalf("launch %s: %v", rec.Result, err)
	}
	stopRun := func(want string) {
		t.Helper()
		rec := r.Invoke(ctx, x, "tmux_run_stop", []byte(`{"record_dir":"record"}`))
		var result map[string]any
		if err := json.Unmarshal(rec.Result, &result); err != nil || len(result) != 3 || result["ok"] != true || result["status"] != want || result["record_dir"] != filepath.Join(w.Root, "record") {
			t.Fatalf("stop: want %s, got %s: %v", want, rec.Result, err)
		}
	}
	stopRun("signal_sent")
	v, err := m.Wait(ctx, x.Actor, launch.JobID, nil)
	if err != nil || v.ExitCode == nil || *v.ExitCode != 143 {
		t.Fatalf("watcher did not observe SIGTERM: %+v %v", v, err)
	}
	stopRun("already_finished")
}
