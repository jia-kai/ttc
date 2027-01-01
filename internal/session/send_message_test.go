package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"ttc/internal/historytest"

	"ttc/internal/history"
	"ttc/internal/jobs"
	"ttc/internal/llm"
	"ttc/internal/prompts"
	"ttc/internal/tool"
)

func sendMessage(t *testing.T, registry *tool.Registry, actor string, args map[string]any) map[string]any {
	t.Helper()
	data, _ := json.Marshal(args)
	record := registry.Invoke(t.Context(), tool.Execution{Actor: actor, CallID: "call"}, "send_message", data)
	var result map[string]any
	if err := json.Unmarshal(record.Result, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func recipient(t *testing.T, result map[string]any, index int) map[string]any {
	t.Helper()
	rows, ok := result["recipients"].([]any)
	if !ok || index >= len(rows) {
		t.Fatal("missing recipient", result)
	}
	return rows[index].(map[string]any)
}

func sendRootMessage(t *testing.T, r *Runtime, to, body string) map[string]any {
	t.Helper()
	return recipient(t, sendMessage(t, r.Tools, "main", map[string]any{"to": []string{to}, "message": body}), 0)
}

func TestSendMessageRegistrationAndTargetValidation(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	steer, ok := r.Tools.Get("send_message")
	if !ok || steer.Definition().Description != prompts.ToolDescription("send_message") {
		t.Fatal("send_message not registered")
	}
	for _, name := range []string{"child_steer", "notify_parent", "child_message"} {
		if _, ok := r.Tools.Get(name); ok {
			t.Fatal("obsolete tool", name)
		}
	}
	for _, args := range []string{
		`{"message":"guidance"}`,
		`{"to":[],"message":"guidance"}`,
		`{"to":["sub:a","sub:a"],"message":"guidance"}`,
		`{"to":["sub:a"],"message":" "}`,
		`{"to":["sub:a"],"message":"hi","from":"root"}`,
	} {
		if _, err := steer.DecodeCall(1, []byte(args)); err == nil {
			t.Error("accepted", args)
		}
	}
}

func TestSendMessageFIFOContinueSameAssignment(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	started, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		n := requests.Add(1)
		if n == 1 {
			close(started)
			<-release
			// The provider may reuse this exact input for internal retries.
			// Parent sends must not mutate an already admitted request.
			for _, message := range req.Messages {
				if strings.Contains(message.Content, `"type":"child_message"`) {
					t.Error("queued guidance mutated a frozen request")
				}
			}
		} else {
			var got []string
			for _, m := range req.Messages {
				if m.EventSeq != 0 && strings.Contains(m.Content, `"type":"child_message"`) {
					got = append(got, m.Content)
					projected, err := m.ModelContent()
					if err != nil {
						t.Fatal(err)
					}
					var guidance struct {
						Message string `json:"message"`
					}
					if err := json.Unmarshal([]byte(m.Content), &guidance); err != nil {
						t.Fatal(err)
					}
					if m.Role() != "user" || projected != "<root_message>\n"+guidance.Message+"\n</root_message>" {
						t.Fatal("child did not receive concise steering", projected)
					}
				}
			}
			if len(got) != 2 || !strings.Contains(got[0], `"message":"first"`) || !strings.Contains(got[1], `"message":"second"`) {
				t.Errorf("queued messages not FIFO: %v", got)
			}
		}
		return emitFinish(emit, "answer")
	}}
	_, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(`{"id":"sub:research","action":"new","assignment":"task"}`)}})
	first := childInvocation(t, r, ids[0], `{"id":"sub:research","action":"new","assignment":"task"}`)
	receive(t, started)
	for _, text := range []string{"first", "second"} {
		result := sendRootMessage(t, r, "sub:research", text)
		if result["state"] != "queued" {
			t.Fatal(result)
		}
	}
	close(release)
	if _, err := r.jobs().Wait(context.Background(), "main", first["job_id"].(string), nil); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatal(requests.Load())
	}
	var delivered, childRows int
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE json_extract(content_json,'$.type')='child_message' AND delivered_request_id IS NOT NULL`).Scan(&delivered); err != nil || delivered != 2 {
		t.Fatal(delivered, err)
	}
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE actor_id=? AND kind='message' AND json_extract(content_json,'$.event_seq') IS NOT NULL`, first["child_id"]).Scan(&childRows); err != nil || childRows != 2 {
		t.Fatal(childRows, err)
	}
	if result := sendRootMessage(t, r, "sub:research", "too late"); result["state"] != "failed" {
		t.Fatal(result)
	}
}

