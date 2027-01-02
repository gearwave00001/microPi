package subagents

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// Issue #108(a): empty tools:, inheritProjectContext: false, inheritSkills: false parsing.
func TestRoleIsolation_MarkdownParsing(t *testing.T) {
	t.Run("empty tools sets ToolsSpecified with non-nil empty slice", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			line string
		}{
			{"bare empty", "tools:"},
			{"empty brackets", "tools: []"},
			{"empty quotes", `tools: ""`},
			{"whitespace brackets", "tools: [  ]"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				md := "---\nname: zero\ndescription: zero tools\n" + tc.line + "\n---\nAnswer from memory only.\n"
				spec, ok := parseMarkdownRole("zero.md", md)
				if !ok {
					t.Fatal("expected parseMarkdownRole to succeed")
				}
				if !spec.ToolsSpecified {
					t.Fatalf("expected ToolsSpecified=true for %q", tc.line)
				}
				if spec.Tools == nil || len(spec.Tools) != 0 {
					t.Fatalf("expected non-nil empty Tools slice for %q, got %#v", tc.line, spec.Tools)
				}
			})
		}
	})

	t.Run("omitted tools leaves ToolsSpecified false", func(t *testing.T) {
		md := "---\nname: normal\ndescription: default tools\n---\nHelp out.\n"
		spec, ok := parseMarkdownRole("normal.md", md)
		if !ok {
			t.Fatal("expected parseMarkdownRole to succeed")
		}
		if spec.ToolsSpecified || len(spec.Tools) != 0 {
			t.Fatalf("expected ToolsSpecified=false and empty Tools, got %+v", spec)
		}
	})

	t.Run("inheritProjectContext and inheritSkills flags", func(t *testing.T) {
		md := "---\nname: isolated\ndescription: isolated role\ninheritProjectContext: false\ninheritSkills: false\ntools: [read, grep]\n---\nStay isolated.\n"
		spec, ok := parseMarkdownRole("isolated.md", md)
		if !ok {
			t.Fatal("expected parseMarkdownRole to succeed")
		}
		if !spec.NoProjectContext {
			t.Fatal("expected NoProjectContext=true")
		}
		if !spec.NoSkills {
			t.Fatal("expected NoSkills=true")
		}
		if !spec.ToolsSpecified || len(spec.Tools) != 2 || spec.Tools[0] != "read" || spec.Tools[1] != "grep" {
			t.Fatalf("unexpected tools: specified=%v tools=%v", spec.ToolsSpecified, spec.Tools)
		}

		mdSnake := "---\nname: isolated-snake\ninherit_project_context: false\ninherit_skills: false\n---\nBody.\n"
		specSnake, ok := parseMarkdownRole("isolated-snake.md", mdSnake)
		if !ok || !specSnake.NoProjectContext || !specSnake.NoSkills {
			t.Fatalf("expected snake_case flags parsed, got ok=%v spec=%+v", ok, specSnake)
		}

		mdTrue := "---\nname: inherited\ninheritProjectContext: true\ninheritSkills: true\n---\nBody.\n"
		specTrue, ok := parseMarkdownRole("inherited.md", mdTrue)
		if !ok || specTrue.NoProjectContext || specTrue.NoSkills {
			t.Fatalf("expected true flags to keep inheritance enabled, got ok=%v spec=%+v", ok, specTrue)
		}
	})
}

