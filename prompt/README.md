# Embedded prompt assets

Put TTC-authored prose deliberately sent to a model here, including tool
validation errors, recovery hints, runtime warnings, framing, and captions
shared with child feedback. Trace the delivery path: a caption wrapped in an
error can still reach the model, but a model reading an export does not make its
presentation text a prompt asset.

Go owns behavior, dynamic values, schema keys, status values, and UI-, archive-,
CLI- or server-only wording. User/project content and external diagnostics are
payloads, not authored assets. Keep synthetic conversations in test fixtures.

## Choose a source

| Asset                          | Use it for                                                      |
| ------------------------------ | --------------------------------------------------------------- |
| [`system.yaml`](system.yaml)   | Shared and role-specific instructions.                          |
| [`tools.yaml`](tools.yaml)     | Tool descriptions and conditional description fragments.        |
| `*-messages.yaml`              | Short guidance, diagnostics and message framing.                |
| [`runtime.yaml`](runtime.yaml) | Failed-child caller guidance and fallback messages.             |
| `*.md`                         | Long instructions: `compaction.md`, `naming.md`, `recovery.md`. |
| `skills/*/SKILL.md`            | Bundled skills, embedded separately by `skills/embed.go`.       |

YAML message keys are exported Go constant names. Values must be nonempty UTF-8
text. YAML is embedded as decoded: in a folded block (`>`), one blank source
line gives one newline, so use two for a Markdown paragraph break. Markdown
assets use hyphenated basenames (`recovery.md` generates `Recovery`) and are
embedded byte for byte, including the final newline. Preserve printf slots and
significant whitespace in either format.

Use system text for decisions and tool text for how to call a tool and act on
its results. Write complete sentences from the recipient's perspective. When the
next action depends on a condition, name both. Keep guidance needed to avoid
irreversible mistakes up front. Put rare recovery steps in the error that needs
them. Check that the assembled request describes what the actor can execute: for
example, an aside keeps main's prefix but its appended `Btw` guidance overrides
tool workflows it cannot run. See
[request assembly and roles](../docs/system_prompt.md) and the
[skill contract](../docs/tools.md#skill); tool permissions belong to the runtime
registry, not skill frontmatter.

For role-specific tool guidance, place `{{role}}` in the description and put the
two alternatives in that tool's `notes` as `role_main` and `role_child`.
Generation expands both variants. Each request gets only its own wording; asides
keep main's descriptions. Reserve `notes` for description assembly. Put tool
results and diagnostics in `*-messages.yaml` instead.

## Generate and check

Edit source assets, not the generated file. Run `make format` for Markdown/YAML,
then `make prompts` to generate git-ignored
`internal/prompts/assets_generated.go`. `make build`, `make test` and
`make check` do this before compilation. Prompt sources are not needed at
runtime. Generation checks asset names, text, YAML fields, symbol conflicts and
tool coverage; Go vet checks format-string callers. Tool-error regression checks
catch direct prose literals, not every indirect model-input path.
