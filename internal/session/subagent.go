package session

import (
	"context"
	"errors"
	"fmt"
	"io"

	"ttc/internal/agentid"
	"ttc/internal/history"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

// Active assignments and /btw asides share this bound. The idle cache is independent.
const maxChildSlots = 16

func childToolDefinitions(tools *tool.Registry) []llm.ToolDefinition {
	defs := tools.Definitions()
	for i := range defs {
		defs[i].Description = prompts.ChildToolDescription(defs[i].Name, defs[i].Description)
	}
	return defs
}

func (r *Runtime) codingChildTools(actor string) *tool.Registry {
	tools := r.Tools.Filter(func(name string) bool {
		switch name {
		case "subagent", "send_message", "child_diff", "question", "job_stop":
			return false
		}
		return true
	})
	if _, ok := r.Tools.Get("job_stop"); ok {
		tool.AddChildJobStop(tools, r.jobs())
	}
	r.addFinishAssignmentTool(tools, actor)
	r.addSendMessageTool(tools, actor)
	return tools
}

func (r *Runtime) childSlotsFullLocked() bool {
	return r.coordinator.activeChildren+r.jobs().RunningAsides() >= maxChildSlots
}

type assignmentRequest struct {
	ID            string   `json:"id"`
	Action        string   `json:"action"`
	Assignment    string   `json:"assignment"`
	Easy          *bool    `json:"easy,omitempty"`
	Independent   *bool    `json:"independent,omitempty"`
	JobReadGrants []string `json:"job_read_grants,omitempty"`
}

func validateAssignment(a assignmentRequest) error {
	if !agentid.Valid(a.ID) {
		return tool.Fail("invalid_arguments", prompts.ChildInvalidID)
	}
	switch a.Action {
	case "new", "clear":
	case "resume":
		if a.Easy != nil || a.Independent != nil {
			return tool.Fail("invalid_arguments", prompts.ChildMetadataOnResume)
		}
	default:
		return tool.Fail("invalid_arguments", prompts.ChildInvalidAction)
	}
	if err := validateReadGrantCount(a.JobReadGrants); err != nil {
		return err
	}
	return tool.Required("assignment", a.Assignment)
}

func (r *Runtime) addSubagentTool() {
	r.addSendMessageTool(r.Tools, "main")
	tool.AddChildDiff(r.Tools, r.Store)
	tool.Register(r.Tools, "subagent", fmt.Sprintf(prompts.ToolDescription("subagent"), maxChildSlots), map[string]any{
		"id": tool.Property("string"), "assignment": tool.Property("string"),
		"action": map[string]any{"type": "string", "enum": []string{"new", "resume", "clear"}},
		"easy":   tool.Property("boolean"), "independent": tool.Property("boolean"),
		"job_read_grants": map[string]any{"type": "array", "items": tool.Property("string"), "maxItems": maxJobReadGrants},
	}, []string{"id", "action", "assignment"}, validateAssignment, r.assignChild)
	r.Tools.SetProjector("subagent", projectSubagent)
}

func projectSubagent(p tool.Projection) string {
	return p.FieldsText("child_id", "child_turn_id", "job_id", "assignment_status", "child_state", "easy", "independent")
}

func (r *Runtime) assignChild(ctx context.Context, x tool.Execution, a assignmentRequest) (any, error) {
	if x.Actor != "main" {
		return nil, tool.Fail("ownership", prompts.ChildCannotAssign)
	}
	if err := r.checkContext(false); err != nil {
		return nil, err
	}
	a.JobReadGrants = distinctReadGrants(a.JobReadGrants)
	if err := r.jobs().ValidateReadGrants(x.Actor, a.JobReadGrants); err != nil {
		return nil, tool.Fail("not_found", err.Error())
	}
	selection, easySelection, err := r.Store.ToolModelSelections(ctx, x.CallID)
	if err != nil {
		return nil, err
	}
	task, err := r.prepareAssignment(ctx, a, selection, easySelection)
	if err != nil {
		return nil, err
	}
	child, assignment := task.child, task.assignment
	ready := make(chan struct{})
	launch, err := r.jobs().StartTask(child.id, jobs.TaskOptions{Kind: "subagent", Background: true, Easy: child.easy, Inspector: assignment.inspection.inspect}, func(childCtx context.Context, stdout, stderr io.Writer) (result jobs.TaskResult, runErr error) {
		<-ready
		defer func() {
			task.cancelled = childCtx.Err() != nil
			runErr = errors.Join(runErr, r.finishChild(child, task, runErr))
			result.SubagentOutcome = assignment.completion.Outcome
		}()
		return jobs.TaskResult{}, r.runChild(childCtx, task, stdout, stderr)
	})
	id := launch.ID()
	r.coordinator.childMu.Lock()
	child.job, assignment.job = id, id
	if err == nil {
		err = r.publishAssignment(child)
	}
	r.coordinator.childMu.Unlock()
	close(ready)
	if err != nil {
		if id != "" {
			_, stopErr := r.jobs().Stop("main", id)
			return nil, errors.Join(err, stopErr)
		}
		return nil, errors.Join(err, r.finishChild(child, task, err))
	}
	return r.childResult(child, assignment, launch.Snapshot()), nil
}

// childTask freezes one child request's context, capabilities and model selection.
type childTask struct {
	actor, turn, prompt string
	input               llm.Request
	tools               *tool.Registry
	aside               bool
	child               *codingChild
	assignment          *childAssignment
	cursor              contextCursor
	cancelled           bool
}

func (r *Runtime) runChild(ctx context.Context, task childTask, stdout, stderr io.Writer) error {
	actor, turn := task.actor, task.turn
	actorContext := &assignmentAgentContext{runtime: r, task: task, cursor: task.cursor}
	if task.child != nil {
		r.coordinator.childMu.Lock()
		actorContext.prefix = task.child.prefix
		task.child.prefix.Reset()
		r.coordinator.childMu.Unlock()
	}
	messages, err := r.startAssignmentMessages(task)
	if err != nil {
		return err
	}
	actorContext.messages = messages
	var policy agentPolicy = &assignmentAgentPolicy{runtime: r, context: actorContext}
	output := agentOutput{stdout: stdout, stderr: stderr, textLimit: 32 << 20, streamText: true, showReply: true}
	executionTools := task.tools
	if task.aside {
		// Advertise the root schemas for prefix reuse; enforce read-only dispatch separately.
		executionTools = task.tools.Filter(func(name string) bool { return name != "child_diff" && readOnlyTool(name) })
		policy = &asideAgentPolicy{}
		output.textLimit, output.streamText, output.showReply = 64<<10, false, false
	}
	runner := AgentRunner{runtime: r, actor: actor, turn: turn, tools: executionTools, context: actorContext, policy: policy, output: output, saveEmpty: true}
	_, err = runner.run(ctx)
	if question := actorContext.task.pendingAsideQuestion(); question != nil {
		return errors.Join(err, r.appendAsideMessage(task, *question))
	}
	return err
}

func (r *Runtime) startAssignmentMessages(task childTask) ([]llm.Message, error) {
	actor, turn, prompt := task.actor, task.turn, task.prompt
	messages := append([]llm.Message(nil), task.input.Messages...)
	if task.aside {
		instruction := llm.Message{Type: llm.TypeRuntimeInstruction, Content: btwInstruction}
		if err := r.appendAsideMessage(task, instruction); err != nil {
			return nil, err
		}
		return append(messages, instruction), nil
	}
	var grantNotice *llm.Message
	if task.assignment != nil && len(task.assignment.initialReadGrants) != 0 {
		notice := llm.NewJobReadGrantNotice(task.assignment.initialReadGrants)
		grantNotice = &notice
	}
	r.routeMu.RLock()
	question := llm.Message{Type: llm.TypeUserInput, Content: prompt, InputSource: "task"}
	committed, err := r.Store.AppendMessage(r.Current(), turn, actor, question)
	if err == nil {
		question.InputTimeMS = committed.CreatedMS
	}
	var grant history.CommittedMessage
	if err == nil && grantNotice != nil {
		grant, err = r.Store.AppendMessage(r.Current(), turn, actor, *grantNotice)
	}
	r.routeMu.RUnlock()
	if err != nil {
		return nil, err
	}
	messages = append(messages, question)
	r.emit(Event{Kind: "message", Actor: actor, Text: prompt, EntryID: committed.EntryID, MessageType: question.Type})
	if grantNotice != nil {
		messages = append(messages, *grantNotice)
		r.emit(Event{Kind: "message", Actor: actor, Text: grantNotice.Content, EntryID: grant.EntryID, MessageType: grantNotice.Type})
	}
	return messages, nil
}
