# OpenAI subscription models

## Catalog and startup

- Configure OpenAI with flags (`--openai-base-url`, `--import-codex-auth`), not
  provider JSON. [Provider composition](design.md#adding-a-provider) defines the
  extension points.
- Authenticated `/models` uses a protocol `client_version` independent of TTC
  and installed Codex versions. Discovery and selection make no inference
  requests.
- Deadline: 30 seconds or the caller's shorter limit. Retry transport failures,
  429 and 5xx up to three total attempts with exponential jitter; Retry-After
  overrides delay, capped at 30 seconds. Credential, certificate, other status
  and invalid-catalog errors fail immediately.
- Show only `visibility="list"`, ordered by provider priority; each exact model
  ID is a family. Catalog metadata defines reasoning
  efforts/descriptions/defaults, not name heuristics. Reject unsupported choices
  or no selectable models. Explicit `none` sends reasoning metadata; models
  without controls show synthetic `none` and omit reasoning.
- Select models and variants in the UI, not root launch flags. Private
  `model-choices.json` remembers explicit provider/model/variant choices,
  including Fast. Save before queuing; save failure rejects the choice.
  Activity/compaction/read-only inspection do not change it. Switch-record
  failure keeps the active model but leaves the accepted startup preference. Cap
  the file at 64 KiB, reject invalid input and serialize read-modify-write saves
  across instances with a short file lock.
- Cache raw remote `ModelInfo`, not resolved budgets, in private `0600`
  `openai-models.json` beside TTC's credentials (4 MiB maximum). Schema v3 is
  scoped to provider, account, endpoint and catalog/client version; account and
  endpoint are stored only as SHA-256 hashes. Other schemas are cache misses,
  not migration inputs. Empty cache paths disable disk caching.
- Startup validates identity, uses a valid cache without synchronous catalog
  HTTP, and starts one bounded refresh. Identity validation can wait for another
  process's credential writer/token refresh until the startup deadline; it is
  not bypassed for latency. Missing, mismatched or corrupt caches require
  synchronous discovery and persistence. Corruption warns after replacement.
  Unsafe/unreadable files and cold persistence failures are errors; warm refresh
  failures warn and retain cached choices. `--offline-script` bypasses provider
  construction and discovery; it rejects login and provider flags.
- Background refresh updates picker choices and the disk cache, not the active
  selection or existing requests. An open picker retains its snapshot;
  submission resolves against the latest catalog and fails for removed choices.
  Explicit reselection adopts refreshed metadata even with the same ID and
  variant. Plain-mode `/login` clears picker choices and discards old discovery
  work before authorization; success discovers choices under the new identity.
  Failure or cancellation leaves the picker unavailable but the active main
  selection unchanged. Both `/login` and `--login` clear the selected provider's
  saved easy choice before authorization, even if authorization or discovery
  fails; a failure to clear it aborts authorization.
- Resolve the startup choice against available metadata. With no saved choice or
  an unavailable model, use the first selectable model/default variant;
  unavailable variants use that model's default. Notify on either unavailable
  selection.

## Switching and replay

- `/model` or Ctrl+X M selects family then variant; plain mode uses
  `/model MODEL_ID [VARIANT]`. Switch after the current tool batch, before the
  next request, or immediately while idle (including after final
  response/interruption). Latest choice wins; identical full selections add no
  record.
- In the model picker, E opens variants from a family and toggles the easy
  choice on a variant without closing the picker; `[E]` marks its family and
  variant. Enter selects the main model. Plain mode uses
  `/model easy MODEL_ID [VARIANT]` or `/model easy off` to clear the choice and
  use the main model. Use `/model main easy` or `/model main main` for a main
  model with either reserved ID, and `/model easy -- off` for an easy model
  named `off`; each form accepts an optional variant. The choice is saved
  independently per provider. If the saved model or variant is unavailable at
  startup, TTC uses the main model and reports the unavailable choice.
- Atomically apply selection and inspectable `model_switch` metadata; failure
  keeps the old active model. Save turn-start and per-request selections,
  linking each request to its assistant message. Main and easy model switches do
  not affect running children. Resume retains the child's frozen selection.
  Clear resolves the current model using the retained or overridden `easy` flag.
- Native replay replaces canonical assistant messages on the wire, not in
  history. Provenance binds provider, underlying model and codec. Standard and
  Fast of one base are compatible; foreign replay is stripped from request
  copies, while unsupported compatible representations fail validation. Validate
  text, calls, phase, item IDs and encrypted reasoning. Stored JSON arguments
  compare after marshaling (preserving large numbers); finalized argument events
  must match completed output items exactly, unlike fragments. Estimate
  model-visible occupancy, not encrypted transport JSON size.
- Writable loads keep runtime/CLI choice and record a target-session switch if
  needed. Read-only loads display stored selection without enabling requests.
- Retained audio requires a model advertising `audio` in `input_modalities`.
  Switching to a model without it blocks requests containing those attachments,
  even if the originals are unavailable. TTC does not substitute a transcript.

## Live input prefix

- Shared, provider-neutral `LivePrefix` validates that canonical projected input
  and its configuration extend the last admitted request unchanged. For native
  input it also checks exact sequence lineage; a rewritten but equivalent
  encoding is not a valid extension. Admission uses the same native preparation
  for estimation and streaming. The prefix advances only on admission commit;
  mismatch fails rather than silently rebuilding it.
- Main and child conversations preserve the exact native prefix, provider
  affinity and historical runtime-context cursor across assignments, eviction
  and reload at a safe cut. Restoring a prefix does not restore live activity.
  Requests always use current system instructions and tool definitions. A new
  conversation, changed effective configuration (including model or variant) or
  compaction handoff starts a fresh prefix. An aside starts from a canonical
  snapshot; naming and compaction summaries do not advance the coding prefix.
- OpenAI encodes only the suffix but sends the full input, including the exact
  retained native items. Previously encoded attachments and unavailable-original
  notices stay unchanged even if source files or cache entries disappear. New
  attachments resolve normally. Retained input, including attachment bytes,
  costs memory proportional to its encoded size and does not pin filesystem
  cache entries.

## Request retries

- An inference attempt has a 90-second inactivity watchdog from before send, not
  a total generation deadline. Only validated model progress (including
  reasoning, tool progress and recognized lifecycle events) refreshes it. Raw
  bytes, partial frames, pings and unknown events do not; parse failures end the
  attempt. Catalog and authorization instead track raw HTTP progress such as
  headers and nonempty reads. Caller deadlines still win, and Linux suspend time
  does not count toward the watchdog.
- Retry upstream HTTP, transport, stream and protocol failures within the
  request budget. Explicit structured context-length rejection does not retry or
  auto-compact; local validation, TLS certificate errors, callback/storage
  failure and cancellation stop. Default budget: nine attempts across retries
  and partial-response continuations, resetting after success. Unpublished
  parser state does not block retry. Naming and summary replies are buffered and
  retried atomically.
- Retry waits are cancelable and inspectable. Exponential jittered backoff caps
  at 150 seconds; numeric/date `Retry-After` overrides it within that cap (zero
  or past values retry immediately). Failures retain request IDs and bounded,
  control-safe error details rather than arbitrary bodies.
- A provider-issued partial error can start a new coding request with the saved
  canonical partial output, no partial native replay, and a
  [recovery warning](../prompt/recovery.md); it never resumes the failed stream
  or repeats side effects. A restart does not retry unfinished requests. Calls
  become executable in output-index order only after `response.completed`, with
  finalized arguments, name and call ID validated against completed items.
  Failed/truncated streams execute no calls; SSE events/arguments are capped at
  8 MiB and retained output at 32 MiB.
- Abort cancels the local HTTP attempt and closes its body. Subscription
  inference has no supported remote cancel path; local abort does not guarantee
  upstream inference or billing stops. `/force-reconnect` closes provider-owned
  inference, catalog and authorization connections; active exchanges see
  retryable transport errors. It does not reset credentials, retry budgets or
  partial-response rules, or restart failed turns. Unsupported transports reject
  reset explicitly.

## Standard and Fast

- Advertised Fast `service_tiers` create `MODEL_ID/fast`; ordinary IDs are
  Standard. Both share reasoning/capabilities. Send the original slug and
  advertised `priority`/`fast` tier; Standard explicitly sends `default`.
  Subscription routing headers match model/tier; record actual tier when
  reported.
- No advertisement means no Fast choice. Invalid/duplicate choice metadata
  fails; no hardcoded catalog or deprecated speed-tier fallback. See
  [speed availability/usage](https://learn.chatgpt.com/docs/agent-configuration/speed)
  and
  [requested/actual tiers](https://developers.openai.com/api/docs/guides/fast-mode).

## Context and metering

- Budget from `context_window`, using `max_context_window` only if absent; apply
  `effective_context_window_percent`, not the larger maximum automatically. The
  sidebar shows the latest parent request's resolved budget.
- Estimate each document as `max(4096, original_bytes)` tokens, each image as
  4096 tokens and audio at 10 tokens per second, rounded up and capped at 12,000
  tokens per file. The cap affects estimates only, not the audio sent. Do not
  count base64 transport size. These are heuristics, not expansion bounds:
  compressed text, PDF page images and provider augmentation can cost more.

### Budget metadata

`ModelInfo.Limits` carries endpoint capacities; `catalog.Policy` supplies TTC
reserves when preparing `ModelSpec.Budget`. Never invent remote model limits.

| Token field                | Meaning                                          |
| -------------------------- | ------------------------------------------------ |
| `context_limit`            | Effective input-plus-output capacity             |
| `max_output_tokens`        | Endpoint ceiling, or zero when unpublished       |
| `output_allowance`         | Coding output reserve; cap where supported       |
| `estimation_margin`        | Estimation/wire-overhead reserve                 |
| `recent_tokens_min`        | Soft minimum for recent model/tool cycles        |
| `recent_tokens_max`        | Tail target cap; unconsumed tool cycles excepted |
| `next_turn_input_reserve`  | Free capacity for new input after compaction     |
| `summary_output_allowance` | Summary reserve; cap where supported             |

Reject unknown variants/options, invalid capacities and invalid reserve policy.
Preparation clamps output/summary allowances to published ceilings and omits
models unable to fit application reserves; no remaining models is an error.
Request admission checks fixed instructions plus required
summary/output/headroom. Subscription transport publishes neither an output
ceiling nor an output-cap request field, so allowances reserve context rather
than cap generation. [Compaction](compaction.md#trigger-and-retention) owns
admission and handoff inequalities, retention defaults and failure behavior.

### Usage accounting

- Preserve reported zero versus unavailable and separate cache writes. Show
  latest successful parent input/cache and cumulative output/reasoning. Run
  totals count each finished parent/child/aside/naming/compaction response once
  since process start or `/new`, including later cache reads; other session
  changes/compaction retain them in memory. Ordinary input = input − reads −
  writes; output includes reasoning. Cache reads/writes are disjoint input
  subsets; reasoning is an output subset. Uncached input subtracts reads only.
  Show missing usage as coverage, not estimated zero; an optional total is
  unavailable if any reported response omitted it. Offline scripts report no
  usage and use local context estimates.
- Copy counters under the runtime mutex. Match parent reported input/cache and
  frozen model to the producing request ID. Admission and the sidebar share the
  provider's input estimate. Occupancy includes coding/summary output
  allowances, summary instruction tokens and safety margin: `Context n.n%` for
  matching measured input, `Context (est.) n.n%` for measured-prefix growth or
  local estimates. Compaction refreshes occupancy immediately while prior
  reported usage remains visible. A successful response without usage clears the
  reported display but does not remove cached measurements.
- OpenAI caches successful input measurements at its API boundary. Reuse
  requires identical instructions, tool schemas, underlying request model and
  encoding policy, followed by an exact native-item prefix match. The estimate
  is measured prefix tokens plus estimated suffix tokens; divergent requests
  cannot borrow an unmatched request's measurement. Only submitted complete
  inputs receive measurements, not every intermediate prefix. Speed and
  reasoning-effort switches preserve compatible measurements; different models
  do not share them. The bounded cache is shared across actors; eviction only
  loses estimation precision. Native replay remains specific to its producing
  model.
- New main requests save bounded provider checkpoints containing counts and
  fingerprints, not payloads. Typed completion observations bind checkpoints to
  successful usage on the selected branch. Loads restore the latest eligible
  measurement after compaction and the latest successful parent response's
  reported usage. Legacy checkpoints and requests without checkpoints retain
  reported usage but do not reconstruct measurements from current schemas. Other
  explicit history resets clear parent context usage, not the shared provider
  cache. `/new` clears run totals; loads, `/clear` and other session changes
  never rebuild them from history. `/force-compact` can attempt summary
  inference despite its input estimate.
- Cost needs each producing model/tier's rates: ordinary input × input rate +
  reads × cached-input rate + writes × cache-write rate + output × output rate.
  Mixed-model totals determine neither cost nor a subscription bill. See
  [prompt caching](https://developers.openai.com/api/docs/guides/prompt-caching).
- Send stable `prompt_cache_key` and matching `session-id` across turns and tool
  cycles. A writable fork can retain the source provider identity despite having
  a new local session ID. Each child has its own provider identity, distinct
  from its reusable public ID; clearing the child replaces it. Each `/btw` aside
  keeps main's cache key from the time it forked, independently of its own
  conversation ID. The
  [compaction summary](compaction.md#summary-and-history-retrieval) uses the
  compacting actor's coding identity for its selected history cut. Naming uses a
  purpose-suffixed identity. Identities expose no paths/credentials; OpenAI
  rejects empty, whitespace/control/non-ASCII IDs before auth/network.
- `store:false` disables server response storage, not caching. Replay locally,
  without `previous_response_id`; stable prefixes/affinity cannot guarantee
  hits. Codex 0.159.2 shares storage, affinity and
  `usage.input_tokens_details.cached_tokens` decoding:
  [requests](https://github.com/openai/codex/blob/rust-v0.159.2/codex-rs/core/src/client.rs),
  [headers](https://github.com/openai/codex/blob/rust-v0.159.2/codex-rs/codex-api/src/requests/headers.rs),
  [usage](https://github.com/openai/codex/blob/rust-v0.159.2/codex-rs/codex-api/src/sse/responses.rs).

## Design references

- TTC follows Codex's subscription catalog/exact efforts/errors, with explicit
  compiled module composition rather than a runtime provider registry:
  [endpoint](https://github.com/openai/codex/blob/2cc65cdd4c7c167f0c7252fcb5165d649c16aca0/codex-rs/codex-api/src/endpoint/models.rs),
  [manager](https://github.com/openai/codex/blob/2cc65cdd4c7c167f0c7252fcb5165d649c16aca0/codex-rs/models-manager/src/lib.rs).
- OpenCode uses a shared catalog/config, OAuth filtering and name heuristics:
  [subscription plugin](https://github.com/anomalyco/opencode/blob/2fa3363c924c5c3e367b84a87ae478296a0ed59b/packages/opencode/src/plugin/openai/codex.ts),
  [variants](https://github.com/anomalyco/opencode/blob/2fa3363c924c5c3e367b84a87ae478296a0ed59b/packages/opencode/src/provider/transform.ts).
- pi's legacy Codex provider uses generated metadata/effort mappings, separately
  from ChatGPT OAuth:
  [catalog](https://github.com/earendil-works/pi/blob/1b347794e2a630e4359f2584f4eea388145d0ddf/packages/ai/scripts/generate-models.ts),
  [transport](https://github.com/earendil-works/pi/blob/1b347794e2a630e4359f2584f4eea388145d0ddf/packages/ai/src/api/openai-codex-responses.ts).
