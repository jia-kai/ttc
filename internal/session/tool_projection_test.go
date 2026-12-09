package session

import (
	"encoding/json"
	"testing"

	"ttc/internal/tool"
)

func TestSessionToolProjectionPolicies(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	childTools := r.Tools.Filter(func(string) bool { return false })
	r.addNotifyParentTool(childTools, "main/child_fixture")
	const queued = `{"ok":true,"state":"queued","delivered":false,"message_event_seq":7,"job_id":"job_a","child_id":"child_a","child_turn_id":"turn_a"}`
	const queuedText = "state: queued\ndelivered: false\nmessage_event_seq: 7\nchild_id: child_a\nchild_turn_id: turn_a\njob_id: job_a"
	for _, tc := range []struct {
		name, exact, want string
	}{
		{"await", `{"ok":true,"wait_time_seconds":0.30}`, "wait_time_seconds: 0.30"},
		{"await", `{"ok":false,"wait_time_seconds":0.30,"error":{"code":"cancelled","message":"context canceled"}}`,
			"ok: false\ncode: cancelled\nmessage: context canceled\nwait_time_seconds: 0.30"},
		{"image_show", `{"ok":true,"path":"plot.png","image_id":"image_a","width":16,"height":24,"click_pending":true,"snapshot":"/private/image","actor":"main"}`,
			"image_id: image_a\npath: plot.png\nwidth: 16\nheight: 24\nclick_pending: true"},
		{"question", `{"ok":true,"answers":[{"id":"color","values":["red"],"source":"option"},{"id":"details","values":[" first\nsecond "],"source":"custom"}]}`,
			`answers: [{"id":"color","values":["red"],"source":"option"},{"id":"details","values":[" first\nsecond "],"source":"custom"}]`},
		{"subagent", `{"ok":true,"child_id":"child_a","child_turn_id":"turn_a","job_id":"job_a","assignment_status":"running","child_state":"running","persistent":true,"label":"audit","kind":"subagent","easy":true,"owner_actor_id":"owner_a","started_at":"clock","stdout":"preview","stdout_selection":{},"truncated":true}`,
			"child_id: child_a\nchild_turn_id: turn_a\njob_id: job_a\nlabel: audit\nassignment_status: running\nchild_state: running\npersistent: true"},
		{"subagent", `{"ok":true,"child_id":"child_a","child_turn_id":"turn_a","job_id":"job_a","assignment_status":"failed","child_state":"closed","persistent":true,"result_entry_id":0,"tracked_file_count":2,"answer":"partial\ntext","answer_truncated":true,"error":"failed cause","warning":"partial work","transcript_path":"trace.md","transcript_jsonl_path":"trace.jsonl","finish_event_seq":15,"finished_at":"clock"}`,
			"child_id: child_a\nchild_turn_id: turn_a\njob_id: job_a\nassignment_status: failed\nchild_state: closed\npersistent: true\nresult_entry_id: 0\ntracked_file_count: 2\nanswer_truncated: true\nwarning: partial work\ntranscript_path: trace.md\ntranscript_jsonl_path: trace.jsonl\nerror: failed cause\nanswer:\npartial\ntext"},
		{"subagent", `{"ok":true,"assignment_status":"failed","child_state":"closed","transcript_export_error":"disk full","answer":""}`,
			"assignment_status: failed\nchild_state: closed\ntranscript_export_error: disk full\nanswer:\n"},
		{"child_steer", queued, queuedText},
		{"notify_parent", queued, queuedText},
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
			registry := r.Tools
			if tc.name == "notify_parent" {
				registry = childTools
			}
			record := tool.Record{Name: tc.name, Result: json.RawMessage(tc.exact)}
			registry.ProjectRecord(&record)
			if got := record.ProjectedText(); got != tc.want {
				t.Fatalf("projection\n got: %q\nwant: %q", got, tc.want)
			}
			if string(record.Result) != tc.exact {
				t.Fatal("projection changed the execution record", record.Result)
			}
		})
	}
}
