package session

import (
	"context"
	"fmt"
	"slices"

	"ttc/internal/history"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

const maxIdleContexts = 16

// Only transcripts, cursors and provider prefixes participate in the cache. The
// lightweight directory is needed for identity, isolation and discovery even on
// a cold start. Eviction never writes to storage or changes assignment state.
func (c *SessionCoordinator) releaseContext(child *codingChild) {
	if child.outcome != "completed" {
		// Reconstruct a safe exchange boundary on the next explicit resume.
		child.dropContext()
		return
	}
	if len(c.idleCache) == maxIdleContexts {
		c.idleCache[0].dropContext()
		c.idleCache = slices.Delete(c.idleCache, 0, 1)
	}
	c.idleCache = append(c.idleCache, child)
}

func (child *codingChild) dropContext() {
	child.messages = nil
	child.prefix.Reset()
	child.cursor = contextCursor{}
}

func (r *Runtime) installAgents(records []history.AgentRecord) {
	c := r.coordinator
	c.childMu.Lock()
	defer c.childMu.Unlock()
	for _, a := range records {
		child := &codingChild{
			id: a.ChildID, state: "idle", outcome: a.Outcome, job: a.JobID, turn: a.TurnID,
			easy: a.Easy, independent: a.Independent, cacheKey: a.CacheKey,
			after: a.After, selection: a.Selection,
		}
		c.children[child.id] = child
	}
}

func (r *Runtime) restoreAgents() error {
	session, err := r.Store.Session(r.Current())
	if err != nil {
		return err
	}
	records, err := r.Store.AgentRecords(r.ctx, session.EntryTip)
	if err != nil {
		return err
	}
	r.installAgents(records)
	return nil
}

// Reserve an execution slot and the address before doing a potentially slow
// database replay. Other agents can finish and route messages during replay.
func (c *SessionCoordinator) reserveAgent(a assignmentRequest) (*codingChild, error) {
	c.childMu.Lock()
	defer c.childMu.Unlock()
	old := c.children[a.ID]
	if old != nil && a.Action == "new" {
		return nil, tool.Fail("duplicate_id", prompts.ChildIDTaken)
	}
	if old == nil && a.Action != "new" {
		return nil, tool.Fail("not_found", prompts.ChildUnknownFollowup)
	}
	if old != nil && (old.state != "idle" || old.closing) {
		return nil, tool.Fail("child_busy", prompts.ChildFollowupBusy)
	}
	if c.runtime.childSlotsFullLocked() {
		return nil, tool.Fail("capacity", fmt.Sprintf(prompts.ChildCapacity, maxChildSlots))
	}
	if i := slices.Index(c.idleCache, old); i >= 0 {
		c.idleCache = slices.Delete(c.idleCache, i, i+1)
	}
	c.activeChildren++
	c.children[a.ID] = &codingChild{id: a.ID, state: "starting"}
	return old, nil
}

func (r *Runtime) prepareAssignment(ctx context.Context, a assignmentRequest, selection llm.Selection, easySelection *llm.Selection) (task childTask, err error) {
	c := r.coordinator
	old, err := c.reserveAgent(a)
	if err != nil {
		return task, err
	}
	defer func() {
		if err != nil {
			c.childMu.Lock()
			defer c.childMu.Unlock()
			c.activeChildren--
			if old == nil {
				delete(c.children, a.ID)
			} else {
				old.dropContext()
				c.children[a.ID] = old
			}
		}
	}()
	child := &codingChild{id: a.ID}
	if old != nil {
		child.easy, child.independent = old.easy, old.independent
	}
	if a.Easy != nil {
		child.easy = *a.Easy
	}
	if a.Independent != nil {
		child.independent = *a.Independent
	}
	if child.easy && easySelection != nil {
		selection = *easySelection
	}
	if a.Action == "resume" {
		selection = old.selection
		child.cacheKey, child.after = old.cacheKey, old.after
		child.messages, child.cursor, child.prefix = old.messages, old.cursor, old.prefix
		if child.messages == nil {
			child.messages, child.cursor, err = r.restoreConversation(ctx, r.Current(), a.ID, child.after)
			if err != nil {
				return task, err
			}
		}
		if old.outcome == "interrupted" || old.outcome == "cancelled" || old.outcome == "failed" {
			a.Assignment = prompts.ChildInterrupted + "\n\n" + a.Assignment
		}
	} else {
		child.cacheKey = history.NewID("agent")
		if a.Action == "clear" {
			session, e := r.Store.Session(r.Current())
			if e != nil {
				return task, e
			}
			child.after = session.EntryTip
		}
	}
	tools := r.codingChildTools(a.ID)
	input := llm.Request{
		ConversationID: child.cacheKey, Selection: selection, System: childSystemTemplate,
		Tools: childToolDefinitions(tools), Messages: child.messages,
		OutputTokens: selection.Model.Budget.OutputAllowance,
	}
	// Read historical attachments before taking workspace or admission locks.
	// The original request must be a prefix of the restored conversation, not
	// of some later task, so this check precedes appending the new assignment.
	if a.Action == "resume" && old.messages == nil && child.cursor.snapshot != nil {
		saved := input
		saved.Messages, err = projectInputMessages(selection, saved.Messages)
		if err != nil {
			return task, err
		}
		child.prefix, err = r.Store.RestorePrefix(ctx, r.Current(), child.id, saved)
		if err != nil {
			return task, err
		}
	}
	turn, err := r.Store.BeginChildTurn(r.Current(), child.id, selection)
	if err != nil {
		return task, err
	}
	if a.Action == "clear" {
		r.jobs().ClearReadGrants(child.id)
	}
	child.selection, child.state, child.outcome, child.turn = selection, "running", "running", turn
	assignment := &childAssignment{
		executionID: c.executions.begin(child.id, "subagent", "", r.Generation()).ID,
		inspection:  newChildPromptInspection(a.Assignment), accepting: true,
		queueTokenLimit: min(maxChildMessageQueueTokens, selection.Model.Budget.NextTurnInputReserve),
		turn:            turn, initialReadGrants: a.JobReadGrants,
	}
	child.assignment = assignment
	r.jobs().BeginOwned(child.id)
	c.childMu.Lock()
	c.children[a.ID] = child
	r.orderMu.Lock()
	r.actorAssignments[child.id] = assignment
	r.orderMu.Unlock()
	c.childMu.Unlock()
	return childTask{
		assignment: assignment, actor: child.id, turn: turn, prompt: a.Assignment,
		input: input, cursor: child.cursor, tools: tools, child: child,
	}, nil
}