// Issue #108(a): empty tools: role gets zero tools (no send_message auto-append) in non-fork mode
// AND subagent-fork-role-guard blocks all tool calls (including read and send_message) in fork mode.
func TestRoleIsolation_EmptyToolsNonForkAndForkGuard(t *testing.T) {
	t.Run("non-fork empty tools has zero active tools", func(t *testing.T) {
		cwd := t.TempDir()
		agentDir := t.TempDir()
		projAgents := filepath.Join(coding.ProjectConfigDir(cwd), "agents")
		if err := os.MkdirAll(projAgents, 0o755); err != nil {
			t.Fatal(err)
		}
		md := "---\nname: pure-text\ndescription: no tools at all\ntools:\n---\nRespond with plain text only.\n"
		if err := os.WriteFile(filepath.Join(projAgents, "pure-text.md"), []byte(md), 0o600); err != nil {
			t.Fatal(err)
		}

		prov := &capturingForkProvider{}
		rootSess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, prov)
		mgr := ForSession(rootSess)

		res, inst, err := mgr.invoke(context.Background(), InvokeSpec{
			TypeName: "pure-text",
			Role:     "Pure Text",
			Prompt:   "say hi",
			OneShot:  true,
		})
		if err != nil {
			t.Fatalf("invoke: %v", err)
		}
		<-inst.done
		_ = res

		if active := inst.sess.ActiveToolNames(); len(active) != 0 {
			t.Fatalf("expected zero active tools (no send_message auto-append), got %v", active)
		}
		reqs := prov.snapshot()
		if len(reqs) == 0 {
			t.Fatal("expected at least one provider request")
		}
		if len(reqs[0].ToolSchemas) != 0 {
			t.Fatalf("expected zero declared provider tools, got %+v", reqs[0].ToolSchemas)
		}
	})

	t.Run("fork empty tools blocks every tool call via subagent-fork-role-guard", func(t *testing.T) {
		var mu sync.Mutex
		childReq := 0
		var toolResults []ai.ToolResultMessage

		prov := &capturingForkProvider{}
		prov.responder = func(reqNum int, msgs []ai.Message) *ai.AssistantMessage {
			mu.Lock()
			defer mu.Unlock()
			if reqNum == 1 {
				return &ai.AssistantMessage{
					Provider:   prov.ID(),
					Model:      "faux-fork-1",
					StopReason: ai.StopReasonStop,
					Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "parent done"}},
				}
			}
			childReq++
			if childReq == 1 {
				return &ai.AssistantMessage{
					Provider:   prov.ID(),
					Model:      "faux-fork-1",
					StopReason: ai.StopReasonToolUse,
					Content: []ai.AssistantContentBlock{
						ai.ToolCall{ID: "tc-read", Name: "read", Arguments: map[string]any{"path": "go.mod"}},
						ai.ToolCall{ID: "tc-send", Name: "send_message", Arguments: map[string]any{"recipient": "root", "message": "hi"}},
					},
				}
			}
			if childReq == 2 {
				for _, m := range msgs {
					if tr, ok := m.(ai.ToolResultMessage); ok {
						toolResults = append(toolResults, tr)
					}
				}
				return &ai.AssistantMessage{
					Provider:   prov.ID(),
					Model:      "faux-fork-1",
					StopReason: ai.StopReasonStop,
					Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "all blocked"}},
				}
			}
			return nil
		}

		root := newCapturingRootSession(t, prov)
		if _, err := root.Send(context.Background(), "parent turn"); err != nil {
			t.Fatalf("root Send: %v", err)
		}
		mgr := ForSession(root)
		if err := mgr.DefineRole(RoleSpec{
			Name:           "fork-zero-tools",
			Description:    "zero tools",
			SystemPrompt:   "No tools allowed.",
			ToolsSpecified: true,
			Tools:          []string{},
		}); err != nil {
			t.Fatalf("DefineRole: %v", err)
		}

		if _, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
			TypeName: "fork-zero-tools",
			Role:     "Zero Tools Fork",
			Prompt:   "try calling tools",
			Fork:     true,
			OneShot:  true,
		}); err != nil {
			t.Fatalf("InvokeAndWait: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(toolResults) < 2 {
			t.Fatalf("expected 2 blocked tool results, got %d: %+v", len(toolResults), toolResults)
		}
		for _, tr := range toolResults {
			if !tr.IsError {
				t.Fatalf("expected tool %q to be blocked by zero-tool guard, got success: %+v", tr.ToolName, tr)
			}
			text := ""
			for _, b := range tr.Content {
				if tc, ok := b.(ai.TextContent); ok {
					text += tc.Text
				}
			}
			if !strings.Contains(text, "does not allow any tools") {
				t.Fatalf("expected zero-tool guard reason for %q, got %q", tr.ToolName, text)
			}
		}
	})
}

