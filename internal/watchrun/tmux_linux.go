package watchrun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"ttc/internal/prompts"
)

const (
	runSessionName   = "ttc-runs"
	runSessionMarker = "@ttc-managed-runs"
	runSessionFormat = "v1"
	runSessionInit   = "TTC_RUN_SESSION_INIT"
)

// TmuxLauncher launches externally owned recorder processes. Zero values use
// tmux on PATH and the current executable. Overrides are intended for tests.
type TmuxLauncher struct {
	Executable string
}

// TmuxLaunch preserves recovery identity even when a launch's outcome is unknown.
// Started means the window-creation client started, not that the workload did.
type TmuxLaunch struct {
	SessionName string
	SessionID   string
	WindowName  string
	WindowID    string
	PaneID      string
	RecordDir   string
	Started     bool
}

func quoteShell(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

func literalTmuxFormat(s string) string { return strings.ReplaceAll(s, "#", "##") }

// Launch starts the durable recorder in a new, unfocused window in the managed
// session. Cancellation after the window-creation client starts is an ambiguous
// launch without killing that client or the run. Inspect the window and records
// before retrying an ambiguous launch.
// The environment is replaced explicitly, avoiding stale tmux-server variables.
func (l TmuxLauncher) Launch(ctx context.Context, command, label, recordDir, workdir string) (TmuxLaunch, error) {
	v := TmuxLaunch{RecordDir: recordDir}
	if err := ctx.Err(); err != nil {
		return v, err
	}
	if strings.TrimSpace(command) == "" {
		return v, syscall.EINVAL
	}
	var err error
	v.RecordDir, err = filepath.Abs(recordDir)
	if err != nil {
		return v, err
	}
	if _, err = os.Lstat(v.RecordDir); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return v, err
	}
	if info, e := os.Stat(filepath.Dir(v.RecordDir)); e != nil {
		return v, e
	} else if !info.IsDir() {
		return v, syscall.ENOTDIR
	}
	workdir, err = filepath.Abs(workdir)
	if err != nil {
		return v, err
	}
	if info, e := os.Stat(workdir); e != nil {
		return v, e
	} else if !info.IsDir() {
		return v, syscall.ENOTDIR
	}
	executable := l.Executable
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			return v, err
		}
	}
	if _, err = os.Stat(executable); err != nil {
		return v, err
	}
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		return v, err
	}
	env, err := exec.LookPath("env")
	if err != nil {
		return v, err
	}
	var token [12]byte
	if _, err = rand.Read(token[:]); err != nil {
		return v, err
	}
	key := hex.EncodeToString(token[:])
	server, err := resolveTmuxServer(ctx, tmux)
	if err != nil {
		return v, err
	}
	sessionID, err := server.runSession(ctx, key)
	if err != nil {
		return v, err
	}
	v.SessionID, v.SessionName = sessionID, runSessionName
	if label == "" {
		label = "workload"
	}
	v.WindowName = label + " [ttc-run-" + key + "]"
	// exec bypasses the server's default shell after its initial command parse.
	// env -i removes stale entries, including variables unset by the TTC host.
	argv := []string{env, "-i"}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "TMUX=") && !strings.HasPrefix(entry, "TMUX_PANE=") {
			argv = append(argv, entry)
		}
	}
	words := make([]string, 0, len(argv)+12)
	for _, a := range argv {
		words = append(words, quoteShell(a))
	}
	// Keep the new pane's tmux coordinates, not the caller's pane identity.
	words = append(words, `"TMUX=$TMUX"`, `"TMUX_PANE=$TMUX_PANE"`)
	for _, a := range []string{executable, "watch-run", "--record-dir", v.RecordDir, "--", "/bin/sh", "-eu", "-c", command} {
		words = append(words, quoteShell(a))
	}
	// A new-window hook may rename the window or change its active pane. The
	// bootstrap configures only its own pane by stable ID before running anything.
	client := quoteShell(tmux) + " -N -S " + quoteShell(server.socket)
	script := `: "${TMUX_PANE:?}"; if ! ` + client + ` set-option -p -t "$TMUX_PANE" remain-on-exit off; then ` +
		client + ` kill-pane -t "$TMUX_PANE"; exit 1; fi; cd ` + quoteShell(workdir) + ` && exec ` + strings.Join(words, " ")
	cmd := server.command(server.guardMutation("new-window", "-d", "-P", "-F", "#{window_id} #{pane_id}",
		"-t", sessionID+":", "-n", literalTmuxFormat(v.WindowName), "/bin/sh", "-c", script)...)
	// Capture privately: a canceled caller must not race an ongoing client write.
	type result struct {
		output string
		err    error
	}
	done := make(chan result, 1)
	if err := ctx.Err(); err != nil {
		return v, err
	}
	// Start separately to distinguish definite pre-launch failure.
	var output strings.Builder
	cmd.Stdout = &output
	// Diagnostics can include the wrapper invocation/environment; keep them out
	// of model-facing errors and separate from the identity protocol.
	cmd.Stderr = io.Discard
	if err = cmd.Start(); err != nil {
		return v, err
	}
	v.Started = true
	go func() { err := cmd.Wait(); done <- result{output.String(), err} }()
	select {
	case <-ctx.Done():
		return v, ctx.Err()
	case r := <-done:
		fields := strings.Fields(r.output)
		if len(fields) >= 2 && strings.HasPrefix(fields[0], "@") && strings.HasPrefix(fields[1], "%") {
			v.WindowID = fields[0]
			v.PaneID = fields[1]
		}
		return v, r.err
	}
}

