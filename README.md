# TTC - True Terminal Coding

TTC is an opinionated coding agent for terminal-native, research-heavy coding
workflows on headless servers. If you agree with the following, then TTC may be
helpful to you:

- Agents should be collaborative tools, not owners of the whole project.
- A minimalistic, fully terminal-based workflow is productive. Agents should
  live in tmux as normal processes instead of having their own background
  session management or a lifespan longer than their TUIs. No need for
  complications like a server-client agent architecture.
- Agents should not try to decide the safety of individual tool calls. Users
  choose their isolation boundary: run directly, use the opt-in `ttc rail`
  [filesystem wrapper](#filesystem-guardrails-with-rail), or provide an external
  container. Agents should be fully autonomous within the predefined boundary.
- Agents should provide a small set of useful LLM-facing tools to make effective
  use of LLM capabilities.
- Agents should work out of the box, with minimum configurations needed.
- Agents only need to run on Linux hosts.

Besides conventional tools like file editing, web access, and shell execution,
TTC also supports the following:

- Background jobs, subagents, wakeup timers, and
  [durable runs in the `ttc-runs` tmux session](docs/tools.md#tmux_run).
- Built-in planning, tmux, LSP and TTC-configuration skills.
- [File reads](docs/tools.md#read) can return multiple line ranges from one
  file.
- Image display and confirmed point coordinates delivered to the LLM as a later
  runtime message. Native binary input through `read()`: original PNG/JPEG/
  non-animated GIF images and provider-announced documents such as PDF, Word,
  PowerPoint and spreadsheets. Thumbnails, full-resolution image previews and
  terminal placements share antialiased downsampling; preview enlargement uses
  bilinear interpolation.
- Inline and block math using MathJax.
- Click a message or tool row to inspect saved details. In the tool inspector,
  press `M` to see the exact text originally delivered to the model.

TTC reads `AGENTS.md` and `.agents/skills`. TTC deliberately omits things like
MCP, plugins, and modes such as plan mode.

Skills may restrict their audience with opening YAML frontmatter, for example
`roles: [main]`; supported roles are `main`, `child` and `aside`. Omitting
`roles` makes a skill available to all roles. The bundled `file-based-plan`
skill is main-only. Role restrictions control catalog visibility and skill
loading without filesystem access checks. See the
[skill contract](docs/tools.md#skill).

The [requirements](docs/requirement.md),
[implementation design](docs/design.md), [tool contracts](docs/tools.md),
[compaction design](docs/compaction.md), and
[system prompt](docs/system_prompt.md) describe the intended behavior and
architecture. TTC's design draws from [Codex](https://github.com/openai/codex),
[pi](https://github.com/earendil-works/pi), and
[OpenCode](https://github.com/anomalyco/opencode).

## Screenshots

A few examples of TTC's terminal-native workflow:

**Images in the conversation.** Generate an image and view it alongside the
commands and edits that produced it—here, a pelican riding a bicycle.

![TTC conversation showing a generated illustration of a pelican riding a bicycle](docs/screenshots/pelican.png)

**Interactive plots.** Open a plot, pan or zoom, and confirm a point to send its
pixel coordinates back to the agent.

![TTC image viewer displaying a plot with point selection and pan and zoom controls](docs/screenshots/plot.png)

**Rendered math.** Inline and block formulas make explanations easier to follow,
including converting a selected point from image pixels to plot coordinates.

![TTC rendering mathematical formulas and reporting the coordinates of a selected plot point](docs/screenshots/math.png)

**Inspectable tool calls.** Open a tool row to see its parameters, command,
status, and captured output. Press `M` for model text, separate from these
details and from the full provider request on its own row.

![TTC tool inspector showing a shell command, its parameters, and its output](docs/screenshots/inspect.png)

## Installation

Build on Linux with Go 1.26.5 or later. `make` generates embedded
[prompt assets](prompt/README.md) before compiling. Install `rg` for recursive
file search and GNU `diff` (`diffutils` on Arch) for edit previews and child
diffs. If `diff` is unavailable, edits still work, but previews and text line
counts may be unavailable.

For [durable runs](docs/tools.md#tmux_run), install tmux 3.2 or later on PATH.
TTC does not need to run inside tmux to launch them.

OpenAI is the only compiled production provider and the default
(`--provider openai`). TTC uses ChatGPT subscription authentication, not API
keys. Device-code login prints a URL and code that you can authorize from
another device; the server does not need a browser:

```sh
make build
./ttc --login
./ttc                         # start with the last model choice
```

TTC can delegate bounded, readily verifiable tasks to an optional easy model,
such as a cheaper or faster model, while using the main model for other work.
Choose both models and their reasoning variants with `/model` or Ctrl+X M. If no
easy model is configured, those tasks use the main model. The running jobs
sidebar marks easy-requested agents as `agent*`. See
[model selection](docs/models.md#switching-and-replay) for plain-mode commands.
Switching speed or reasoning effort on the same model preserves context-estimate
calibration.

Instead of logging in, you can explicitly copy existing Codex subscription
credentials into TTC's private store:

```sh
./ttc --import-codex-auth "$HOME/.codex/auth.json"
```

Web search uses Exa's public, rate-limited endpoint by default. To use your own
key, run the standalone setup command:

```sh
./ttc --setup-exa
```

Setup reads stdin (hidden in a terminal), confirms replacing an existing key,
and runs one test search before saving mode 0600. Restart TTC after changes.
Inside rail, run setup from the host and recreate rail because setup atomically
replaces the config file; see
[restart rules](prompt/skills/ttc-config/SKILL.md#restart-rules).

The TUI uses tcell v3's built-in parser timeout: unfinished terminal control
strings expire after one second without input, allowing typing to recover from a
truncated reply.

Use Kitty as the terminal client for TTC's graphics features. When running
through tmux, enable graphics passthrough in your tmux configuration:

```tmux
set -g allow-passthrough on
```

For math rendering, install Node 20 or 22+, npm, and `rsvg-convert` (run
`sudo pacman -S nodejs npm librsvg` on Arch). Graphics-capable TUI startup
automatically installs or upgrades TTC's pinned MathJax packages in the
background. See [math setup](docs/mathjax.md).

## Usage

Start TTC in your project directory, or select the workspace explicitly:

```sh
/path/to/ttc --workdir /path/to/project
```

### Filesystem guardrails with rail

`ttc rail` starts an interactive shell in tmux, inside a Bubblewrap filesystem
sandbox. Run `ttc` or other commands in its panes. There is one server per user
and absolute, symlink-resolved workdir:

```sh
ttc rail                       # attach or create for cwd
ttc rail --workdir /project     # attach or create for another workspace
ttc rail --list                 # list live workdirs and tmux sessions
```

On Arch Linux, install `bubblewrap` and `tmux` with
`sudo pacman -Syu --needed bubblewrap tmux`. Launch rail **without sudo**; the
host must allow unprivileged user namespaces.

Host executables/libraries and `/etc` are read-only. The workdir and TTC's
existing data/cache directories are writable. Home, `/tmp` and `/run` are
private. Existing Bash/Zsh startup files, `~/.gitconfig`, Zsh/tmux/Neovim config
directories (including `~/.config/nvim`), TTC configuration, and ancestor
`AGENTS.md` files and skill directories are imported read-only. Existing Zsh
history is shared writable. The hostname is `{hostname}-ttc`, and the process
namespace is private. **Networking is shared with the host:** host services, the
LAN and the Internet remain accessible.

Detach to keep an instance running; rerun `ttc rail` in that workdir to attach.
Additional tmux sessions share its sandbox; attach uses tmux's usual session
selection. Closing the last session terminates the sandbox. To stop explicitly,
run `tmux kill-server` inside it. Runtime records live under
`$XDG_RUNTIME_DIR/ttc/rail`.

#### Rail configuration

Rail reads `${XDG_CONFIG_HOME:-~/.config}/ttc/rail.json`, then
`<workdir>/ttc-rail.json` (no ancestor search). Allow/deny lists combine;
project allows replace global allows with the same destination. **Denies always
win.** Below is an example global config:

```json
{
  "authorize_services": ["docker", "ssh-agent"],
  "ttc_allow_ssh_auth_sock": false,
  "allow": ["~/tools"],
  "deny": ["~/.ssh"]
}
```

A project config might contain:

```json
{
  "allow": [
    { "source": "/datasets", "dest": "/data" },
    { "source": "../results", "mode": "rw" },
    "docker",
    "ssh-agent"
  ],
  "deny": ["./secrets", { "dest": "/data/private" }]
}
```

**TTC itself unsets `SSH_AUTH_SOCK` by default**, inside or outside rail, so
tool processes do not inherit SSH-agent access. Set
`ttc_allow_ssh_auth_sock: true` in **global** `rail.json` to preserve it;
project config cannot opt in.

**Rail is write containment, not a complete security boundary.** The workspace,
TTC credentials/history/cache, and any additional read-write allows remain
modifiable. Read-only secrets can still be read and sent over the shared
network. Docker access can grant control of the host and defeats filesystem
isolation. SSH-agent access permits authentication/signing with loaded keys;
authorize it only for trusted workloads.

The bundled `ttc-config` skill helps the agent configure supported rail,
web-search and launch settings. Inside rail, read-only config changes must be
made from the host; the skill does not bypass that boundary. For implementation
boundaries, see [rail layering](docs/design.md#rail-layering).

### Interactive usage

Enter starts a normal turn while idle; while busy, it steers the active main
turn after the current LLM response and foreground tool batch finish. Alt+Enter
sends while idle or queues a new turn FIFO while busy. Neither key steers child
agents. After dismissing a question, the next message redirects the current turn
instead.

TTC labels model-facing steering with `<steer>` and runtime data with XML-style
markers containing YAML. Ordinary input stays unchanged; compaction summaries
remain historical user-role content rather than developer instructions. See
[message shapes](docs/system_prompt.md#message-shapes).

Use `/help` for the keyboard and command guide. Up/Down select entries while `@`
path suggestions are open; Tab or Enter accepts, and Esc dismisses. Otherwise
Up/Down recall prompts across sessions and restarts, even in multiline input.
The composer soft-wraps without changing the text and grows to six rows, limited
by terminal height. Ctrl+J/K scroll its viewport down/up without moving the
cursor; editing or cursor movement reveals the cursor again. Shift+Enter inserts
a newline when the terminal reports it distinctly from Enter; otherwise paste
multiline text or use Ctrl+X E for the external editor. Pasted and editor
newlines are preserved. Ctrl-C clears a nonempty prompt; with an empty prompt,
it exits TTC and cancels live work. Ctrl-R searches the most recent 1000 prompts
(at most 8 MiB), newest matches first. History and `@` path search split queries
on all non-letter characters (including digits); every word must match a
case-insensitive substring, in any order. Non-letter, non-space characters must
also occur in order as a subsequence, so `abc-def` matches `abcxyz-uvdefww` but
not `abcxyz_uvdefww`. Whitespace-only queries match everything. In path search,
a typed directory prefix sets the search root; only the remainder is matched.
History word matches are highlighted; Enter fills the input and Esc cancels.

Multiple TTC instances can share the default data directory and the same
workspace. Each starts an independent conversation; workspace conflicts are your
responsibility. Session history is a tree: `/load ID` or `--session ID` forks
writable history into a new session, sharing a frozen prefix through its last
complete tool exchange. Later work diverges independently, and only new work is
undoable.

Archived predecessors remain read-only. Loading restores neither files nor live
jobs and does not repair interrupted work; after a crash, files may be ahead of
saved history.

At a compaction boundary, loading also recovers saved, undelivered notifications
(including completed subagent answers) and automatically resumes their delivery.
It does not replay already delivered events or restore memory-only queued
prompts and unadmitted steers. Ordinary loads do not restore pending
notifications.

The first model request includes cwd, whether Git inspection found a repository,
and its branch (`detached` when HEAD has no branch). Git is optional. Ordinary
shell commands have a one-hour execution deadline, independent of foreground or
background mode. Foreground calls wait up to 10 seconds, then return the same
running job in the background without restarting it or resetting its deadline.
Background completions always notify the agent. See the [tool contracts]
(docs/tools.md#shell) for limits and normalization warnings.

Runtime-owned jobs, subagents, and timers belong to the active runtime.
Compaction preserves them; switching TTC sessions or exiting cancels them.

Main, child and aside compaction have a **10-minute timeout** and remain
cancelable. A failed or interrupted main turn pauses automatic notification
turns; pending messages stay queued. Send a prompt, successfully `/compact` or
`/load`, or change session/model to resume. `/compact [focus]` while idle uses
the same handoff as automatic compaction.

Original `read()` image bytes and rendered thumbnails/formulas share a
disposable filesystem cache at `${XDG_CACHE_HOME:-~/.cache}/ttc/assets`: **4 GiB
total**, with least-recently-used eviction and **30-day idle retention**. Active
images are not pinned.

View a file directly without starting an agent session:

```sh
ttc /path/to/notes.md           # Markdown with math and images
ttc /path/to/plot.png           # interactive image preview
ttc -- -notes.md               # filename beginning with a dash
```

Markdown uses case-insensitive `.md` or `.markdown` extensions and must be UTF-8
text without NUL bytes. Images are detected by signature: PNG, JPEG and
single-frame GIF, regardless of extension (except Markdown extensions).
Unsupported or malformed files fail with an error; inputs must be regular files
at most 32 MiB, with image canvases limited to 16,777,216 pixels. Image viewing
requires Kitty graphics and supports the shared pan/zoom controls. Redirected
Markdown output is plain text wrapped at 80 columns; redirected images fail.
File viewing cannot be combined with agent launch flags.

## Testing

Markdown and YAML formatting uses the Makefile-pinned Prettier with the
repository's 80-column configuration. CI checks tracked files. To format them
locally:

```sh
make format
make format-check
```

Validation uses self-contained unit tests and a **local mock OpenAI HTTP
server** with synthetic credentials. Normal tests make no live inference
requests:

```sh
make test
make ci-test                  # automated suites without real Kitty; used by CI
make full-test                # all automated suites; prerequisites in tests/README.md
make check                    # race tests and vet
make integration              # PTY workflows and automated demos; needs Python 3
make rail-integration         # real Bubblewrap/tmux PTY regression; needs user namespaces
make demo                     # interactive TUI, local mock server; needs Python 3
```

The demo exercises core tools on a copied research fixture and renders its
Markdown notebook. It requires no subscription credentials and makes no live
inference requests; the mock also handles web search locally. Type `Run demo`,
answer the question, and inspect rows with a click or Tab.

See [testing and demo instructions](tests/README.md) for coverage, individual
regressions, saved artifacts, and automated Kitty screenshots on headless Linux.

## License

TTC is licensed under the [MIT License](LICENSE).
