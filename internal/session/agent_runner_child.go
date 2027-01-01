package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

// assignmentAgentContext owns a private transcript, request-context cursor and
// live wire prefix. Parent compaction can move journal writes to a new session
// but cannot replace these actor-local inputs.
type assignmentAgentContext struct {
	runtime  *Runtime
	task     childTask
	messages []llm.Message
	cursor   contextCursor
	prefix   llm.LivePrefix
}

func (c *assignmentAgentContext) admit(ctx context.Context, recovery *llm.Message) (agentRequest, error) {
	r := c.runtime
	compacted := false
	for {
		if err := ctx.Err(); err != nil {
			return agentRequest{}, err
		}
		r.routeMu.RLock()
		admitted, next, err := r.admitChild(ctx, c.task, c.messages, c.cursor, c.prefix)
		if admitted.AsideEntry != nil {
			c.task.prompt = ""
		}
		if !c.task.aside && errors.Is(err, errNeedsCompaction) {
			r.routeMu.RUnlock()
			if compacted {
				return agentRequest{}, errors.New(prompts.ChildAdmissionAfterCompaction)
			}
			messages, cursor, err := r.compactChild(ctx, c.task, c.messages, c.cursor, recovery)
			if err != nil {
				return agentRequest{}, err
			}
			c.messages, c.cursor = messages, cursor
			c.prefix.Reset()
			compacted = true
			continue
		}
		if err != nil {
			r.routeMu.RUnlock()
			return agentRequest{}, err
		}
		c.cursor, c.messages, c.prefix = next, admitted.Messages, admitted.prefix
		_, err = r.Store.RecordSystemPrompt(r.Current(), c.task.turn, c.task.actor, admitted.RequestID, admitted.input.System)
		r.routeMu.RUnlock()
		if q := admitted.AsideEntry; q != nil {
			r.emit(Event{Kind: "message", Actor: c.task.actor, Text: q.Message.Content, EntryID: q.EntryID, MessageType: q.Message.Type})
		}
		// Admission already consumed these notices. A separate prompt artifact
		// failure cannot roll that back. Keep event delivery outside routeMu.
		if err := errors.Join(err, r.deliverNoticeEntries(c.task.actor, admitted.NoticeEntries)); err != nil {
			return agentRequest{}, err
		}
		return agentRequest{id: admitted.RequestID, Request: admitted.input}, nil
	}
}

func (c *assignmentAgentContext) append(messages ...llm.Message) {
	c.messages = append(c.messages, messages...)
}

func (*assignmentAgentContext) observe(int64, llm.Selection, *llm.Usage, bool) {}

type assignmentAgentPolicy struct {
	runtime *Runtime
	context *assignmentAgentContext
	entry   int64 // Assistant entry containing the current tool intents.
}

func (p *assignmentAgentPolicy) stage(reply llm.Message) {
	task, r := p.context.task, p.runtime
	r.coordinator.childMu.Lock()
	defer r.coordinator.childMu.Unlock()
	if strings.TrimSpace(reply.Content) != "" {
		task.assignment.answer, task.assignment.truncated = childAnswer(reply.Content)
		task.assignment.result = 0
	}
	task.assignment.pending = &reply
}

func (p *assignmentAgentPolicy) committed(reply llm.Message, entry int64) {
	p.entry = entry
	task, r := p.context.task, p.runtime
	r.coordinator.childMu.Lock()
	defer r.coordinator.childMu.Unlock()
	if strings.TrimSpace(reply.Content) != "" {
		task.assignment.result = entry
	}
	task.assignment.pending = nil
}

func (p *assignmentAgentPolicy) complete(_ llm.Selection, reply llm.Message) (agentDecision, error) {
	task, r := p.context.task, p.runtime
	if len(reply.Calls) == 0 {
		return agentDecision{correction: prompts.ChildFinishRequired}, nil
	}
	if len(reply.Calls) != 1 || reply.Calls[0].Name != "finish_assignment" {
		return agentDecision{}, nil
	}
	// Only successful finish_assignment closes the gate while the runner is live.
	r.orderMu.Lock()
	accepted := !task.assignment.accepting
	r.orderMu.Unlock()
	if !accepted {
		return agentDecision{}, nil
	}
	// Reuse the committed call for the unabridged job output. Only the
	// bounded handoff needs to live on the assignment.
	var args finishAssignmentArgs
	if err := json.Unmarshal(reply.Calls[0].Arguments, &args); err != nil {
		return agentDecision{}, err
	}
	r.coordinator.childMu.Lock()
	task.assignment.answer, task.assignment.truncated = childAnswer(args.Answer)
	task.assignment.result = p.entry
	task.child.messages, task.child.cursor, task.child.prefix = p.context.messages, p.context.cursor, p.context.prefix
	p.context.prefix.Reset()
	r.coordinator.childMu.Unlock()
	return agentDecision{done: true, output: args.Answer}, nil
}

type finishAssignmentArgs struct {
	Answer string `json:"answer"`
}

func (r *Runtime) addFinishAssignmentTool(registry *tool.Registry, actor string) {
	tool.Register(registry, "finish_assignment", prompts.ToolDescription("finish_assignment"), map[string]any{
		"answer": tool.Property("string"),
	}, []string{"answer"}, func(a finishAssignmentArgs) error {
		return tool.Required("answer", a.Answer)
	}, func(ctx context.Context, x tool.Execution, _ finishAssignmentArgs) (any, error) {
		if x.Actor != actor || actor == "main" {
			return nil, tool.Fail("ownership", prompts.ChildFinishInactive)
		}
		// A sole call cannot race another launch by this assignment. Jobs may
		// finish during the check, but cannot become running again.
		if id := r.jobs().RunningFinite(actor); id != "" {
			return nil, tool.Fail("running_jobs", fmt.Sprintf(prompts.ChildFinishRunning, id))
		}
		r.coordinator.childMu.Lock()
		defer r.coordinator.childMu.Unlock()
		r.orderMu.Lock()
		defer r.orderMu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		child := r.messageChildLocked(actor)
		if child == nil {
			return nil, tool.Fail("assignment_inactive", prompts.ChildFinishInactive)
		}
		assignment := child.assignment
		// Send and finish arbitrate on the same gate: messages queued first
		// get a new admission; later sends see the assignment as inactive.
		if len(assignment.queued) != 0 || assignment.runtimeNotices.messageFailures != 0 {
			return nil, tool.Fail("pending_messages", prompts.ChildFinishPending)
		}
		assignment.accepting = false
		return nil, nil
	})
	registry.SetProjector("finish_assignment", func(p tool.Projection) string { return p.FieldsText("ok") })
}

// Aside output stays private until its final successful response; tool-cycle
// text and interrupted attempts must not leak into the answer buffer.
type asideAgentPolicy struct{}

func (*asideAgentPolicy) stage(llm.Message)            {}
func (*asideAgentPolicy) committed(llm.Message, int64) {}
func (p *asideAgentPolicy) complete(_ llm.Selection, reply llm.Message) (agentDecision, error) {
	if len(reply.Calls) != 0 {
		return agentDecision{}, nil
	}
	return agentDecision{done: true, output: reply.Content}, nil
}
