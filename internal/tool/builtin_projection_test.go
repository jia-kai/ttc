package tool

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ttc/internal/capture"
	"ttc/internal/jobs"
	"ttc/internal/prompts"
)

func builtinProjectionRegistry() *Registry {
	r := NewRegistry()
	AddFiles(r, nil)
	AddShell(r, nil, nil, nil)
	AddTmuxRun(r, nil, nil)
	AddTmuxRunStop(r, nil)
	AddTmuxRunReattach(r, nil, nil)
	AddChildDiff(r, nil)
	AddSkills(r, nil)
	AddWeb(r, &http.Client{}, WebSearchConfig{})
	return r
}

func TestBuiltinProjectionPolicies(t *testing.T) {
	r := builtinProjectionRegistry()
	cases := map[string]struct {
		result string
		keep   []string
		omit   []string
	}{
		"read": {`{"kind":"file","path":"/p","start_line":1,"next_offset":2,"truncated":true,"content":" α\r\n"}`,
			[]string{"start_line: 1", "next_offset: 2", "content (5 bytes):\n α\r\n"}, nil},
		"write": {`{"path":"/p","bytes":0,"created":false}`,
			[]string{"path: /p", "bytes: 0", "created: false"}, nil},
		"edit": {`{"path":"/p","replacements":0,"unchanged":true}`,
			[]string{"path: /p", "replacements: 0", "unchanged: true"}, nil},
		"patch": {`{"files":[{"action":"move","path":"/new"}]}`,
			[]string{`"action":"move"`, `"path":"/new"`}, nil},
		"glob": {`{"root":"/root","paths":[],"truncated":false}`,
			[]string{"root: /root", "paths: []", "truncated: false"}, nil},
		"grep": {`{"matches":[{"path":"a\nb","line":17,"text":" \t "}],"truncated":false}`,
			[]string{"path_base: workspace", "matches: 1", `path: "a\nb"` + "\n17:3:  \t "}, nil},
		"shell": {`{"job_id":"job_a","kind":"shell","status":"completed","started_at":"timestamp","exit_code":7,"stdout":"\nhello\n","stderr":"err","truncated":false}`,
			[]string{"exit_code: 7", "stdout (7 bytes):\n\nhello\n", "stderr (3 bytes):\nerr"}, []string{"started_at", "timestamp"}},
		"job_list": {`{"jobs":[{"job_id":"job_a","kind":"shell","status":"completed","exit_code":0,"read_only":true,"promoted":true,"unread":true,"owner_actor_id":"main","command":"echo 'hi'\n"}],"children":[{"child_id":"main/child_a","child_turn_id":"ct_a","job_id":"job_b","child_state":"idle","assignment_status":"failed","easy":true}]}`,
			[]string{"jobs: 1", "exit_code: 0", "*unread*", "*promoted*", "*read_only*", "command (10 bytes):\necho 'hi'\n", "child_state: idle  assignment_status: failed  *easy*"}, []string{"owner_actor_id", ": true"}},
		"job_read": {`{"job_id":"job_filtered","kind":"grep","stream":"stdout","start_byte":9007199254740993,"next_cursor":"9007199254741001","status":"completed","truncated":true,"grep_origin":{"source_job_id":"job_source","stream":"stderr","start_byte":9007199254740992},"output":"match\n"}`,
			[]string{"job_id: job_filtered", "start_byte: 9007199254740993", "next_cursor: 9007199254741001", `"source_job_id":"job_source"`, `"start_byte":9007199254740992`, "output (6 bytes):\nmatch\n"}, nil},
		"job_mark_read": {`{"marked_count":2}`, []string{"marked_count: 2"}, nil},
		"job_stop": {`{"job_id":"job_watch","kind":"watch","status":"running"}`,
			[]string{"status: running", prompts.BuiltinProjectionWatchStop}, nil},
		"tmux_run": {`{"record_dir":"/run","status":"launch_unknown","error":"ambiguous handshake","ok":true}`,
			[]string{"record_dir: /run", "status: launch_unknown", "error: ambiguous handshake", prompts.BuiltinProjectionTmuxCheckRecords}, []string{"ok: false"}},
		"tmux_run_reattach": {`{"job_id":"job_w","kind":"watch","status":"failed","record_dir":"/run","exit_code":0,"record_error":"missing stdout"}`,
			[]string{"job_id: job_w", "status: failed", "record_dir: /run", "exit_code: 0", "record_error: missing stdout"}, nil},
		"tmux_run_stop": {`{"record_dir":"/run","status":"signal_sent"}`,
			[]string{"status: signal_sent", prompts.BuiltinProjectionTmuxSignalSent}, nil},
		"lsp_query": {`{"kind":"locations","locations":[{"path":"/a","start_line":1,"start_column":2,"end_line":1,"end_column":5}],"next_offset":1,"truncated":true}`,
			[]string{"kind: locations", `"start_column":2`, `"end_column":5`, "next_offset: 1"}, nil},
		"child_diff": {`{"child_id":"child","child_turn_id":"turn","scope":"ttc_tracked","tracked_file_count":2,"summary_only":false,"paths_truncated":true,"paths":[{"path":"/a","change_types":["edit"],"insertions":0,"segments_truncated":true,"segments":[{"change_types":["edit"],"diff_status":"ok","diff":"+x\n"}]}]}`,
			[]string{"scope: ttc_tracked", "tracked_file_count: 2", "paths_truncated: true", "insertions: 0", "segments_truncated: true", "diff_status: ok", "diff (3 bytes):\n+x\n"}, []string{"deletions:"}},
		"skill": {`{"name":"example","path":"/skills/SKILL.md","source":"project","content":"  # Skill\n\n \n"}`,
			[]string{"content (13 bytes):\n  # Skill\n\n \n", "source: project", "path: /skills/SKILL.md"}, nil},
		"web_fetch": {`{"document_id":"doc_a","url":"https://example.test","format":"text","offset":0,"next_offset":1,"cursor_unit":"matching_lines","truncated":true,"untrusted":true,"matches":[{"line":2,"content":"abc\n","truncated":true}]}`,
			[]string{"url: https://example.test", "document_id: doc_a", "offset: 0", "next_offset: 1", "cursor_unit: matching_lines", "untrusted: true", "line: 2  truncated: true", "content (4 bytes):\nabc\n"}, nil},
		"web_search": {`{"document_id":"doc_a","url":"","format":"markdown","offset":0,"next_offset":null,"cursor_unit":"unicode_characters","truncated":false,"untrusted":true,"query":"already in input","content":"[x](https://x)\n"}`,
			[]string{"document_id: doc_a", "untrusted: true", "cursor_unit: unicode_characters", "content (15 bytes):\n[x](https://x)\n"}, []string{"url:", "next_offset:", "already in input"}},
	}
	if len(r.Definitions()) != len(cases) {
		t.Fatalf("builtin projection fixture count %d; registered tools %d", len(cases), len(r.Definitions()))
	}
	for _, definition := range r.Definitions() {
		t.Run(definition.Name, func(t *testing.T) {
			fixture, ok := cases[definition.Name]
			if !ok {
				t.Fatal("missing builtin projection fixture")
			}
			record := Record{Name: definition.Name, Result: json.RawMessage(fixture.result)}
			r.ProjectRecord(&record)
			if record.ProjectedText() == fixture.result {
				t.Fatal("builtin did not select a projection")
			}
			assertProjection(t, record.ProjectedText(), fixture.keep, fixture.omit)
			if string(record.Result) != fixture.result {
				t.Fatal("projection changed structured result")
			}
		})
	}
}

