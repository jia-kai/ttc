package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"ttc/internal/history"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

// maxChildSlots bounds retained coding children (including idle children) plus
// running /btw asides in one runtime.
const maxChildSlots = 16

func (r *Runtime) addSubagentTool() {
	r.addChildSteerTool()
	tool.AddChildDiff(r.Tools, r.Store)
	type args struct {
		Prompt        string   `json:"prompt"`
		ChildID       string   `json:"child_id,omitempty"`
		Label         string   `json:"label,omitempty"`
		Background    bool     `json:"background,omitempty"`
		Persistent    *bool    `json:"persistent"`
		Easy          *bool    `json:"easy,omitempty"`
		JobReadGrants []string `json:"job_read_grants,omitempty"`
	}
	tool.Register(r.Tools, "subagent", fmt.Sprintf(prompts.ToolDescription("subagent"), maxChildSlots), map[string]any{"prompt": tool.Property("string"), "child_id": tool.Property("string"), "label": tool.Property("string"), "background": tool.Property("boolean"), "persistent": tool.Property("boolean"), "easy": tool.Property("boolean"), "job_read_grants": map[string]any{"type": "array", "items": tool.Property("string"), "maxItems": maxJobReadGrants}}, []string{"prompt", "persistent"}, func(a args) error {
		if err := validateReadGrantCount(a.JobReadGrants); err != nil {
			return err
		}
		if err := tool.Required("prompt", a.Prompt); err != nil {
			return err
		}
		if a.Persistent == nil {
			return tool.Fail("invalid_arguments", prompts.ChildExplicitPersistence)
		}
		if a.ChildID != "" {
			return nil
		}
		if words := len(strings.Fields(a.Label)); words < 1 || words > 4 || utf8.RuneCountInString(a.Label) > 64 || strings.IndexFunc(a.Label, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }) >= 0 {
			return tool.Fail("invalid_arguments", prompts.ChildValidLabel)
		}
		return nil
	}, func(ctx context.Context, x tool.Execution, a args) (any, error) {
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
		r.coordinator.childMu.Lock()
		child := r.coordinator.children[a.ChildID]
		if a.ChildID != "" {
			if child == nil {
				r.coordinator.childMu.Unlock()
				return nil, tool.Fail("not_found", prompts.ChildUnknownFollowup)
			}
			if a.Label != "" && strings.Join(strings.Fields(a.Label), " ") != child.label {
				r.coordinator.childMu.Unlock()
				return nil, tool.Fail("invalid_arguments", prompts.ChildFollowupLabel)
			}
			if child.state != "idle" || child.closing {
				r.coordinator.childMu.Unlock()
				return nil, tool.Fail("child_busy", prompts.ChildFollowupBusy)
			}
			selection = child.selection
		}
		easy := a.Easy != nil && *a.Easy
		if child == nil && easy {
			if easySelection != nil {
				selection = *easySelection
			}
		}
		if child == nil {
			asideCount := 0
			for _, job := range r.jobs().Live() {
				if job.Kind == "btw" {
					asideCount++
				}
			}
			if len(r.coordinator.children)+asideCount >= maxChildSlots {
				r.coordinator.childMu.Unlock()
				return nil, tool.Fail("capacity", fmt.Sprintf(prompts.ChildCapacity, maxChildSlots))
			}
			child = &codingChild{id: "main/" + history.NewID("child"), label: strings.Join(strings.Fields(a.Label), " "), easy: easy, tools: r.Tools.Filter(func(name string) bool {
				return name != "subagent" && name != "child_steer" && name != "child_diff" && name != "question"
			})}
			r.addNotifyParentTool(child.tools, child.id)
			r.coordinator.children[child.id] = child
		}
		turn, err := r.Store.BeginChildTurn(r.Current(), child.id, selection)
		if err != nil {
			if a.ChildID == "" {
				delete(r.coordinator.children, child.id)
			}
			r.coordinator.childMu.Unlock()
			return nil, err
		}
		// Follow-ups currently freeze the existing selection. If a caller
		// explicitly replaces it, reset only after the new turn is durable.
		if !reflect.DeepEqual(child.selection, selection) {
			child.prefix.Reset()
		}
		child.selection = selection
		child.state = "running"
		child.job = ""
		child.turn = turn
		assignment := &childAssignment{
			executionID:     r.coordinator.executions.begin(child.id, "subagent", "", r.Generation()).ID,
			inspection:      newChildPromptInspection(a.Prompt),
			accepting:       true,
			queueTokenLimit: min(maxChildMessageQueueTokens, selection.Model.Budget.NextTurnInputReserve),
			turn:            turn, persistent: *a.Persistent, background: a.Background,
			answer: child.lastAnswer, truncated: child.lastTruncated, result: child.lastResult,
			inheritedAnswer:   child.lastAnswer != "",
			initialReadGrants: a.JobReadGrants,
		}
		child.assignment = assignment
		r.jobs().BeginOwned(child.id)
		r.orderMu.Lock()
		r.actorAssignments[child.id] = assignment
		r.orderMu.Unlock()
		input := llm.Request{ConversationID: child.id, Selection: child.selection, System: childSystemTemplate,
			Tools: child.tools.Definitions(), Messages: child.messages, OutputTokens: child.selection.Model.Budget.OutputAllowance}
		task := childTask{assignment: assignment, actor: child.id, turn: turn, prompt: a.Prompt, input: input, cursor: child.cursor, tools: child.tools, child: child}
		ready := make(chan struct{})
		r.coordinator.childMu.Unlock()
		id, err := r.jobs().StartTask(child.id, jobs.TaskOptions{Kind: "subagent", Label: child.label, Background: a.Background, Easy: child.easy, Inspector: assignment.inspection.inspect}, func(childCtx context.Context, stdout, stderr io.Writer) (result jobs.TaskResult, runErr error) {
			<-ready
			defer func() {
				task.cancelled = childCtx.Err() != nil
				if finishErr := r.finishChild(child, task, runErr); finishErr != nil {
					runErr = errors.Join(runErr, finishErr)
				}
			}()
			return jobs.TaskResult{}, r.runChild(childCtx, task, stdout, stderr)
		})
		r.coordinator.childMu.Lock()
		child.job = id
		assignment.job = id
		if err == nil {
			err = r.publishChild(child.view())
		}
		r.coordinator.childMu.Unlock()
		close(ready)
		if err != nil {
			if id != "" {
				_, _ = r.jobs().Stop("main", id)
			} else {
				err = errors.Join(err, r.finishChild(child, task, err))
				result := r.childResult(child, assignment, jobs.Snapshot{Kind: "subagent", Owner: child.id, Label: child.label, Status: "failed"})
				if !a.Background {
					result.Error = err.Error()
				}
				return result, nil // Failed completion/launch metadata is the tool result; storage failures also abort the runtime.
			}
			return nil, err
		}
		if a.Background {
			v, e := r.jobs().View("main", id)
			return r.childResult(child, assignment, v), e
		}
		v, err := r.jobs().Wait(ctx, "main", id, func(v jobs.Snapshot) {
			if x.Update != nil {
				x.Update(r.childResult(child, assignment, v))
			}
		})
		return r.childResult(child, assignment, v), err
	}, func(a *args) []tool.InputWarning {
		if a.ChildID == "" {
			return nil
		}
		var warnings []tool.InputWarning
		if a.Easy != nil {
			r.coordinator.childMu.Lock()
			child := r.coordinator.children[a.ChildID]
			if child != nil {
				warnings = append(warnings, tool.InputWarning{Code: "input_ignored", Parameter: "easy", Requested: *a.Easy, Effective: child.easy, Message: prompts.ChildFollowupEasy})
			}
			r.coordinator.childMu.Unlock()
		}
		normalized := strings.Join(strings.Fields(a.Label), " ")
		if normalized != a.Label {
			warnings = append(warnings, tool.AdjustedInput("label", a.Label, normalized)...)
			a.Label = normalized
		}
		return warnings
	})
	r.Tools.SetProjector("subagent", projectSubagent)
}