type tmuxServer struct {
	path   string
	socket string
	pid    string
}

func (s tmuxServer) command(args ...string) *exec.Cmd {
	return exec.Command(s.path, append([]string{"-N", "-S", s.socket}, args...)...)
}

func (s tmuxServer) query(ctx context.Context, args ...string) (string, error) {
	return tmuxOutput(ctx, s.path, append([]string{"-N", "-S", s.socket}, args...)...)
}

func tmuxOutput(ctx context.Context, path string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, path, args...).Output()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return strings.TrimSuffix(string(out), "\n"), err
}

// The read-only probe can race a server restart. Check the PID again in the
// same server command that inserts the mutation; IDs are only server-local.
func (s tmuxServer) guardMutation(args ...string) []string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		// tmux command strings accept single quotes and backslash-escaped quotes.
		quoted[i] = quoteShell(arg)
	}
	return []string{"if-shell", "-F", "#{==:#{pid}," + s.pid + "}", strings.Join(quoted, " "), `has-session -t '$-1'`}
}

// Resolve the inherited server or the default server. An unresolved default
// may be started during session creation, but never fall back from $TMUX.
func resolveTmuxServer(ctx context.Context, tmux string) (tmuxServer, error) {
	if inherited := os.Getenv("TMUX"); inherited == "" {
		s, err := probeTmuxServer(ctx, tmux, "")
		if err == nil {
			return s, nil
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return tmuxServer{path: tmux}, nil // Let tmux start the default server if absent.
		}
		return tmuxServer{}, fmt.Errorf(prompts.TmuxRunFindServer, err)
	}
	// TMUX is socket,server-pid,session-index; the socket path can contain commas.
	addr, index, ok := splitLastComma(os.Getenv("TMUX"))
	socket, pid, hasPID := splitLastComma(addr)
	if !ok || !hasPID || !filepath.IsAbs(socket) || !decimalID(pid) || !decimalID(index) {
		return tmuxServer{}, errors.New(prompts.TmuxRunInvalidServer)
	}
	s, err := probeTmuxServer(ctx, tmux, socket)
	if err != nil {
		return tmuxServer{}, fmt.Errorf(prompts.TmuxRunFindServer, err)
	}
	if s.pid != pid {
		return tmuxServer{}, errors.New(prompts.TmuxRunInvalidServer)
	}
	s.socket = socket
	return s, nil
}

func probeTmuxServer(ctx context.Context, tmux, socket string) (tmuxServer, error) {
	args := []string{"-N"}
	if socket != "" {
		args = append(args, "-S", socket)
	}
	out, err := tmuxOutput(ctx, tmux, append(args, "display-message", "-p", "#{pid} #{socket_path}")...)
	if err != nil {
		return tmuxServer{}, err
	}
	pid, path, _ := strings.Cut(out, " ")
	if !decimalID(pid) || !filepath.IsAbs(path) {
		return tmuxServer{}, errors.New(prompts.TmuxRunInvalidServer)
	}
	return tmuxServer{path: tmux, socket: path, pid: pid}, nil
}

