# TTC v1 design

TTC runs one active main session per Linux process. [README](../README.md)
covers usage; [requirements](requirement.md) defines the product contract. This
document covers ownership and invariants that cross implementation boundaries.
See [tools](tools.md) for tool contracts, [models](models.md) for provider
behavior, [compaction](compaction.md) for context cuts, and
[system prompt](system_prompt.md) for model-facing messages.

## Boundaries

| Durable evidence                       | Live runtime only                       |
| -------------------------------------- | --------------------------------------- |
| Conversations, prefixes and artifacts  | Streams, retry waits and context caches |
| Tool records, usage and runtime events | Jobs, timers and mailboxes              |
| File snapshots and undo cursors        | Pending input and questions             |

- History describes execution; it never restarts it. No agent daemon, process
  adoption or durable scheduler. Ordinary interruption ends the turn, not
  independent main-owned jobs. Exit, session switch and history restore cancel
  and join owned work; compaction preserves it. A hard kill cannot guarantee
  cleanup, and managed subprocesses must stay in their process group.
- The main actor (`main` internally, `root` to agents) assigns stable child IDs
  such as `sub:storage`. Each [assignment](tools.md#subagent) has its own turn,
  job and mailbox. Only active assignments and asides count toward the limit
  of 16. Cleanup closes registration, cancels and joins owned work and fences
  late events against later assignments.
- Child conversations persist eagerly. An LRU cache holds up to 16 idle contexts
  without limiting resumable children; eviction requires no writeback. Failed,
  cancelled or interrupted assignments resume from a safe conversation cut.
  Clearing an idle child starts a new conversation and provider identity under
  its existing public ID; exports retain earlier assignments. Legacy sessions
  can be continued, but children without public IDs remain history-only.
- Listing, control and new waits use [job metadata](jobs.md). The manager
  retains it for running jobs, the last 64 completions across all actors and
  kinds (in commit order), and older unread jobs. Only a controller can
  acknowledge a result, by delivery or explicit
  [marking](tools.md#job_mark_read). A successful `finish_assignment` also
  acknowledges the child's remaining unread results.
- `job_read` and grep use an independent runtime-wide 1 GiB LRU cache keyed by
  job ID. Read grants survive metadata eviction but pin neither metadata nor
  content. File-backed entries charge only the reference size, so disk usage is
  unbounded. Reference eviction or manager `Close` removes temporary list
  snapshots, never user recordings. Compaction preserves both metadata and
  cache; loading history restores neither.
- [`tmux_run`](tools.md#tmux_run) uses an externally owned recorder. Its runtime
  watcher observes files; canceling the watcher never signals the workload.
  [`shell`](tools.md#shell) can use the same raw recorder but still owns its
  process group. Preview limits do not restrict reads of recorded output. Rail's
  separate sandbox supervisor and tmux registry do not restore TTC jobs.

## Message semantics

One persisted semantic type determines both model role and presentation.
Producers assign it before admission; actor, causality and input source are
separate metadata. Roles are not inferred from human-authored text, and
presentation flags are not a second classifier. Unknown types and incompatible
metadata fail at the storage and provider boundaries. See
[message shapes](system_prompt.md#message-shapes) for the role mapping and text
projection.

- Notification source events, admitted messages and human previews are distinct.
  Admission persists the bounded delivery, not a reference whose content can
  change. Live and replayed child previews validate the same source references;
  export may expand the explicitly referenced completion, not the child's
  private conversation.
- Progress and tool-stream updates are presentation, not model messages.
  Inspectors may show the current canonical projection, which does not prove a
  record was admitted or sent. Only boundary captures show the exact request.

## Go module structure

Use direct construction and small interfaces at consumers. The CLI owns
configuration and lifecycle; the session owns actors, admission and their shared
model/tool/recovery cycle. Main, coding-child and aside policies differ in
context, capabilities and completion, not in how requests execute. History owns
durable facts, workspace owns reversible filesystem operations, providers own
input preparation and transport, and the frontend owns presentation. Keep
LLM-facing prose in generated [prompt assets](../prompt/README.md), not in
runtime services or UI code.

## History and frontend boundaries

- History owns SQL, transaction boundaries and branch selection. Typed reads
  assemble context, replay and inspection data; formatting does not do storage
  I/O. Large window inspections and context reconstruction use bounded reads or
  separate read-only WAL connections as appropriate, rather than occupying the
  commit connection. Ancestry queries anchor on selected IDs, not unrelated
  history.
- Admission commits evidence and delivery together. Completion commits typed
  attempt evidence and an immutable usage observation. Operational accounting
  follows selected completion/source identities; it does not parse diagnostic
  text or consult mutable latest-request status.
- Startup and load prepare the target, including recovery and accounting, before
  retiring live work. Failed preparation leaves the current runtime usable.
  Activation joins old work and installs prepared state without target storage
  operations. Process-wide usage totals outlive runtime work and individual
  conversation accounting.
- The coordinator serializes live controls and input admission. Session switches
  fence new effects and wait for already admitted control effects, including
  `/btw` admission. Input targets the displayed operation. If it has finished
  and the session is idle, send a normal prompt. Never redirect input to a
  replacement operation or session: return it with its attachment snapshots.
  Read-only job inspection can see a retiring manager; mutations are ordered
  through the coordinator.
- Runtime updates and settled results share an ordered, bounded event stream.
  Reserve space before routing commits and backpressure outside shared locks.
  Shut down publication before joining producers. Startup, reload and handoff
  project the same transcript from a session name and frozen history tip. A zero
  tip is empty, including an unsaved session. Manual and automatic compaction
  publish their committed tip before later updates can arrive.

## Rail layering

Rail separates policy resolution, mount planning and launch; no backend or
plugin framework. The
[rail reference](../prompt/skills/ttc-config/SKILL.md#rail-configuration-reference)
owns configuration and security limits.

1. Resolve configuration lexically into policy; it cannot determine effective
   access. Build a transient spec from defaults, authorized requests, and
   captured environment/UID without probing the filesystem.
2. Plan against host observations and the evolving namespace. Resolve sources
   and destinations separately. Order parents before children, replaying
   tentative placements if a discovered canonical ancestor adds a dependency.
   Apply primary binds, protective/SSH overlays, then deny masks.
3. Lower the plan to Bubblewrap and tmux settings without consulting the host,
   changing access decisions or reordering operations. The launcher owns
   readiness, cleanup and descriptors; planned file bytes become sealed,
   read-only binds with no visible staging paths.

Bounded revalidation immediately before launch checks observed identities,
symlinks, metadata and SSH listings, not recursive contents or later changes.
SSH drop-ins snapshot allowed regular-file targets while preserving symlink
paths. Denied files are not read; their final masks are empty files with
acceptable SSH ownership. Snapshot bytes are fixed; ordinary binds, directory
membership and ancestor replacement can still change. Cancellation is checked
between host syscalls.

## Event ordering and main timeline

- One admission/publication gate assigns durable commit order across actors.
  SQLite allocates original event IDs; copies keep source identity. Physical
  copies create no new action, cursor move or delivery. Timestamps never break
  ties, and worker completion order need not be repeatable.
- Persist tool intents in provider call order before dispatch. Persist terminal
  results once, in observed completion order; reconstruct model input in call
  order. Human admission and local file apply/commit share a workspace gate:
  checkpoint input before releasing it, and attribute edits to the current main
  turn and latest admitted human undo owner at commit, not launch. Idle
  notification wakes do not create human checkpoints.
- Acquire the workspace gate before the history writer. No SQL transaction spans
  filesystem work, model/UI calls or worker joins. File tools and child commits
  hold a routing read lock; main handoff takes its write lock. Streams and
  blocking non-file tools hold neither. Completions resolve the current session
  at commit.
- Admission freezes a committed cutoff, projected runtime context and ordered
  deliveries. Main and children share a durable-reference backlog; lifecycle and
  wake policy stay outside it. A coalesced timer moves to its latest firing's
  source position with that firing's cumulative count. Acknowledgment consumes
  only selected references after commit; later arrivals can't change admitted
  content. Delivery means inclusion at admission, not notification creation or a
  successful model response.
- Child terminal state and completion notice commit together before reuse.
  Completion queues one notice, not a second job-exit wake. `/btw` events are
  UI-only. See
  [async message contracts](tools.md#async-messages-sent-to-the-model) and
  [compaction handoff](compaction.md#handoff).
- Explicit user interruption persists a developer instruction after tool
  settlement and before the next admission. Provider errors and runtime cleanup
  do not create it. Persistence failure blocks subsequent inference; the notice
  itself neither triggers inference nor changes auto-wake policy.

### Live input prefix

The shared `llm` layer enforces two independent append-only checks. Before
estimation it validates the projected canonical messages and model-facing
configuration, excluding audit-only metadata. A native preparation must then
prove direct extension of the prior immutable native sequence (or a fresh build
when there is no prior sequence); canonical-only backends still get the first
check. A live prefix cannot gain or lose native preparation. Native items are
copied exactly, and only the suffix is encoded. Estimation and streaming use the
same prepared input. Retries reuse the frozen request; neither canonical nor
native mismatch can silently rebuild it.

Install the candidate prefix only on successful admission; failed admission
changes neither the prefix nor delivery cursors. Main and each child restore
their own [prefix and provider affinity](models.md#live-input-prefix) at the
selected history cut, including after restart or idle eviction. A fresh
conversation, changed effective configuration or successful compaction starts a
new prefix. Asides start from canonical snapshots. Naming and summary requests
don't borrow or advance coding prefixes.

## Parallel tool execution

[Tool batch ordering](tools.md#common-contracts) applies within one response,
not across external shells or child work. Join foreground calls before the next
request. Ordinary call errors don't skip siblings; storage failure stops and
joins the batch, settling unstarted calls where possible. Interrupted model
streams execute no calls. The workspace gate serializes complete edits and
restores within one runtime, not across independent TTC processes.

## Provider and model abstraction

Sessions consume a neutral inference interface. Providers own native codecs,
complete-input estimation and measured-prefix reuse; sessions own capacity
policy and compaction decisions. Estimates return optional immutable wire
preparation and payload-free calibration evidence. Usage is endpoint evidence,
not an estimate. See [models](models.md#context-and-metering) and
[compaction](compaction.md#trigger-and-retention).

Replay belongs to a provider, base model and codec. Validate native item
identity, text and tool calls against canonical evidence. Strip incompatible
replay from request copies, never saved originals. See
[model compatibility](models.md#switching-and-replay).

Auth owns credential storage/refresh; the frontend presents typed login steps.
The provider's HTTP manager owns shared connections, not per-agent requests or
credentials. The CLI orchestrates catalog policy, refresh and shutdown. Catalog
identity must be guarded across cache commit and publication, not just included
in cache keys.

### Adding a provider

Implement the neutral module contract in a concrete provider package and add one
explicit builtin registration (the first is the CLI default). Keep flags, wire
encoding, auth and catalog discovery provider-owned. Return inference and
catalog bindings, not running catalog workers. The CLI owns startup, refresh and
teardown, closing provider connections after consumers stop. Offline scripting
bypasses production provider construction.

Use an injected resolver for verified original binaries. Emit exact boundary
captures and parse native records into neutral inspection documents; storage and
frontend do not interpret provider JSON. A supporting provider must preserve
[canonical and native input extension](#live-input-prefix).

### Request retries

The provider owns transport retries; the session owns recovery across admitted
requests. See [provider retries](models.md#request-retries) for watchdogs,
reconnect, retry eligibility and backoff.

- Before committed model output, retry eligible failures under the same attempt
  budget. Native parser-private output does not prevent retry. Naming and
  summary replies are buffered until complete. Explicit structured context
  rejection does not silently compact or invalidate context.
- After committed partial output, only a provider-classified partial failure
  authorizes a new coding request. Preserve canonical partial output without
  native replay, settle its calls as not executed, retain earlier tool outcomes
  and append the [recovery warning](../prompt/recovery.md) via normal admission.
  Keep that warning pending across compaction. Never resume a partial stream or
  automatically repeat side effects. Cancellation, local validation and
  callback/persistence failures stop.
- Retry waits are cancellable, typed and inspectable. Persist failure outcomes
  and bounded upstream diagnostics; neither restart nor history load resumes a
  retry. Steering waits for settled response and tool boundaries.

## Inspectable request messages

- Save exact per-request instructions for accounting and canonical audit.
  [Compaction](compaction.md#summary-and-history-retrieval) owns summary history
  and retention; internal requests and diagnostics never become coding input.
- Capture provider request bytes before each HTTP attempt and native output
  items as they complete. Keep distinct attempt outcomes, exclude headers and
  credentials, and don't synthesize native items from interrupted deltas. Raw
  and readable artifacts are each capped at 256 MiB; failed capture or
  persistence stops inference. Canonical history is independent of captures.
- Each attempt has one stable header and immutable revisions. Compaction links
  retained checkpoints to the latest preceding capture instead of copying
  captures. Only audit reads follow these links, so undo and forks select the
  right revisions without expanding scrollback or model input. At handoff, an
  open readable inspector refreshes only its attempt; raw views stay pinned.
- Default detail diffs ordered items against the preceding same-actor/purpose
  request on selected ancestry, even across cache identities. Bounded matching
  preserves duplicate occurrences; missing prior item indexes or exhausted diff
  budgets give an explicit full baseline. Corrupt referenced artifacts fail,
  rather than becoming an empty baseline. Readable details show native items in
  neutral structured form with delta JSON; `E` expands ordinary containers, `R`
  opens exact raw data, and `N`/`P` move among the request, responses and
  outcome. Opaque values remain summarized outside raw captures.
- Ordinary authored rows don't expose payload inspection. Runtime notices open
  saved details; child preview rows open the validated full answer and
  assignment metadata. Job inspectors expose bounded presentation snapshots,
  including accepted child guidance, without entering admission or reviving
  handles. LSP inspection cannot read protocol stdout.
- Plain output uses `/inspect <entry-id>` for saved records. Exact JSONL
  preserves native replay evidence; Markdown omits opaque state and summarizes
  internal requests. Large paged inspectors load adjacent pages on continued
  scrolling past a boundary, not simply on reaching or drawing it. Brackets
  navigate pages explicitly; Home/End stay within the current page.

## Tool codecs and shared Markdown

Use versioned tool codecs for historical execution records; decoding cannot
execute or revive handles. Keep exact input/result, original model delivery and
human Markdown separate. Preview, detail and export can differ without changing
execution evidence. Live cards replace by call identity; completion is
immutable. [Tool contracts](tools.md#common-contracts) and
[saved presentation](tools.md#saved-presentation-and-live-updates) own record
limits and replay.

Human `/export` freezes a committed cut and writes Markdown, JSONL and sibling
assets, refusing existing targets. The bundle includes selected prompt and file
snapshots and child failure transcripts. Markdown links to the bundled child
transcripts; original image references and exact delivery paths are not
rewritten. JSONL includes exact provider captures as base64. User exports are
outside history retention. [`conversation_export`](tools.md#conversation_export)
instead selects actor-specific ancestry and writes a scratch transcript; it does
not pin attachments. Compaction does not eagerly write transcript files.

## Serialized edits and shared undo

- Parent and child file tools share one history with distinct provenance. A
  human undo covers the full suffix, including asynchronous child writes, failed
  or interrupted turns. No selective child undo. Undo/redo and branch restore
  require idle main and stop live work before applying the restore. A failed
  restore can still stop jobs, close timers, and discard pending deliveries,
  even if the history cursor and live prefix stay unchanged. Redo restores
  recorded bytes, not execution. New input branches; branch restore uses a
  balanced cut and the common ancestor. See
  [reversible file operations](tools.md#reversible-file-operations).
- Workspace applies a typed, stale-checked history plan. Validate all expected
  snapshots before restore, including paths outside the workspace. External
  changes can block restore. Shell writes are never checkpointed. Only the live
  workspace manager's actual creation receipts grant authority to remove empty
  parent directories; historical file records do not. Cleanup checks directory
  identity through parent descriptors, but external replacement can still race
  it.
- Per-file renames are atomic, but multi-file apply and SQL commit are separate.
  On partial edit, record the applied subset where possible and report actual
  effects even if recording fails. Unexpected partial restore reports completed
  and remaining paths and keeps the old cursor. A crash can leave files ahead of
  history; startup does not repair them.
- Writable loads fork a frozen selected prefix through the last balanced main
  exchange. Later writes belong to the fork; the imported tip is an undo
  boundary. Archived predecessors remain read-only. Loading restores no files or
  live work; [boundary recovery](compaction.md#reload-recovery) recovers
  eligible saved deliveries as fresh events, never acknowledgments on the
  source.

## Minimal SQLite schema

The [schema](../internal/history/schema.sql) owns physical tables. Local SQLite
uses WAL, foreign keys and full sync. A shared data-directory lock excludes
initialization/upgrades during cooperating store lifetimes, not same-version
work. Stop other TTC instances before upgrading. Upgrade adjacent history
versions in one transaction; unsupported formats fail. Artifact batches commit
first. A cleanup marker commits with history so interrupted post-commit file
removal resumes at startup. Legacy conversion stays at the migration boundary
and does not repair execution, backfill unavailable historical evidence, or
rewrite original captures.

- Blank sessions remain in memory until first user admission creates the
  session, turn, input and undo baseline atomically. Pickers use durable
  sessions scoped by canonical workspace, even before it has a saved workspace
  record.
- Logical ancestry includes local branches and frozen base ancestors, not later
  source work or sibling branches. Shared source identities preserve accounting
  and artifact references without duplicating actions. Manual base links grant
  read access only, not source-runtime completion or delivery rights. Active
  completion routing follows its own compaction successor chain.
- The [job ID sequence](jobs.md#identity-and-execution) persists independently
  of live handles. Session and inspection queries use indexed ancestry/keyset
  reads rather than full transcript scans. Exports select the tool revision at
  the frozen cut.
- `cas.sqlite` uses its own schema version and indexes immutable objects by the
  SHA-256 of their original bytes. Store the smaller of raw and Zstandard bytes
  inline up to 64 KiB. Larger payloads use a null BLOB and a hash-derived path
  under `objects/`. Publish files durably before committing CAS rows, and CAS
  rows before history references. Verify size and digest on read.
- Ordered inspection items and chunk indexes use versioned binary trees with
  content-defined blocks. Unchanged subtrees share storage. Chunk indexes carry
  byte and character counts; item indexes carry comparison hashes. Exact raw
  captures and readable projections remain independently inspectable.
- [Retention](requirement.md#data-retention) rechecks lineage activity
  atomically before deletion; loaded forks protect their whole lineage. Cleanup
  runs under an exclusive maintenance lock with exclusive lifetime access. When
  both checks are due, expire history first, then trace all retained roots and
  their typed children before sweeping the CAS. Failed discovery prevents
  deletion. Reclamation can fail after deletions commit. Each successful check,
  even below the history threshold, advances its own weekly clock; failures,
  cancellation and deferrals do not. Estimated entry counts can include ID gaps.

## Validation

Keep storage fault injection behind test-only helpers. Exercise commit/cut
races, external file conflicts and restart without work resurrection. Use local
mock providers and headless PTYs; verify Kitty/tmux graphics separately. See
[testing](../README.md#testing) and [integration coverage](../tests/README.md).

## Design basis

See [README](../README.md) for related projects. Further references:
[composable agents](https://www.anthropic.com/engineering/building-effective-agents),
[context engineering](https://www.anthropic.com/engineering/effective-context-engineering-for-ai-agents)
and
[prompt caching](https://developers.openai.com/api/docs/guides/prompt-caching).

## Terminal rendering ownership

- Frontend owns transcript, screen, geometry and graphics. Stable identities
  replace streamed cards with final Markdown and reject late updates. Viewport
  layout uses bounded caches and estimated offscreen heights, with a source
  anchor independent of follow-tail. Resize preserves the anchor; fences span
  chunks and decorated source positions can be approximate. Child assistant text
  uses clipped transcript rows; inspect the request for the captured reply.
- One Markdown layout handles text, math and image boxes. Rasterization is
  separate from terminal geometry. Local images resolve relative to the document
  or chat workspace; remote URLs remain text. Click a rendered image to open a
  pan/zoom preview. Standalone Markdown and image viewing reuse the terminal
  frontend without starting runtime or history.
- Fullscreen reads a frozen snapshot with independent scroll state while live
  work continues. It uses the full width, hides the sidebar and idle composer,
  and suspends automatic dialogs and mouse capture for terminal copy. Typing
  opens a composer overlay; exit restores the live anchor and mouse reporting.
- The account-wide sidebar quota is TUI-only live state. Settled inference
  requests schedule a provider lookup off the UI loop. Refreshes start at least
  60 seconds apart; model results during the cooldown coalesce into one pending
  refresh. Failed lookups leave the last successful summary in place.

### Binary, image and math assets

- Binary tool reads and human attachments share classification, validation and
  verified original-byte caching. Canonical history stores references, not
  inline bytes. On a cache miss the resolver verifies the source again; it never
  substitutes changed bytes. Provider encoding and unavailable-original notices
  follow [model input behavior](models.md#live-input-prefix).
- Cached binary originals, thumbnails and formula rasters share one
  content-addressed cache. Recipe mappings reference bytes without duplicating
  them. Recipes use source bytes, not paths, and include render parameters and
  renderer version. See [cache limits](../README.md#interactive-usage) and
  [MathJax lifecycle](mathjax.md).
- A cancelable frontend worker processes visible assets and cancels work that
  scrolls offscreen. Graphics and screen output share a serialized TTY. Retain
  only viewport placements and delete only TTC-owned image IDs. In tmux a joined
  no-output control client detects window returns for repaint/re-upload; it
  counts as attached and affects hooks/`destroy-unattached`. Mixed tmux clients
  are outside the graphics guarantee.

### Composer and session windows

- A single input dispatcher routes global shortcuts before the focused dialog,
  sidebar, inline question or composer. Hidden inputs do not receive local
  edits. Bracketed paste retains its start target across focus changes.
- Inline questions keep their own draft/cursor across inspection, fullscreen and
  modal navigation. Accepting a command or history picker result dismisses the
  form without dropping its draft; cancellation returns to it. Question
  mutations are ordered with prompt admission, not with slow control effects.
- Completion work is bounded and cancelable. Accept async path and attachment
  results only for the matching draft/cursor/generation. Recall uses original
  authored history, not continuation copies or runtime notices. Path search
  skips symlink directories. Both use the same matcher; see
  [interactive usage](../README.md#interactive-usage) for keys and matching.
- The external editor suspends the terminal and graphics, not runtime event
  handling. Failure preserves the draft/cursor; successful edits replace the
  draft without sending. Session pickers read workspace metadata, not
  transcripts; loading switches only after preparation succeeds.

## Read-only side questions

- `/btw` freezes the latest balanced main request while busy, or current
  canonical history and model while idle. It inherits main instructions and
  schema advertisements, then appends aside guidance, a fresh runtime baseline
  and the question. Advertisements do not grant execution: dispatch uses a
  read-only registry. The aside inherits main's provider cache key at the fork
  but owns its conversation ID, history and live prefix. It cannot advance
  main's prefix, and sharing a key does not guarantee a cache hit.
- Asides skip local capacity admission and automatic compaction, including after
  tools/recovery. They still validate input and enforce response limits.
  Provider rejection is shown in the aside result, not applied to main.
- Asides share child capacity, survive compaction and cancel on session switch.
  They save inspectable answers (64 KiB final-answer limit) outside parent
  context and never enqueue wakes. Popups wait for focus to be available and
  older answers remain in history if the 16-popup queue overflows. Blank and
  read-only sessions, or sessions with redo pending, cannot fork an aside.
