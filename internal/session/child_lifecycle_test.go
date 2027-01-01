package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"ttc/internal/historytest"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

func childInvocation(t *testing.T, r *Runtime, callID, arguments string) map[string]any {
	t.Helper()
	record := r.Tools.Invoke(t.Context(), tool.Execution{SessionID: r.Current(), Actor: "main", CallID: callID}, "subagent", []byte(arguments))
	var result map[string]any
	if err := json.Unmarshal(record.Result, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func requireChildLifecycle(t *testing.T, value any, status, state string) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(err)
	}
	if result["assignment_status"] != status || result["child_state"] != state || result["status"] != nil || result["state"] != nil {
		t.Fatalf("ambiguous child lifecycle: %s; want assignment=%s child=%s", encoded, status, state)
	}
}

// assignmentTestPreparation lets tests observe the previous preparation that
// reached the provider at estimate time, without depending on its native codec.
type assignmentTestPreparation struct {
	provider string
	sequence llm.NativeSequence
}

func (p *assignmentTestPreparation) Provider() string                   { return p.provider }
func (p *assignmentTestPreparation) NativeSequence() llm.NativeSequence { return p.sequence }

func estimateAssignmentTestPrefix(ctx context.Context, req llm.Request) (llm.InputEstimate, error) {
	estimate, err := llm.EstimateInput(ctx, req)
	if err != nil {
		return estimate, err
	}
	var prior llm.NativeSequence
	if req.Prefix != nil {
		prior = req.Prefix.NativeSequence()
	}
	sequence, err := llm.AppendNativeSequence(ctx, struct{}{}, "input", prior, nil)
	if err != nil {
		return llm.InputEstimate{Input: -1, Estimated: true}, err
	}
	estimate.Prepared = &assignmentTestPreparation{provider: req.Selection.Provider, sequence: sequence}
	return estimate, nil
}

func checkAssignmentTestPrefix(t *testing.T, req llm.Request, want llm.PreparedInput) {
	t.Helper()
	prepared, ok := req.Prepared.(*assignmentTestPreparation)
	var prior llm.NativeSequence
	if want != nil {
		prior = want.NativeSequence()
	}
	if !ok || !prepared.NativeSequence().Extends(prior) {
		t.Errorf("%s estimate did not use its expected prior preparation (type %T)", req.ConversationID, req.Prepared)
	}
}

func TestChildIdleFollowupRetainsContextAndDistinctAssignments(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	var conversations []string
	var prior llm.PreparedInput
	r.Provider = &childProvider{estimate: estimateAssignmentTestPrefix, stream: func(ctx context.Context, request llm.Request, emit func(llm.StreamEvent) error) error {
		checkAssignmentTestPrefix(t, request, prior)
		prior = request.Prepared
		conversations = append(conversations, request.ConversationID)
		if !strings.HasPrefix(request.ConversationID, "agent_") {
			t.Error("invalid provider identity", request.ConversationID)
		}
		var baseline map[string]any
		for _, m := range request.Messages {
			if m.Type == llm.TypeRuntimeContext {
				if err := json.Unmarshal([]byte(m.Content), &baseline); err != nil {
					return err
				}
			}
		}
		if baseline["your_id"] != "sub:research" || baseline["children"] != nil {
			t.Error("wrong child baseline", baseline)
		}
		if len(conversations) == 2 {
			messages, _ := json.Marshal(request.Messages)
			if !strings.Contains(string(messages), "First complete answer") {
				t.Error("resume lost isolated context")
			}
		}
		return emitFinish(emit, "First complete answer")
	}}
	const args = `{"id":"sub:research","action":"new","assignment":"first"}`
	turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(args)}})
	first := childInvocation(t, r, ids[0], args)
	requireChildLifecycle(t, waitChild(t, r, first), "completed", "idle")
	// Scheduler jobs and idle child contexts have distinct lifecycle fields.
	for _, tc := range []struct {
		args            string
		count           int
		includeChildren bool
	}{
		{`{"state":"all"}`, 1, true},
		{`{"kind":"subagent","state":"all"}`, 1, true},
		{`{"kind":"subagent"}`, 0, true},
		{`{"kind":"shell","state":"all"}`, 0, false},
	} {
		record := r.Tools.Invoke(t.Context(), tool.Execution{SessionID: r.Current(), Actor: "main"}, "job_list", []byte(tc.args))
		var got struct {
			Jobs     []map[string]any `json:"jobs"`
			Children []tool.ChildView `json:"children"`
		}
		if err := json.Unmarshal(record.Result, &got); err != nil || got.Jobs == nil || len(got.Jobs) != tc.count || len(got.Children) != tc.count || (got.Children != nil) != tc.includeChildren {
			t.Fatalf("job_list(%s): %s, %v", tc.args, record.Result, err)
		}
		if tc.count == 1 {
			if got.Jobs[0]["status"] != "completed" || got.Jobs[0]["assignment_status"] != nil {
				t.Fatal(got.Jobs)
			}
			requireChildLifecycle(t, got.Children[0], "completed", "idle")
		}
	}
	if _, err := r.StopChild(t.Context(), "main", "sub:research"); err == nil {
		t.Fatal("idle child accepted cancellation")
	}
	for _, rejected := range []string{args, `{"id":"sub:research","action":"resume","assignment":"follow","independent":false}`} {
		if result := childInvocation(t, r, ids[0], rejected); result["ok"] == true {
			t.Fatal("invalid reuse accepted", result)
		}
	}
	second := childInvocation(t, r, ids[0], `{"id":"sub:research","action":"resume","assignment":"follow"}`)
	requireChildLifecycle(t, waitChild(t, r, second), "completed", "idle")
	if second["child_id"] != "sub:research" || second["job_id"] == first["job_id"] || second["child_turn_id"] == first["child_turn_id"] {
		t.Fatal(first, second)
	}
	for _, assignment := range []map[string]any{first, second} {
		query, _ := json.Marshal(map[string]any{"job_ids": []any{assignment["job_id"]}})
		record := r.Tools.Invoke(t.Context(), tool.Execution{Actor: "main"}, "job_list", query)
		var listed struct {
			Jobs     []map[string]any `json:"jobs"`
			Children []tool.ChildView `json:"children"`
		}
		if err := json.Unmarshal(record.Result, &listed); err != nil || len(listed.Jobs) != 1 || listed.Jobs[0]["job_id"] != assignment["job_id"] {
			t.Fatal(string(record.Result), err)
		}
		if assignment["job_id"] == first["job_id"] {
			if len(listed.Children) != 0 {
				t.Fatal("old assignment selected current child", listed.Children)
			}
		} else if len(listed.Children) != 1 || listed.Children[0].JobID != second["job_id"] {
			t.Fatal("missing latest idle child", listed.Children)
		}
	}
	if len(conversations) != 2 || conversations[0] != conversations[1] {
		t.Fatal(conversations)
	}
	var finished int
	if err := historytest.DB(t, r.Store).QueryRow("SELECT count(*) FROM entries WHERE json_extract(content_json,'$.type')='child_turn_finished'").Scan(&finished); err != nil || finished != 2 {
		t.Fatal(finished, err)
	}
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
}