func (s tmuxServer) findRunSession(ctx context.Context) (string, error) {
	out, err := s.query(ctx, "list-sessions", "-F", "#{session_id} #{session_name}")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		id, name, _ := strings.Cut(line, " ")
		if name == runSessionName && strings.HasPrefix(id, "$") && decimalID(id[1:]) {
			return id, nil
		}
	}
	return "", nil
}

// Let tmux arbitrate concurrent creation by its unique session name. Configure
// lifetime and ownership in the creation queue. Guard each mutation against hooks that rename
// or replace the target: only this invocation's new session has its token.
func (s tmuxServer) createRunSession(ctx context.Context, token string) ([]string, error) {
	target := "=" + runSessionName + ":"
	guard := "#{==:#{" + runSessionInit + "}," + token + "}"
	const info = `printf '%s\n' 'TTC watched runs appear in this session, one window per run.' 'Closing this session can interrupt all active runs.'; exec /bin/sleep infinity`
	identityFormat := token + " #{pane_id} #{pane_pid} #{pid} #{socket_path} " + token
	args := []string{"new-session", "-d", "-P", "-F", identityFormat,
		"-s", runSessionName, "-n", "info", "-e", runSessionInit + "=" + token, "/bin/sh", "-c", info}
	if s.pid != "" {
		args = s.guardMutation(args...)
	}
	args = append(args,
		";", "if-shell", "-F", "-t", target, guard, "set-option -t "+target+" destroy-unattached off",
		";", "if-shell", "-F", "-t", target, guard, "set-option -t "+target+" "+runSessionMarker+" "+runSessionFormat,
		";", "if-shell", "-F", "-t", target, guard, "set-environment -u -t "+target+" "+runSessionInit)
	if s.pid != "" {
		args = append([]string{"-N", "-S", s.socket}, args...)
	}
	cmd := exec.CommandContext(ctx, s.path, args...)
	out := &anchorOutput{token: token, ready: make(chan struct{})}
	cmd.Stdout = out
	cmd.WaitDelay = time.Second // Bound pipe draining if a descendant inherits stdout.
	// The server can already be running a blocking hook while the client
	// still has the new pane's identity in transit. On cancellation, drain
	// that frame for cleanup, but never wait indefinitely for a stuck client.
	cmd.Cancel = func() error {
		select {
		case <-out.ready:
		case <-time.After(time.Second):
		}
		return cmd.Process.Kill()
	}
	err := cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return out.identity, err
}

type anchorOutput struct {
	token    string
	ready    chan struct{}
	buf      strings.Builder
	identity []string
}

func (o *anchorOutput) Write(p []byte) (int, error) {
	// Hooks can print to the same client, and socket paths can contain newlines.
	for rest := string(p); rest != "" && o.identity == nil; {
		line, tail, complete := strings.Cut(rest, "\n")
		o.buf.WriteString(line)
		if !complete {
			break
		}
		framed, ok := strings.CutPrefix(o.buf.String(), o.token+" ")
		if !ok {
			o.buf.Reset()
		} else if identity, ok := strings.CutSuffix(framed, " "+o.token); ok {
			o.identity = strings.SplitN(identity, " ", 4)
			close(o.ready)
		} else {
			o.buf.WriteByte('\n')
		}
		rest = tail
	}
	return len(p), nil
}

// Remove only our own initial pane if setup failed (e.g. a hook renamed the
// new session). Do not kill a session or a pane respawned by someone else.
func (s tmuxServer) discardRunAnchor(ctx context.Context, identity []string, token string) {
	if len(identity) != 4 || !strings.HasPrefix(identity[0], "%") || !decimalID(identity[0][1:]) || !decimalID(identity[1]) || identity[2] != s.pid {
		return
	}
	pane, pid := identity[0], identity[1]
	owned := "#{&&:#{==:#{pid}," + s.pid + "},#{&&:#{==:#{pane_pid}," + pid + "},#{==:#{" + runSessionInit + "}," + token + "}}}"
	initialized := "#{&&:#{==:#{session_name}," + runSessionName + "},#{==:#{" + runSessionMarker + "}," + runSessionFormat + "}}"
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	// The pane or session may already have gone away.
	_, _ = s.query(cleanup, "if-shell", "-F", "-t", pane, "#{&&:"+owned+",#{!:"+initialized+"}}", "kill-pane -t "+pane)
}