func TestGrepProjectionGroupsPathsAndPreservesLiteralMatches(t *testing.T) {
	const raw = `{"matches":[{"path":"../a\n\t\"\\:λ ","line":1,"text":" \tλ: \r"},{"path":"../a\n\t\"\\:λ ","line":17,"text":""},{"path":"b","line":42,"text":"path: b\n "}],"truncated":true}`
	const want = "truncated: true\npath_base: workspace\nmatches: 3\n" +
		`path: "../a\n\t\"\\:λ "` + "\n1:7:  \tλ: \r\n17:0: \n" +
		`path: "b"` + "\n42:9: path: b\n "
	record := Record{Name: "grep", Result: json.RawMessage(raw)}
	builtinProjectionRegistry().ProjectRecord(&record)
	if got := record.ProjectedText(); got != want {
		t.Fatalf("projection\n got: %q\nwant: %q", got, want)
	}
}

func TestGrepProjectionFitsFullPageOfRepeatedPaths(t *testing.T) {
	r, w, x, req := toolFixture(t)
	const path = "repeated_path.txt"        // 17 bytes, counted only once in the projection.
	match := strings.Repeat("match123", 10) // 80 bytes per match, 40,000 bytes total.
	if err := os.WriteFile(filepath.Join(w.Root, path), []byte(strings.Repeat(match+"\n", 500)), 0600); err != nil {
		t.Fatal(err)
	}
	record := invoke(t, r, w, x, req, "grep", `{"pattern":"match123","limit":500}`)
	ok(t, record)
	text := record.ProjectedText()
	if len(text) > 64<<10 {
		t.Fatalf("projection is %d bytes, over the 64 KiB cap", len(text))
	}
	lines := strings.Split(text, "\n")
	if len(lines) != 504 || lines[0] != "truncated: false" || lines[1] != "path_base: workspace" ||
		lines[2] != "matches: 500" || lines[3] != `path: "`+path+`"` {
		t.Fatalf("unexpected projection headers or line count (%d), projection starts %q", len(lines), text[:min(len(text), 128)])
	}
	for i, line := range lines[4:] {
		if want := fmt.Sprintf("%d:80: %s", i+1, match); line != want {
			t.Fatalf("match %d = %q, want %q", i+1, line, want)
		}
	}
}

