---
name: tmux
description:
  Inspect and control tmux panes and windows, run interactive commands, and
  monitor long-running work on headless Linux hosts.
---

# tmux

Pane inspection and control require `shell` and tmux on PATH. If either is
unavailable, report it and inspect supplied logs or propose commands instead.
TTC's shell has no PTY; send interactive input to a tmux pane instead.

## Find the target

Identify TTC's own pane before sending keys. Prefer stable pane IDs (`%75`) and
window IDs (`@19`); indexes and names can change or be ambiguous. A target may
also be `session:window.pane`. Use `$TMUX_PANE` for TTC's own pane; an
untargeted `display-message` identifies the active pane, which may contain
another program. If `TMUX_PANE` is absent, inspect the pane list; do not assume
the active pane contains TTC. Choose the intended workload pane separately. Do
not send shell command text to TTC's own pane: TTC would receive it as a prompt,
not execute it as a shell command.

```sh
if [ -n "${TMUX_PANE:-}" ]; then
    tmux display-message -p -t "$TMUX_PANE" '#{pane_id} #{session_name}:#{window_index}.#{pane_index}'
fi
tmux list-panes -a -F '#{pane_id} #{session_name}:#{window_index}.#{pane_index} #{pane_current_command}'
tmux list-windows -a -F '#{window_id} #{session_name}:#{window_index}:#{window_name}'
```

If no tmux server or current session exists, use the session/socket named by the
user. Do not create or replace a server merely to inspect it. Use `-S <socket>`
consistently when working with a custom socket.

## Inspect and send input

`capture-pane -p` returns text, not an image. Negative line numbers address
scrollback; `-S -` includes all retained history. Scrollback is finite.

```json
{ "command": "tmux capture-pane -t %75 -p -S -100" }
```

Shell results contain bounded output; consult their selection/truncation
metadata to see which portions were included. If more text is needed, use the
returned `job_id` with `job_read`, or save the capture to a file in the runtime
`scratch_directory`. Use `limit_bytes` up to 65536 and follow `next_cursor`:

```json
{
  "job_id": "job_xyz",
  "stream": "stdout",
  "cursor": "eof:-100:lines",
  "limit_bytes": 16384
}
```

Replace example IDs with the actual target and returned job ID. Send command
text literally, then Enter separately. Quote text as shell data; do not
interpolate untrusted output into a command.

```sh
tmux send-keys -t %75 -l 'make test'
tmux send-keys -t %75 Enter
tmux send-keys -t %75 C-c
tmux select-window -t @19
```

Send individual keys to editors or pagers. `C-c` interrupts the pane's program;
inside TTC it exits TTC. `C-d` sends EOF to many shells, but scrolls down in
TTC. Do not interrupt, clear or close another pane merely to make its output
cleaner.

## Long-running work

Use `shell(background=true)` for ordinary builds and tests. Use `tmux_run` for
work that must outlive TTC. The tool starts the job in a TTC-managed tmux
session; it works even if TTC itself is outside tmux. The tool saves output and
exit status; don't add your logging wrappers.

For example, run a local HTTP server to preview files from a test directory:

```json
{
  "command": "python3 -m http.server 8000 --bind 127.0.0.1",
  "workdir": "/path/to/project/preview",
  "record_dir": "/path/to/project/runs/web-server-unique",
  "label": "Local test server"
}
```

Choose a `record_dir` that doesn't exist yet, under an existing parent. Use
`job_read` for saved output, `tmux_run_reattach` to resume observation, and
`tmux_run_stop` with `record_dir` to request a stop. `job_stop` only stops
observation.

For requested periodic checks, use `wakeup_schedule` and cancel the timer with
`wakeup_cancel` when done. Reattaching does not restore reminders.

Keep interactive editors, debuggers, and shells in ordinary tmux panes.
