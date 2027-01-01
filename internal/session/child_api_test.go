package session

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"ttc/internal/history"
	"ttc/internal/llm"
)

func childAPIObject(t *testing.T, value any) map[string]json.RawMessage {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(body, &object); err != nil {
		t.Fatal(err)
	}
	return object
}

func requireNoChildDiagnostics(t *testing.T, value any) map[string]json.RawMessage {
	t.Helper()
	object := childAPIObject(t, value)
	for _, key := range []string{"stderr", "stderr_selection"} {
		if object[key] != nil {
			t.Fatalf("child diagnostics leaked through %s: %s", key, object[key])
		}
	}
	body, _ := json.Marshal(object)
	if strings.Contains(string(body), "PRIVATE_STDERR_SENTINEL") {
		t.Fatalf("child diagnostics leaked: %s", body)
	}
	return object
}

func TestChildCompletionStorageAndAPIContractsAreSeparate(t *testing.T) {
	const largeID int64 = 9007199254740993
	for _, state := range []string{"idle", "closed", "unknown"} {
		t.Run(state, func(t *testing.T) {
			record := history.ChildFinish{
				Type: "child_turn_finished", ChildID: "sub:test", TurnID: "turn", JobID: "job",
				Outcome: "completed", ContextState: state,
				ResultEntry: largeID, Answer: "Observed evidence", Truncated: true,
				Error: "cause", Warning: "warning", TranscriptPath: "transcript.md",
				TranscriptJSONLPath: "transcript.md.jsonl", TranscriptExportError: "export failure",
			}
			stored := childAPIObject(t, record)
			if stored["outcome"] == nil || stored["context_state"] == nil || stored["assignment_status"] != nil || stored["child_state"] != nil {
				t.Fatal("storage inherited the API contract", stored)
			}
			// Storage extensions stay durable data; they are not implicitly public.
			stored["private_extension"] = json.RawMessage(`{"precise":9007199254740993}`)
			stored["stderr"] = json.RawMessage(`"PRIVATE_STDERR_SENTINEL"`)
			stored["stderr_selection"] = json.RawMessage(`{"cleaning_error":"PRIVATE_STDERR_SENTINEL"}`)
			body, err := json.Marshal(stored)
			if err != nil {
				t.Fatal(err)
			}
			message, err := notificationDeliveryMessage(history.NotificationDelivery{Source: history.NotificationSourceRef{EventSeq: largeID + 2, RecoveredFrom: largeID + 1}, Body: body})
			if err != nil {
				t.Fatal(err)
			}
			if message.Type != llm.TypeRuntimeNotification || message.EventSeq != largeID+2 {
				t.Fatal("notification identity lost", message)
			}
			var recovered map[string]json.RawMessage
			if err := json.Unmarshal([]byte(message.Content), &recovered); err != nil {
				t.Fatal(err)
			}
			if string(recovered["event_seq"]) != strconv.FormatInt(largeID+2, 10) || string(recovered["recovered_from_event_seq"]) != strconv.FormatInt(largeID+1, 10) || string(recovered["result_entry_id"]) != strconv.FormatInt(largeID, 10) {
				t.Fatal("routing or result identity lost precision", message.Content)
			}
			delete(recovered, "event_seq")
			delete(recovered, "recovered_from_event_seq")
			live := requireNoChildDiagnostics(t, childCompletionNotification(record))
			for _, key := range []string{"answer", "answer_truncated", "error", "warning", "transcript_path", "transcript_jsonl_path", "transcript_export_error"} {
				if live[key] == nil {
					t.Fatalf("lost completion evidence %s: %v", key, live)
				}
			}
			requireNoChildDiagnostics(t, recovered)
			if !reflect.DeepEqual(live, recovered) {
				t.Fatal("live/recovered completion projections differ", live, recovered)
			}
			if live["outcome"] != nil || live["context_state"] != nil || live["private_extension"] != nil || live["status"] != nil {
				t.Fatal("storage fields leaked into API", live)
			}
			if state == "unknown" {
				if live["child_state"] != nil {
					t.Fatal("unknown historical state invented", live)
				}
			} else if string(live["child_state"]) != strconv.Quote(state) {
				t.Fatal("observed completion state lost", live)
			}
		})
	}
}

func TestChildToolResultUsesExplicitExecutionFields(t *testing.T) {
	r, _ := runtimeFixture(t, []llm.ScriptResponse{{Calls: []llm.ToolCall{finishCall("done")}}})
	const args = `{"id":"sub:audit","action":"new","assignment":"audit","independent":true}`
	_, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "spawn", Name: "subagent", Arguments: []byte(args)}})
	launch := childInvocation(t, r, ids[0], args)
	completion := waitChild(t, r, launch)
	requireNoChildDiagnostics(t, launch)
	for _, key := range []string{"answer", "result_entry_id", "finish_event_seq", "error", "warning", "stdout", "transcript_path", "outcome", "context_state", "status", "persistent", "background", "label", "record_dir", "stdout_selection", "wake_on_exit"} {
		if launch[key] != nil {
			t.Fatalf("launch leaked %s: %v", key, launch[key])
		}
	}
	if launch["easy"] != false || launch["independent"] != true || completion["answer"] != "done" {
		t.Fatal(launch, completion)
	}
}