func TestSendMessageCancellationReportsUndelivered(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	started := make(chan struct{})
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	_, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(`{"id":"sub:research","action":"new","assignment":"task"}`)}})
	first := childInvocation(t, r, ids[0], `{"id":"sub:research","action":"new","assignment":"task"}`)
	receive(t, started)
	result := sendRootMessage(t, r, "sub:research", "original evidence")
	if result["state"] != "queued" {
		t.Fatal(result)
	}
	if _, err := r.StopChild(context.Background(), "main", first["child_id"].(string)); err != nil {
		t.Fatal(err)
	}
	var undelivered int
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE json_extract(content_json,'$.body.type')='message_undelivered'`).Scan(&undelivered); err != nil || undelivered != 1 {
		t.Fatal(undelivered, err)
	}
	var acknowledged int
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE json_extract(content_json,'$.type')='child_message' AND delivered_request_id IS NOT NULL`).Scan(&acknowledged); err != nil || acknowledged != 0 {
		t.Fatal(acknowledged, err)
	}
}

func TestSendMessageWaitsForForegroundBatch(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	started, release := make(chan struct{}), make(chan struct{})
	tool.Register(r.Tools, "child_block", "test block", nil, nil, func(a struct{}) error { return nil }, func(ctx context.Context, x tool.Execution, a struct{}) (any, error) {
		close(started)
		<-release
		return map[string]bool{"settled": true}, nil
	})
	var requests atomic.Int32
	r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		if requests.Add(1) == 1 {
			return emit(llm.StreamEvent{Kind: "call", Call: &llm.ToolCall{ID: "block", Name: "child_block", Arguments: []byte(`{}`)}})
		}
		toolIndex, noticeIndex := -1, -1
		for i, message := range req.Messages {
			if message.Type == llm.TypeToolResult && message.CallID == "block" {
				toolIndex = i
			}
			if strings.Contains(message.Content, `"type":"child_message"`) {
				noticeIndex = i
			}
		}
		if toolIndex < 0 || noticeIndex <= toolIndex {
			t.Errorf("unsafe message order: tool=%d notice=%d", toolIndex, noticeIndex)
		}
		return emitFinish(emit, "done")
	}}
	_, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(`{"id":"sub:research","action":"new","assignment":"task"}`)}})
	first := childInvocation(t, r, ids[0], `{"id":"sub:research","action":"new","assignment":"task"}`)
	receive(t, started)
	result := sendRootMessage(t, r, "sub:research", "after tools")
	if result["state"] != "queued" {
		t.Fatal(result)
	}
	if requests.Load() != 1 {
		t.Fatal("request admitted before tools settled")
	}
	close(release)
	if _, err := r.jobs().Wait(context.Background(), "main", first["job_id"].(string), nil); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatal(requests.Load())
	}
}