func projectSubagent(p tool.Projection) string {
	text := p.FieldsText("child_id", "child_turn_id", "job_id", "label", "assignment_status", "child_state", "persistent",
		"result_entry_id", "tracked_file_count", "answer_truncated", "warning", "transcript_path", "transcript_jsonl_path", "transcript_export_error")
	// A child failure is an assignment outcome, not a failed tool invocation.
	// Leave structured invocation errors to the registry's shared renderer.
	if raw := p.Fields["error"]; len(raw) > 0 && raw[0] == '"' {
		text += "\n" + p.FieldsText("error")
	}
	if v, ok := p.Value.(childToolResult); ok && v.Answer != nil {
		return text + "\nanswer:\n" + *v.Answer
	}
	if raw := p.Fields["answer"]; len(raw) > 0 && raw[0] == '"' {
		var answer string
		if json.Unmarshal(raw, &answer) == nil {
			return text + "\nanswer:\n" + answer
		}
	}
	return text
}

// childTask freezes one child request's context, capabilities and model selection.
type childTask struct {
	actor, turn, prompt string
	input               llm.Request    // Frozen model input; independent from executable capabilities.
	tools               *tool.Registry // Dispatch registry; asides cannot execute all advertised schemas.
	aside               bool
	child               *codingChild
	assignment          *childAssignment
	cursor              contextCursor
	cancelled           bool
}

