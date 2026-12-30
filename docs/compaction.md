# Context compaction

Compaction replaces an actor's input with a user-role historical context message
containing the generated Markdown summary verbatim, followed by retained inputs
and recent messages. Shared system instructions teach continuation semantics;
summaries do not become developer policy. Main freezes its predecessor in a new
continuation; child compaction replaces only child context. Live work and
pending input survive either handoff.

## Trigger and retention

- With capacity `C`, estimated coding input `I`, coding output allowance `O`,
  estimation margin `M`, summary output allowance `Q` and the appended summary
  instruction's estimated tokens `D`, compact when `I + O + M + Q + D >= C`. `D`
  includes instruction message framing. Nonempty manual focus adds a separate
  message immediately before the final summary instruction; both messages are
  counted in summary preflight. A handoff must satisfy:

  ```text
  fixed_input + compaction_context + retained_history + O + M + Q + D
      + next_turn_input_reserve < C
  recent_cycle_tail <= recent_tokens_max  (except unconsumed tool-result cycles)
  ```

  [Model budget metadata](models.md#budget-metadata) defines the fields and
  validation, including the distinction between context reserves and output
  caps.

- Admission [estimates](models.md#usage-accounting) the assembled coding input;
  do not add reported output separately. Summary preflight estimates the
  selected input plus trailing focus/instruction and reserves `Q + M`. This is
  proactive slack, not a guarantee: uncapped output, heuristic estimates or a
  model switch can still leave too little room for summary or handoff. An
  explicit provider context-length rejection leaves context usable without retry
  or automatic compaction. Try `/compact [focus]` or a larger-context model.
  `/btw` bypasses capacity checks and automatic compaction; provider rejection
  appears in its result.
- Loading a writable session can invalidate measured prefixes because inherited
  runtime messages are omitted. If a user message starts the first turn after
  load, its first request still prepares and estimates input but skips the local
  capacity check. Automatic recovery keeps normal checks. Committing admission
  consumes this exception even if the provider rejects the request. Later
  requests, including tool follow-ups, use normal checks. A history reset or
  successful compaction also clears the exception.
- `/force-compact [focus]` is an explicit idle main-actor command that bypasses
  only the estimated summary input-size check. It uses the same structured
  request and cache identity as `/compact`; automatic and child compaction keep
  their checks. It still validates messages, retention, summary output and final
  handoff capacity/headroom. Provider limits and bounded retries still apply.
  Upstream rejection alone is recoverable; invariant or persistence failures
  follow the failure policy below. Empty, read-only and unusable sessions cannot
  be forced. The saved compaction boundary records whether the request was
  forced.
- Preserve the latest two admitted prompts and latest two committed steers
  independently, chronologically, with exact text/attachments. Child tasks,
  asides and historical queued prompts count as ordinary prompts. Unadmitted
  input stays live. Store retained inputs individually with exact source,
  timestamps, text, attachments and undo checkpoints across repeated compaction
  and loads. Budget and deliver each contiguous group as a single
  [user-role retained-input message](system_prompt.md#message-shapes), sorted by
  original timestamp with stable ties. Model input shows seconds before
  compaction to two decimal places; absolute UTC millisecond timestamps stay
  canonical-only. Assign attachment indices after sorting. No per-group
  developer framing is added.
- Retain complete assistant/tool cycles after the latest human input, not whole
  user/model turns. Target:

  ```text
  min(recent_tokens_max, max(recent_tokens_min, last_two_cycle_tokens))
  ```

  Keep the longest suffix within that target at a complete cycle boundary.
  Summarize oversized consumed cycles; never split tool pairs. Keep the newest
  call/result cycle outside summary input until a later assistant response
  consumes its results, including text and native binary results, even beyond
  the tail target. Overlapping pending calls move the cut back to the preceding
  complete cycle boundary. Human/runtime messages alone do not establish
  consumption. Compact preceding history first, then supply the fresh results
  unchanged after the summary. Unresolved calls block compaction. Subscription
  defaults: 4096–16000 estimated tokens, excluding independently retained
  inputs. The replacement must fit capacity/next-turn headroom. If it cannot
  fit, or no older model work or unretained human input can be summarized, leave
  context unchanged. [Tool delivery limits](tools.md#common-contracts) apply
  before retention; replay keeps the delivered notice for an overflow result
  rather than rereading its scratch file.

## Summary and history retrieval

- Freeze a committed cut; send the original structured actor messages selected
  for summarization. Keep message roles, raw calls, model-facing tool results,
  compatible native replay and attachment references; use normal delivery and
  retained-input projection, not a text transcript. Preserve the actor's model,
  system instructions, tool schemas and coding conversation/cache identity.
  Disable tools without removing their schemas. Append
  [optional focus](../prompt/compaction-messages.yaml) and then the
  [summary instruction](../prompt/compaction.md). The cut may omit part of the
  last coding input, so summarize a separate snapshot under the same cache
  affinity, not by truncating or extending the live prefix. The snapshot can
  project afresh with normal attachment resolution, including unavailable
  notices. Preserve canonical summary request/reply inspection in the frozen
  predecessor and provider-boundary inspection in the continuation; temporary
  instructions and summary request records never enter live coding input.
- No chunking or regeneration. Reject empty/tool-calling summaries and summaries
  over 1 MiB; requested handoff sections are guidance, not a validated schema.
- Main and coding-child compaction use a cooperative 10-minute deadline for the
  whole operation, including naming, summary inference/retries and handoff.
  Earlier owning-operation deadlines and cancellation still apply. Synchronous
  storage I/O or lock waits can delay return after the deadline expires.
- Compaction writes no eager transcript files. Inspect durable SQLite history or
  use [`conversation_export`](tools.md#conversation_export) to recover the
  actor's history on demand. `before_compaction` selects the latest successful
  actor cut, including its retained suffix, excluding later arrivals. Export
  files are disposable scratch, not archives; stale links in old summaries
  cannot prevent history-based retrieval.
- Drop opaque replay from replacement input; resupply full project instructions
  and current runtime context next request. Summaries are not live-job status.

## Handoff

- One shared engine selects retained history, freezes the actor's cut, requests
  the summary and constructs the canonical replacement for main and coding
  children. Actor adapters supply only ownership-specific commits, scope and
  live state; they do not format or reinterpret the handoff.
- The first replacement message has type `compaction_context` and user role.
  Canonical content is the raw generated Markdown; model projection encloses it
  directly in `<compaction_context>` without JSON quoting or an instruction
  prefix. Interpretation belongs to shared system instructions, not generated
  higher-authority text. All actors budget the exact model projection; main
  persists canonical content unchanged and isolated actors keep it in their
  input. Historical summaries keep their saved text and project under the same
  user-role policy. A prior compaction context counts as summarized work for
  later compaction, not as an assistant response consuming fresh tool results.
- Pause only the compacting actor; others may append committed tails. Main takes
  the routing gate, waits for file mutations and rechecks summary, retained
  input, committed tail, pending notices and fresh context together. Abort if
  they do not fit capacity/headroom.
- One SQLite transaction creates `{lineage-name}-cont-0`, then `-cont-1`,
  inserts summary/suffix/tail and freezes the predecessor. Preserve source/event
  identity; update the runtime session pointer before releasing the gate.
  Summary-first input is a projection, not global event order. Retained
  checkpoints stay undoable; pre-cut edits establish the continuation floor.
  Restoring just before a retained input uses its original checkpoint.
- Interactive scrollback restarts at the latest main handoff, including on
  reload. Before **Compaction context**, TTC shows the last eight user and
  main-agent text blocks in full, oldest first, with Markdown rendered for
  assistant replies. These come from the saved pre-compaction conversation, not
  just the retained model context. Undo into retained history limits them to the
  selected copies. Earlier requests stay in the
  [audit history](design.md#inspectable-request-messages), not scrollback. A
  request still in flight reappears on its next update. Use
  `conversation_export` for earlier history.
- Child handoff preserves ID/read-only policy, leaving main session/file
  tip/undo untouched. Validate pending guidance and the next runtime-notice
  batch under the publication gate without consuming either. Commit one
  `child_compacted` on success with child/turn, estimated usage, not archive
  links or the summary body. Failure ends the child turn without a success
  event.
- Only a successful handoff resets the compacting actor's
  [live input prefix](models.md#live-input-prefix). Other actors keep theirs.
- Refresh estimated occupancy at handoff. Count successful summary inference
  even if the subsequent handoff fails; do not replace last coding usage.

## Failure policy

- Cancellation, transport interruption, timeout, rate limits, temporary server
  failure or exhausted disk leave prior context usable. Failed/interrupted turns
  pause automatic notification turns without consuming pending messages. An
  explicit prompt, successful `/compact`, `/force-compact` or `/load`, or
  session/model change resumes them; failure alone never starts another
  compaction attempt.
- Summary input/output size limits, replacement capacity/headroom failures and
  absence of older summarizable history are recoverable: keep the original
  context and live jobs/timers/interactions. A failed capacity check does not
  reject already admitted tool results. The actor may need smaller input or a
  larger-context model before it can continue.
- Other summary/invariant/persistence failures invalidate affected context.
  Persist main failure and block the live process even if that write fails;
  cancel jobs/timers/interactions. History remains inspectable/exportable. Start
  or load another usable session; reloading does not clear failure. Failed
  children close without invalidating main.
- Failed handoff never switches/freezes main history. Child failure/cancellation
  still captures eager immutable diagnostic transcripts; these are not
  compaction archives. Startup leaves execution records untouched; manual
  loading forks balanced context without work repair or restored jobs or timers.

## Reload recovery

- Reload uses durable history, not archive files. Historical assistant summaries
  retain their role and content; current projection does not rewrite saved text
  or provider requests.
- `/load ID` and `--session ID` share a frozen writable-history prefix through
  its last complete tool exchange. If selected history ends at main compaction
  or a handoff before the next coding request, recover committed, undelivered
  child completions and runtime notifications. Recovered snapshots keep this
  boundary until coding resumes. Ordinary loads and read-only/fatal contexts do
  not recover messages.
- Delivery is automatic; if context is still full, a new compaction precedes the
  coding request. `/compact [focus]` while idle also preserves recovered
  messages. Partial replies remain inspectable, but are never reused as
  successful summaries.
- Recovery creates fresh notification events in the loaded session in commit
  order, with `recovered_from_event_seq` identifying historical notifications.
  History returns pending-event data; session applies the same model-facing
  projection as live notifications, without restoring live child handles.
  Recovery only delivers supported notification types. It does not acknowledge
  or modify the source session, include sibling branches, replay delivered
  events, or duplicate child answers carried by retained main tool results.
  Repeated undelivered timer firings coalesce to the latest firing. Recovered
  messages survive another load before delivery.
- Delivered means admitted to a coding request, even if that request later fails
  or is interrupted; recovery does not replay those messages.
- Loading does not restore files, jobs, children, timers or pending
  interactions. Unadmitted human input cannot be recovered from a killed
  process.
