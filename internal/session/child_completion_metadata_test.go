package session

import (
	"encoding/json"
	"fmt"
	"testing"

	"ttc/internal/history"
	"ttc/internal/llm"
)

func TestFinishChildPersistsInspectableAssignmentMetadata(t *testing.T) {
	for _, easy := range []bool{false, true} {
		t.Run(fmt.Sprint(easy), func(t *testing.T) {
			r, _ := runtimeFixture(t, []llm.ScriptResponse{{Calls: []llm.ToolCall{finishCall("# Saved answer\n\n- first item")}}, {Calls: []llm.ToolCall{finishCall("new answer")}}})
			r.Emit = nil
			launch := func(action string, flag bool) map[string]any {
				t.Helper()
				args := fmt.Sprintf(`{"id":"sub:saved","action":%q,"assignment":"report","easy":%t,"independent":%t}`, action, flag, !flag)
				turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(args)}})
				result := waitChild(t, r, childInvocation(t, r, ids[0], args))
				requireChildLifecycle(t, result, "completed", "idle")
				if err := r.Store.FinishTurn(turn, "completed"); err != nil {
					t.Fatal(err)
				}
				return result
			}
			result := launch("new", easy)
			notice := pendingMainNotices(t, r)[0]
			entry, err := r.Store.Entry(notice.EventSeq)
			if err != nil {
				t.Fatal(err)
			}
			var finish history.ChildFinish
			if err := json.Unmarshal(entry.Content, &finish); err != nil || finish.Easy == nil || *finish.Easy != easy || finish.Independent == nil || *finish.Independent == easy || finish.Label != "" {
				t.Fatalf("completion lost assignment metadata: %+v, %v", finish, err)
			}
			if result["label"] != nil || result["persistent"] != nil {
				t.Fatal("obsolete attribution leaked", result)
			}
			id, err := r.Store.Append(r.Current(), "", "main", "message", "user", true, notice)
			if err != nil {
				t.Fatal(err)
			}
			launch("clear", !easy)
			answer, err := r.Store.ReadChildAnswer(t.Context(), id)
			if err != nil || answer.ResponseID != finish.ResultEntry || answer.ChildID != "sub:saved" || answer.Easy == nil || *answer.Easy != easy || answer.Independent == nil || *answer.Independent == easy {
				t.Fatalf("saved answer metadata changed after clear: %+v, %v", answer, err)
			}
		})
	}
}
