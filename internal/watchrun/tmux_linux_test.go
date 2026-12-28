package watchrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ttc/internal/runlog"
)

const (
	testRunsSession = "ttc-runs"
	testRunsMarker  = "@ttc-managed-runs"
	testSessionList = "#{session_id} #{session_name}"
	testWindowState = "#{window_id} #{window_active} #{window_layout}"
)

// TestTmuxRecorderHelper supplies the production recorder entrypoint from the
// test executable, without building or depending on an installed TTC binary.
func TestTmuxRecorderHelper(t *testing.T) {
	if os.Getenv("TTC_TMUX_RECORDER_HELPER") != "1" {
		return
	}
	for i, a := range os.Args {
		if a == "watch-run" {
			code, err := Run(os.Args[i+2], os.Args[i+4:], nil, os.Stdout, os.Stderr)
			if err != nil {
				os.Exit(99)
			}
			os.Exit(code)
		}
	}
	os.Exit(98)
}

type tmuxTestFixture struct {
	TmuxLauncher
	tmux, socket, tmuxEnv   string
	sessionID, window, pane string
}

func (f tmuxTestFixture) command(args ...string) *exec.Cmd {
	if f.socket != "" {
		args = append([]string{"-S", f.socket}, args...)
	}
	cmd := exec.Command(f.tmux, args...)
	cmd.Env = append(os.Environ(), "TMUX=", "TMUX_PANE=")
	return cmd
}

func (f tmuxTestFixture) run(t *testing.T, args ...string) string {
	t.Helper()
	return strings.TrimSpace(f.runRaw(t, args...))
}

func (f tmuxTestFixture) runRaw(t *testing.T, args ...string) string {
	t.Helper()
	out, err := f.command(args...).CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %v: %v %s", args, err, out)
	}
	return string(out)
}