func TestRecoveredNonChildNotificationPreservesBodyAndPrecision(t *testing.T) {
	const original = `{"type":"job_exit","job_id":"job","detail":{"exact":9007199254740993},"event_seq":1,"recovered_from_event_seq":{"stale":2}}`
	body := json.RawMessage(original)
	message, err := notificationDeliveryMessage(history.NotificationDelivery{Source: history.NotificationSourceRef{EventSeq: 9, RecoveredFrom: 8}, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	var actual map[string]json.RawMessage
	if err := json.Unmarshal([]byte(message.Content), &actual); err != nil {
		t.Fatal(err)
	}
	if string(actual["event_seq"]) != "9" || string(actual["recovered_from_event_seq"]) != "8" || string(actual["detail"]) != `{"exact":9007199254740993}` || string(body) != original {
		t.Fatal("non-child body changed or used untrusted routing", message.Content)
	}
	if _, err := notificationDeliveryMessage(history.NotificationDelivery{Source: history.NotificationSourceRef{EventSeq: 9}, Body: json.RawMessage(`{`)}); err == nil {
		t.Fatal("invalid recovered JSON accepted")
	}
}

func TestChildNoticeOmissionPathsPreserveDeliveryMetadata(t *testing.T) {
	const preciseID int64 = 9007199254740993
	for _, path := range []struct {
		name        string
		answerBytes int
		sqlOmitted  bool
	}{
		{"formatted_prefix", 6144, false},
		{"historical_source_prefix", 8192, true},
	} {
		for _, recovered := range []bool{false, true} {
			t.Run(path.name+"/recovered="+strconv.FormatBool(recovered), func(t *testing.T) {
				r, _ := runtimeFixture(t, nil)
				seedRuntime(t, r, "Observe bounded completion")
				finish := history.ChildFinish{
					Type: "child_turn_finished", ChildID: "sub:bounded", TurnID: "child_turn", JobID: "child_job",
					Outcome: "failed", ContextState: "idle",
					ResultEntry: preciseID, Answer: strings.Repeat("x", path.answerBytes),
					Warning: "source-only warning", TranscriptPath: "source-only transcript",
				}
				var source any = finish
				var provenance int64
				actor := finish.ChildID
				if recovered {
					provenance, actor = preciseID+1, "main"
					source = map[string]any{"type": "runtime_event", "body": finish, "recovered_from_event_seq": provenance}
				}
				seq, err := r.Store.Append(r.Current(), "", actor, "status", "", false, source)
				if err != nil {
					t.Fatal(err)
				}
				delivery, err := r.Store.ReadNotificationDelivery(seq, maxRuntimeNoticeBytes)
				if err != nil || (len(delivery.TruncatedFields) != 0) != path.sqlOmitted {
					t.Fatal("fixture did not exercise the intended omission path", delivery.TruncatedFields, err)
				}
				message, err := r.projectRuntimeNotice(seq, maxRuntimeNoticeBytes)
				if err != nil {
					t.Fatal(err)
				}
				var actual map[string]json.RawMessage
				if err := json.Unmarshal([]byte(message.Content), &actual); err != nil {
					t.Fatal(err)
				}
				want := map[string]string{
					"type": `"child_turn_finished"`, "child_id": `"sub:bounded"`,
					"child_turn_id": `"child_turn"`, "job_id": `"child_job"`,
					"assignment_status": `"failed"`, "child_state": `"idle"`,
					"result_entry_id": strconv.FormatInt(preciseID, 10), "event_seq": strconv.FormatInt(seq, 10),
					"output_omitted": "true",
				}
				if recovered {
					want["recovered_from_event_seq"] = strconv.FormatInt(provenance, 10)
				}
				for key, value := range want {
					if string(actual[key]) != value {
						t.Fatalf("%s=%s want=%s in %s", key, actual[key], value, message.Content)
					}
				}
				prefix := noticeString(t, actual, "answer")
				if prefix == "" || !strings.HasPrefix(finish.Answer, prefix) || len(prefix) >= len(finish.Answer) || actual["answer_delivery_truncated"] == nil {
					t.Fatal("bounded delivery lost answer prefix", actual)
				}
				if noticeString(t, actual, "warning") != finish.Warning || noticeString(t, actual, "transcript_path") != finish.TranscriptPath || actual["outcome"] != nil || actual["context_state"] != nil {
					t.Fatal("failure evidence lost or storage fields leaked", actual)
				}
				text, err := message.ModelContent()
				if err != nil || message.EventSeq != seq || string(actual["details"]) == "" || len(text) > maxRuntimeNoticeBytes {
					t.Fatal("bounded delivery lost identity/details or exceeded budget", message, err)
				}
			})
		}
	}
}