func TestSendMessageQueuedDuringCompaction(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		name := "fits"
		if oversized {
			name = "oversized"
		}
		t.Run(name, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			tool.Register(r.Tools, "child_noop", "test noop", nil, nil, func(a struct{}) error { return nil }, func(ctx context.Context, x tool.Execution, a struct{}) (any, error) {
				return map[string]bool{"settled": true}, nil
			})
			compactionBudget(t, r)
			// Allow the first cycle to be consumed before compaction; fresh
			// results cannot be summarized just to manufacture older work.
			r.selection.Model.Budget.ContextLimit += 6000
			started, release := make(chan struct{}), make(chan struct{})
			var coding, summaries atomic.Int32
			var prior llm.PreparedInput
			r.Provider = &childProvider{estimate: estimateAssignmentTestPrefix, stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				if req.NoTools {
					summaries.Add(1)
					close(started)
					<-release
					return emit(llm.StreamEvent{Kind: "text", Text: "Concise child handoff."})
				}
				if n := coding.Add(1); n <= 2 {
					checkAssignmentTestPrefix(t, req, prior)
					prior = req.Prepared
					if err := emit(llm.StreamEvent{Kind: "text", Text: strings.Repeat("Old child research notes. ", 700)}); err != nil {
						return err
					}
					return emit(llm.StreamEvent{Kind: "call", Call: &llm.ToolCall{ID: fmt.Sprintf("noop-%d", n), Name: "child_noop", Arguments: []byte(`{}`)}})
				}
				checkAssignmentTestPrefix(t, req, nil) // Child compaction explicitly rebuilt the prefix.
				count := 0
				for _, message := range req.Messages {
					if strings.Contains(message.Content, `"type":"child_message"`) {
						count++
						if !message.Type.IsRuntime() || message.InputSource != "" {
							t.Error("parent guidance became a retained human prompt")
						}
					}
				}
				want := 1
				if oversized {
					want = 0
				}
				if count != want {
					t.Errorf("queued guidance count = %d", count)
				}
				return emitFinish(emit, "done")
			}}
			_, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(`{"id":"sub:research","action":"new","assignment":"task"}`)}})
			first := childInvocation(t, r, ids[0], `{"id":"sub:research","action":"new","assignment":"task"}`)
			receive(t, started)
			text := "guidance arriving while summarizing"
			if oversized {
				text = strings.Repeat("large parent instruction ", 5000)
			}
			result := sendRootMessage(t, r, "sub:research", text)
			if oversized {
				if result["ok"] == true || !strings.Contains(fmt.Sprint(result), "message_queue_capacity") {
					t.Fatal(result)
				}
			} else if result["state"] != "queued" {
				t.Fatal(result)
			}
			close(release)
			view, err := r.jobs().Wait(context.Background(), "main", first["job_id"].(string), nil)
			if err != nil {
				t.Fatal(err)
			}
			if summaries.Load() != 1 {
				t.Fatal("repeated compaction", summaries.Load())
			}
			var delivered int
			if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE json_extract(content_json,'$.type')='child_message' AND delivered_request_id IS NOT NULL`).Scan(&delivered); err != nil {
				t.Fatal(err)
			}
			if oversized {
				if coding.Load() != 3 || delivered != 0 || view.Status != "completed" {
					t.Fatal(coding.Load(), delivered, view)
				}
				var undelivered int
				if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE json_extract(content_json,'$.body.type')='message_undelivered'`).Scan(&undelivered); err != nil || undelivered != 0 {
					t.Fatal(undelivered, err)
				}
			} else if coding.Load() != 3 || delivered != 1 || view.Status != "completed" {
				t.Fatal(coding.Load(), delivered, view)
			}
		})
	}
}

