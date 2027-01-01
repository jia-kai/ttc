package session

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"ttc/internal/historytest"
	"ttc/internal/llm"
	"ttc/internal/tool"
)

func TestSubagentRequiresActionAndAssignmentAndRejectsLegacyOptions(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	for _, args := range []string{
		`{"id":"sub:a","assignment":"audit"}`,
		`{"id":"sub:a","action":"new"}`,
		`{"id":"sub:a","action":"new","assignment":"  "}`,
		`{"id":"sub:a","action":"other","assignment":"audit"}`,
		`{"id":"sub:a","action":"new","assignment":"audit","persistent":true}`,
		`{"id":"sub:a","action":"new","assignment":"audit","background":false}`,
		`{"id":"sub:a","action":"new","assignment":"audit","label":"review"}`,
	} {
		record := r.Tools.Invoke(context.Background(), tool.Execution{SessionID: r.Current(), Actor: "main", CallID: "not-admitted"}, "subagent", []byte(args))
		if !strings.Contains(string(record.Result), "invalid_arguments") && !strings.Contains(string(record.Result), "invalid_input") {
			t.Fatalf("%s: %s", args, record.Result)
		}
		if len(r.ChildViews("main")) != 0 || len(r.JobMetadata()) != 0 {
			t.Fatal("invalid assignment created live state")
		}
	}
}

