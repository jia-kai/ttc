# Job data model

A job ID names work in one runtime. It supports two independent lookups:

- **Metadata:** What ran, who owns it, and has its result been acknowledged?
  Listing, control and new waits use this lookup.
- **Content:** What output can I still read? `job_read` and its grep operation
  use this lookup, including after the job disappears from `job_list`.

For example, a controller can mark an old shell job read, immediately lose its
listing, and still page stdout by ID. Conversely, an unread job stays listed
when capture pressure has already discarded some or all of its output.

## Identity and execution

One manager serves main and all children. It assigns `j-<runtime>-<counter>` IDs
at successful registration. The runtime prefix is random and the local hex
counter has no gaps. Main can distinguish an expired metadata ID from one never
issued here without storing tombstones. Children receive the same error for
missing and inaccessible IDs.

| Work                                 | Admission                                        | Completion                  |
| ------------------------------------ | ------------------------------------------------ | --------------------------- |
| Shell, language server, tmux watcher | 32 running slots shared across actors            | Exit or end of observation  |
| Coding child, aside                  | 16 shared session slots, including idle children | End of assignment or aside  |
| Grep, frozen listing                 | Synchronous tool; no worker slot                 | Registered already complete |

`shell` (including LSP), `tmux_run` and `tmux_run_reattach` reserve worker slots
through one FIFO queue across all actors, before any external launch.
`wait_capacity_seconds` (0–86400, default 30) limits only this wait, not
execution or foreground time. Zero tries immediately without skipping the queue.
The manager grants a single-use ticket before waking the waiter. Granting
reserves a slot; registering the worker transfers it atomically. Failed starts,
cancellation and owner teardown return unused reservations. A transferred slot
belongs to the worker until terminal commit.

At capacity, stop an unneeded job before retrying. In particular, put `job_stop`
before a tmux launch in a batch: ordered controls cannot overtake a waiting tmux
call. Listing, stopping and acknowledging results need no slot.

A worker goes from `running` to `completed`, `failed` or `cancelled` once.
Scheduler status is separate from a process exit code or a child assignment's
outcome. Promoting a foreground shell changes delivery, not identity, capacity
or deadline. Stopping a watcher does not stop the external command.

The manager commits state under its lock and publishes callbacks outside it. A
launch holds a direct reference for the initial handoff. A waiter that has
already selected a job does not need to rediscover it after completion. Actor
teardown waits for callback publication as well as worker exit.

Grep and listing snapshots share a prepare-and-publish path. The manager assigns
an ID only after the first grep page or the entire listing file is ready.
Failure or cancellation before publication releases the draft without creating
an unread job.

## Metadata and acknowledgement

The manager indexes running jobs separately. Its finished inventory consists of
the **latest 64 completions** plus **older unread results**. Age counts
subsequent terminal commits across all actors and kinds, not elapsed time,
launch order or notification order. The completion that displaces an already
read job removes its metadata. Acknowledging an older unread job removes its
metadata immediately.

Only a controlling agent can acknowledge a result. A read-only grant permits
listing and reading, not acknowledgement, waiting or control. Grants do not pin
either lookup. Acknowledgement can come from:

- Delivery of a full foreground result or completion notice. A child answer must
  cover the captured text and leave no diagnostics unseen.
- Any delivered `job_read` on a finished job, including partial and empty pages.
  A new grep counts for its snapshot and for a finished source the reader
  controls. Paging the snapshot reads only the snapshot.
- `job_mark_read` for results the controller chooses to skip. Explicit IDs must
  all be valid, controlled and finished. `ids="*"` acknowledges finished jobs
  owned by the caller or its idle or closed descendants.

Tool execution supplies a receipt for the output it prepared. The session
applies that receipt only after committing the delivery. A size-limit notice
keeps the job ID but discards the receipt. Completion notifications count only
when admitted to a request. Queuing, UI inspection, listing and waiting do not
acknowledge results.

When older unread results exist, the next ordinary model request can include a
developer reminder with up to 16 of the oldest IDs for that recipient. A
retained child handles its own work. Main handles assignment results, asides and
jobs left by closed children. Reminders do not wake an agent and are limited to
one per recipient per five minutes of runtime, counted from successful request
admission.

## Content and resource lifetime

Each stream uses an in-memory byte ring or a reference to a file. The runtime
shares one 1 GiB LRU budget. Memory captures have a 32 MiB per-stream bound;
lost prefixes are reported as truncated. Cached results are charged for ring
allocations and estimated descriptor and index space, not file contents. Reads
open short-lived file snapshots. The budget is not a process memory limit.

When metadata leaves the inventory, the manager retains only the read identity,
access information and source needed for paging or searching. The cache groups
the remaining streams under the ID. Reading promotes cached content. Reclaiming
that entry removes the lookup and its grants without invalidating a reader that
already acquired it. The cache does not retain a process, command, assignment,
inspector or preview.

A paged listing is a frozen JSONL file, filtered for the requesting actor at
creation. It cannot recursively include itself. TTC removes temporary listing
files after the last reference is released; it never deletes user recordings.
The memory budget is not a disk quota.

Compaction preserves the manager. Shutdown joins workers and releases both
indexes and their resources. History records execution but does not restore
handles. See [execution and job tools](tools.md#execution-and-jobs) for the wire
formats and filters.
