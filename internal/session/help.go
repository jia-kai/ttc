package session

// Help returns the command reference without consulting or changing runtime state.
func Help() string { return helpMarkdown }

// helpMarkdown is shared by plain output and the terminal's Markdown inspector.
const helpMarkdown = `# TTC help

Keyboard shortcuts apply to the TUI; plain-mode messages queue while busy.

## Send and stop

- **Enter / Alt+Enter while idle** — Start a normal turn.
- **Enter while busy** — Steer the active main turn after the LLM response and foreground tool batch finish; child agents are not steered.
- **Alt+Enter while busy** — Queue a new turn FIFO.
- **Foreground shells** — Delay steer delivery until they finish or move to the background.
- **/cancel-queue** — Cancel the newest queued prompt, including while waiting for turn admission, and restore its text and attachment snapshots to the composer.
- **/cancel-steer** — Do the same for the newest unadmitted steer. Both commands preserve older inputs, work busy or idle, and report empty lists.
- **Shift+Enter** — Insert a newline if the terminal reports it distinctly from Enter; otherwise paste multiline text or use the external editor.
- **Paste** — Insert text without sending it.
- **Esc, Esc in the composer** — Interrupt the current turn after closing any open view.
- **Ctrl+C (any view)** — Clear the main prompt if it contains text; otherwise exit TTC and cancel live work.
- **Ctrl+X Q, /quit** — Exit TTC and cancel live work.

## Conversation and views

- **/help** — Open this guide while busy or idle without interrupting work.
- **Up / Down** — Select open @ path suggestions; otherwise recall previous/next prompts across sessions or restore the draft.
- **Ctrl+R** — Search recent prompts across sessions; Enter fills input, Esc cancels.
- **Alt+Up / Alt+Down** — Focus a conversation message.
- **Click a message** — Open its details.
- **Click a sidebar job or timer** — Open its details and source-agent name; timers include original scheduling parameters, current state and a live countdown.
- **Tab with an empty input** — Inspect the focused message.
- **Ctrl+U** — Scroll up.
- **Ctrl+D** — Scroll down; at the bottom, follow new output.
- **Ctrl+X F** — Toggle fullscreen copy mode; live redraws and mouse tracking pause.
- **Ctrl+X S** — Toggle the sidebar overlay.
- **Esc in a view** — Close that view.
- **Esc while scrolled** — Return to live output.
- **/inspect ENTRY_ID** — Open a saved message's details.

## Edit input

The composer soft-wraps without changing text and grows to six rows, limited by terminal height. Editing or cursor movement reveals the cursor after manual scrolling.

- **Ctrl+J / Ctrl+K** — Scroll the input viewport down/up without moving the cursor.
- **Left** or **Ctrl+B without foreground shells** — Move the cursor left.
- **Right / Ctrl+F** — Move the cursor right.
- **Alt+B** — Move back one word.
- **Alt+F** — Move forward one word.
- **Ctrl+A / Home** — Move to the start of the line.
- **Ctrl+E / End** — Move to the end of the line.
- **Ctrl+W / Alt+Backspace** — Delete the previous word.
- **Alt+D** — Delete the next word.
- **Ctrl+Y** — Paste the last cut text.
- **Ctrl+X E** or **/editor** — Edit the draft using VISUAL, EDITOR, or vi.
- **Ctrl+P** — Open the command menu.
- **Enter in the command menu** — Put the selected command in the input.
- **/** — Show command suggestions at the start of input.
- **@** — Show file attachment suggestions. Path and Ctrl+R search split words on non-letter characters; words match substrings in any order, while non-space separators must also occur in order.
- **Tab in suggestions** — Accept the selected suggestion.
- **Shift+Up / Shift+Down in suggestions** — Select a path or command suggestion; plain Up/Down selects only path suggestions.
- **/attach PATH** — Snapshot text, directories, or supported native images/documents.

## Sessions and history

These commands require an idle turn.

- **Ctrl+X N** or **/new** — Start a new session and clear all-agent run totals.
- **/clear** — Start a new session without clearing run totals.
- **Ctrl+X L** or **/sessions** — Open the session picker, grouped by date.
- **/load ID** — Load a saved session.
- **/rename TITLE** — Set a title of 1–60 characters; overrides automatic naming.
- **/undo** — Undo file-tool edits; shell changes are excluded.
- **/redo** — Restore undone file-tool edits.
- **Ctrl+X G** or **/history** — Browse user inputs; only alternate paths branch.
- **Space in history** — Inspect the selected input.
- **Enter in history** — Restore the checkpoint before the selected input.
- **/branch ENTRY_ID** — Restore a checkpoint directly.
- **/export PATH** — Write Markdown and an exact JSONL sidecar to new files.

## Context

- **/compact [FOCUS]** — Summarize earlier context while idle, optionally focusing on a topic.
- **/force-compact [FOCUS]** — Explicitly attempt the same provider summary while idle, bypassing only the summary input-size estimate guard. The provider may still reject it; retention, output limits and handoff checks remain unchanged.
- **Automatic compaction** — Summarize older context before a request exceeds its budget.
- **Compaction retention** — Preserve the last two admitted normal/queued prompts and last two committed steers, with original text/attachments and source/age metadata. Recent complete model/tool cycles have a separate token cap; oversized cycles enter the summary.

## Jobs and questions

- **Ctrl+B with foreground shells** — Move all running foreground shells to the background.
- **/background** — Select a foreground shell to move to the background; plain mode moves all.
- **tmux with its default prefix** — Press Ctrl+B twice to send Ctrl+B to TTC.
- **Ctrl+X J** or **/jobs** — Inspect jobs.
- **Ctrl+X T** or **/timers** — Inspect timers.
- **/btw QUESTION** — Ask a parallel read-only agent; its answer opens in a popup.
- **Questions** — Replace the input area while keeping the conversation visible. Ctrl+U/D scroll the conversation; PgUp/PgDn scroll the question body. The mouse wheel scrolls the pane under the pointer.
- **Free-form question answers** — Use the cursor, word and line editing keys above, including Ctrl+X E for the editor. Tab/Shift+Tab switches question tabs; Left/Right moves the cursor while editing and switches tabs otherwise.
- **Enter in a question** — Select an option or finish text and advance; only Enter on Submit sends answers. Shift+Enter inserts a newline when the terminal reports it distinctly.
- **Esc in a question** — Leave text editing, then dismiss without answering. The next message redirects the turn; local commands leave the question pending.
- **Ctrl+X ?** or **/questions [FORM_ID]** — Reopen the pending round with its drafts.
- **/answer FORM_ID JSON_ARRAY** — Submit question answers in plain mode.

## Model and login

- **/force-reconnect** — Reset all connections to the current provider, busy or idle, after a network change. Active HTTP exchanges use normal retry/partial-response recovery within their remaining budgets; already failed turns are not replayed. Credentials, shell jobs and timers are preserved. This does not verify connectivity.
- **Ctrl+X M** or **/model** — Pick a model and reasoning variant. Enter selects the main model; E on a variant toggles it as the easy model. E marks the easy choice and * the main choice.
- **/model [main] ID [VARIANT]** — Select the main model directly; use **/model main easy** or **/model main main** for those reserved IDs.
- **/model easy ID [VARIANT]** or **/model easy off** — Select or clear the optional easy model (also available in plain mode). Use **/model easy -- off** for a model named off.
- **Model changes during work** — Apply at the next LLM request after the current response and foreground tool batch finish.
- **/login in plain mode** — Start device authorization while idle.
- **ttc --login** — Log in before starting the TUI.
`
