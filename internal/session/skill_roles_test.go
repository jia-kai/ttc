package session

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"ttc/internal/historytest"

	"ttc/internal/llm"
	"ttc/internal/skills"
	"ttc/internal/tool"
)

func setupRoleSkills(t *testing.T, r *Runtime) {
	t.Helper()
	for name, roles := range map[string]string{"role-main": "[main]", "role-child": "[child]", "role-aside": "[aside]", "role-multi": "[child, aside]", "role-all": ""} {
		path := filepath.Join(r.Workspace.Root, ".agents", "skills", name, "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		content := "plain unrestricted instructions"
		if roles != "" {
			content = "---\ndescription: useful metadata\nroles: " + roles + "\n---\nPRIVATE " + name + " instructions"
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := skills.Discover(context.Background(), r.Workspace.Root, "")
	if err != nil {
		t.Fatal(err)
	}
	r.Skills = c
	r.Tools = r.Tools.Filter(func(name string) bool { return name != "skill" })
	tool.AddSkills(r.Tools, c)
}

func assertRoleCatalog(t *testing.T, role string, messages []llm.Message) {
	t.Helper()
	catalogs := 0
	latestRole := ""
	for _, message := range messages {
		if !message.Type.IsRuntime() || !strings.Contains(message.Content, `"type":"runtime_context"`) {
			continue
		}
		var v runtimeContext
		if err := json.Unmarshal([]byte(message.Content), &v); err != nil {
			t.Fatal(err)
		}
		if v.Project == nil {
			continue
		}
		catalogs++
		actor := v.Actor
		if actor == "root" {
			actor = "main"
		}
		actorRole, err := skills.RoleForActor(actor)
		if err != nil {
			t.Fatal(err)
		}
		// Historical catalogs retain their original actor and role. The fresh
		// receiving catalog, rather than rewriting history, establishes availability.
		catalogRole := string(actorRole)
		latestRole = catalogRole
		found := map[string]bool{}
		for _, s := range v.Project.Skills {
			if s.Content != "" {
				t.Fatal("advertised instruction content", s)
			}
			found[s.Name] = true
		}
		for _, candidate := range []string{"main", "child", "aside"} {
			if found["role-"+candidate] != (catalogRole == candidate) {
				t.Fatal(role, "incorrect catalog from", v.Actor, found)
			}
		}
		if !found["role-all"] || found["role-multi"] != (catalogRole != "main") || found["file-based-plan"] != (catalogRole == "main") {
			t.Fatal(role, "incorrect default/multi/bundled catalog from", v.Actor, found)
		}
	}
	if catalogs == 0 || latestRole != role {
		t.Fatal("missing model-facing receiving skill catalog")
	}
}

func TestSkillRolesAtActualReceivingAndToolBoundaries(t *testing.T) {
	for _, role := range []string{"main", "child", "aside"} {
		t.Run(role, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			setupRoleSkills(t, r)
			requests := make(chan llm.Request, 3)
			calls := 0
			r.Provider = &childProvider{stream: func(_ context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				requests <- req
				calls++
				if calls == 1 {
					assertRoleCatalog(t, role, req.Messages)
					name := "role-main"
					if role == "main" {
						name = "role-child"
					}
					call := llm.ToolCall{ID: "explicit-denial", Name: "skill", Arguments: []byte(`{"name":"` + name + `"}`)}
					return emit(llm.StreamEvent{Kind: "call", Call: &call})
				}
				found := false
				for _, message := range req.Messages {
					if message.Type != llm.TypeToolResult || message.CallID != "explicit-denial" {
						continue
					}
					found = true
					if !strings.Contains(message.Content, "skill_unavailable") || strings.Contains(message.Content, "PRIVATE") || strings.Contains(message.Content, r.Workspace.Root) {
						t.Error("denied load leaked/fell back", message.Content)
					}
				}
				if !found {
					t.Error("no explicit denial result at model boundary")
				}
				if role == "child" {
					return emitFinish(emit, "Used only skills available to this role.")
				}
				return emit(llm.StreamEvent{Kind: "text", Text: "Used only skills available to this role."})
			}}
			switch role {
			case "main":
				message := llm.Message{Type: llm.TypeUserInput, Content: "Review role skills"}
				if _, err := r.Run(&message); err != nil {
					t.Fatal(err)
				}
			case "child":
				args := `{"action":"new","id":"sub:audit","assignment":"Review role skills"}`
				turn, ids := batchIntents(t, r, "main", []llm.ToolCall{{ID: "assign", Name: "subagent", Arguments: []byte(args)}})
				if result := waitChild(t, r, childInvocation(t, r, ids[0], args)); result["assignment_status"] != "completed" {
					t.Fatal(result)
				}
				if err := r.Store.FinishTurn(turn, "completed"); err != nil {
					t.Fatal(err)
				}
			case "aside":
				seedRuntime(t, r, "Review role skills")
				id, err := r.startBTW("Review role skills")
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				job, err := r.jobs().Wait(ctx, "main", id, nil)
				if err != nil || job.Status != "completed" {
					t.Fatal(job, err)
				}
			}
			first, second := receive(t, requests), receive(t, requests)
			if role != "main" && first.ConversationID != second.ConversationID {
				t.Fatal("actor identity changed", first.ConversationID, second.ConversationID)
			}
		})
	}
}

func TestSkillRolesAsideInheritsRealMainAdmission(t *testing.T) {
	for _, active := range []bool{false, true} {
		name := "idle"
		if active {
			name = "active"
		}
		t.Run(name, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.Emit = nil
			setupRoleSkills(t, r)
			requests := make(chan llm.Request, 8)
			ready, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			mainCalls, asideCalls := 0, 0
			r.Provider = &childProvider{stream: func(ctx context.Context, req llm.Request, emit func(llm.StreamEvent) error) error {
				requests <- req
				if !strings.Contains(req.ConversationID, "/btw_") {
					mainCalls++
					if mainCalls == 1 {
						call := llm.ToolCall{ID: "historical-load", Name: "skill", Arguments: []byte(`{"name":"role-main"}`)}
						return emit(llm.StreamEvent{Kind: "call", Call: &call})
					}
					close(ready)
					if active {
						select {
						case <-release:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return emit(llm.StreamEvent{Kind: "text", Text: "Main evidence."})
				}
				asideCalls++
				if asideCalls == 1 {
					call := llm.ToolCall{ID: "aside-denial", Name: "skill", Arguments: []byte(`{"name":"role-main"}`)}
					return emit(llm.StreamEvent{Kind: "call", Call: &call})
				}
				return emit(llm.StreamEvent{Kind: "text", Text: "Aside answer."})
			}}
			done := make(chan error, 1)
			go func() {
				message := llm.Message{Type: llm.TypeUserInput, Content: "Main question evidence"}
				_, err := r.Run(&message)
				done <- err
			}()
			select {
			case <-ready:
			case err := <-done:
				t.Fatal("main stopped before second admission", err)
			case <-time.After(3 * time.Second):
				t.Fatal("main admission did not finish")
			}
			if !active {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			assertRoleCatalog(t, "main", receive(t, requests).Messages)
			parent := receive(t, requests)
			assertRoleCatalog(t, "main", parent.Messages)
			before, err := r.Store.Messages(r.Current())
			if err != nil {
				t.Fatal(err)
			}
			id, err := r.startBTW("Aside question")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			job, err := r.jobs().Wait(ctx, "main", id, nil)
			if err != nil || job.Status != "completed" {
				t.Fatal(job, err)
			}
			prefix := parent.Messages
			if !active {
				prefix = llm.ContextFor(parent.Selection, before)
			}
			for i := range 2 {
				request := receive(t, requests)
				if request.ConversationID != job.Owner || request.ConversationID == parent.ConversationID || request.ProviderCacheKey() != parent.ProviderCacheKey() {
					t.Fatalf("aside identity %q, affinity %q; parent %q", request.ConversationID, request.ProviderCacheKey(), parent.ConversationID)
				}
				if request.System != parent.System || !reflect.DeepEqual(request.Tools, parent.Tools) || !reflect.DeepEqual(request.Selection, parent.Selection) || request.OutputTokens != parent.OutputTokens {
					t.Fatal("aside changed main system, full tool schemas, selection, or output allowance")
				}
				if len(request.Messages) <= len(prefix) || !reflect.DeepEqual(prefix, request.Messages[:len(prefix)]) {
					t.Fatal("aside changed inherited main prefix")
				}
				suffix := request.Messages[len(prefix):]
				if len(suffix) < 3 || i == 0 && len(suffix) != 3 || suffix[0].Content != btwInstruction || suffix[1].Type != llm.TypeRuntimeContext || suffix[2].InputSource != "btw" || suffix[2].Content != "Aside question" || suffix[2].InputTimeMS == 0 {
					t.Fatal("expected aside guidance, fresh baseline, then timestamped question")
				}
				for _, m := range suffix[3:] {
					if m.InputSource == "btw" {
						t.Fatal("aside question repeated on continuation")
					}
				}
				assertRoleCatalog(t, "aside", request.Messages)
				assertRoleCatalog(t, "aside", request.Messages[len(prefix)+1:])
				inheritedCatalog, historicalLoad, userEvidence := false, false, false
				for _, message := range request.Messages {
					if message.Type.IsRuntime() && strings.Contains(message.Content, `"type":"runtime_context"`) {
						var runtime runtimeContext
						if err := json.Unmarshal([]byte(message.Content), &runtime); err != nil {
							t.Fatal(err)
						}
						inheritedCatalog = inheritedCatalog || runtime.Actor == "root" && runtime.Project != nil
					}
					historicalLoad = historicalLoad || message.CallID == "historical-load" && strings.Contains(message.Content, "PRIVATE role-main instructions")
					userEvidence = userEvidence || message.Content == "Main question evidence"
					if message.CallID == "aside-denial" && !strings.Contains(message.Content, "skill_unavailable") {
						t.Error("aside inherited permission to load main-only skill", message.Content)
					}
				}
				if !inheritedCatalog || !historicalLoad || !userEvidence {
					t.Fatal("lost inherited catalog provenance or historical evidence")
				}
			}
			after, err := r.Store.Messages(r.Current())
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("aside modified saved parent messages", err)
			}
			assertRoleCatalog(t, "main", parent.Messages)
			if active {
				r.Interrupt()
				<-done
			}
		})
	}
}

func TestSkillRolesReannouncedAfterCompaction(t *testing.T) {
	for _, actor := range []string{"main", "sub:skills", "main/btw_skills"} {
		t.Run(actor, func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			setupRoleSkills(t, r)
			compactionBudget(t, r)
			seedCompactionHistory(t, r, strings.Repeat("Earlier evidence. ", 500))
			selection := r.selection
			initial, cursor, err := r.runtimeContext(context.Background(), actor, selection, contextCursor{})
			if err != nil {
				t.Fatal(err)
			}
			role, err := skills.RoleForActor(actor)
			if err != nil {
				t.Fatal(err)
			}
			assertRoleCatalog(t, string(role), []llm.Message{*initial})
			r.Provider = &childProvider{stream: func(_ context.Context, _ llm.Request, emit func(llm.StreamEvent) error) error {
				return emit(llm.StreamEvent{Kind: "text", Text: "Earlier evidence summarized."})
			}}
			if actor == "main" {
				r.mainContext = cursor
				_, err = r.compactContext(context.Background(), "", selection, nil, false)
				cursor = r.mainContext
			} else {
				turn, beginErr := r.Store.BeginChildTurn(r.Current(), actor, selection)
				if beginErr != nil {
					t.Fatal(beginErr)
				}
				system := childSystemTemplate
				if role == skills.Aside {
					system = systemTemplate
				}
				messages := []llm.Message{{Type: llm.TypeUserInput, Content: "Review", InputTimeMS: time.Now().UnixMilli()}, {Type: llm.TypeAssistant, Content: strings.Repeat("Earlier evidence. ", 500)}}
				task := childTask{
					actor: actor, turn: turn, tools: r.Tools, aside: role == skills.Aside,
					input: llm.Request{
						ConversationID: actor, Selection: selection, System: system,
						Tools: r.Tools.Definitions(), Messages: messages, OutputTokens: selection.Model.Budget.OutputAllowance,
					},
				}
				seedIsolatedHistory(t, r, actor, turn, messages)
				_, cursor, err = r.compactChild(context.Background(), task, messages, cursor, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			message, _, err := r.runtimeContext(context.Background(), actor, selection, cursor)
			if err != nil || message == nil {
				t.Fatal(message, err)
			}
			assertRoleCatalog(t, string(role), []llm.Message{*message})
		})
	}
}

func TestSkillCatalogRejectsUnknownRuntimeActor(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	if message, _, err := r.runtimeContext(context.Background(), "child", r.selection, contextCursor{}); err == nil || message != nil {
		t.Fatal(message, err)
	}
}

func TestSkillCatalogFailedAdmissionRetries(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	setupRoleSkills(t, r)
	seedRuntime(t, r, "Review skill catalog")
	turn := admissionTurn(t, r)
	before := r.mainContext
	if _, err := historytest.DB(t, r.Store).Exec(`CREATE TRIGGER fail_skill_admission BEFORE INSERT ON model_requests BEGIN SELECT RAISE(ABORT,'forced admission failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.admitMain(context.Background(), turn, r.selection); err == nil {
		t.Fatal("admission unexpectedly succeeded")
	}
	if !reflect.DeepEqual(before, r.mainContext) {
		t.Fatal("failed admission advanced catalog cursor")
	}
	if _, err := historytest.DB(t, r.Store).Exec("DROP TRIGGER fail_skill_admission"); err != nil {
		t.Fatal(err)
	}
	_, message, err := r.admitMain(context.Background(), turn, r.selection)
	if err != nil || message == nil {
		t.Fatal(message, err)
	}
	assertRoleCatalog(t, "main", []llm.Message{*message})
}