func newTmuxTestFixture(t *testing.T, useDefaultSocket bool) tmuxTestFixture {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	root := t.TempDir()
	// Even an unintended fallback to the default socket must stay in the test.
	t.Setenv("TMUX_TMPDIR", root)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TTC_TMUX_RECORDER_HELPER", "1")
	t.Setenv("TTC_TMUX_CURRENT", "host-current")
	t.Setenv("TTC_TMUX_STALE", "")
	// Unsetting rather than replacing proves env -i clears stale server values.
	if err := os.Unsetenv("TTC_TMUX_STALE"); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(root, "recorder")
	if err = os.WriteFile(helper, []byte("#!/bin/sh\nexec "+quoteShell(exe)+" -test.run=^TestTmuxRecorderHelper$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	f := tmuxTestFixture{tmux: tmux, TmuxLauncher: TmuxLauncher{Executable: helper}}
	if !useDefaultSocket {
		// A comma in the socket path must not be mistaken for a TMUX delimiter.
		f.socket = filepath.Join(root, "server,fixture.sock")
	}
	t.Cleanup(func() { _ = f.command("-N", "kill-server").Run() })
	return f
}

func (f *tmuxTestFixture) startUserSession(t *testing.T) {
	t.Helper()
	identity := f.run(t, "-f", "/dev/null", "new-session", "-d", "-s", "fixture", "-P", "-F", "#{pid} #{session_id} #{window_id} #{pane_id}", "/bin/sleep 60")
	fields := strings.Fields(identity)
	if len(fields) != 4 || !strings.HasPrefix(fields[1], "$") {
		t.Fatalf("unexpected fixture identity %q", identity)
	}
	f.sessionID, f.window, f.pane = fields[1], fields[2], fields[3]
	if f.socket != "" {
		f.tmuxEnv = f.socket + "," + fields[0] + "," + strings.TrimPrefix(f.sessionID, "$")
	}
	// Exercise inherited configuration and indexes; the run window must still
	// have one pane and disappear when its workload exits.
	f.run(t, "set-option", "-g", "base-index", "7")
	f.run(t, "set-option", "-g", "pane-base-index", "4")
	f.run(t, "set-option", "-gw", "remain-on-exit", "on")
	f.run(t, "set-environment", "-g", "TTC_TMUX_STALE", "server-only")
}

func tmuxFixture(t *testing.T) tmuxTestFixture {
	t.Helper()
	f := newTmuxTestFixture(t, false)
	f.startUserSession(t)
	t.Setenv("TMUX", f.tmuxEnv)
	t.Setenv("TMUX_PANE", f.pane)
	return f
}

func TestTmuxLaunchDurable(t *testing.T) {
	f := tmuxFixture(t)
	if binary := os.Getenv("TTC_TEST_BINARY"); binary != "" {
		var err error
		f.Executable, err = filepath.Abs(binary)
		if err != nil {
			t.Fatal(err)
		}
	}
	// TTC's pane is inactive, while the user has a different session attached.
	// Keep a control client attached throughout the test without needing a TTY.
	caller := f.run(t, "split-window", "-d", "-t", f.window, "-P", "-F", "#{pane_id}", "/bin/sleep 60")
	t.Setenv("TMUX_PANE", caller)
	other := f.run(t, "new-session", "-d", "-s", "other", "-P", "-F", "#{session_id}", "/bin/sleep 60")
	otherPane := f.run(t, "split-window", "-t", other+":", "-P", "-F", "#{pane_id}", "/bin/sleep 60")
	client := f.command("-C", "attach-session", "-t", "other")
	input, err := client.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		_ = input.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = input.Close()
		_ = client.Process.Kill()
		_ = client.Wait()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const clientFocus = "#{session_id} #{pane_id}"
	f.waitOutput(t, ctx, other+" "+otherPane, "list-clients", "-F", clientFocus)
	callerWindows := f.run(t, "list-windows", "-t", f.sessionID, "-F", testWindowState)
	otherWindows := f.run(t, "list-windows", "-t", other, "-F", testWindowState)
	if got := f.run(t, "list-sessions", "-F", testSessionList); strings.Contains(got, testRunsSession) {
		t.Fatalf("managed session should not exist before a launch: %q", got)
	}
	root := t.TempDir()
	workdir := filepath.Join(root, "work-#{session_name};")
	if err := os.Mkdir(workdir, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "records")
	release := filepath.Join(root, "release")
	command := `printf '%s\n' 'live stdout' "$TTC_TMUX_CURRENT" "${TTC_TMUX_STALE-unset}" "$PWD" "$TMUX_PANE"; printf 'live stderr\n' >&2
while [ ! -e ` + quoteShell(release) + ` ]; do sleep 0.02; done
exit 7`
	const label = "literal #{session_name}"
	v, err := f.Launch(ctx, command, label, dir, workdir)
	if err != nil || !v.Started || !strings.HasPrefix(v.SessionID, "$") || v.SessionID == f.sessionID || v.SessionID == other || v.SessionName != testRunsSession ||
		!strings.HasPrefix(v.WindowName, label) || !strings.HasPrefix(v.WindowID, "@") || v.WindowID == f.window ||
		!strings.HasPrefix(v.PaneID, "%") || v.PaneID == caller || v.PaneID == f.pane {
		t.Fatalf("launch %+v %v", v, err)
	}
	anchor := f.managedAnchor(t, v.SessionID)
	if got := f.run(t, "list-windows", "-t", v.SessionID, "-F", "#{window_id} #{window_active}"); got != anchor+" 1\n"+v.WindowID+" 0" {
		t.Fatalf("unexpected managed session windows or focus: %q", got)
	}
	assertUserState := func() {
		t.Helper()
		if got := f.run(t, "list-clients", "-F", clientFocus); got != other+" "+otherPane {
			t.Fatalf("attached client's focus changed: %q", got)
		}
		if got := f.run(t, "list-windows", "-t", f.sessionID, "-F", testWindowState); got != callerWindows {
			t.Fatalf("caller session windows = %q, want %q", got, callerWindows)
		}
		if got := f.run(t, "list-panes", "-t", f.window, "-F", "#{pane_id} #{pane_active}"); got != f.pane+" 1\n"+caller+" 0" {
			t.Fatalf("original panes or focus changed: %q", got)
		}
		if got := f.run(t, "list-windows", "-t", other, "-F", testWindowState); got != otherWindows {
			t.Fatalf("other session windows = %q, want %q", got, otherWindows)
		}
	}
	assertUserState()
	if got := f.run(t, "list-panes", "-t", v.WindowID, "-F", "#{pane_id} #{window_name}"); got != v.PaneID+" "+v.WindowName {
		t.Fatalf("unexpected run window panes or name: %q", got)
	}
	f.run(t, "select-window", "-t", v.WindowID)
	if got := f.run(t, "display-message", "-p", "-t", v.SessionID+":", "#{window_id}"); got != v.WindowID {
		t.Fatalf("selected window = %q, want %q", got, v.WindowID)
	}
	for {
		pane := f.run(t, "capture-pane", "-p", "-t", v.PaneID)
		if strings.Contains(pane, "live stdout") && strings.Contains(pane, "live stderr") {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("live stdout or stderr missing from run pane: %q", pane)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = WaitReady(ctx, dir); err != nil {
		t.Fatal(err)
	}
	id, err := ReadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := observeFresh(ctx, dir, id)
	out, stderr := recordedLog(t, dir, runlog.Stdout), recordedLog(t, dir, runlog.Stderr)
	if err != nil || c.ExitCode != 7 || out != "live stdout\nhost-current\nunset\n"+workdir+"\n"+v.PaneID+"\n" || stderr != "live stderr\n" {
		t.Fatalf("completion %+v %v %q %q", c, err, out, stderr)
	}
	// Completion publication precedes recorder exit by a small scheduling gap.
	f.waitOutput(t, ctx, anchor, "list-windows", "-t", v.SessionID, "-F", "#{window_id}")
	assertUserState()
}

// managedAnchor identifies the selected info window before selecting any run.
func (f tmuxTestFixture) managedAnchor(t *testing.T, session string) string {
	t.Helper()
	if got := f.run(t, "show-options", "-qv", "-t", session, testRunsMarker); got != "v1" {
		t.Fatalf("managed session marker = %q, want local v1", got)
	}
	if got := f.run(t, "show-options", "-qv", "-t", session, "destroy-unattached"); got != "off" {
		t.Fatalf("managed session destroy-unattached = %q, want local off", got)
	}
	window := f.run(t, "display-message", "-p", "-t", session+":", "#{window_id} #{window_name}")
	id, name, _ := strings.Cut(window, " ")
	if !strings.HasPrefix(id, "@") || name != "info" {
		t.Fatalf("managed session should have the info anchor selected: %q", window)
	}
	return id
}

func (f tmuxTestFixture) waitOutput(t *testing.T, ctx context.Context, want string, args ...string) {
	t.Helper()
	for {
		got := f.run(t, args...)
		if got == want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("tmux %v: got %q, want %q", args, got, want)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestTmuxLaunchCancellationAndValidation(t *testing.T) {
	launcher := tmuxFixture(t)
	root := t.TempDir()
	dir := filepath.Join(root, "records")
	ctx, cancel := context.WithCancel(context.Background())
	v, err := launcher.Launch(ctx, "sleep 0.1; printf survived", "", dir, root)
	if err != nil {
		t.Fatal(err)
	}
	cancel() // No connection from this context to the detached recorder.
	observe, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err = WaitReady(observe, dir); err != nil {
		t.Fatal(err)
	}
	id, err := ReadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := observeFresh(observe, dir, id)
	if out := recordedLog(t, dir, runlog.Stdout); err != nil || c.ExitCode != 0 || out != "survived" {
		t.Fatalf("survival %+v %v %q", c, err, out)
	}
	if !v.Started {
		t.Fatal("not launched")
	}
	duplicate, err := launcher.Launch(observe, "touch duplicate", "", dir, root)
	if err == nil || duplicate.Started {
		t.Fatalf("duplicate %+v %v", duplicate, err)
	}
	canceled, err := launcher.Launch(ctx, "true", "", filepath.Join(root, "cancel"), root)
	if !errors.Is(err, context.Canceled) || canceled.Started {
		t.Fatalf("canceled %+v %v", canceled, err)
	}
}

func TestTmuxLaunchOutsideColdStartAndReuse(t *testing.T) {
	f := newTmuxTestFixture(t, true)
	// Hook stdout shares the creation client's stream with the anchor identity.
	const config = "set-hook -g after-new-session 'display-message -p hook-output ; set-environment -g TTC_TEST_COLD_HOOK_RAN yes'\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".tmux.conf"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("TMUX"); err != nil {
		t.Fatal(err)
	}
	// A stale pane variable alone does not make this an inherited launch.
	t.Setenv("TMUX_PANE", "%999999")
	if out, err := f.command("-N", "display-message", "-p", "#{pid}").CombinedOutput(); err == nil {
		t.Fatalf("default server already running: %s", out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	var server, session, anchor string
	for i := range 2 {
		if i == 1 {
			t.Setenv("TMUX", "")
		}
		dir := filepath.Join(root, fmt.Sprintf("record-%d", i))
		v, err := f.Launch(ctx, `printf '%s\n' "$TMUX_PANE"`, "", dir, root)
		if err != nil || !v.Started || v.SessionName != testRunsSession || !strings.HasPrefix(v.SessionID, "$") ||
			!strings.HasPrefix(v.WindowID, "@") || !strings.HasPrefix(v.PaneID, "%") {
			t.Fatalf("launch %d: %+v %v", i, v, err)
		}
		pid := f.run(t, "display-message", "-p", "#{pid}")
		if i == 0 {
			if got := f.run(t, "show-environment", "-g", "TTC_TEST_COLD_HOOK_RAN"); got != "TTC_TEST_COLD_HOOK_RAN=yes" {
				t.Fatalf("cold-start hook did not run: %q", got)
			}
			server, session, anchor = pid, v.SessionID, f.managedAnchor(t, v.SessionID)
		} else if pid != server || v.SessionID != session || f.managedAnchor(t, v.SessionID) != anchor {
			t.Fatalf("second launch did not reuse server %s, session %s and anchor %s: server %s, launch %+v", server, session, anchor, pid, v)
		}
		if got := f.run(t, "list-sessions", "-F", testSessionList); got != session+" "+testRunsSession {
			t.Fatalf("unexpected default server sessions: %q", got)
		}
		if got := f.run(t, "list-clients"); got != "" {
			t.Fatalf("default server has attached clients: %q", got)
		}
		if err := WaitReady(ctx, dir); err != nil {
			t.Fatal(err)
		}
		id, err := ReadIdentity(dir)
		if err != nil {
			t.Fatal(err)
		}
		c, err := observeFresh(ctx, dir, id)
		if out := recordedLog(t, dir, runlog.Stdout); err != nil || c.ExitCode != 0 || out != v.PaneID+"\n" {
			t.Fatalf("run %d completion %+v %v %q", i, c, err, out)
		}
		f.waitOutput(t, ctx, anchor, "list-windows", "-t", session, "-F", "#{window_id}")
	}
}

func TestTmuxCancellationDrainsPendingAnchorIdentity(t *testing.T) {
	t.Run("delayed frame", func(t *testing.T) { testCanceledCreation(t, true) })
	t.Run("incomplete frame", func(t *testing.T) { testCanceledCreation(t, false) })
}

func testCanceledCreation(t *testing.T, complete bool) {
	root := t.TempDir()
	// Model a client that has only forwarded part of the server's output
	// when cancellation arrives. A blocked hook keeps it from exiting.
	installTmuxTestClient(t, root, `#!/bin/sh
cd "$(dirname "$0")" || exit 1
printf 'hook output\ntoken %%1 123 '
touch pending
if [ "$TTC_TEST_COMPLETE" != yes ]; then exec sleep 10; fi
while [ ! -f release ]; do sleep 0.01; done
printf '456 /tmp/socket\npath token\n'
exec sleep 10
`)
	var want []string
	t.Setenv("TTC_TEST_COMPLETE", "no")
	if complete {
		t.Setenv("TTC_TEST_COMPLETE", "yes")
		want = []string{"%1", "123", "456", "/tmp/socket\npath"}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := tmuxServer{path: filepath.Join(root, "tmux")}
	done := make(chan struct{})
	var anchor []string
	var err error
	go func() {
		defer close(done)
		anchor, err = s.createRunSession(ctx, "token")
	}()
	deadline := time.After(5 * time.Second)
	for {
		if _, e := os.Stat(filepath.Join(root, "pending")); e == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("client did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if e := os.WriteFile(filepath.Join(root, "release"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	select {
	case <-done:
		if !errors.Is(err, context.Canceled) || !slices.Equal(anchor, want) {
			t.Fatalf("canceled creation returned %q, %v", anchor, err)
		}
	case <-deadline:
		t.Fatal("cancellation waited for the blocked hook")
	}
}

func TestTmuxColdStartCancellationCleansUpAnchor(t *testing.T) {
	f := newTmuxTestFixture(t, true)
	// Keep the server available for inspection after cleanup. Rename and block
	// session creation after tmux prints the anchor identity but before TTC's
	// initialization commands can publish the managed-session marker.
	config := `set-option -s exit-empty off
set-hook -g after-new-session 'rename-session -t =ttc-runs pending-cancel ; wait-for ttc-test-release'
`
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".tmux.conf"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observe, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	root := t.TempDir()
	dir := filepath.Join(root, "record")
	type result struct {
		launch TmuxLaunch
		err    error
	}
	done := make(chan result, 1)
	go func() {
		v, err := f.Launch(ctx, "printf should-not-launch", "", dir, root)
		done <- result{v, err}
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for f.command("-N", "has-session", "-t", "=pending-cancel").Run() != nil {
		select {
		case r := <-done:
			t.Fatalf("launch returned before the hook blocked: %+v %v", r.launch, r.err)
		case <-observe.Done():
			t.Fatal("cold-start hook did not block session creation")
		case <-tick.C:
		}
	}
	cancel()
	select {
	case r := <-done:
		if !errors.Is(r.err, context.Canceled) || r.launch.Started {
			t.Fatalf("launch canceled during server startup: %+v %v", r.launch, r.err)
		}
	case <-observe.Done():
		t.Fatal("canceled launch did not return")
	}
	if got := f.run(t, "list-sessions", "-F", testSessionList); got != "" {
		t.Fatalf("canceled cold start left sessions behind: %q", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected workload records: %v", err)
	}
}

func TestTmuxLaunchInheritedCallerDoesNotNeedLivePane(t *testing.T) {
	f := tmuxFixture(t)
	var session string
	for _, tc := range []struct{ name, pane string }{
		{"missing", ""},
		{"stale", "%999999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUX_PANE", tc.pane)
			if tc.pane == "" {
				if err := os.Unsetenv("TMUX_PANE"); err != nil {
					t.Fatal(err)
				}
			}
			root := t.TempDir()
			dir := filepath.Join(root, "record")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			v, err := f.Launch(ctx, "true", "", dir, root)
			if err != nil || !v.Started || v.SessionName != testRunsSession || v.SessionID == f.sessionID {
				t.Fatalf("launch %+v %v", v, err)
			}
			if session == "" {
				session = v.SessionID
			} else if v.SessionID != session {
				t.Fatalf("launch %+v did not reuse inherited server session %q", v, session)
			}
			anchor := f.managedAnchor(t, v.SessionID)
			if err := WaitReady(ctx, dir); err != nil {
				t.Fatal(err)
			}
			f.waitOutput(t, ctx, anchor, "list-windows", "-t", v.SessionID, "-F", "#{window_id}")
		})
	}
}

func TestTmuxLaunchRejectsInvalidInheritedServerWithoutFallback(t *testing.T) {
	f := tmuxFixture(t)
	// A reachable default server must not be used for invalid nonempty TMUX.
	defaultServer := tmuxTestFixture{tmux: f.tmux}
	t.Cleanup(func() { _ = defaultServer.command("-N", "kill-server").Run() })
	defaultServer.startUserSession(t)
	windows := f.run(t, "list-windows", "-a", "-F", "#{session_id} #{window_id}")
	defaultSessions := defaultServer.run(t, "list-sessions", "-F", testSessionList)
	staleSocket := filepath.Join(filepath.Dir(f.socket), "missing.sock")
	for _, tc := range []struct {
		name, tmux string
	}{
		{"malformed TMUX", f.socket},
		{"stale socket", staleSocket + strings.TrimPrefix(f.tmuxEnv, f.socket)},
		{"stale server PID", f.socket + ",99999999," + strings.TrimPrefix(f.sessionID, "$")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMUX", tc.tmux)
			root := t.TempDir()
			dir := filepath.Join(root, "record")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			v, err := f.Launch(ctx, "printf should-not-launch", "", dir, root)
			if err == nil || v.Started {
				t.Fatalf("invalid caller launched: %+v %v", v, err)
			}
			if got := f.run(t, "list-windows", "-a", "-F", "#{session_id} #{window_id}"); got != windows {
				t.Fatalf("windows changed: %q, want %q", got, windows)
			}
			if got := defaultServer.run(t, "list-sessions", "-F", testSessionList); got != defaultSessions {
				t.Fatalf("default sessions changed: %q, want %q", got, defaultSessions)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected workload records: %v", err)
			}
		})
	}
}

func TestTmuxMutationsRejectReplacementServer(t *testing.T) {
	f := tmuxFixture(t)
	s := tmuxServer{path: f.tmux, socket: f.socket, pid: "0"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sessions := f.run(t, "list-sessions", "-F", testSessionList)
	windows := f.run(t, "list-windows", "-a", "-F", "#{window_id}")
	if _, err := s.createRunSession(ctx, "wrongpid"); err == nil {
		t.Fatal("initialized a session on the wrong server")
	}
	if _, err := s.query(ctx, s.guardMutation("new-window", "-d", "-t", f.sessionID+":", "/bin/sleep", "60")...); err == nil {
		t.Fatal("launched a window on the wrong server")
	}
	// Even a matching pane ID, pane PID and initialization token cannot
	// authorize cleanup when the create result belongs to another server.
	const token = "cleanup-test"
	f.run(t, "set-environment", "-t", f.sessionID, runSessionInit, token)
	identity := strings.SplitN(f.run(t, "display-message", "-p", "-t", f.pane, "#{pane_id} #{pane_pid} #{pid} #{socket_path}"), " ", 4)
	if len(identity) != 4 {
		t.Fatalf("unexpected pane identity: %q", identity)
	}
	s.pid, identity[2] = identity[2], s.pid
	s.discardRunAnchor(ctx, identity, token) // Server replaced before the probe.
	s.pid = identity[2]
	s.discardRunAnchor(ctx, identity, token) // Server replaced after the probe.

	if got := f.run(t, "list-sessions", "-F", testSessionList); got != sessions {
		t.Fatalf("sessions changed: %q, want %q", got, sessions)
	}
	if got := f.run(t, "list-windows", "-a", "-F", "#{window_id}"); got != windows {
		t.Fatalf("windows changed: %q, want %q", got, windows)
	}
}

func TestTmuxConcurrentLaunchesShareManagedSession(t *testing.T) {
	t.Run("inherited", func(t *testing.T) {
		testTmuxConcurrentLaunches(t, tmuxFixture(t))
	})
	t.Run("default existing", func(t *testing.T) {
		f := newTmuxTestFixture(t, true)
		f.startUserSession(t)
		testTmuxConcurrentLaunches(t, f)
	})
	t.Run("default cold", func(t *testing.T) {
		testTmuxConcurrentLaunches(t, newTmuxTestFixture(t, true))
	})
}

func testTmuxConcurrentLaunches(t *testing.T, f tmuxTestFixture) {
	t.Helper()
	var userWindows string
	if f.sessionID != "" {
		// Both sessions must survive detached even when the global option is on.
		f.run(t, "set-option", "-t", f.sessionID, "destroy-unattached", "off")
		f.run(t, "set-option", "-g", "destroy-unattached", "on")
		userWindows = f.run(t, "list-windows", "-t", f.sessionID, "-F", testWindowState)
	}
	root := t.TempDir()
	release := filepath.Join(root, "release")
	command := `printf '%s\n' "$TMUX_PANE"
while [ ! -e ` + quoteShell(release) + ` ]; do sleep 0.02; done`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const launches = 6
	type result struct {
		launch TmuxLaunch
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, launches)
	for i := range launches {
		go func() {
			<-start
			v, err := f.Launch(ctx, command, "", filepath.Join(root, fmt.Sprintf("record-%d", i)), root)
			results <- result{v, err}
		}()
	}
	close(start)
	var session string
	windows := make(map[string]bool, launches)
	var running []TmuxLaunch
	for range launches {
		r := <-results
		v := r.launch
		if r.err != nil || !v.Started || !strings.HasPrefix(v.SessionID, "$") || v.SessionID == f.sessionID ||
			v.SessionName != testRunsSession || v.WindowID == "" || v.PaneID == "" || windows[v.WindowID] {
			t.Errorf("launch %+v %v", v, r.err)
			continue
		}
		if session == "" {
			session = v.SessionID
		}
		if v.SessionID != session {
			t.Errorf("launch %+v not in shared session %q", v, session)
		}
		windows[v.WindowID] = true
		running = append(running, v)
	}
	if t.Failed() {
		t.FailNow()
	}
	wantSessions := session + " " + testRunsSession
	if f.sessionID != "" {
		wantSessions = f.sessionID + " fixture\n" + wantSessions
	}
	if got := f.run(t, "list-sessions", "-F", testSessionList); got != wantSessions {
		t.Fatalf("unexpected sessions: %q", got)
	}
	anchor := f.managedAnchor(t, session)
	if windows[anchor] {
		t.Fatalf("a run took focus in the managed session: %q", anchor)
	}
	windows[anchor] = true
	for _, window := range strings.Fields(f.run(t, "list-windows", "-t", session, "-F", "#{window_id}")) {
		if !windows[window] {
			t.Fatalf("unexpected window in managed session: %q", window)
		}
		delete(windows, window)
	}
	if len(windows) != 0 {
		t.Fatalf("missing managed windows: %v", windows)
	}
	if f.sessionID != "" {
		if got := f.run(t, "show-options", "-gqv", "destroy-unattached"); got != "on" {
			t.Fatalf("launch changed global destroy-unattached: %q", got)
		}
		if got := f.run(t, "list-windows", "-t", f.sessionID, "-F", testWindowState); got != userWindows {
			t.Fatalf("user windows changed: %q, want %q", got, userWindows)
		}
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, v := range running {
		if err := WaitReady(ctx, v.RecordDir); err != nil {
			t.Fatalf("run %s not ready: %v", v.WindowID, err)
		}
		id, err := ReadIdentity(v.RecordDir)
		if err != nil {
			t.Fatal(err)
		}
		c, err := observeFresh(ctx, v.RecordDir, id)
		if out := recordedLog(t, v.RecordDir, runlog.Stdout); err != nil || c.ExitCode != 0 || out != v.PaneID+"\n" {
			t.Fatalf("run %s completion %+v %v %q", v.WindowID, c, err, out)
		}
	}
	f.waitOutput(t, ctx, anchor, "list-windows", "-t", session, "-F", "#{window_id}")
}

func TestTmuxLaunchRejectsUnmanagedSessionCollision(t *testing.T) {
	for _, tc := range []struct {
		name, local, global string
	}{
		{name: "unmarked"},
		{name: "unsupported version", local: "v2"},
		{name: "trailing marker space", local: "v1 "},
		{name: "global marker only", global: "v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tmuxFixture(t)
			collision := f.run(t, "new-session", "-d", "-s", testRunsSession, "-n", "user-window", "-P", "-F", "#{session_id}", "/bin/sleep 60")
			if tc.local != "" {
				f.run(t, "set-option", "-t", collision, testRunsMarker, tc.local)
			}
			if tc.global != "" {
				f.run(t, "set-option", "-g", testRunsMarker, tc.global)
			}
			windows := f.run(t, "list-windows", "-a", "-F", "#{session_id} #{window_name} "+testWindowState)
			destroy := f.run(t, "show-options", "-qv", "-t", collision, "destroy-unattached")
			root := t.TempDir()
			dir := filepath.Join(root, "record")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			v, err := f.Launch(ctx, "printf should-not-launch", "", dir, root)
			if err == nil || v.Started || ctx.Err() != nil {
				t.Fatalf("expected collision rejection before launch or timeout: %+v %v", v, err)
			}
			if got := f.run(t, "list-windows", "-a", "-F", "#{session_id} #{window_name} "+testWindowState); got != windows {
				t.Fatalf("windows changed: %q, want %q", got, windows)
			}
			wantLocal := tc.local
			if wantLocal != "" {
				wantLocal += "\n"
			}
			if got := f.runRaw(t, "show-options", "-qv", "-t", collision, testRunsMarker); got != wantLocal {
				t.Fatalf("local marker changed: %q, want %q", got, wantLocal)
			}
			if got := f.run(t, "show-options", "-gqv", testRunsMarker); got != tc.global {
				t.Fatalf("global marker changed: %q, want %q", got, tc.global)
			}
			if got := f.run(t, "show-options", "-qv", "-t", collision, "destroy-unattached"); got != destroy {
				t.Fatalf("local destroy-unattached changed: %q, want %q", got, destroy)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected workload records: %v", err)
			}
		})
	}
}

func TestTmuxLaunchCleansUpAnchorRenamedBySessionHook(t *testing.T) {
	f := tmuxFixture(t)
	sessions := f.run(t, "list-sessions", "-F", testSessionList)
	windows := f.run(t, "list-windows", "-t", f.sessionID, "-F", testWindowState)
	f.run(t, "set-hook", "-g", "after-new-session", `rename-session -t =ttc-runs renamed-runs ; set-environment -g TTC_TEST_RENAMED yes`)
	root := t.TempDir()
	dir := filepath.Join(root, "record")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, err := f.Launch(ctx, "printf should-not-launch", "", dir, root)
	if err == nil || v.Started || ctx.Err() != nil {
		t.Fatalf("expected launch rejection after hook renamed the session: %+v %v", v, err)
	}
	if got := f.run(t, "show-environment", "-g", "TTC_TEST_RENAMED"); got != "TTC_TEST_RENAMED=yes" {
		t.Fatalf("session hook did not run: %q", got)
	}
	f.waitOutput(t, ctx, sessions, "list-sessions", "-F", testSessionList)
	if got := f.run(t, "list-windows", "-t", f.sessionID, "-F", testWindowState); got != windows {
		t.Fatalf("caller session windows changed: %q, want %q", got, windows)
	}
	if got := f.run(t, "list-panes", "-t", f.window, "-F", "#{pane_id} #{pane_active}"); got != f.pane+" 1" {
		t.Fatalf("caller pane or focus changed: %q", got)
	}
	if got := f.run(t, "show-options", "-qv", "-t", f.sessionID, testRunsMarker); got != "" {
		t.Fatalf("caller session was marked as managed: %q", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected workload records: %v", err)
	}
}

func TestTmuxLaunchWaitsForConcurrentInitialization(t *testing.T) {
	f := tmuxFixture(t)
	session := f.run(t, "new-session", "-d", "-s", testRunsSession, "-n", "info", "-P", "-F", "#{session_id}", "/bin/sleep 60")
	f.run(t, "set-option", "-t", session, "destroy-unattached", "off")
	root := t.TempDir()
	f.run(t, "set-environment", "-t", session, runSessionInit, "competing-launch")
	// Publish the marker just after the pending check, so the launch must retry.
	realTmux := quoteShell(f.tmux)
	installTmuxTestClient(t, root, `#!/bin/sh
if [ "$4" = show-environment ] && [ "$7" = TTC_RUN_SESSION_INIT ]; then
  `+realTmux+` "$@" || exit $?
  exec `+realTmux+` "$1" "$2" "$3" set-option -t "$6" @ttc-managed-runs v1
fi
exec `+realTmux+` "$@"
`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir := filepath.Join(root, "record")
	v, err := f.Launch(ctx, "true", "", dir, root)
	if err != nil || !v.Started || v.SessionID != session || v.SessionName != testRunsSession {
		t.Fatalf("launch did not wait for marker on %s: %+v %v", session, v, err)
	}
	if err := WaitReady(ctx, dir); err != nil {
		t.Fatal(err)
	}
	anchor := f.managedAnchor(t, session)
	f.waitOutput(t, ctx, anchor, "list-windows", "-t", session, "-F", "#{window_id}")
}

func installTmuxTestClient(t *testing.T, root, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "tmux"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
}

func writeFakeTmux(t *testing.T, root, launchScript string) {
	t.Helper()
	socket := filepath.Join(root, "server,fixture.sock")
	script := `#!/bin/sh
[ "$1" = -N ] || exit 2
shift
[ "$1" = -S ] && [ "$2" = ` + quoteShell(socket) + ` ] || exit 2
case "$3" in
  display-message)
    [ "$#" -eq 5 ] && [ "$4" = -p ] && [ "$5" = '#{pid} #{socket_path}' ] || exit 2
    printf '123 %s\n' "$2"; exit 0 ;;
  list-sessions) printf '$42 ttc-runs\n'; exit 0 ;;
  show-options)
    [ "$#" -eq 7 ] && [ "$4" = -qv ] && [ "$5" = -t ] && [ "$6" = '$42' ] &&
      [ "$7" = @ttc-managed-runs ] || exit 2
    printf 'v1\n'; exit 0 ;;
  if-shell)
    [ "$4" = -F ] && [ "$5" = '#{==:#{pid},123}' ] || exit 2
    case "$6" in "'new-window' "*"'\$42:'"*) ;; *) exit 2;; esac ;;
  *) exit 2 ;;
esac
` + launchScript
	installTmuxTestClient(t, root, script)
	t.Setenv("TMUX", socket+",123,12")
	t.Setenv("TMUX_PANE", "%41")
}

func TestTmuxClientCancellationIsAmbiguousAndDoesNotKill(t *testing.T) {
	root := t.TempDir()
	started := filepath.Join(root, "client-started")
	release := filepath.Join(root, "release-client")
	marker := filepath.Join(root, "client-finished")
	// A delayed client models a server request whose side effects may already
	// have committed. Cancel only after the launch client has started.
	writeFakeTmux(t, root, `printf started > `+quoteShell(started)+`
i=0
while [ ! -e `+quoteShell(release)+` ]; do
  i=$((i + 1))
  [ "$i" -lt 250 ] || exit 2
  sleep 0.02
done
printf '@42 %%43\n'
printf done > `+quoteShell(marker)+"\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	v, err := (TmuxLauncher{}).Launch(ctx, "true", "", filepath.Join(root, "record"), root)
	if releaseErr := os.WriteFile(release, nil, 0600); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if !errors.Is(err, context.Canceled) || !v.Started || v.SessionName != testRunsSession || v.SessionID != "$42" || v.WindowName == "" {
		t.Fatalf("ambiguous client %+v %v", v, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request cancellation killed the external client")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTmuxPartialLaunchIdentityIgnoresDiagnostics(t *testing.T) {
	root := t.TempDir()
	// Force the problematic cross-stream ordering instead of depending on
	// scheduling between tmux's buffered stdout and immediate error output.
	writeFakeTmux(t, root, "printf 'injected option error\\n' >&2\nprintf '@42 %%43\\n'\nexit 1\n")
	v, err := (TmuxLauncher{}).Launch(context.Background(), "true", "partial", filepath.Join(root, "record"), root)
	if err == nil || !v.Started || v.SessionName != testRunsSession || v.SessionID != "$42" ||
		v.WindowID != "@42" || v.PaneID != "%43" || !strings.HasPrefix(v.WindowName, "partial") {
		t.Fatalf("partial identity %+v %v", v, err)
	}
}

func TestTmuxBootstrapFailureClosesRunWindow(t *testing.T) {
	f := tmuxFixture(t)
	root := t.TempDir()
	marker := filepath.Join(root, "setup-target")
	// Fault only the independent option setup request from inside the run pane.
	script := `#!/bin/sh
if [ "$4" = set-option ] && [ "$8" = remain-on-exit ] && [ "$9" = off ]; then
  printf '%s\n' "$7" > ` + quoteShell(marker) + `
  set -- "$1" "$2" "$3" "$4" "$5" "$6" "$7" "$8" invalid-option-value
fi
exec ` + quoteShell(f.tmux) + ` "$@"
`
	installTmuxTestClient(t, root, script)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir := filepath.Join(root, "record")
	v, err := f.Launch(ctx, "printf should-not-launch", "", dir, root)
	if err != nil || !v.Started || !strings.HasPrefix(v.WindowID, "@") || !strings.HasPrefix(v.PaneID, "%") || v.SessionName != testRunsSession || v.SessionID == f.sessionID {
		t.Fatalf("new-window did not succeed independently of bootstrap: %+v %v", v, err)
	}
	anchor := f.managedAnchor(t, v.SessionID)
	f.waitOutput(t, ctx, anchor, "list-windows", "-t", v.SessionID, "-F", "#{window_id}")
	if target, err := os.ReadFile(marker); err != nil || string(target) != v.PaneID+"\n" {
		t.Fatalf("bootstrap option setup target = %q, want %q: %v", target, v.PaneID, err)
	}
	if got := f.run(t, "list-panes", "-t", f.window, "-F", "#{pane_id}"); got != f.pane {
		t.Fatalf("bootstrap changed the calling window: %q", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected workload records: %v", err)
	}
}

func TestTmuxLaunchWithWindowHookRenamingAndSplitting(t *testing.T) {
	f := tmuxFixture(t)
	root := t.TempDir()
	dir := filepath.Join(root, "record")
	release := filepath.Join(root, "release")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	firstRun, err := f.Launch(ctx, "true", "", filepath.Join(root, "first"), root)
	if err != nil || !firstRun.Started || firstRun.SessionName != testRunsSession {
		t.Fatalf("initialize managed session: %+v %v", firstRun, err)
	}
	anchor := f.managedAnchor(t, firstRun.SessionID)
	f.waitOutput(t, ctx, anchor, "list-windows", "-t", firstRun.SessionID, "-F", "#{window_id}")
	// The hook both removes the requested name as a reliable target and makes a
	// different pane active. The recorder must use its returned pane, not either.
	f.run(t, "set-hook", "-t", firstRun.SessionID, "after-new-window", `rename-window "renamed by hook" ; split-window "/bin/sleep 60"`)
	command := `printf '%s\n' "$TMUX_PANE"
while [ ! -e ` + quoteShell(release) + ` ]; do sleep 0.02; done`
	v, err := f.Launch(ctx, command, "requested name", dir, root)
	if err != nil || !v.Started || v.SessionID != firstRun.SessionID || v.WindowID == "" || v.PaneID == "" {
		t.Fatalf("launch %+v %v", v, err)
	}
	if got := f.run(t, "display-message", "-p", "-t", v.PaneID, "#{window_name}"); got != "renamed by hook" {
		t.Fatalf("hook window name = %q", got)
	}
	panes := f.run(t, "list-panes", "-t", v.WindowID, "-F", "#{pane_id} #{pane_active}")
	first, second, _ := strings.Cut(panes, "\n")
	if first != v.PaneID+" 0" || !strings.HasPrefix(second, "%") || !strings.HasSuffix(second, " 1") || strings.Contains(second, "\n") {
		t.Fatalf("unexpected run and hook panes: %q", panes)
	}
	if err := WaitReady(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	id, err := ReadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := observeFresh(ctx, dir, id)
	if out := recordedLog(t, dir, runlog.Stdout); err != nil || c.ExitCode != 0 || out != v.PaneID+"\n" {
		t.Fatalf("completion %+v %v %q", c, err, out)
	}
	f.waitOutput(t, ctx, second, "list-panes", "-t", v.WindowID, "-F", "#{pane_id} #{pane_active}")
	if got := f.run(t, "list-panes", "-t", f.window, "-F", "#{pane_id}"); got != f.pane {
		t.Fatalf("hook or bootstrap changed the calling window: %q", got)
	}
}
