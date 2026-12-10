# Testing TTC locally

Run commands from the checkout root. Go and Linux requirements are in the
[root README](../README.md#installation). The PTY suites need Python 3, `rg`,
and GNU `diff`. Tests use scripted inference or a local mock Responses/SSE
server with synthetic credentials; none requires an OpenAI login or live
inference. The HTTP demo needs permission to bind a loopback TCP socket.

## Choose a suite

| Command                 | Use it for                                                     |
| ----------------------- | -------------------------------------------------------------- |
| `make check`            | Go race tests and vet.                                         |
| `make integration`      | PTY workflows and automated plain/TUI demos.                   |
| `make rail-integration` | Real Bubblewrap mounts, service forwarding and tmux lifecycle. |
| `make ci-test`          | CI: MathJax, Go, PTY, rail and Python suites.                  |
| `make full-test`        | CI plus real Kitty screenshots, direct and through tmux.       |

The CI and full suites run sequentially even with `-j` and stop at the first
failure. Neither installs host packages or runs manual demos or benchmarks. Run
outside rail if `./ttc` is read-only.

- **Math:** install Node, npm and `rsvg-convert` as in the
  [MathJax setup guide](../docs/mathjax.md). A cold cache needs npm network
  access; the suite prepares the pinned MathJax cache before Go tests. The math
  PTY driver needs no display, Kitty or tmux server (even with `--tmux`, which
  simulates passthrough).
- **Rail:** install `bubblewrap`, `tmux` and the OpenSSH client, and allow
  unprivileged user/PID/UTS namespaces. Install Zsh for its shell-history
  regression. The rail driver uses private fixtures and local sockets, not real
  credentials or the Internet.

## Interactive demo

```sh
make demo
```

In TTC, keep **Demo Sol / low** selected and send `Run demo`. In the question
form, press Enter on **Yes**, choose **Other** on **Notes**, type `Looks good.`
and press Enter. Press Enter on **Data**, then again on **Submit** to send the
three answers. The mock returns a Markdown research notebook.

To inspect the scripted run, open a tool row for saved invocation details and
press `M` for model-facing text. Open the child's **Request** row to inspect its
input and full answer (ending in `CHILD-FULL-TAIL`); the conversation rows show
clipped previews. In Kitty, click the field thumbnail to pan/zoom and confirm a
point or cancel. Use `/help` for other controls. To check that your terminal
sends a distinct Shift+Enter, try it in this demo; PTY regressions inject
encoded keys and cannot test what your terminal sends.

Each invocation prints a fresh private `demo-*` directory under `/tmp/ttc/<uid>`
with a copy of the [research fixture](fixtures/research/README.md), request
captures and session history. Restart `make demo` to reset the script. The test
drivers reject unsafe scratch paths (shared sticky root, private UID directory).
Automated runs also save terminal/transcript and coverage data; start with
`failure.txt`, `server-failure.txt` when present, and `screen.txt`. Other PTY
drivers print their own artifact directories with terminal logs and failure
context. Preserve those files before reproducing a failure.

## Focused regressions

Build `./ttc` with `make build` first. Drivers with `--binary /path/to/ttc` can
use a scratch build. See the [Makefile](../Makefile) for full suite membership.

```sh
python3 tests/demo.py                      # plain PTY, loopback HTTP
python3 tests/demo.py --tui                # TUI PTY, loopback HTTP
python3 tests/pty_input.py                 # editor, paste, steering, /btw, diffs
python3 tests/pty_question_input.py        # question draft/cursor across views
python3 tests/pty_control_strings.py       # idle timeout and fragmented APC
python3 tests/pty_history.py               # prompt recall and search
python3 tests/pty_parallel.py              # independent loads with shared data/workspace
python3 tests/pty_fork.py                  # frozen prefixes and concurrent forks
python3 tests/pty_await.py                 # main/child wakeups and timer cleanup
python3 tests/pty_compaction.py            # automatic handoff and ancestor discovery
python3 tests/pty_compaction_reload.py     # reload and pending delivery
python3 tests/pty_force_compaction.py      # forced summary after size guard
python3 tests/pty_partial_retry.py         # mock SSE, one edit despite retry, undo
python3 tests/pty_subagent.py              # mock HTTP, easy fallback, direct answer
python3 tests/pty_subagent.py --failure    # bounded retry, partial answer and warning
python3 tests/pty_subagent.py --offline    # foreground disposal and UTF-8 answer limit
python3 tests/pty_child_inspection.py      # saved metadata and full child answer
python3 -m unittest discover -s tests -p test_scratch.py
```

Without socket permissions, use the scripted PTY drivers (e.g. `pty_input.py`
and `pty_compaction.py`) and the in-process HTTP regression. The latter runs a
real HTTP server and OpenAI adapter over `net.Pipe`, so it still exercises
request parsing and streamed responses without a TCP bind:

```sh
go test -race ./internal/session -run TestHTTPMockOpenAIIntegrationTwentyToolTypes -v
```

## Real Kitty on a headless host

For Arch Linux (install `tmux` as well for `--tmux` modes):

```sh
sudo pacman -S --needed kitty xorg-server-xvfb xorg-xauth mesa noto-fonts noto-fonts-cjk nodejs npm librsvg python-pillow
make kitty-test
python3 tests/kitty_visual.py                 # reuse ./ttc
python3 tests/kitty_visual.py --tmux          # exercise graphics probing through tmux
python3 tests/kitty_visual.py --offline --tmux # scripted graphics/search, no HTTP server
python3 tests/kitty_visual.py --question-only # native question cursor; also supports --tmux
python3 tests/kitty_markdown.py               # standalone ttc FILE viewer
python3 tests/kitty_markdown.py --tmux
python3 tests/pty_math.py --tmux              # simulated passthrough, real MathJax
python3 tests/pty_math.py --disable-color
```

Use Kitty with `kitten @ screenshot` (verified with 0.49.2). The harness starts
Xvfb on a private display, uses Mesa software OpenGL and needs local display and
control sockets even in `--offline` mode. `kitty_visual.py --tmux` starts
private tmux with graphics passthrough and RGB, clearing `KITTY_WINDOW_ID` in
its pane. PNGs are primarily diagnostic; the tmux return tests compare pixels to
check recovery from terminal image-cache loss. The driver prints a
`kitty-visual-*` artifact directory containing logs, captures and `demo.json`
pointing to the copied demo project and history.

## Benchmarks

Prepare the MathJax cache with `make build` and `python3 tests/pty_math.py`.
Benchmark warm typesetting and PNG conversion with:

```sh
go test ./internal/assets -run '^$' -bench BenchmarkMathJax -benchtime=10x
```

Prompt search benchmarks use bounded synthetic data; set `TTC_PROMPT_BENCH_DATA`
to the path of a private JSON string array to use your own prompts.