func TestChildClearReplacesConversationAndPreservesUnspecifiedFlags(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	seen := map[string]bool{}
	r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		if seen[req.ConversationID] {
			t.Error("clear reused conversation", req.ConversationID)
		}
		seen[req.ConversationID] = true
		messages, _ := json.Marshal(req.Messages)
		if strings.Contains(string(messages), "old private answer") {
			t.Error("clear leaked previous context")
		}
		return emitFinish(emit, "old private answer")
	}}
	for i, tc := range []struct {
		args              string
		easy, independent bool
	}{
		{`{"id":"sub:a","action":"new","assignment":"first","easy":true,"independent":true}`, true, true},
		{`{"id":"sub:a","action":"clear","assignment":"next"}`, true, true},
		{`{"id":"sub:a","action":"clear","assignment":"again","independent":false}`, true, false},
		{`{"id":"sub:a","action":"clear","assignment":"last","easy":false}`, false, false},
	} {
		turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "launch", Name: "subagent", Arguments: []byte(tc.args)}})
		launch := childInvocation(t, r, ids[0], tc.args)
		requireChildLifecycle(t, waitChild(t, r, launch), "completed", "idle")
		views := r.ChildViews("main")
		if launch["child_id"] != "sub:a" || launch["easy"] != tc.easy || launch["independent"] != tc.independent || len(views) != 1 || views[0].Easy != tc.easy || views[0].Independent != tc.independent || len(seen) != i+1 {
			t.Fatal(launch, views, seen)
		}
		if err := r.Store.FinishTurn(turn, "completed"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChildBusyFollowupAndCancellationNotifyOnce(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	started := make(chan struct{})
	r.Provider = &childProvider{stream: func(ctx context.Context, request llm.Request, emit func(llm.StreamEvent) error) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	const args = `{"id":"sub:research","action":"new","assignment":"first"}`
	turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(args)}})
	first := childInvocation(t, r, ids[0], args)
	requireChildLifecycle(t, first, "running", "running")
	receive(t, started)
	for _, action := range []string{"resume", "clear"} {
		result := childInvocation(t, r, ids[0], `{"id":"sub:research","assignment":"follow up","action":"`+action+`"}`)
		encoded, _ := json.Marshal(result)
		if result["ok"] == true || !strings.Contains(string(encoded), "child_busy") {
			t.Fatal(result)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stopped, err := r.StopChild(ctx, "main", "sub:research")
	if err != nil {
		t.Fatal(err)
	}
	requireChildLifecycle(t, stopped, "cancelled", "idle")
	requireChildLifecycle(t, waitChild(t, r, first), "cancelled", "idle")
	if len(pendingMainNotices(t, r)) != 1 || len(r.ChildViews("main")) != 1 {
		t.Fatal("cancellation lost context or duplicated notice")
	}
	if err := r.Store.FinishTurn(turn, "completed"); err != nil {
		t.Fatal(err)
	}
}

func TestChildFailureKeepsImmutableReplyAndAllowsResume(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	var conversation string
	r.Provider = &childProvider{stream: func(ctx context.Context, request llm.Request, emit func(llm.StreamEvent) error) error {
		if conversation != "" {
			if request.ConversationID != conversation {
				t.Error("failed assignment lost conversation")
			}
			return emitFinish(emit, "recovered")
		}
		conversation = request.ConversationID
		if err := emit(llm.StreamEvent{Kind: "text", Text: "Partial evidence"}); err != nil {
			return err
		}
		return errors.New("synthetic failure")
	}}
	const args = `{"id":"sub:research","action":"new","assignment":"first"}`
	_, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(args)}})
	result := waitChild(t, r, childInvocation(t, r, ids[0], args))
	requireChildLifecycle(t, result, "failed", "idle")
	resumed := waitChild(t, r, childInvocation(t, r, ids[0], `{"id":"sub:research","action":"resume","assignment":"continue"}`))
	requireChildLifecycle(t, resumed, "completed", "idle")
	entry, err := r.Store.Entry(int64(result["result_entry_id"].(float64)))
	if err != nil || !strings.Contains(string(entry.Content), "Partial evidence") {
		t.Fatal(entry, err)
	}
}
