# TTC - True Terminal Coding

TTC is a coding agent for collaborative research workflows on headless Linux. It
runs as a normal terminal process over SSH or in tmux, not a server with a
detached agent lifecycle. TTC does not ask for per-tool approval: choose your
isolation boundary before launch by running directly, using the opt-in
[`ttc rail` filesystem wrapper](#filesystem-guardrails-with-rail), or using a
container.

- Background jobs, subagents, wakeup timers, and
  [durable tmux runs](docs/tools.md#tmux_run) for work that must outlive TTC.
- Terminal-native image previews and rendered math. [`read`](docs/tools.md#read)
  supports multiple line ranges, original PNG/JPEG/single-frame GIF inputs,
  audio and provider-supported documents.
- Inspect saved request and tool details; in the tool inspector, press `M` for
  the exact text delivered to the model.
- Reads `AGENTS.md` and `.agents/skills`; bundles planning, tmux, LSP and
  configuration [skills](docs/tools.md#skill). No MCP, plugins or plan mode.

See the [requirements](docs/requirement.md) for intent and the
[implementation design](docs/design.md), [model contracts](docs/models.md),
[tool contracts](docs/tools.md), [compaction design](docs/compaction.md) and
[system prompt](docs/system_prompt.md) for behavior. TTC draws from
[Codex](https://github.com/openai/codex),
[pi](https://github.com/earendil-works/pi), and
[OpenCode](https://github.com/anomalyco/opencode).

For local English voice input, run
[the standalone `./stt` app](stt-src/README.md) on the X11 desktop running
Kitty. It defaults to Qwen3-ASR with hybrid GPU/CPU inference on Intel Iris Xe.

## Screenshots

A few examples of TTC's terminal-native workflow:

**Images in the conversation.** Assistant replies can show local images inline
with standard Markdown (`![Plot](./plot.png)`). In a graphics-capable terminal,
click an inline image to open a pan/zoom preview.

![A field image rendered inline in a TTC assistant reply](docs/screenshots/markdown-image.png)

**Rendered math.** TTC renders inline and display formulas in Markdown.

![Formulas rendered in a Markdown table in TTC](docs/screenshots/math.png)

**Inspectable tool calls.** Open a tool row to see its parameters, command,
status, and captured output. Press `M` for model text, separate from these
details and from the full provider request on its own row.

![TTC tool inspector showing the exact shell output delivered to the model](docs/screenshots/inspect.png)

## Installation

Build on Linux with Go 1.26.5 or later. `make` generates embedded
[prompt assets](prompt/README.md) and builds a static binary by default. Use
`make build CGO_ENABLED=1` for libc-based DNS and user lookups.

Install `rg` for recursive file search and GNU `diff` (`diffutils` on Arch) for
edit previews and child diffs. If `diff` is unavailable, edits still work, but
previews and text line counts may be unavailable.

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

Use Kitty as the terminal client for TTC's graphics features. When running
through tmux, enable graphics passthrough in your tmux configuration:

```tmux
set -g allow-passthrough on
```

For math rendering,
[install Node, npm and `rsvg-convert`](docs/mathjax.md#setup-and-cache). TTC
prepares its pinned MathJax dependencies in the background.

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
ttc rail --gpu                  # attach or create with DRM render access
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

`--gpu` grants every process in the sandbox access to the host user's accessible
PCI DRM render nodes and selected read-only device metadata. It does not mount
display devices or enable GPU acceleration in applications by itself. Use it
only for trusted workloads: it exposes the host GPU driver and shared GPU
resources. Repeat `--gpu` on reattach; to change modes, stop the instance and
recreate it. For Intel Iris Xe on Arch, install `vulkan-intel` and
`vulkan-tools` on the host and check `vulkaninfo --summary` on the host and
inside the new rail.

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

Use `/help` for the full keyboard and command guide.

- **Enter** sends while idle or steers the active main turn after the current
  response and foreground tool batch. It does not steer children. After
  dismissing a question, the next message redirects the current main turn. To
  start a separate turn, wait until the agent is idle.
- **Ctrl+Up** or **`/cancel-steer`** restores the newest pending steer and its
  attachment snapshots to an empty composer. Once the steer has been included in
  a model request, it can no longer be recalled. In plain mode, `/cancel-steer`
  prints the returned text and paths to reattach instead of editing stdin.
- **Shift+Enter** inserts a newline. If the terminal cannot distinguish it from
  Enter, paste multiline text or open the draft in an editor with **Ctrl+X E**.
  **Ctrl+J/K** scrolls the composer without moving its cursor.
- **Ctrl+X U** and **Ctrl+X D** jump to the previous or next assistant reply of
  at least 512 bytes, skipping collapsed subagent rows.
- **`/`** at the start of input suggests commands; **`@`** suggests paths.
  Up/Down selects, Tab or Enter accepts, and Esc dismisses either menu. Enter
  runs an already complete command.
- **Up/Down** outside suggestions recalls prompts across sessions and restarts;
  **Ctrl+R** searches them. Path and prompt searches match each letter-only word
  as a case-insensitive substring in any order; punctuation and digits,
  including repetitions, must also match in order. Whitespace-only queries match
  all; a typed directory prefix sets the `@` search root. Ctrl+R searches the
  most recent 1000 prompts (at most 8 MiB), newest first; Enter recalls the
  selection and Esc preserves the draft.
- **Ctrl+C** clears the draft, including attachments. With an empty draft, it
  exits and cancels live work.
- **`/model` or Ctrl+X M** selects the main model, reasoning variant and
  optional easy model for bounded tasks. Easy-model tasks use main if none is
  configured; `agent*` marks easy-requested agents. See
  [model selection](docs/models.md#switching-and-replay) for plain-mode
  commands.

- **Undo and redo** include recorded `write`, `edit` and `patch` changes inside
  and outside the workspace. Conflicting file changes block restoration. Shell
  effects are not undone.
- **Sessions:** multiple instances can share the data directory and workspace,
  but do not coordinate workspace edits. `/load ID` or `--session ID` forks
  writable history through the last complete tool exchange; archived history
  stays read-only and only new work is undoable. Loading restores neither files
  nor live work and does not repair a crash. If you start the first turn after
  loading, its first request skips the local context-size check even if the
  estimate exceeds 100%. The provider can still reject it. Only
  [compaction-boundary loads](docs/compaction.md#reload-recovery) recover saved,
  undelivered notifications, not unadmitted human input.
- **Jobs:** ordinary [shell calls](docs/tools.md#shell) default to a one-hour
  deadline; foreground calls still running after 10 seconds become background
  jobs without restarting or extending that deadline. Compaction preserves live
  jobs, subagents and timers; switching sessions or exiting cancels them.
- **Compaction:** use `/compact [focus]` while idle for the same handoff as
  automatic compaction. After a main handoff, interactive scrollback restarts
  with the last eight user and main-agent text blocks in full, oldest first.
  Open **Compaction context** to inspect the saved summary. Main and
  coding-child compaction are cancelable, with a 10-minute deadline; `/btw` does
  not compact. Failed or interrupted main turns pause automatic notification
  turns; see [how to resume](docs/compaction.md#failure-policy).

### History storage

TTC stores conversations in `history.sqlite` and shares immutable artifacts
across sessions in `cas.sqlite` and `objects/` under the private data directory.
TTC uses `--data-dir`, `TTC_DATA_DIR`, an absolute `$XDG_DATA_HOME/ttc`, or
`~/.local/share/ttc`, in that order. Back up the whole directory with TTC
stopped. Don't delete individual databases or object files.

On the first session startup with older history, stop other TTC instances and
allow roughly another copy of `lineages/` plus working space. Startup checks
free space before importing. A mandatory upgrade shows progress, verifies and
imports referenced artifacts, then removes the old `lineages/` tree after
committing the new references. If interrupted, restart TTC to retry. Older
versions cannot open upgraded history.

At startup, two independent weekly checks require exclusive access for cleanup.
Other running instances defer cleanup. When history database plus WAL storage
reaches 2 GiB, TTC removes conversation families inactive for 30 days. Artifact
cleanup removes only objects no longer referenced by history, regardless of
store size. The startup CAS size includes its database, WAL and external
objects, not readable transcript copies. Neither policy caps active history.

### File viewer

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

Original binary inputs and rendered thumbnails/formulas share the disposable
`${XDG_CACHE_HOME:-~/.cache}/ttc/assets` cache (4 GiB, least-recently-used
eviction and 30-day idle retention). Active images are not pinned.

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
requests. Unit tests and vet use the same CGO setting as the build. Race tests
always enable CGO and require a C compiler:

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