func TestSubagentEasySelection(t *testing.T) {
	for _, tc := range []struct {
		name             string
		configured, easy bool
		explicit         bool
	}{
		{"default", true, false, false}, {"false", true, false, true}, {"easy", true, true, true}, {"fallback", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			parent := r.CurrentSelection()
			easy := parent
			easy.Model.ID = "easy-model"
			easy.Variant = "easy-variant"
			if tc.configured {
				if err := r.RestoreEasyModel(easy); err != nil {
					t.Fatal(err)
				}
			}
			want := parent
			if tc.configured && tc.easy {
				want = easy
			}
			selections := make(chan llm.Selection, 4)
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				selections <- req.Selection
				return emitFinish(emit, "answer")
			}}
			args := map[string]any{"assignment": "first", "id": "sub:audit", "action": "new"}
			if tc.explicit {
				args["easy"] = tc.easy
			}
			encoded, _ := json.Marshal(args)
			seedRuntime(t, r, "Create a child")
			turn, err := r.Store.BeginTurn(r.Current(), "user", parent)
			if err != nil {
				t.Fatal(err)
			}
			admitted, _, err := r.admitMain(context.Background(), turn, parent)
			if err != nil {
				t.Fatal(err)
			}
			_, ids, err := r.Store.Assistant(r.Current(), turn, "main", admitted.RequestID, llm.Message{Type: llm.TypeAssistant, Calls: []llm.ToolCall{{ID: "create", Name: "subagent", Arguments: encoded}}})
			if err != nil {
				t.Fatal(err)
			}
			r.selection.Model.ID = "changed-parent"
			if err := r.RequestEasyModel(nil); err != nil {
				t.Fatal(err)
			}
			if !tc.configured {
				if err := r.RestoreEasyModel(easy); err != nil {
					t.Fatal(err)
				}
			}
			first := childInvocation(t, r, ids[0], string(encoded))
			requireChildLifecycle(t, waitChild(t, r, first), "completed", "idle")
			if (first["easy"] == true) != tc.easy || r.ChildViews("main")[0].Easy != tc.easy {
				t.Fatalf("creation lost easy attribution: %v", first)
			}
			job, err := r.jobs().View("main", first["job_id"].(string))
			if err != nil || job.Easy != tc.easy {
				t.Fatalf("job lost easy attribution: %+v, %v", job, err)
			}
			if got := receive(t, selections); !reflect.DeepEqual(got, want) {
				t.Fatalf("creation: got %+v want %+v", got, want)
			}
			var modelJSON string
			if err := historytest.DB(t, r.Store).QueryRow("SELECT model_json FROM model_requests WHERE actor_id=?", first["child_id"]).Scan(&modelJSON); err != nil {
				t.Fatal(err)
			}
			var recorded llm.Selection
			if err := json.Unmarshal([]byte(modelJSON), &recorded); err != nil || !reflect.DeepEqual(recorded, want) {
				t.Fatalf("recorded selection = %+v, want %+v: %v", recorded, want, err)
			}
			if err := r.Store.FinishTurn(turn, "completed"); err != nil {
				t.Fatal(err)
			}
			if err := r.RequestEasyModel(nil); err != nil {
				t.Fatal(err)
			}
			for _, flag := range []*bool{nil, new(bool), func() *bool { v := true; return &v }()} {
				args := map[string]any{"assignment": "follow", "id": first["child_id"], "action": "resume"}
				if flag != nil {
					args["easy"] = *flag
				}
				follow, _ := json.Marshal(args)
				turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "follow", Name: "subagent", Arguments: follow}})
				result := childInvocation(t, r, ids[0], string(follow))
				if flag != nil {
					if result["ok"] == true || result["job_id"] != nil {
						t.Fatal("resume accepted easy override", result)
					}
					if err := r.Store.FinishTurn(turn, "completed"); err != nil {
						t.Fatal(err)
					}
					continue
				}
				requireChildLifecycle(t, waitChild(t, r, result), "completed", "idle")
				if (result["easy"] == true) != tc.easy {
					t.Fatalf("follow-up lost frozen easy attribution: %v", result)
				}
				job, err := r.jobs().View("main", result["job_id"].(string))
				if err != nil || job.Easy != tc.easy {
					t.Fatalf("follow-up job lost easy attribution: %+v, %v", job, err)
				}
				if got := receive(t, selections); !reflect.DeepEqual(got, want) {
					t.Fatalf("follow-up: got %+v want %+v", got, want)
				}
				if err := r.Store.FinishTurn(turn, "completed"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestEasyModelSnapshotMatchesAdmissionAndSiblingCalls(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.Emit = nil
	seedRuntime(t, r, "Delegate")
	parent := r.CurrentSelection()
	easy := parent
	easy.Model.ID = "frozen-easy"
	if err := r.RestoreEasyModel(easy); err != nil {
		t.Fatal(err)
	}
	selections := make(chan llm.Selection, 2)
	r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
		selections <- req.Selection
		return emitFinish(emit, "done")
	}}
	turn, err := r.Store.BeginTurn(r.Current(), "user", parent)
	if err != nil {
		t.Fatal(err)
	}
	admitted, cm, err := r.admitMain(context.Background(), turn, parent)
	if err != nil {
		t.Fatal(err)
	}
	fields := runtimeFields(t, cm, "runtime_context")
	var announced easyModelContext
	if err := json.Unmarshal(fields["easy_model"], &announced); err != nil || !strings.Contains(announced.Model, "/frozen-easy/") {
		t.Fatalf("announcement: %s %v", cm.Content, err)
	}
	var calls []llm.ToolCall
	for _, id := range []string{"one", "two"} {
		calls = append(calls, llm.ToolCall{ID: id, Name: "subagent", Arguments: []byte(`{"assignment":"audit","id":"sub:` + id + `","action":"new","easy":true}`)})
	}
	_, ids, err := r.Store.Assistant(r.Current(), turn, "main", admitted.RequestID, llm.Message{Type: llm.TypeAssistant, Calls: calls})
	if err != nil {
		t.Fatal(err)
	}
	changed := easy
	changed.Model.ID = "later-easy"
	if err := r.RestoreEasyModel(changed); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		result := childInvocation(t, r, id, string(calls[i].Arguments))
		requireChildLifecycle(t, waitChild(t, r, result), "completed", "idle")
		if got := receive(t, selections); !reflect.DeepEqual(got, easy) {
			t.Fatalf("sibling selected %+v, want %+v", got, easy)
		}
	}
}
