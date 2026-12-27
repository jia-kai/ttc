package llm

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestModelPayloadFraming(t *testing.T) {
	for _, text := range []string{"", "plain", "\ntext\n\n", "\x00\r\t\xff", "<<<ttc", "<<</ttc-123", "<<<ttc-01", strings.Repeat("9", 10000)} {
		got, err := FormatModelPayload(ModelPayload{Metadata: PayloadMetadata{Kind: "test"}, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		id := modelPayloadID(text)
		want := "<<<" + id + ":\nkind: test\n>>>\n" + text + "\n<<</" + id + ">>>"
		if got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
}

func TestModelPayloadOmissions(t *testing.T) {
	const prefix, middle, suffix = "\xffα", "\n\x00\t", "<<</ttc-0\r\n"
	first := "<<<ttc-123" + strings.Repeat("a", 100)
	second := strings.Repeat("b", 100)
	start := len(prefix + first + middle)
	got, err := FormatModelPayload(ModelPayload{
		Metadata: PayloadMetadata{Kind: "test"}, Text: prefix + first + middle + second + suffix,
		Omissions: []PayloadOmission{
			{Start: len(prefix), End: len(prefix + first), Bytes: [2]int64{14, 3841}},
			{Start: start, End: start + len(second), Bytes: [2]int64{3844, 3944}},
		},
	})
	want := "<<<ttc-2:\nkind: test\n>>>\n" + prefix +
		"<<<ttc-2:\nkind: previously_delivered\nbytes: [14, 3841]\n/>>>" + middle +
		"<<<ttc-2:\nkind: previously_delivered\nbytes: [3844, 3944]\n/>>>" + suffix + "\n<<</ttc-2>>>"
	if err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
}

func TestModelPayloadOmissionMustSaveBytes(t *testing.T) {
	const marker = "<<<ttc-0:\nkind: previously_delivered\nbytes: [0, 99]\n/>>>"
	for _, n := range []int{len(marker) - 1, len(marker), len(marker) + 1} {
		text := "<<<ttc" + strings.Repeat("a", n-len("<<<ttc"))
		got, err := FormatModelPayload(ModelPayload{
			Metadata: PayloadMetadata{Kind: "test"}, Text: text,
			Omissions: []PayloadOmission{{End: n, Bytes: [2]int64{0, 99}}},
		})
		if n > len(marker) {
			text = marker
		}
		if err != nil || got != "<<<ttc-0:\nkind: test\n>>>\n"+text+"\n<<</ttc-0>>>" {
			t.Fatalf("size %d: %q, %v", n, got, err)
		}
	}
}

func TestModelPayloadIDs(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"", "ttc"}, {"ordinary ttc-0", "ttc"}, {"<<<ttc", "ttc-0"},
		{"<<<ttc-123 <<<ttc-0", "ttc-2"}, {"<<</ttc-01", "ttc-1"},
		{"<<<ttc-0 <<<ttc-1 <<<ttc-2 <<<ttc-3", "ttc-4"},
		{"<<<ttc-" + strings.Repeat("9", 10000), "ttc-0"},
	} {
		if got := modelPayloadID(tc.text); got != tc.want {
			t.Fatalf("%q: %s != %s", tc.text, got, tc.want)
		}
	}
	// Every canonical prefix is occupied, not merely the whole decimal token.
	for _, prefix := range []int{1, 12, 123} {
		text := "<<<ttc-123"
		for i := 0; i < prefix; i++ {
			if i != 1 && i != 12 {
				text += " <<<ttc-" + jsonNumber(i)
			}
		}
		if got := modelPayloadID(text); got == "ttc-"+jsonNumber(prefix) {
			t.Fatal("prefix not blocked", prefix)
		}
	}
}
func jsonNumber(i int) string { b, _ := json.Marshal(i); return string(b) }

func FuzzModelPayloadID(f *testing.F) {
	for _, seed := range []string{"", "<<<ttc-8", "<<<ttc-123 <<<ttc-0", "<<</ttc-01", "<<<ttc-999999999999999999999999999999999999999"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > 8192 {
			t.Skip()
		}
		want := "ttc"
		for n := 0; strings.Contains(text, "<<<"+want) || strings.Contains(text, "<<</"+want); n++ {
			want = "ttc-" + jsonNumber(n)
		}
		if got := modelPayloadID(text); got != want {
			t.Fatalf("got %s want %s for %q", got, want, text)
		}
	})
}

