package session

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/render"
	"ttc/internal/tool"
)

func fileMutation(name string) bool {
	return name == "write" || name == "edit" || name == "patch"
}

func readOnlyTool(name string) bool {
	switch name {
	case "tmux_run":
		return false // Launch is ordered control work, never a concurrent read.
	case "read", "glob", "grep", "skill", "web_fetch", "web_search", "job_list", "job_read", "wakeup_list", "lsp_query", "conversation_export", "child_diff", "subscription_quota":
		return true
	}
	return false
}

func failedTool(call llm.ToolCall, code, message string) tool.Record {
	result, _ := json.Marshal(map[string]any{"ok": false, "error": tool.Fail(code, message)})
	return tool.Record{Name: call.Name, Arguments: call.Arguments, Result: result, Markdown: render.Tool(call.Name, call.Arguments, result)}
}

// runToolBatch settles every emitted call once. Reads run concurrently before
// ordered writes/control calls; shells and children overlap both phases. The
// caller drains completions and persists them as they arrive. Returned records
// retain model call order, independent of completion order. Routing locks cover
// child file mutations/commits so compaction can advance their continuation.
// A successful await registration is acknowledged to its worker immediately,
// but its result is persisted only after all siblings settle and the wait ends.
func (r *Runtime) runToolBatch(ctx context.Context, turn, actor string, registry *tool.Registry, calls []llm.ToolCall, ids []string, streamErr error) ([]tool.Record, error) {
	started := time.Now()
	if len(calls) != len(ids) {
		return nil, errors.New(prompts.SessionToolIntentMismatch)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type completion struct {
		index    int
		record   tool.Record
		accepted chan struct{}
	}
	done := make(chan completion)
	entryIDs := make([]int64, len(ids))
	requestIDs := make([]int64, len(ids))
	binaryFiles := make([][]llm.BinaryFileType, len(ids))
	budget := toolResultBudget{}
	for i, id := range ids {
		// Call IDs are globally unique. A continuation may archive rather than copy
		// this intent; its historical entry is still inspectable while the call runs.
		// Even a canceled stream must settle every admitted call. Metadata reads
		// therefore outlive execution cancellation, like the result commits below.
		metadata, err := r.Store.ToolExecution(context.WithoutCancel(ctx), id)
		if err != nil {
			return nil, err
		}
		entryIDs[i], requestIDs[i] = metadata.EntryID, metadata.RequestID
		binaryFiles[i] = metadata.Selection.Model.BinaryFileTypes()
		limit := max(1, metadata.Selection.Model.Budget.ContextLimit/5)
		if budget.limit == 0 || limit < budget.limit {
			budget.limit = limit
		}
	}
	run := func(i int) {
		call := calls[i]
		var record tool.Record
		if streamErr != nil {
			record = failedTool(call, "interrupted", prompts.SessionToolInterrupted)
		} else if err := ctx.Err(); err != nil {
			record = failedTool(call, "cancelled", err.Error())
		} else if call.Name == "finish_assignment" && len(calls) != 1 {
			record = failedTool(call, "invalid_batch", prompts.ChildFinishAlone)
		} else {
			update := func(value any) {
				result, err := json.Marshal(value)
				if err != nil {
					return
				}
				jobID := captureJobID(call.Name, result)
				var md render.Markdown
				if jobID != "" {
					md = render.InspectedTool(call.Name, call.Arguments, result)
				} else {
					md = render.Tool(call.Name, call.Arguments, result)
				}
				text := md.Summary
				r.emit(Event{Kind: "tool_update", Actor: actor, CallID: ids[i], PendingKey: pendingToolKey(requestIDs[i], call.ID), JobID: jobID, EntryID: entryIDs[i], Text: text, Detail: md.Detail})
			}
			update(map[string]string{"status": "running"})
			if fileMutation(call.Name) {
				r.routeMu.RLock()
			}
			record = registry.Invoke(ctx, tool.Execution{SessionID: r.Current(), CallID: ids[i], Actor: actor, Update: update, BinaryFiles: binaryFiles[i]}, call.Name, call.Arguments)
			if fileMutation(call.Name) {
				r.routeMu.RUnlock()
			}
		}
		if streamErr != nil || record.ModelText == nil {
			registry.ProjectRecord(&record)
		}
		if jobID := captureJobID(call.Name, record.Result); jobID != "" {
			base := render.InspectedTool(call.Name, call.Arguments, record.Result).Detail
			record.Markdown.Detail = r.JobDetail(jobID, base)
		}
		accepted := make(chan struct{})
		done <- completion{i, record, accepted}
		<-accepted // Admit the next ordered call after persistence or await deferral.
	}
	var reads sync.WaitGroup
	var workers sync.WaitGroup
	for i, call := range calls {
		if readOnlyTool(call.Name) {
			reads.Add(1)
			workers.Add(1)
			go func() { defer workers.Done(); defer reads.Done(); run(i) }()
		} else if call.Name == "shell" || call.Name == "subagent" {
			workers.Add(1)
			go func() { defer workers.Done(); run(i) }()
		}
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		reads.Wait()
		for i, call := range calls {
			if !readOnlyTool(call.Name) && call.Name != "shell" && call.Name != "subagent" {
				run(i)
			}
		}
	}()
	records := make([]tool.Record, len(calls))
	var batchErr error
	persist := func(result completion) {
		delivered, delivery := budget.deliver(result.record)
		// Keep isolated actors' in-memory replay identical to history-backed replay.
		delivered.ModelText = &delivery.Text
		r.routeMu.RLock()
		// Preserve exact execution separately from the model-visible delivery.
		entry, err := r.Store.CallResult(r.Current(), turn, actor, ids[result.index], delivered.Result, delivered.Files, result.record, delivered.Markdown, actor == "main", delivery)
		if err == nil && delivered.JobReceipt != nil {
			r.jobs().Acknowledge(actor, delivered.JobReceipt)
		}
		r.routeMu.RUnlock()
		records[result.index] = delivered
		if err != nil {
			batchErr = errors.Join(batchErr, err)
			cancel()
			return
		}
		if len(delivered.JobOutput) != 0 {
			r.orderMu.Lock()
			if seen := r.actorOutputLocked(actor); seen != nil {
				for _, view := range delivered.JobOutput {
					seen.remember(view)
				}
			}
			r.orderMu.Unlock()
		}
		text := delivered.Markdown.Summary
		r.emit(Event{Kind: "tool", Actor: actor, Text: text, EntryID: entry, CallID: ids[result.index]})
	}
	var deferred *completion
	for range calls {
		result := <-done
		var status struct {
			OK bool `json:"ok"`
		}
		if result.record.Name == "await" && json.Unmarshal(result.record.Result, &status) == nil && status.OK {
			// Release the ordered worker so calls following await can still run.
			deferred = &result
		} else {
			persist(result)
		}
		close(result.accepted)
	}
	workers.Wait()
	if deferred != nil {
		err := r.settleAwait(ctx, actor)
		record, resultErr := completeAwait(deferred.record, time.Since(started), err)
		if resultErr != nil {
			return records, errors.Join(batchErr, err, resultErr)
		}
		registry.ProjectRecord(&record)
		deferred.record = record
		persist(*deferred)
		batchErr = errors.Join(batchErr, err)
	}
	return records, batchErr
}
