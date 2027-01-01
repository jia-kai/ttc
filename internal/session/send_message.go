package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"ttc/internal/agentid"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

// Bound both accumulated payload and envelope count. The assignment-specific
// ceiling also respects the model's reserved compaction headroom.
const maxChildMessageQueueTokens = 4096
const maxChildMessageQueueCount = 32
const maxParentNotificationBytes = 2048
const maxParentNotificationsPerAssignment = 32
const maxJobReadGrants = 128

func validateReadGrantCount(ids []string) error {
	if len(ids) > maxJobReadGrants {
		return tool.Fail("invalid_arguments", fmt.Sprintf(prompts.ToolJobReadGrantsLimit, maxJobReadGrants))
	}
	return nil
}

// distinctReadGrants bounds repeated work without changing the first-seen order.
func distinctReadGrants(ids []string) []string {
	if len(ids) < 2 {
		return ids
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

type sendMessageArgs struct {
	To            []string `json:"to"`
	Message       string   `json:"message"`
	JobReadGrants []string `json:"job_read_grants,omitempty"`
}

type messageResult struct {
	To    string      `json:"to"`
	State string      `json:"state"`
	Seq   int64       `json:"message_event_seq,omitempty"`
	Error *tool.Error `json:"error,omitempty"`
}

func (r *Runtime) addSendMessageTool(registry *tool.Registry, actor string) {
	properties := map[string]any{
		"to":      map[string]any{"type": "array", "items": tool.Property("string"), "minItems": 1, "maxItems": maxChildSlots, "uniqueItems": true},
		"message": tool.Property("string"),
	}
	if actor == "main" {
		properties["job_read_grants"] = map[string]any{"type": "array", "items": tool.Property("string"), "maxItems": maxJobReadGrants}
	}
	tool.Register(registry, "send_message", prompts.ToolDescription("send_message"), properties, []string{"to", "message"}, func(a sendMessageArgs) error {
		if !utf8.ValidString(a.Message) || strings.TrimSpace(a.Message) == "" {
			return tool.Fail("invalid_arguments", prompts.ChildMessageNonempty)
		}
		if len(a.To) == 0 || len(a.To) > maxChildSlots {
			return tool.Fail("invalid_arguments", prompts.ChildMessageTarget)
		}
		seen := map[string]bool{}
		for _, id := range a.To {
			if seen[id] || (id != "root" && !agentid.Valid(id)) {
				return tool.Fail("invalid_arguments", prompts.ChildMessageTarget)
			}
			seen[id] = true
		}
		if actor != "main" && a.JobReadGrants != nil {
			return tool.Fail("ownership", prompts.ChildMessageGrants)
		}
		return validateReadGrantCount(a.JobReadGrants)
	}, func(ctx context.Context, x tool.Execution, a sendMessageArgs) (any, error) {
		if x.Actor != actor {
			return nil, tool.Fail("ownership", prompts.ChildMessageOwnership)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := r.checkContext(false); err != nil {
			return nil, err
		}
		a.JobReadGrants = distinctReadGrants(a.JobReadGrants)
		if len(a.JobReadGrants) > 0 {
			if err := r.jobs().ValidateReadGrants(actor, a.JobReadGrants); err != nil {
				return nil, tool.Fail("not_found", err.Error())
			}
		}
		return r.sendMessages(ctx, x, a)
	})
	registry.SetProjector("send_message", func(p tool.Projection) string { return p.FieldsText("recipients") })
}

// Hold one admission gate across the entire fan-out. Concurrent broadcasts can
// never appear in opposite orders at two recipients, or straddle a reassignment.
func (r *Runtime) sendMessages(ctx context.Context, x tool.Execution, a sendMessageArgs) (any, error) {
	r.coordinator.childMu.Lock()
	defer r.coordinator.childMu.Unlock()
	r.routeMu.RLock()
	defer r.routeMu.RUnlock()
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.orderError != nil {
		return nil, r.orderError
	}
	var sender *codingChild
	if x.Actor != "main" {
		sender = r.messageChildLocked(x.Actor)
		if sender == nil {
			return nil, tool.Fail("assignment_inactive", prompts.ChildMessageSenderInactive)
		}
	}
	results := make([]messageResult, 0, len(a.To))
	for _, to := range a.To {
		seq, failure := r.routeMessageLocked(sender, x, to, a)
		result := messageResult{To: to, State: "queued", Seq: seq, Error: failure}
		if failure != nil {
			result.State = "failed"
		}
		results = append(results, result)
	}
	return map[string]any{"recipients": results}, nil
}

// messageChildLocked checks the assignment gate under childMu and orderMu.
func (r *Runtime) messageChildLocked(id string) *codingChild {
	child := r.coordinator.children[id]
	if child == nil || child.closing || child.state != "running" || child.job == "" || child.assignment == nil || !child.assignment.accepting || r.actorAssignments[id] != child.assignment {
		return nil
	}
	return child
}

func (r *Runtime) routeMessageLocked(sender *codingChild, x tool.Execution, to string, a sendMessageArgs) (int64, *tool.Error) {
	from := agentid.Public(x.Actor)
	if from == to {
		return 0, tool.Fail("self_message", prompts.ChildMessageSelf)
	}
	body := map[string]any{"type": "child_message", "message": a.Message, "from": from, "sender_call_id": x.CallID}
	if sender != nil {
		body["from_turn_id"] = sender.turn
	}
	if to == "root" {
		if len(a.Message) > maxParentNotificationBytes {
			return 0, tool.Fail("message_too_large", fmt.Sprintf(prompts.ChildMessageTooLarge, maxParentNotificationBytes))
		}
		if sender.assignment.parentNotifications >= maxParentNotificationsPerAssignment {
			return 0, tool.Fail("notification_capacity", fmt.Sprintf(prompts.ChildMessageLimit, maxParentNotificationsPerAssignment))
		}
		body["job_id"] = sender.job
		id, err := r.Store.Append(r.Current(), "", "main", "status", "", false, map[string]any{"type": "runtime_event", "body": body})
		if err != nil {
			return 0, tool.Fail("storage", err.Error())
		}
		if err := r.enqueueMainNotificationLocked(id, noticeKind{}); err != nil {
			r.orderError = errors.Join(r.orderError, err)
			return 0, tool.Fail("storage", err.Error())
		}
		sender.assignment.parentNotifications++
		return id, nil
	}
	child := r.messageChildLocked(to)
	// Don't expose whether an isolated peer exists.
	if child == nil || sender != nil && (sender.independent || child.independent) {
		return 0, tool.Fail("assignment_inactive", prompts.ChildMessageInactive)
	}
	assignment := child.assignment
	remaining := assignment.queueTokenLimit - assignment.queuedTokens
	capacity := func() *tool.Error {
		return tool.Fail("message_queue_capacity", fmt.Sprintf(prompts.ChildMessageQueueCapacity, remaining, maxChildMessageQueueCount))
	}
	if len(assignment.queued) >= maxChildMessageQueueCount || len(a.Message) > 3*remaining {
		return 0, capacity()
	}
	body["child_id"], body["child_turn_id"], body["job_id"] = child.id, child.turn, child.job
	if len(a.JobReadGrants) != 0 {
		body["job_read_grants"] = a.JobReadGrants
	}
	content, _ := json.Marshal(body)
	message := llm.Message{Type: llm.TypeChildGuidance, Content: string(content)}
	tokens := noticeTokens(message)
	if tokens < 0 || tokens > remaining {
		return 0, capacity()
	}
	// Outgoing evidence belongs to the sender. Only admission records incoming
	// messages in the destination's history; cancelled queues must not leak
	// into that agent's later conversation exports.
	id, err := r.Store.Append(r.Current(), "", x.Actor, "status", "", false, body)
	if err != nil {
		return 0, tool.Fail("storage", err.Error())
	}
	message.EventSeq = id
	message.Content = eventContent(message.Content, id, 0)
	assignment.queued = append(assignment.queued, message)
	if len(a.JobReadGrants) != 0 {
		if assignment.queuedReadGrants == nil {
			assignment.queuedReadGrants = map[int64][]string{}
		}
		assignment.queuedReadGrants[id] = a.JobReadGrants
	}
	assignment.queuedTokens += tokens
	if sender == nil {
		assignment.inspection.appendSteer(a.Message)
	}
	r.signalActorLocked(child.id)
	return id, nil
}

// failMessagesLocked returns undelivered messages to their sending assignment,
// never a newer assignment of the same agent. Root takes over if the sender has
// finished or a pending failure report itself cannot be delivered. Holds orderMu.
func (r *Runtime) failMessagesLocked(actor string, assignment *childAssignment) error {
	var result error
	for _, message := range assignment.queued {
		var source struct {
			From    string `json:"from"`
			Turn    string `json:"from_turn_id"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(message.Content), &source); err != nil {
			result = errors.Join(result, err)
			continue
		}
		destination := "main"
		if sender := r.actorAssignments[source.From]; sender != nil && sender.accepting && sender.turn == source.Turn {
			destination = source.From
		}
		preview := utf8Prefix(source.Message, 256)
		body, _ := json.Marshal(map[string]any{
			"type": "message_undelivered", "from": source.From, "to": actor, "message_event_seq": message.EventSeq,
			"message_preview": strings.ReplaceAll(preview, "<", "&lt;"), "preview_truncated": len(preview) < len(source.Message),
		})
		result = errors.Join(result, r.queueActorNotificationLocked(destination, string(body)))
	}
	for node := assignment.runtimeNotices.first; node != nil; node = node.next {
		if !node.messageFailure {
			continue
		}
		// Transfer the same durable source: admission by root must acknowledge
		// the original failure, including through compaction recovery.
		result = errors.Join(result, r.enqueueMainNotificationLocked(node.seq, noticeKind{Type: "message_undelivered"}))
	}
	return result
}