func TestNotificationPayloadProjection(t *testing.T) {
	m := Message{Type: TypeRuntimeNotification, Content: `{"type":"job_exit","job_id":"j","stdout":"  out\n","stderr":"err","stdout_delivery_truncated":true,"unknown":{"n":18446744073709551616},"answer_truncated":true}`}
	got, err := m.ModelContent()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"stdout:\n  payload_index: 0", "stderr:\n  payload_index: 1", "kind: job_output", "job_id: j", "stream: stdout", "delivery_truncated: true", ">>>\n  out\n\n<<</ttc>>>", "!!int 18446744073709551616"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "stdout: |") {
		t.Fatal(got)
	}
}

func TestNotificationPayloadOmissions(t *testing.T) {
	data, err := json.Marshal(map[string]any{
		"type": "job_exit", "stdout": strings.Repeat("x", 100), "stderr": strings.Repeat("y", 100),
		"stdout_omissions": []PayloadOmission{{End: 100, Bytes: [2]int64{0, 100}}},
		"stderr_omissions": []PayloadOmission{{Start: 1, End: 99, Bytes: [2]int64{21, 119}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := (Message{Type: TypeRuntimeNotification, Content: string(data)}).ModelContent()
	if err != nil || strings.Contains(got, "_omissions") ||
		!strings.Contains(got, "stream: stdout\n>>>\n<<<ttc:\nkind: previously_delivered\nbytes: [0, 100]\n/>>>\n<<</ttc>>>") ||
		!strings.Contains(got, "stream: stderr\n>>>\ny<<<ttc:\nkind: previously_delivered\nbytes: [21, 119]\n/>>>y\n<<</ttc>>>") {
		t.Fatal(got, err)
	}
}

func TestNotificationInvalidPayloadOmissions(t *testing.T) {
	for _, spans := range []string{
		`"bad"`, `[{}]`, `[{"end":1,"bytes":[0,1]}]`,
		`[{"start":0,"end":1,"bytes":[0,1,2]}]`, `[{"start":0,"end":1,"bytes":[null,1]}]`,
		`[{"start":-1,"end":1,"bytes":[0,1]}]`, `[{"start":0,"end":0,"bytes":[0,1]}]`,
		`[{"start":0,"end":4,"bytes":[0,1]}]`, `[{"start":0,"end":1,"bytes":[-1,1]}]`,
		`[{"start":0,"end":1,"bytes":[1,1]}]`,
		`[{"start":0,"end":2,"bytes":[0,2]},{"start":1,"end":3,"bytes":[2,4]}]`,
	} {
		m := Message{Type: TypeRuntimeNotification, Content: `{"stdout":"abc","stdout_omissions":` + spans + `}`}
		if _, err := m.ModelContent(); err == nil {
			t.Errorf("accepted %s", spans)
		}
	}
	m := Message{Type: TypeRuntimeNotification, Content: `{"stderr_omissions":[{"start":0,"end":2,"bytes":[0,2]}]}`}
	if _, err := m.ModelContent(); err == nil {
		t.Error("accepted omission without stream")
	}
}

func TestJobExitPreviewMetadata(t *testing.T) {
	for _, tc := range []struct {
		input      string
		keep, omit []string
	}{
		{`"stdout":"abc","stdout_selection":{"total_bytes":3,"head_bytes":3}`, []string{"payload_index: 0"}, []string{"stdout_selection"}},
		{`"truncated":true,"stdout":"","stdout_selection":{"total_bytes":9,"omitted_bytes":9},"stderr":"err","stderr_selection":{"total_bytes":8,"omitted_bytes":5}`, []string{"stdout_truncated: true", "stderr_truncated: true"}, []string{"\ntruncated: ", "already_marked_read"}},
		{`"stdout":"","stdout_selection":{"total_bytes":9,"head_bytes":9}`, []string{"filtered_bytes: 0", "raw_bytes: 9"}, []string{"head_bytes", "job_output", "lost_prefix_bytes"}},
		{`"stdout":"abc","stdout_delivery_truncated":true,"stdout_selection":{"total_bytes":9,"head_bytes":9}`, []string{"shown_bytes: 3", "raw_bytes: 9", "delivery_truncated: true"}, []string{"filtered_bytes", "preview_omitted_bytes", "stdout_truncated"}},
		{`"stderr":"abc","stderr_selection":{"total_bytes":20,"omitted_bytes":14,"lost_prefix_bytes":11,"head_bytes":2,"tail_bytes":4,"cleaning_error":"warning"}`, []string{"stderr_selection:", "filtered_bytes: 3", "raw_bytes: 20", "preview_omitted_bytes: 3", "lost_prefix_bytes: 11", "head_bytes: 2", "tail_bytes: 4", "cleaning_error: warning"}, []string{"shown_bytes", "total_bytes"}},
		{`"stderr":"abc","stderr_selection":{"total_bytes":20,"omitted_bytes":17,"lost_prefix_bytes":17,"head_bytes":3}`, []string{"shown_bytes: 3", "raw_bytes: 20", "lost_prefix_bytes: 17"}, []string{"filtered_bytes", "preview_omitted_bytes", "head_bytes"}},
		{`"stdout":"abc","stdout_selection":{"total_bytes":3,"future":42}`, []string{"future: 42"}, nil},
	} {
		m := Message{Type: TypeRuntimeNotification, Content: `{"type":"job_exit",` + tc.input + `}`}
		text, err := m.ModelContent()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tc.keep {
			if !strings.Contains(text, want) {
				t.Errorf("missing %q: %s", want, text)
			}
		}
		for _, unwanted := range tc.omit {
			if strings.Contains(text, unwanted) {
				t.Errorf("unexpected %q: %s", unwanted, text)
			}
		}
		if inspected, err := m.InspectionContent(); err != nil || !strings.Contains(inspected, "total_bytes:") {
			t.Fatal(inspected, err)
		}
	}
}

func TestJobExitCompactModelOnly(t *testing.T) {
	const content = `{"type":"job_exit","job_id":"j-1","label":"j-1","kind":"shell","status":"completed","exit_code":0,"stdout":"","stderr":"","truncated":false}`
	m := Message{Type: TypeRuntimeNotification, Content: content}
	text, err := m.ModelContent()
	if err != nil {
		t.Fatal(err)
	}
	got := modelYAML(t, text, "runtime_notification")
	want := map[string]any{
		"type": "job_exit", "job_id": "j-1", "kind": "shell", "status": "completed",
		"exit_code": 0, "already_marked_read": true,
	}
	if !maps.Equal(got, want) {
		t.Fatal(text)
	}
	inspected, err := m.InspectionContent()
	if err != nil {
		t.Fatal(err)
	}
	raw := modelYAML(t, inspected, "runtime_notification")
	delete(want, "already_marked_read")
	want["label"], want["stdout"], want["stderr"], want["truncated"] = "j-1", "", "", false
	if m.Content != content || !maps.Equal(raw, want) {
		t.Fatal(inspected)
	}
}

func TestJobExitReadMarker(t *testing.T) {
	for _, tc := range []struct {
		fields string
		marked bool
	}{
		{`"kind":"watch","status":"failed","truncated":false`, true},
		{`"kind":"lsp","status":"cancelled","truncated":false`, true},
		{`"kind":"shell","status":"completed","truncated":true`, false},
		{`"kind":"shell","status":"completed"`, false},
		{`"kind":"shell","status":"completed","truncated":false,"delivery_truncated":true`, false},
		{`"kind":"shell","status":"completed","truncated":false,"stdout_delivery_truncated":true`, false},
		{`"kind":"shell","status":"completed","truncated":false,"output_omitted":true`, false},
		{`"kind":"shell","status":"completed","truncated":false,"record_error":"disk full"`, false},
		{`"kind":"shell","status":"completed","truncated":false,"recovered_from_event_seq":123`, false},
		{`"kind":"shell","status":"running","truncated":false`, false},
		{`"kind":"subagent","status":"completed","truncated":false,"already_marked_read":true`, false},
	} {
		m := Message{Type: TypeRuntimeNotification, Content: `{"type":"job_exit","job_id":"j-1","label":"build","stdout":" <<</ttc>>>\n",` + tc.fields + `}`}
		text, err := m.ModelContent()
		if err != nil {
			t.Fatal(err)
		}
		got := modelYAML(t, text, "runtime_notification")
		marker, present := got["already_marked_read"]
		if present != tc.marked || present && marker != true {
			t.Errorf("%s: %s", tc.fields, text)
		}
		if got["label"] != "build" || !strings.Contains(text, ">>>\n <<</ttc>>>\n\n<<</ttc-0>>>") {
			t.Errorf("lost label or framing: %s", text)
		}
		if strings.Contains(tc.fields, `"truncated":true`) && got["truncated"] != true {
			t.Errorf("lost truncation: %s", text)
		}
	}
}

func TestNotificationEmptyStreams(t *testing.T) {
	for _, tc := range []struct {
		content string
		blocks  int
		field   string
	}{
		{`{"type":"job_exit","stdout":"","stderr":""}`, 0, ""},
		{`{"type":"job_exit","stdout":"","stderr":"error output"}`, 1, "stderr"},
		{`{"type":"job_exit","stdout":"output","stderr":""}`, 1, "stdout"},
		{`{"type":"child_notification","answer":"","stdout":"","stderr":""}`, 1, "answer"},
	} {
		text, err := (Message{Type: TypeRuntimeNotification, Content: tc.content}).ModelContent()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(text, "<<<ttc:"); got != tc.blocks {
			t.Fatalf("got %d blocks, want %d: %s", got, tc.blocks, text)
		}
		metadata := modelYAML(t, text, "runtime_notification")
		for _, stream := range []string{"stdout", "stderr"} {
			if stream == tc.field {
				continue
			}
			value, present := metadata[stream]
			if present != (metadata["type"] != "job_exit") || present && value != "" {
				t.Fatalf("unexpected empty %s: %+v", stream, metadata)
			}
		}
		if tc.blocks != 0 {
			if !strings.Contains(text, "field: "+tc.field) || !strings.Contains(text, "payload_index: 0") {
				t.Fatal("wrong payload reference", text)
			}
		}
	}
}

func TestNotificationChildPayloadAndStructuredErrors(t *testing.T) {
	m := Message{Type: TypeRuntimeNotification, Content: `{"type":"child_notification","actor_id":"main","child_id":"child","job_id":"job","message":"\n<<<ttc-01\n  raw\t\n","message_delivery_truncated":true,"error":{"code":4,"details":[null,[],{}]},"warning":null,"answer_truncated":true}`}
	original := m
	got, err := m.ModelContent()
	if err != nil {
		t.Fatal(err)
	}
	if m.Content != original.Content || m.Type != original.Type {
		t.Fatal("projection mutated canonical message")
	}
	metadata := modelYAML(t, got, "runtime_notification")
	if metadata["warning"] != nil || metadata["error"] == nil || metadata["answer_truncated"] != true {
		t.Fatal(metadata)
	}
	for _, want := range []string{"<<<ttc-1:", "type: child_notification", "actor_id: main", "child_id: child", "job_id: job", "delivery_truncated: true", ">>>\n\n<<<ttc-01\n  raw\t\n\n<<</ttc-1>>>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %s", want, got)
		}
	}
}

func TestNotificationOmittedOutputPreservesRecoveryReference(t *testing.T) {
	for _, omitted := range []bool{false, true} {
		content, err := json.Marshal(struct {
			Type                    string `json:"type"`
			EventSeq                int    `json:"event_seq"`
			OutputOmitted           bool   `json:"output_omitted"`
			Answer                  string `json:"answer"`
			AnswerDeliveryTruncated bool   `json:"answer_delivery_truncated"`
		}{"child_notification", 42, omitted, "answer prefix", omitted})
		if err != nil {
			t.Fatal(err)
		}
		text, err := (Message{Type: TypeRuntimeNotification, Content: string(content), EventSeq: 42}).ModelContent()
		if err != nil {
			t.Fatal(err)
		}
		metadata := modelYAML(t, text, "runtime_notification")
		seq, present := metadata["event_seq"]
		if present != omitted || omitted && seq != 42 {
			t.Fatalf("omitted=%t: invalid recovery metadata %+v", omitted, metadata)
		}
		if !strings.Contains(text, ">>>\nanswer prefix\n<<</ttc>>>") {
			t.Fatal("lost answer prefix", text)
		}
	}
}

func TestRuntimeInstructionPayloadProjection(t *testing.T) {
	for _, kind := range []string{"runtime_context", "runtime_context_update"} {
		fields := `"project":{"instructions":[{"path":"/repo/AGENTS.md","content":"  raw\n\ttext\n","unknown":123}],"available_skills":[]}`
		raw := `{"type":"` + kind + `",` + fields + `}`
		if kind == "runtime_context_update" {
			raw = `{"type":"` + kind + `","set":{` + fields + `}}`
		}
		got, err := (Message{Type: TypeRuntimeContext, Content: raw}).ModelContent()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"payload_index: 0", "unknown: 123", "kind: project_instruction", "scope: " + kind, ">>>\n  raw\n\ttext\n\n<<</ttc>>>"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q: %s", want, got)
			}
		}
	}
	for _, value := range []string{"[]", "null"} {
		got, err := (Message{Type: TypeRuntimeContext, Content: `{"type":"runtime_context_update","set":{"project":{"instructions":` + value + `}}}`}).ModelContent()
		if err != nil || !strings.Contains(got, "instructions: "+value) || strings.Contains(got, "<<<") {
			t.Fatal(got, err)
		}
	}
}

func payloadMetadataForTest(t *testing.T, text string) map[string]any {
	t.Helper()
	_, rest, ok := strings.Cut(text, ":\n")
	if !ok {
		t.Fatal(text)
	}
	metadata, _, ok := strings.Cut(rest, ">>>\n")
	if !ok {
		t.Fatal(text)
	}
	var got map[string]any
	if err := yaml.Unmarshal([]byte(metadata), &got); err != nil {
		t.Fatal(err)
	}
	return got
}
