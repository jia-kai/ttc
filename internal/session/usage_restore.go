package session

import (
	"fmt"

	"ttc/internal/llm"
)

// preparedAccounting stages conversation-derived presentation independently of
// active runtime state. Restored provider evidence is content-keyed and may be
// retained even if a later activation step fails.
type preparedAccounting struct {
	cursor   contextCursor
	cacheKey string
	prefix   llm.LivePrefix
	usage    ContextUsage
	reported *ReportedUsage
}

func (r *Runtime) prepareAccounting(session string, selection llm.Selection) (preparedAccounting, error) {
	state, err := r.Store.ReadContextState(r.ctx, session)
	if err != nil {
		return preparedAccounting{}, fmt.Errorf("read saved context: %w", err)
	}
	cursor, err := restoreContextCursor(r.ctx, "main", state.Messages[state.ContextStart:])
	if err != nil {
		return preparedAccounting{}, fmt.Errorf("restore root context: %w", err)
	}
	saved := state.Usage
	if anchor := saved.Anchor; anchor != nil && anchor.Checkpoint != nil {
		if err := r.Provider.RestoreEstimate(*anchor.Checkpoint, anchor.Tokens); err != nil {
			return preparedAccounting{}, fmt.Errorf("restore token checkpoint: %w", err)
		}
	}
	// Reset rebuilds configured defaults rather than active-registry extensions.
	key, err := r.Store.MainCacheKey(r.ctx, session)
	if err != nil {
		return preparedAccounting{}, err
	}
	messages, err := projectInputMessages(selection, state.Messages)
	if err != nil {
		return preparedAccounting{}, err
	}
	request := llm.Request{
		ConversationID: session, CacheKey: key, Selection: selection, System: systemTemplate,
		Tools: r.defaultTools, Messages: messages,
		OutputTokens: selection.Model.Budget.OutputAllowance,
	}
	prefix, err := r.Store.RestorePrefix(r.ctx, session, "main", request)
	if err != nil {
		return preparedAccounting{}, fmt.Errorf("restore saved input: %w", err)
	}
	_, result, _, err := prefix.Prepare(r.ctx, request, r.Provider.EstimateInput)
	if err != nil {
		return preparedAccounting{}, fmt.Errorf("estimate saved context: %w", err)
	}
	accounting := preparedAccounting{cursor: cursor, cacheKey: key, prefix: prefix, usage: usageFromEstimate(selection, result)}
	if last := saved.Reported; last != nil {
		accounting.reported = copyReported(&ReportedUsage{Model: last.Selection.Model.ID + " · " + last.Selection.Variant, Tokens: last.Tokens})
	}
	return accounting, nil
}

// replaceAccounting installs prepared conversation-derived state, never run totals.
func (r *Runtime) replaceAccounting(accounting preparedAccounting) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usage = accounting.usage
	r.reported = accounting.reported
}