// Issue #108(b) & (c): NoProjectContext & NoSkills wiring, keep global AGENTS.md,
// suppress project AGENTS.md & <project> snapshot, and refuse fork: true when NoProjectContext is set.
func TestRoleIsolation_NoProjectContextAndNoSkills(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentDir, "AGENTS.md"), []byte("GLOBAL_AGENT_RULE_108\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("PROJECT_SECRET_RULE_108\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "secret_file_108.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(agentDir, "skills", "test-skill-108")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: test-skill-108\ndescription: SKILL_DESC_108\n---\nSkill body.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o600); err != nil {
		t.Fatal(err)
	}
	projAgents := filepath.Join(coding.ProjectConfigDir(cwd), "agents")
	if err := os.MkdirAll(projAgents, 0o755); err != nil {
		t.Fatal(err)
	}
	roleMD := "---\nname: clean-room\ndescription: isolated worker\ninheritProjectContext: false\ninheritSkills: false\n---\nWork cleanly.\n"
	if err := os.WriteFile(filepath.Join(projAgents, "clean-room.md"), []byte(roleMD), 0o600); err != nil {
		t.Fatal(err)
	}

	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)

	// Fork must be refused when NoProjectContext is set.
	if _, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "clean-room",
		Role:     "Clean Fork",
		Prompt:   "should fail",
		Fork:     true,
	}); err == nil || !strings.Contains(err.Error(), "inheritProjectContext") {
		t.Fatalf("expected fork refusal error for NoProjectContext role, got %v", err)
	}

	// Non-fork must keep global AGENTS.md, strip project AGENTS.md, strip <project> snapshot, and strip skills.
	_, inst, err := mgr.invoke(context.Background(), InvokeSpec{
		TypeName: "clean-room",
		Role:     "Clean Worker",
		Prompt:   "report",
		OneShot:  true,
	})
	if err != nil {
		t.Fatalf("invoke clean-room: %v", err)
	}
	<-inst.done

	sysPrompt := inst.sess.SystemPrompt()
	if !strings.Contains(sysPrompt, "GLOBAL_AGENT_RULE_108") {
		t.Fatalf("expected global <agentDir>/AGENTS.md to be preserved in system prompt")
	}
	if strings.Contains(sysPrompt, "PROJECT_SECRET_RULE_108") {
		t.Fatalf("expected project AGENTS.md to be stripped from system prompt")
	}
	if strings.Contains(sysPrompt, "secret_file_108.txt") {
		t.Fatalf("expected <project> file-tree snapshot to be suppressed from system prompt")
	}
	if strings.Contains(sysPrompt, "SKILL_DESC_108") {
		t.Fatalf("expected skills to be stripped when inheritSkills: false")
	}
}

// Issue #108(d): persisted root session launching a worktree child must stamp the worktree path as child Session.CWD().
func TestRoleIsolation_WorktreeChildSessionCWD(t *testing.T) {
	repo := initTestGitRepo(t)
	agentDir := t.TempDir()
	sessDir := t.TempDir()

	model := &ai.Model{
		ID:          "faux-1",
		DisplayName: "Faux 1",
		Provider:    &echoProvider{},
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: "faux-sub",
			Reasoning:  true,
		},
		Capabilities: ai.ModelCapabilities{
			ContextWindow: 64000,
			MaxThinking:   ai.ThinkingLevelHigh,
		},
	}
	svcs, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      repo,
		AgentDir: agentDir,
		ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
			NoExtensions:             true,
			NoThemes:                 true,
			ExtensionFactories:       []extension.InlineExtension{InlineExtension()},
			AdditionalExtensionPaths: []string{"builtin:" + ExtensionName},
		},
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionServices: %v", err)
	}
	sm, err := coding.SessionManagerFor(svcs, coding.SessionStartOptions{
		SessionDir: sessDir,
		SessionID:  "root-wt-test",
	})
	if err != nil {
		svcs.Close()
		t.Fatalf("SessionManagerFor: %v", err)
	}
	res, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{
		Services:       svcs,
		SessionManager: sm,
		Model:          model,
	})
	if err != nil {
		svcs.Close()
		t.Fatalf("CreateAgentSessionFromServices: %v", err)
	}
	if err := res.Session.BindExtensions(context.Background(), coding.ExtensionBindings{Mode: extension.ModePrint}); err != nil {
		_ = res.Session.Close()
		svcs.Close()
		t.Fatalf("BindExtensions: %v", err)
	}
	t.Cleanup(func() {
		ReleaseSession(res.Session)
		_ = res.Session.Close()
		svcs.Close()
	})
	if res.Session.Path() == "" {
		t.Fatal("expected persisted root session path")
	}

	mgr := ForSession(res.Session)
	invRes, inst, err := mgr.invoke(context.Background(), InvokeSpec{
		TypeName:     "implementer",
		Role:         "Worktree Worker",
		Prompt:       "check cwd",
		Workspace:    "worktree",
		KeepWorktree: true,
		OneShot:      true,
	})
	if err != nil {
		t.Fatalf("invoke worktree child: %v", err)
	}
	t.Cleanup(func() {
		RemoveWorktree(context.Background(), repo, invRes.WorktreePath, invRes.WorktreeBranch)
	})
	<-inst.done

	if invRes.WorktreePath == "" {
		t.Fatal("expected non-empty WorktreePath")
	}
	if got := inst.sess.CWD(); got != invRes.WorktreePath {
		t.Fatalf("worktree child Session.CWD() = %q, want worktree path %q (repo was %q)", got, invRes.WorktreePath, repo)
	}
}

