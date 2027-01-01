package session

import (
	"encoding/json"
	"testing"

	"ttc/internal/tool"
)

func TestSessionToolProjectionPolicies(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	for _, tc := range []struct {
		name, exact, want string
	}{
		{"await", `{"ok":true,"wait_time_seconds":0.30}`, "wait_time_seconds: 0.30"},
		{"await", `{"ok":false,"wait_time_seconds":0.30,"error":{"code":"cancelled","message":"context canceled"}}`,
			"ok: false\ncode: cancelled\nmessage: context canceled\nwait_time_seconds: 0.30"},
		{"question", `{"ok":true,"answers":[{"id":"color","values":["red"],"source":"option"},{"id":"details","values":[" first\nsecond "],"source":"custom"}]}`,
			`answers: [{"id":"color","values":["red"],"source":"option"},{"id":"details","values":[" first\nsecond "],"source":"custom"}]`},
		{"subagent", `{"ok":true,"child_id":"sub:a","child_turn_id":"turn_a","job_id":"j-1","assignment_status":"running","child_state":"running","easy":true,"independent":false}`,
			"child_id: sub:a\nchild_turn_id: turn_a\njob_id: j-1\nassignment_status: running\nchild_state: running\neasy: true\nindependent: false"},
		{"send_message", `{"ok":true,"recipients":[{"to":"sub:a","state":"queued","message_event_seq":7}]}`, `recipients: [{"to":"sub:a","state":"queued","message_event_seq":7}]`},
		{"conversation_export", `{"ok":true,"path":"/scratch/output.jsonl","bytes":0,"format":"jsonl","scope":"before_compaction","actor":"main","source_session":"s1","source_tip":12}`,
			"path: /scratch/output.jsonl\nbytes: 0\nformat: jsonl\nscope: before_compaction\nactor: main\nsource_session: s1\nsource_tip: 12"},
		{"wakeup_schedule", `{"ok":true,"wakeup_id":"wake_a","name":"check","next_at":"2026-01-01T00:00:00Z","repeat_seconds":0,"status":"scheduled"}`,
			"wakeup_id: wake_a\nname: check\nstatus: scheduled\nnext_at: 2026-01-01T00:00:00Z\nrepeat_seconds: 0"},
		{"wakeup_list", `{"ok":true,"wakeups":[]}`, "wakeups: []"},
		{"wakeup_list", `{"ok":true,"wakeups":[{"wakeup_id":"wake_a","name":"check","status":"scheduled","next_at":"2026-01-01T00:00:00Z","repeat_seconds":60,"fired_count":0},{"wakeup_id":"wake_b","name":"report","status":"failed","fired_count":1,"last_result":"failed","message":"report\nback","startup_notes":"private inspection detail"}]}`,
			"wakeups:\n- wakeup_id: wake_a\n  name: check\n  status: scheduled\n  next_at: 2026-01-01T00:00:00Z\n  repeat_seconds: 60\n  fired_count: 0\n- wakeup_id: wake_b\n  name: report\n  status: failed\n  fired_count: 1\n  last_result: failed\n  message: \"report\\nback\""},
		{"wakeup_update", `{"ok":true,"wakeup_id":"wake_a","name":"check","next_at":"2026-01-01T00:00:00Z","repeat_seconds":0,"fired_count":1,"message":"check again","status":"scheduled"}`,
			"wakeup_id: wake_a\nname: check\nstatus: scheduled\nnext_at: 2026-01-01T00:00:00Z\nrepeat_seconds: 0\nfired_count: 1\nmessage: check again"},
		{"wakeup_cancel", `{"ok":true,"wakeup_id":"wake_a","status":"cancelled"}`, "wakeup_id: wake_a\nstatus: cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := tool.Record{Name: tc.name, Result: json.RawMessage(tc.exact)}
			r.Tools.ProjectRecord(&record)
			if got := record.ProjectedText(); got != tc.want {
				t.Fatalf("projection\n got: %q\nwant: %q", got, tc.want)
			}
			if string(record.Result) != tc.exact {
				t.Fatal("projection changed the execution record", record.Result)
			}
		})
	}
}