func (r *Runtime) runChild(ctx context.Context, task childTask, stdout, stderr io.Writer) error {
	actor, turn, prompt := task.actor, task.turn, task.prompt
	defer r.clearActorImage(actor, "")
	actorContext := &assignmentAgentContext{runtime: r, task: task, cursor: task.cursor}
	if task.child != nil {
		// Only the worker owns the live prefix while running; neither the
		// registry nor the immutable task snapshot must retain old wire bodies.
		r.coordinator.childMu.Lock()
		actorContext.prefix = task.child.prefix
		task.child.prefix.Reset()
		r.coordinator.childMu.Unlock()
	}
	messages := append([]llm.Message(nil), task.input.Messages...)
	var grantNotice *llm.Message
	if task.assignment != nil && len(task.assignment.initialReadGrants) != 0 {
		notice := llm.NewJobReadGrantNotice(task.assignment.initialReadGrants)
		grantNotice = &notice
	}
	var publications *publicationReservation
	if task.aside {
		publications = r.reservePublications(1)
		defer publications.release()
	}
	r.routeMu.RLock()
	if task.aside {
		instruction := llm.Message{Type: llm.TypeRuntimeInstruction, Content: btwInstruction}
		committed, err := r.Store.AppendMessage(r.Current(), turn, actor, instruction)
		if err != nil {
			r.routeMu.RUnlock()
			return err
		}
		r.emitReserved(publications, Event{Kind: "message", Actor: actor, MessageType: instruction.Type, EntryID: committed.EntryID})
		messages = append(messages, instruction)
	}
	question := llm.Message{Type: llm.TypeUserInput, Content: prompt, InputSource: "task"}
	if task.aside {
		question.InputSource = "btw"
	}
	committed, err := r.Store.AppendMessage(r.Current(), turn, actor, question)
	if err == nil {
		question.InputTimeMS = committed.CreatedMS
	}
	var grant history.CommittedMessage
	if err == nil && grantNotice != nil {
		// Assignment metadata has no source event to acknowledge. Persist it
		// beside the task, once, rather than queueing it for request retries.
		grant, err = r.Store.AppendMessage(r.Current(), turn, actor, *grantNotice)
	}
	r.routeMu.RUnlock()
	if publications != nil {
		publications.release()
	}
	if err != nil {
		return err
	}
	messages = append(messages, question)
	r.emit(Event{Kind: "message", Actor: actor, Text: prompt, EntryID: committed.EntryID, MessageType: question.Type})
	if grantNotice != nil {
		messages = append(messages, *grantNotice)
		r.emit(Event{Kind: "message", Actor: actor, Text: grantNotice.Content, EntryID: grant.EntryID, MessageType: grantNotice.Type})
	}
	actorContext.messages = messages
	var policy agentPolicy = &assignmentAgentPolicy{runtime: r, context: actorContext}
	output := agentOutput{stdout: stdout, stderr: stderr, textLimit: 32 << 20, streamText: true, showReply: true}
	executionTools := task.tools
	if task.aside {
		// Keep the request schemas identical to main's for prefix reuse, but
		// never trust the model to enforce the read-only instruction itself.
		executionTools = task.tools.Filter(func(name string) bool { return name != "child_diff" && readOnlyTool(name) })
		policy = &asideAgentPolicy{stdout: stdout}
		output.textLimit, output.streamText, output.showReply = 64<<10, false, false
	}
	runner := AgentRunner{runtime: r, actor: actor, turn: turn, tools: executionTools, context: actorContext, policy: policy, output: output, saveEmpty: true}
	_, err = runner.run(ctx)
	return err
}
