package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"ttc/internal/history"
	"ttc/internal/llm"
	"ttc/internal/workspace"
)

func startChildDiffAssignment(t *testing.T, w *workspace.Manager, session, child string) (Execution, string, int64) {
	t.Helper()
	selection := llm.Selection{Model: llm.ScriptModel()}
	turn, err := w.Store.BeginChildTurn(session, child, selection)
	if err != nil {
		t.Fatal(err)
	}
	request, err := w.Store.StartRequest(session, turn, child, "coding", selection)
	if err != nil {
		t.Fatal(err)
	}
	return Execution{SessionID: session, Actor: child}, turn, request
}

func finishChildDiffAssignment(t *testing.T, w *workspace.Manager, x Execution, turn, outcome string, count int) {
	t.Helper()
	finish := history.ChildFinish{ChildID: x.Actor, TurnID: turn, JobID: "test-job", Outcome: outcome, ContextState: "closed"}
	if _, err := w.Store.FinishChildTurn(x.SessionID, &finish); err != nil || finish.TrackedFileCount == nil || *finish.TrackedFileCount != count {
		t.Fatalf("wrong handoff count (want %d): %+v, %v", count, finish, err)
	}
}

func readChildDiff(t *testing.T, r *Registry, x Execution, args string) childDiffResult {
	t.Helper()
	result := r.Invoke(t.Context(), x, "child_diff", []byte(args))
	ok(t, result)
	var out childDiffResult
	if err := json.Unmarshal(result.Result, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestChildDiffSplitsInterleavedEditsAndUsesOnlySavedBytes(t *testing.T) {
	r, w, main, mainReq := toolFixture(t)
	AddChildDiff(r, w.Store)
	child, turn, childReq := startChildDiffAssignment(t, w, main.SessionID, "main/child_a")
	edit := func(actor Execution, request int64, old, new string) {
		t.Helper()
		args, err := json.Marshal(map[string]string{"path": "shared", "old_text": old, "new_text": new})
		if err != nil {
			t.Fatal(err)
		}
		ok(t, invoke(t, r, w, actor, request, "edit", string(args)))
	}
	ok(t, invoke(t, r, w, child, childReq, "write", `{"path":"shared","content":"child-first\n"}`))
	ok(t, invoke(t, r, w, main, mainReq, "write", `{"path":"foreign-only","content":"FOREIGN_ONLY\n"}`))
	edit(child, childReq, "child-first", "child-first-net")
	edit(main, mainReq, "child-first-net", "foreign intermediate")
	edit(main, mainReq, "foreign intermediate", "child-first-net") // Exact restoration must still split.
	edit(child, childReq, "child-first-net", "child-second")
	edit(main, mainReq, "child-second", "child-second\nFOREIGN_TRACKED")
	edit(child, childReq, "child-second", "child-third")
	path := filepath.Join(w.Root, "shared")
	if err := os.WriteFile(path, []byte("child-third\nFOREIGN_TRACKED\nUNTRACKED_SHELL\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Root, "shell-only"), []byte("never tracked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	edit(child, childReq, "child-third", "child-fourth")
	finishChildDiffAssignment(t, w, child, turn, "completed", 1)
	if err := os.WriteFile(path, []byte("LIVE_WORKSPACE_BYTES\n"), 0600); err != nil {
		t.Fatal(err)
	}

	summary := readChildDiff(t, r, main, `{"child_id":"main/child_a"}`)
	if !summary.SummaryOnly || summary.Scope != "ttc_tracked" || summary.TurnID != turn || summary.TrackedFileCount != 1 || len(summary.Paths) != 1 {
		t.Fatalf("wrong summary: %+v", summary)
	}
	if p := summary.Paths[0]; p.Path != path || !slices.Equal(p.ChangeTypes, []string{"added", "modified"}) || len(p.Segments) != 0 {
		t.Fatalf("wrong path summary: %+v", p)
	}
	assertChildDiffCounts(t, summary.Paths[0], 4, 3)

	details := readChildDiff(t, r, main, `{"child_id":"main/child_a","summary_only":false}`)
	if details.SummaryOnly || details.TurnID != turn || len(details.Paths) != 1 {
		t.Fatalf("wrong detailed result: %+v", details)
	}
	segments := details.Paths[0].Segments
	if len(segments) != 4 {
		t.Fatalf("expected separate segments after same-path writes: %+v", segments)
	}
	for i, line := range []string{"child-first-net", "child-second", "child-third", "child-fourth"} {
		s := segments[i]
		if s.Status != "available" || !strings.Contains(s.Diff, "\n+"+line+"\n") {
			t.Fatalf("wrong diff for segment %d: %+v", i, s)
		}
		for _, foreign := range []string{"FOREIGN_TRACKED", "foreign intermediate", "UNTRACKED_SHELL", "LIVE_WORKSPACE_BYTES", "FOREIGN_ONLY"} {
			if strings.Contains(s.Diff, foreign) {
				t.Fatalf("included unrelated bytes: %+v", s)
			}
		}
	}
}

func TestChildDiffResolvesTerminalTurnsWithinSession(t *testing.T) {
	r, w, main, _ := toolFixture(t)
	AddChildDiff(r, w.Store)
	const childID = "main/child_a"
	for _, state := range []string{"completed", "failed", "cancelled"} {
		child, turn, req := startChildDiffAssignment(t, w, main.SessionID, childID)
		ok(t, invoke(t, r, w, child, req, "write", `{"path":"`+state+`","content":"evidence"}`))
		finishChildDiffAssignment(t, w, child, turn, state, 1)
		if latest := readChildDiff(t, r, main, `{"child_id":"`+childID+`"}`); latest.TurnID != turn || filepath.Base(latest.Paths[0].Path) != state {
			t.Fatalf("did not select latest %s assignment: %+v", state, latest)
		}
	}
	_, active, _ := startChildDiffAssignment(t, w, main.SessionID, childID)
	latest := readChildDiff(t, r, main, `{"child_id":"`+childID+`"}`)
	if latest.TurnID == active || filepath.Base(latest.Paths[0].Path) != "cancelled" {
		t.Fatalf("selected a running assignment: %+v", latest)
	}
	assertError := func(x Execution, args, code string) {
		t.Helper()
		result := r.Invoke(t.Context(), x, "child_diff", []byte(args))
		if !strings.Contains(string(result.Result), `"code":"`+code+`"`) {
			t.Fatalf("expected %s, got %s", code, result.Result)
		}
	}
	assertError(main, `{"child_id":"`+childID+`","child_turn_id":"`+active+`"}`, "not_found")
	assertError(main, `{"child_id":"main/child_other","child_turn_id":"`+latest.TurnID+`"}`, "not_found")
	loaded, err := w.Store.Load(main.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	assertError(Execution{SessionID: loaded.ID, Actor: "main"}, `{"child_id":"`+childID+`"}`, "not_found")
}

func TestChildDiffSnapshotPreviewLimits(t *testing.T) {
	r, w, main, mainReq := toolFixture(t)
	AddChildDiff(r, w.Store)
	child, turn, request := startChildDiffAssignment(t, w, main.SessionID, "main/child_a")
	for path, content := range map[string]string{
		"large":   strings.Repeat("x", childDiffSnapshotBytes+1),
		"clipped": strings.Repeat("🟢 text\n", childDiffSegmentBytes/4),
		"missing": "first child edit\n",
		"empty":   "",
		"no-eol":  "+first-\n--last++",
	} {
		args, err := json.Marshal(map[string]string{"path": path, "content": content})
		if err != nil {
			t.Fatal(err)
		}
		ok(t, invoke(t, r, w, child, request, "write", string(args)))
	}
	ok(t, invoke(t, r, w, main, mainReq, "edit", `{"path":"missing","old_text":"first child edit","new_text":"parent edit"}`))
	ok(t, invoke(t, r, w, child, request, "edit", `{"path":"missing","old_text":"parent edit","new_text":"snapshot will be removed"}`))
	if err := os.WriteFile(filepath.Join(w.Root, "binary"), []byte("x\x00y\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Patch removal can save binary originals even though write accepts text only.
	call, err := w.Store.CallIntent(child.SessionID, turn, child.Actor, request, llm.ToolCall{ID: "remove-binary", Name: "patch", Arguments: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Apply(t.Context(), child.SessionID, call, []workspace.Mutation{{Actor: child.Actor, Path: "binary", Delete: true}}); err != nil {
		t.Fatal(err)
	}
	finishChildDiffAssignment(t, w, child, turn, "failed", 6)
	var missingEdits int
	if _, err := w.Store.ReadChildChanges(context.Background(), main.SessionID, child.Actor, turn, func(owned bool, raw json.RawMessage) error {
		if !owned {
			return nil
		}
		var changes []workspace.PathChange
		if err := json.Unmarshal(raw, &changes); err != nil {
			return err
		}
		for _, change := range changes {
			if filepath.Base(change.Path) == "missing" {
				missingEdits++
				if missingEdits == 2 {
					return os.Remove(change.After.Blob)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	result := readChildDiff(t, r, main, `{"child_id":"main/child_a","summary_only":false}`)
	want := map[string]string{"large": "snapshot_too_large", "binary": "binary", "clipped": "truncated", "missing": "unavailable", "empty": "no_text_changes", "no-eol": "available"}
	if result.TrackedFileCount != len(want) || len(result.Paths) != len(want) {
		t.Fatalf("lost path summary: %+v", result)
	}
	for _, p := range result.Paths {
		key := filepath.Base(p.Path)
		if key == "missing" {
			if len(p.Segments) != 2 || p.Segments[0].Status != "available" || p.Segments[1].Status != "unavailable" {
				t.Fatalf("expected one available and one missing snapshot: %+v", p)
			}
			continue
		}
		changeType := "added"
		if key == "binary" {
			changeType = "deleted"
		}
		if len(p.Segments) != 1 || p.Segments[0].Status != want[key] || len(p.Segments[0].Diff) > childDiffSegmentBytes || !slices.Equal(p.ChangeTypes, []string{changeType}) {
			t.Fatalf("wrong snapshot result: %+v", p)
		}
	}
	summary := readChildDiff(t, r, main, `{"child_id":"main/child_a"}`)
	for _, p := range summary.Paths {
		switch filepath.Base(p.Path) {
		case "clipped":
			assertChildDiffCounts(t, p, childDiffSegmentBytes/4, 0)
		case "no-eol":
			assertChildDiffCounts(t, p, 2, 0)
		case "empty":
			assertChildDiffCounts(t, p, 0, 0)
		default:
			if p.Insertions != nil || p.Deletions != nil {
				t.Fatalf("unavailable snapshot counts should be omitted: %+v", p)
			}
		}
	}
}

func assertChildDiffCounts(t *testing.T, p childDiffPath, insertions, deletions int) {
	t.Helper()
	if p.Insertions == nil || p.Deletions == nil || *p.Insertions != insertions || *p.Deletions != deletions {
		t.Fatalf("wrong counts for %q: got %+v, want +%d -%d", p.Path, p, insertions, deletions)
	}
}

func TestChildDiffRetainsOnlyTheSortedPathPrefix(t *testing.T) {
	paths := childDiffPaths{owned: make(map[string]*attributedPath)}
	for i := 1000 + childDiffPathLimit + 1; i >= 1000; i-- {
		paths.own(strconv.Itoa(i))
	}
	if len(paths.owned) != childDiffPathLimit+2 || len(paths.keys) != childDiffPathLimit {
		t.Fatalf("wrong total and prefix length: %d and %d", len(paths.owned), len(paths.keys))
	}
	for i, key := range paths.keys {
		if key != strconv.Itoa(1000+i) || paths.own(key) == nil {
			t.Fatalf("missing retained path at %d: %q", i, key)
		}
	}
	if paths.own(strconv.Itoa(1000+childDiffPathLimit)) != nil {
		t.Fatal("an excluded path resumed accumulating review state")
	}
}

func TestChildDiffEscapingBudgetRetainsSummary(t *testing.T) {
	r, w, main, _ := toolFixture(t)
	AddChildDiff(r, w.Store)
	child, turn, request := startChildDiffAssignment(t, w, main.SessionID, "main/child_a")
	for _, suffix := range []string{"A", "B", "C", "D"} {
		args, err := json.Marshal(map[string]string{"path": strings.Repeat("<", 100) + suffix, "content": strings.Repeat("<", childDiffSegmentBytes) + "\n"})
		if err != nil {
			t.Fatal(err)
		}
		ok(t, invoke(t, r, w, child, request, "write", string(args)))
	}
	finishChildDiffAssignment(t, w, child, turn, "completed", 4)
	result := r.Invoke(t.Context(), main, "child_diff", []byte(`{"child_id":"main/child_a","summary_only":false}`))
	ok(t, result)
	if len(result.Result) > childDiffJSONBytes+16 {
		t.Fatalf("escaped result exceeds delivery envelope: %d bytes", len(result.Result))
	}
	var out childDiffResult
	if err := json.Unmarshal(result.Result, &out); err != nil {
		t.Fatal(err)
	}
	if out.ChildID != child.Actor || out.TurnID != turn || out.TrackedFileCount != 4 || len(out.Paths) != 4 || out.PathsTruncated {
		t.Fatal("budget displaced path summary")
	}
	if got := out.Paths[1].Segments; len(got) != 1 || got[0].Status != "truncated" || len(got[0].Diff) == 0 {
		t.Fatal("expected an explicitly clipped preview within the wire budget")
	}
	if !out.Paths[3].SegmentsTruncated {
		t.Fatal("omission of further previews was not disclosed")
	}
}