func (s *tmuxServer) runSession(ctx context.Context, token string) (id string, err error) {
	if s.pid != "" {
		id, err = s.findRunSession(ctx)
		if err != nil {
			return "", fmt.Errorf(prompts.TmuxRunFindSession, err)
		}
	}
	if id == "" {
		anchor, createErr := s.createRunSession(ctx, token)
		if s.pid == "" {
			if len(anchor) == 4 && decimalID(anchor[2]) && filepath.IsAbs(anchor[3]) {
				// Pin the server that reported creating the session. Reprobing
				// the default now could silently pick up a replacement server.
				s.pid, s.socket = anchor[2], anchor[3]
			} else if createErr != nil && anchor == nil {
				// A competing first launch may have created the session.
				found, probeErr := probeTmuxServer(ctx, s.path, "")
				if probeErr != nil {
					return "", fmt.Errorf(prompts.TmuxRunCreateSession, errors.Join(createErr, probeErr))
				}
				*s = found
			} else {
				return "", errors.New(prompts.TmuxRunInvalidServer)
			}
		}
		defer func() {
			if err != nil {
				s.discardRunAnchor(ctx, anchor, token)
			}
		}()
		id, err = s.findRunSession(ctx)
		if err != nil {
			return "", fmt.Errorf(prompts.TmuxRunFindSession, err)
		}
		if id == "" {
			if createErr != nil {
				return "", fmt.Errorf(prompts.TmuxRunCreateSession, createErr)
			}
			return "", errors.New(prompts.TmuxRunSessionMissing)
		}
	}
	return s.waitForRunMarker(ctx, id)
}

func (s tmuxServer) waitForRunMarker(ctx context.Context, id string) (string, error) {
	// Do not request inherited options: a global marker must not authorize a
	// user's session. Only pending creation merits waiting for a local marker.
	readMarker := func(ctx context.Context) (string, error) {
		return s.query(ctx, "show-options", "-qv", "-t", id, runSessionMarker)
	}
	marker, err := readMarker(ctx)
	if err != nil {
		return "", fmt.Errorf(prompts.TmuxRunFindSession, err)
	}
	if marker == runSessionFormat {
		return id, nil
	}
	if marker != "" {
		return "", errors.New(prompts.TmuxRunSessionConflict)
	}
	pending, err := s.query(ctx, "show-environment", "-t", id, runSessionInit)
	if err != nil || !strings.HasPrefix(pending, runSessionInit+"=") {
		// Publication may have completed between the option and environment reads.
		marker, err = readMarker(ctx)
		if err != nil {
			return "", fmt.Errorf(prompts.TmuxRunFindSession, err)
		}
		if marker == runSessionFormat {
			return id, nil
		}
		return "", errors.New(prompts.TmuxRunSessionConflict)
	}
	ready, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		marker, err := readMarker(ready)
		if marker == runSessionFormat && err == nil {
			return id, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil && ready.Err() == nil {
			return "", fmt.Errorf(prompts.TmuxRunFindSession, err)
		}
		if marker != "" {
			return "", errors.New(prompts.TmuxRunSessionConflict)
		}
		if ready.Err() != nil {
			return "", errors.New(prompts.TmuxRunSessionPending)
		}
		select {
		case <-ready.Done():
		case <-tick.C:
		}
	}
}

func splitLastComma(s string) (before, after string, ok bool) {
	if i := strings.LastIndexByte(s, ','); i >= 0 {
		return s[:i], s[i+1:], true
	}
	return "", "", false
}

func decimalID(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) == -1
}

// WaitReady waits only for immutable recorder metadata, not workload completion.
// Cancellation stops readiness observation without affecting the launched work.
func WaitReady(ctx context.Context, dir string) error {
	timer := time.NewTicker(20 * time.Millisecond)
	defer timer.Stop()
	for {
		if _, err := ReadIdentity(dir); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}
