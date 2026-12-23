package tool

import (
	"context"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"ttc/internal/jobs"
)

func saturateJobs(t *testing.T, m *jobs.Manager, actor string) *jobs.Ticket {
	t.Helper()
	var slot *jobs.Ticket
	for range 32 {
		var err error
		slot, err = m.Reserve(t.Context(), actor, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(slot.Release)
	}
	return slot
}

func TestLaunchCapacityWait(t *testing.T) {
	r, w, x, _ := toolFixture(t)
	synctest.Test(t, func(t *testing.T) {
		m := jobs.New(t.Context(), nil)
		t.Cleanup(m.Close)
		AddShell(r, m, w, nil)
		AddTmuxRun(r, m, w)
		AddTmuxRunReattach(r, m, w)
		saturateJobs(t, m, x.Actor)
		for _, tc := range []struct{ name, args string }{
			{"shell", `{"command":"true","record_dir":"record"}`},
			{"shell", `{"command":"true","protocol":"lsp","background":true}`},
			{"tmux_run", `{"command":"true","record_dir":"record"}`},
			{"tmux_run_reattach", `{"record_dir":"missing"}`},
		} {
			for _, wait := range []struct {
				requested string
				seconds   int
			}{
				{"", 30}, {"0", 0}, {"2", 2}, {"-1", 0}, {"86401", 86400},
			} {
				args := tc.args
				if wait.requested != "" {
					args = strings.TrimSuffix(args, "}") + `,"wait_capacity_seconds":` + wait.requested + `}`
				}
				start := time.Now()
				rec := r.Invoke(t.Context(), x, tc.name, []byte(args))
				assertToolMessage(t, rec, "capacity", jobs.ErrCapacity.Error())
				if elapsed := time.Since(start); elapsed != time.Duration(wait.seconds)*time.Second {
					t.Fatalf("%s %s waited %v, want %ds", tc.name, args, elapsed, wait.seconds)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(time.Second, cancel)
			rec := r.Invoke(ctx, x, tc.name, []byte(tc.args))
			assertToolMessage(t, rec, "cancelled", context.Canceled.Error())
		}
		if _, err := os.Stat(w.Path("record")); !os.IsNotExist(err) {
			t.Fatalf("unexpected record directory before admission: %v", err)
		}
	})
}

func TestTmuxRunReservesBeforeLaunch(t *testing.T) {
	r, w, x, _ := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	t.Cleanup(m.Close)
	AddTmuxRun(r, m, w)
	slot := saturateJobs(t, m, x.Actor)
	// An existing record directory makes the launcher fail without needing tmux.
	invoke := func() Record {
		return r.Invoke(t.Context(), x, "tmux_run", []byte(`{"command":"true","record_dir":".","wait_capacity_seconds":0}`))
	}
	assertToolMessage(t, invoke(), "capacity", jobs.ErrCapacity.Error())
	slot.Release()
	for range 2 {
		if got := invoke().Result; !strings.Contains(string(got), `"status":"launch_failed"`) {
			t.Fatalf("failed launch must not retain a slot: %s", got)
		}
	}
}

func TestShellWaitsForCapacity(t *testing.T) {
	r, w, x, _ := toolFixture(t)
	m := jobs.New(t.Context(), nil)
	t.Cleanup(m.Close)
	AddShell(r, m, w, nil)
	slot := saturateJobs(t, m, x.Actor)
	timer := time.AfterFunc(50*time.Millisecond, slot.Release)
	defer timer.Stop()
	rec := r.Invoke(t.Context(), x, "shell", []byte(`{"command":"printf admitted","wait_capacity_seconds":2}`))
	if !strings.Contains(string(rec.Result), `"stdout":"admitted"`) {
		t.Fatalf("shell should launch after admission: %s", rec.Result)
	}
}