func TestBuiltinProjectionVariantsAndTypedParity(t *testing.T) {
	t.Run("read excerpt order and EOF", func(t *testing.T) {
		result := `{"kind":"file","path":"/a","truncated":true,"excerpts":[{"start_line":50,"content":"","next_offset":null},{"start_line":2,"content":"x\n","next_offset":3}]}`
		assertProjection(t, projectRead(projectionFixture(t, result)), []string{"excerpts: 2\nstart_line: 50\nnext_offset: null\ncontent (0 bytes):\n\nstart_line: 2\nnext_offset: 3\ncontent (2 bytes):\nx\n"}, nil)
	})
	t.Run("read directory and image", func(t *testing.T) {
		assertProjection(t, projectRead(projectionFixture(t, `{"kind":"directory","path":"/a","entries":[{"name":"y","type":"symlink"}],"next_offset":2,"truncated":true}`)),
			[]string{"kind: directory", `"name":"y"`, `"type":"symlink"`, "next_offset: 2"}, []string{"content"})
		assertProjection(t, projectRead(projectionFixture(t, `{"kind":"image","path":"/a","mime_type":"image/png","bytes":211,"width":5,"height":7,"sha256":"identifier"}`)),
			[]string{"kind: image", "mime_type: image/png", "bytes: 211", "width: 5", "height: 7"}, []string{"sha256", "identifier"})
	})
	t.Run("LSP null hover is not empty Markdown", func(t *testing.T) {
		assertProjection(t, projectLSP(projectionFixture(t, `{"kind":"hover","markdown":null}`)), []string{"markdown: null"}, []string{"next_offset"})
		assertProjection(t, projectLSP(projectionFixture(t, `{"kind":"hover","markdown":""}`)), []string{"markdown (0 bytes):\n"}, []string{"next_offset"})
	})
	t.Run("watch identity and operation status both survive", func(t *testing.T) {
		assertProjection(t, projectTmuxRun(projectionFixture(t, `{"record_dir":"/run","status":"watching","job_id":"j","watcher":{"kind":"watch","job_id":"j","status":"failed","record_error":"failure","stdout":"logged","stderr":""}}`)),
			[]string{"status: watching", "job_id: j", "watcher:\nkind: watch\nstatus: failed", "record_error: failure", "stdout (6 bytes):\nlogged"}, []string{prompts.BuiltinProjectionTmuxCheckRecords})
	})
	t.Run("typed and deferred shell projections match", func(t *testing.T) {
		zero := 0
		snapshot := jobs.Snapshot{
			ID: "job_a", Kind: "shell", Status: "completed", ExitCode: &zero, Truncated: true,
			Stdout: "x\xff\xff\n", Stderr: "", StdoutSelection: &capture.Selection{
				TotalBytes: math.MaxInt64, OmittedBytes: math.MaxInt64 - 4, LostPrefixBytes: 9, HeadBytes: 2, TailBytes: 2,
				CleaningError: "capture warning",
			},
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		p := projectionFixture(t, string(raw))
		deferred := projectShell(p)
		p.Value = snapshot
		typed := projectShell(p)
		if typed != deferred {
			t.Fatalf("typed and deferred projections differ: %q != %q", typed, deferred)
		}
		assertProjection(t, typed, []string{"exit_code: 0", `"total_bytes":9223372036854775807`, `"lost_prefix_bytes":9`, `"cleaning_error":"capture warning"`, "stdout (8 bytes):\nx��\n", "stderr (0 bytes):\n"}, nil)
	})
}

func projectionFixture(t *testing.T, raw string) Projection {
	t.Helper()
	var p Projection
	if err := json.Unmarshal([]byte(raw), &p.Fields); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertProjection(t *testing.T, text string, keep, omit []string) {
	t.Helper()
	for _, needle := range keep {
		if !strings.Contains(text, needle) {
			t.Errorf("projection %q missing %q", text, needle)
		}
	}
	for _, needle := range omit {
		if strings.Contains(text, needle) {
			t.Errorf("projection %q contains omitted %q", text, needle)
		}
	}
}