// Issue #108(e): ResolveModelChecked rejects unresolvable explicit provider/id pins instead of
// cross-provider substring matching or falling back to parentModel, while keeping bare-ID and tier fallback.
func TestRoleIsolation_ResolveModelExplicitPinErrors(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentDir, "auth.json"), []byte(`{"prov-a":{"type":"api_key","key":"k-a"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prov := &echoProvider{}
	modelA := &ai.Model{
		ID:          "shared-model-name",
		DisplayName: "Shared A",
		Provider:    prov,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: "prov-a",
		},
	}
	parentModel := &ai.Model{
		ID:          "parent-1",
		DisplayName: "Parent",
		Provider:    prov,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: "parent-prov",
		},
	}

	svcs, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      cwd,
		AgentDir: agentDir,
		ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
			NoExtensions: true,
			NoThemes:     true,
		},
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionServices: %v", err)
	}
	defer svcs.Close()
	rt := svcs.ModelRuntime()
	if err := rt.RegisterNativeProvider(&ai.ModelsProvider{
		ID:   "prov-a",
		Name: "Prov A",
		GetModels: func() ([]*ai.Model, error) {
			return []*ai.Model{modelA}, nil
		},
	}); err != nil {
		t.Fatalf("RegisterNativeProvider: %v", err)
	}

	// Valid explicit pin succeeds.
	got, err := ResolveModelChecked(rt, Config{}, "research", "prov-a/shared-model-name", "", parentModel)
	if err != nil || got == nil || got.ProviderID() != "prov-a" || got.ID != "shared-model-name" {
		t.Fatalf("expected prov-a/shared-model-name, got model=%v err=%v", got, err)
	}

	// Explicit pins that do not exist must return an error (NOT cross-provider substring match or parent fallback).
	for _, badPin := range []string{
		"prov-b/shared-model-name", // different provider matching prov-a's model ID
		"prov-a/missing-model",     // valid auth provider, missing model ID
		"prov-noauth/foo",          // unknown/unauthenticated provider
		"prov-a/",                  // malformed empty model ID
		"/shared-model-name",       // malformed empty provider
	} {
		t.Run("badPin_"+badPin, func(t *testing.T) {
			m, err := ResolveModelChecked(rt, Config{}, "research", badPin, "", parentModel)
			if err == nil {
				t.Fatalf("expected error for explicit pin %q, got model=%v", badPin, m)
			}
			if m := ResolveModel(rt, Config{}, "research", badPin, "", parentModel); m != nil {
				t.Fatalf("expected ResolveModel to return nil for bad pin %q, got %v", badPin, m)
			}
		})
	}

	// Nil runtime with explicit pin must error.
	if m, err := ResolveModelChecked(nil, Config{}, "research", "prov-a/shared-model-name", "", parentModel); err == nil || m != nil {
		t.Fatalf("expected error for nil runtime with pinned model, got m=%v err=%v", m, err)
	}

	// Tier mapped to an unresolvable explicit pin must error.
	badTierCfg := Config{Tiers: map[string]string{"fast": "prov-b/shared-model-name"}}
	if m, err := ResolveModelChecked(rt, badTierCfg, "research", "fast", "", parentModel); err == nil || m != nil {
		t.Fatalf("expected error for tier mapped to bad pin, got m=%v err=%v", m, err)
	}

	// Non-pinned bare ID, substring match, inherit, and unconfigured tiers keep fallback behavior.
	if m, err := ResolveModelChecked(rt, Config{}, "research", "shared-model", "", parentModel); err != nil || m == nil || m.ID != "shared-model-name" {
		t.Fatalf("expected bare-ID substring match, got m=%v err=%v", m, err)
	}
	if m, err := ResolveModelChecked(rt, Config{}, "research", "nonexistent-bare", "", parentModel); err != nil || m != parentModel {
		t.Fatalf("expected parent fallback for unknown bare ID, got m=%v err=%v", m, err)
	}
	if m, err := ResolveModelChecked(rt, Config{}, "research", "fast", "", parentModel); err != nil || m != parentModel {
		t.Fatalf("expected parent fallback for unconfigured tier, got m=%v err=%v", m, err)
	}
	if m, err := ResolveModelChecked(rt, Config{}, "research", "inherit", "", parentModel); err != nil || m != parentModel {
		t.Fatalf("expected parent fallback for inherit, got m=%v err=%v", m, err)
	}

	// Manager.Invoke must return an error on an unresolvable explicit provider/id pin.
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)
	if _, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Bad Pin",
		Prompt:   "should fail",
		Model:    "prov-b/shared-model-name",
	}); err == nil {
		t.Fatal("expected Invoke to fail for unresolvable explicit provider/id pin")
	}
}
