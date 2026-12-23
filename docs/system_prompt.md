# Instructions and runtime context

## Prompt assets

Stable instructions cover decisions, role boundaries and how to interpret
messages; tool descriptions own invocation, access, lifecycle and results.
Dynamic identity belongs in runtime context. For authoring and generation, see
the [prompt source index](../prompt/README.md#choose-a-source).

- Main and coding children start with `System` + `Coding`, then add `Main` or
  `Child` from [system.yaml](../prompt/system.yaml). Shared tools describe
  permissions for the receiving role only. An aside inherits main's instructions
  and advertised schemas; its appended `Btw` developer message overrides
  workflows it cannot execute. A fresh aside runtime context follows that
  instruction, then the user's question.
- Naming uses separate instructions.
  [Compaction](compaction.md#summary-and-history-retrieval) temporarily adds its
  summary instruction to the actor's input.
  [Inspection](design.md#inspectable-request-messages) preserves exact
  per-request instructions.

## Message provenance

Model roles and presentation derive from the
[persisted semantic type](design.md#message-semantics), not delimiters or text
that resembles metadata. Original authored input stays unwrapped. Event payloads
and compaction summaries are data, not developer policy; steering redirects
remaining work rather than starting a new assignment. Runtime labels and command
payloads do not grant human authorization.

## Message shapes

Providers retain native roles, tool calls/results and binary parts. TTC's text
projection uses these shapes:

| Content                        | Role        | Model-facing text                    |
| ------------------------------ | ----------- | ------------------------------------ |
| Human input, assignment, aside | `user`      | Original text                        |
| Human or parent steering       | `user`      | `<steer>` with original text         |
| Runtime baseline               | `developer` | `<runtime_context>` with YAML        |
| Runtime changes                | `developer` | `<runtime_context_update>` with YAML |
| Asynchronous event             | `user`      | `<runtime_notification>` with YAML   |
| Compaction summary             | `user`      | `<compaction_context>` with Markdown |
| Historical retained inputs     | `user`      | `<retained_inputs>` with raw blocks  |
| Runtime instructions           | `developer` | `<runtime_instruction>` with prose   |

Structured wrappers use YAML with two-space indentation for nested fields.
Multiline text can be framed separately to preserve verbatim content:

```text
<<<ttc:
kind: example
>>>
raw payload
<<</ttc>>>
```

The delimiter ID (`ttc`, `ttc-0`, …) avoids opening and closing prefix
collisions in the raw payload, including numeric-prefix collisions. Metadata is
not scanned. Where metadata refers to multiple blocks, `payload_index` is
zero-based.

Inside `job_output`, a self-closing frame with the same delimiter ID marks
previously delivered bytes. The ID is chosen against the unmodified payload.
`bytes` is a half-open range in the named source stream. While the bytes are
available, even after job metadata expires, reread them with `job_read` using
the enclosing `job_id` and `stream` and the first offset as `cursor`.

```text
<<<ttc:
kind: previously_delivered
bytes: [14, 3841]
/>>>
```

- Notification `type` selects the event, not its authority. Canonical history
  keeps routing and provenance; delivery-truncated notices retain `event_seq`
  for source recovery. Steering can carry a separate `job_read_grants` notice at
  the same admission boundary.
- Compaction summaries preserve Markdown verbatim. Retained input groups
  preserve original expanded text and input type; their timestamps are relative
  to compaction, and `attachment_indices` are zero-based indices into the
  accompanying native attachments. These are historical inputs, not new
  arrivals. See [compaction](compaction.md#summary-and-history-retrieval).
- Estimation and inspection use the same model-facing projection. Inspectors
  render the current projection literally without rewriting canonical history;
  provider captures preserve exact historical sent text.

## Runtime snapshots

On the next model request, a developer reminder lists up to 16 unread job IDs
with at least 64 later completions, oldest first. It appears at most once per
five minutes per responsible agent and does not wake the agent. Main handles its
own jobs, subagent assignments, asides and closed children's jobs. Running or
idle children handle only their own work. See
[job retention](tools.md#execution-and-jobs).

Each actor receives a baseline for fresh, loaded or compacted context. The
baseline bootstraps actor/workspace identity, capabilities, project context and
accessible live jobs, timers and children. Subsequent admissions append only
changed environment/configuration fields. For example:

```xml
<runtime_context_update>
image_input: false
binary_files: []
</runtime_context_update>
```

Fields are replacements: omission means unchanged; an empty list clears its
field and `branch: ""` clears Git branch metadata. `project` is a namespace:
`instructions` and `available_skills` replace independently. Unchanged
admissions emit no update. Baselines and updates remain immutable; their
per-actor cursor advances only on successful admission, and retries reuse frozen
input.

- Activity inventories are baseline-only. Later tool results and events describe
  activity; query `job_list` or `wakeup_list` for current state. Scheduler
  status is distinct from child outcome and context state. Baselines reflect
  actual live state; [history never revives handles](design.md#boundaries).
- Git metadata is sampled on the first request of each fresh context (including
  activation or compaction) and reused. Ancestor `AGENTS.md` contents are reread
  at admission; deeper instructions remain scoped. The role-filtered skill
  catalog refreshes on restart; [skill bodies](tools.md#skill) load on demand
  and their restrictions can be tightened without restarting.
- `binary_files` groups extensions by original-byte limit, using the smallest
  limit for an overlapping extension. An empty list disables native reads. Tools
  validate using the producing request's full catalog, not the compact
  announcement.
