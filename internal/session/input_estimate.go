package session

import (
	"context"

	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
)

// mainModelInput is the common main-input template, including for an idle aside
// loaded before this runtime has admitted a main request.
func (r *Runtime) mainModelInput(selection llm.Selection, messages []llm.Message) llm.Request {
	r.mu.Lock()
	session, key := r.current, r.mainCacheKey
	r.mu.Unlock()
	return llm.Request{ConversationID: session, CacheKey: key, Selection: selection, System: systemTemplate,
		Tools: r.Tools.Definitions(), Messages: messages, OutputTokens: selection.Model.Budget.OutputAllowance}
}

// estimateInput applies the same canonical projection as request admission before
// asking the provider to account for its complete native input. Retained human
// inputs must be grouped here too: persisted accounting targets are not yet
// admission projections.
func (r *Runtime) estimateInput(ctx context.Context, request llm.Request) (llm.InputEstimate, error) {
	messages, err := projectInputMessages(request.Selection, request.Messages)
	if err != nil {
		return llm.InputEstimate{Input: -1, Estimated: true}, err
	}
	request.Messages = messages
	return r.Provider.EstimateInput(ctx, request)
}

// prepareContinuation returns the candidate wire input and prefix. Publishing
// canonical audit metadata does not change the admitted native input. Only a
// previously admitted conversation can supply a cold prefix; new, cleared and
// compacted contexts pass an empty restoreActor to avoid traversing history.
func (r *Runtime) prepareContinuation(ctx context.Context, restoreActor string, request llm.Request, prefix llm.LivePrefix) (llm.Request, llm.InputEstimate, llm.LivePrefix, error) {
	messages, err := projectInputMessages(request.Selection, request.Messages)
	if err != nil {
		return llm.Request{}, llm.InputEstimate{Input: -1, Estimated: true}, llm.LivePrefix{}, err
	}
	request.Messages = messages
	if restoreActor != "" && prefix.Empty() {
		prefix, err = r.Store.RestorePrefix(ctx, r.Current(), restoreActor, request)
		if err != nil {
			return llm.Request{}, llm.InputEstimate{Input: -1, Estimated: true}, llm.LivePrefix{}, err
		}
	}
	return prefix.Prepare(ctx, request, r.Provider.EstimateInput)
}

func (r *Runtime) resetMainPrefix() {
	r.mu.Lock()
	r.mainPrefix.Reset()
	r.mu.Unlock()
}

func projectInputMessages(selection llm.Selection, messages []llm.Message) ([]llm.Message, error) {
	return contextbuild.ProjectRetainedInputs(llm.ContextFor(selection, messages))
}