func TestMessageAdmissionFailurePreservesQueueAndGrants(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	seedRuntime(t, r, "parent")
	grant, err := startTaskID(r.jobs(), "main", jobs.TaskOptions{Kind: "fixture"}, func(context.Context, io.Writer, io.Writer) (jobs.TaskResult, error) { return jobs.TaskResult{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	actor := "sub:report_failure"
	turn, err := r.Store.BeginChildTurn(r.Current(), actor, r.selection)
	if err != nil {
		t.Fatal(err)
	}
	assignment := &childAssignment{accepting: true, turn: turn, job: "job_fixture", queueTokenLimit: 1024}
	child := &codingChild{id: actor, turn: turn, job: assignment.job, assignment: assignment, state: "running", selection: r.selection}
	r.coordinator.children[actor] = child
	r.actorAssignments[child.id] = assignment
	invalid := sendMessage(t, r.Tools, "main", map[string]any{"to": []string{actor}, "message": "invalid", "job_read_grants": []string{grant, "missing"}})
	if invalid["ok"] == true || len(assignment.queued) != 0 {
		t.Fatal("invalid mixed grant was queued", invalid)
	}
	maxIDs := make([]string, maxJobReadGrants)
	for i := range maxIDs {
		maxIDs[i] = grant
	}
	oversized := append(append([]string(nil), maxIDs...), grant)
	invalid = sendMessage(t, r.Tools, "main", map[string]any{"to": []string{actor}, "message": "invalid", "job_read_grants": oversized})
	if invalid["ok"] == true || !strings.Contains(fmt.Sprint(invalid), "at most 128 IDs") || len(assignment.queued) != 0 {
		t.Fatal("oversized grant was queued", invalid)
	}
	result := recipient(t, sendMessage(t, r.Tools, "main", map[string]any{"to": []string{actor}, "message": "immutable parent evidence", "job_read_grants": maxIDs}), 0)
	if result["state"] != "queued" {
		t.Fatal(result)
	}
	if !strings.Contains(assignment.queued[0].Content, grant) || strings.Contains(assignment.queued[0].Content, "job_read_grant_notice") {
		t.Fatal("steering must identify grants without redundant prose", assignment.queued[0].Content)
	}
	projected, err := assignment.queued[0].ModelContent()
	const prefix = "<root_message>\nimmutable parent evidence\n</root_message>\n\n"
	if err != nil || !strings.HasPrefix(projected, prefix) {
		t.Fatal("steering text was not preserved before grant data", projected, err)
	}
	var notice struct {
		Type   string   `yaml:"type"`
		JobIDs []string `yaml:"job_ids"`
	}
	decodeSessionModelData(t, strings.TrimPrefix(projected, prefix), "runtime_notification", &notice)
	if notice.Type != "job_read_grants" || !reflect.DeepEqual(notice.JobIDs, []string{grant}) {
		t.Fatal("steering grant notice changed granted capabilities", notice)
	}
	queuedTokens := assignment.queuedTokens
	tools := r.codingChildTools(actor)
	task := childTask{actor: actor, turn: turn, input: childModelInput(actor, r.selection, tools, nil, false), tools: tools, child: child, assignment: assignment}
	task.input.ConversationID = actor
	input := []llm.Message{{Type: llm.TypeUserInput, Content: "task", InputSource: "task"}}
	var before int
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM model_requests WHERE actor_id=?`, actor).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := historytest.DB(t, r.Store).Exec(`CREATE TRIGGER reject_message_admission BEFORE INSERT ON model_requests
BEGIN SELECT RAISE(ABORT,'injected admission failure'); END`); err != nil {
		t.Fatal(err)
	}
	admitted, cursor, err := r.admitChild(context.Background(), task, input, contextCursor{}, llm.LivePrefix{})
	if err == nil || !strings.Contains(err.Error(), "injected admission failure") || admitted.RequestID != 0 || !reflect.DeepEqual(cursor, contextCursor{}) {
		t.Fatal(admitted, cursor, err)
	}
	if len(assignment.queued) != 1 || assignment.queuedTokens != queuedTokens || len(pendingMainNotices(t, r)) != 0 {
		t.Fatal("failed admission consumed or published queue")
	}
	if _, err := r.jobs().Read(context.Background(), actor, grant, jobs.ReadOptions{Limit: 100}); err == nil {
		t.Fatal("failed admission granted access")
	}
	var after, delivered, messages int
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM model_requests WHERE actor_id=?`, actor).Scan(&after); err != nil || after != before {
		t.Fatal(before, after, err)
	}
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE json_extract(content_json,'$.type')='child_message' AND delivered_request_id IS NOT NULL`).Scan(&delivered); err != nil || delivered != 0 {
		t.Fatal(delivered, err)
	}
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE actor_id=? AND kind='message'`, actor).Scan(&messages); err != nil || messages != 0 {
		t.Fatal(messages, err)
	}
	if _, err := historytest.DB(t, r.Store).Exec(`DROP TRIGGER reject_message_admission`); err != nil {
		t.Fatal(err)
	}
	admitted, _, err = r.admitChild(context.Background(), task, input, contextCursor{}, llm.LivePrefix{})
	if err != nil || admitted.RequestID == 0 || len(pendingMainNotices(t, r)) != 0 || len(assignment.queued) != 0 || assignment.queuedTokens != 0 {
		t.Fatal(admitted, err)
	}
	if _, err := r.jobs().Read(context.Background(), actor, grant, jobs.ReadOptions{Limit: 100}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(admitted.Messages[len(admitted.Messages)-1].Content, grant) {
		found := false
		for _, m := range admitted.Messages {
			if strings.Contains(m.Content, grant) {
				found = true
			}
		}
		if !found {
			t.Fatal("grant missing from delivered guidance")
		}
	}
	if err := r.Store.FinishRequest(admitted.RequestID, history.RequestCompletion{Status: "completed"}); err != nil {
		t.Fatal(err)
	}
}

func TestSendMessageCumulativeQueueCapacity(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	seedRuntime(t, r, "parent")
	assignment := &childAssignment{accepting: true, turn: "turn_fixture", job: "job_fixture", queueTokenLimit: 150}
	child := &codingChild{id: "sub:capacity", turn: assignment.turn, job: assignment.job, assignment: assignment, state: "running", selection: r.selection}
	r.coordinator.children[child.id] = child
	r.actorAssignments[child.id] = assignment
	first := sendRootMessage(t, r, child.id, strings.Repeat("a", 180))
	if first["state"] != "queued" {
		t.Fatal(first)
	}
	tokens := assignment.queuedTokens
	second := sendRootMessage(t, r, child.id, strings.Repeat("b", 180))
	if second["ok"] == true || !strings.Contains(fmt.Sprint(second), "message_queue_capacity") || len(assignment.queued) != 1 || assignment.queuedTokens != tokens {
		t.Fatal(second, assignment)
	}
	var evidence int
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM entries WHERE json_extract(content_json,'$.type')='child_message'`).Scan(&evidence); err != nil || evidence != 1 {
		t.Fatal(evidence, err)
	}
}
