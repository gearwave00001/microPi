package subagents

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/internal/speccov"
)

type echoProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *echoProvider) ID() string   { return "faux-sub" }
func (p *echoProvider) Close() error { return nil }

func (p *echoProvider) Stream(_ context.Context, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()

	msgs := transcript.Messages()
	lastUser := ""
	for i := len(msgs) - 1; i >= 0; i-- {
		if um, ok := msgs[i].(ai.UserMessage); ok {
			switch c := um.Content.(type) {
			case ai.UserText:
				lastUser = string(c)
			case ai.UserContentBlocks:
				for _, b := range c {
					if tc, ok := b.(ai.TextContent); ok {
						lastUser = tc.Text
						break
					}
				}
			}
			break
		}
	}
	reply := "reply#" + string(rune('0'+n)) + ": " + strings.TrimSpace(lastUser)
	msg := &ai.AssistantMessage{
		Provider:   p.ID(),
		Model:      "faux-1",
		StopReason: ai.StopReasonStop,
		Content:    []ai.AssistantContentBlock{ai.TextContent{Text: reply}},
	}
	stream := ai.NewAssistantMessageEventStream()
	_ = stream.Push(ai.StartEvent{Partial: msg})
	_ = stream.Push(ai.TextStartEvent{ContentIndex: 0})
	_ = stream.Push(ai.TextDeltaEvent{ContentIndex: 0, Delta: reply})
	_ = stream.Push(ai.TextEndEvent{ContentIndex: 0, Content: reply})
	_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: msg})
	return stream, nil
}

func newTestRootSession(t *testing.T, cwd, agentDir string) (*coding.Session, *coding.AgentSessionServices) {
	t.Helper()
	return newTestRootSessionWithProvider(t, cwd, agentDir, &echoProvider{})
}

func newTestRootSessionWithProvider(t *testing.T, cwd, agentDir string, prov ai.Provider) (*coding.Session, *coding.AgentSessionServices) {
	t.Helper()
	model := &ai.Model{
		ID:          "faux-1",
		DisplayName: "Faux 1",
		Provider:    prov,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: prov.ID(),
			Reasoning:  true,
		},
		Capabilities: ai.ModelCapabilities{
			ContextWindow: 64000,
			MaxThinking:   ai.ThinkingLevelHigh,
		},
	}
	svcs, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      cwd,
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
	res, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{
		Services: svcs,
		Model:    model,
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
	return res.Session, svcs
}

// µPi: guards built-in Antigravity role roster, custom .micropi/agents/*.md discovery, and define_subagent.
func TestRolesDiscoveryAndDefine(t *testing.T) {
	builtins := BuiltinRoles()
	for _, want := range []string{"sentinel", "orchestrator", "research", "architect", "implementer", "challenger", "verifier", "self"} {
		if _, ok := builtins[want]; !ok {
			t.Fatalf("missing built-in role %q", want)
		}
	}

	cwd := t.TempDir()
	agentDir := t.TempDir()
	projAgents := filepath.Join(coding.ProjectConfigDir(cwd), "agents")
	if err := os.MkdirAll(projAgents, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: security-auditor\ndescription: Audits auth flows\nmodel: strong\nthinkingLevel: high\nwrite: false\n---\nCheck every auth boundary.\n"
	if err := os.WriteFile(filepath.Join(projAgents, "security.md"), []byte(md), 0o600); err != nil {
		t.Fatal(err)
	}

	discovered := DiscoverFileRoles(agentDir, cwd)
	role, ok := discovered["security-auditor"]
	if !ok {
		t.Fatalf("expected security-auditor role in %+v", discovered)
	}
	if role.Model != "strong" || role.ThinkingLevel != "high" || role.EnableWrite || !strings.Contains(role.SystemPrompt, "auth boundary") {
		t.Fatalf("unexpected discovered role: %+v", role)
	}
}

// µPi: guards async subagent execution, idle-lifecycle wakeup via hub mailbox, persisted child JSONLs
// excluded from ListAllSessions, and depth/concurrency limits.
func TestSubagentLifecycleMailboxPersistenceAndLimits(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)

	// Invoke async subagent and wait for Turn 1 report on root hub.
	res, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Codebase Researcher",
		Prompt:   "find entry point",
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if res.ID != "sub1" {
		t.Fatalf("subagent ID = %q, want sub1", res.ID)
	}

	hub := rootSess.BackgroundJobs()
	if outcome := hub.WaitForEnd(context.Background(), 5*time.Second); outcome != jobs.OutcomeEnded {
		t.Fatalf("WaitForEnd = %q, want ended", outcome)
	}
	reports := hub.TakeUnreported(jobs.ReportedWait)
	if len(reports) != 1 || reports[0].ID != "sub1" || !strings.Contains(reports[0].PendingReport, "find entry point") {
		t.Fatalf("unexpected Turn 1 report: %+v", reports)
	}

	// Subagent should now be idle (not terminal) and have a persisted child JSONL outside top-level ListAllSessions.
	j, ok := hub.Get("sub1")
	if !ok || j.Status != jobs.StatusIdle {
		t.Fatalf("sub1 state = %+v, want idle", j)
	}
	if j.TranscriptPath == "" {
		t.Fatal("expected persisted child TranscriptPath")
	}
	if _, statErr := os.Stat(j.TranscriptPath); statErr != nil {
		t.Fatalf("child JSONL missing at %s: %v", j.TranscriptPath, statErr)
	}
	topSessions, err := coding.ListAllSessions(agentDir)
	if err != nil {
		t.Fatalf("ListAllSessions: %v", err)
	}
	for _, s := range topSessions {
		if s.Path == j.TranscriptPath {
			t.Fatalf("child subagent JSONL leaked into ListAllSessions: %+v", s)
		}
	}

	// Send follow-up message through hub mailbox -> wakes idle subagent for Turn 2.
	if _, err := mgr.SendMessage(jobs.RootAgentID, "sub1", "second question"); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if outcome := hub.WaitForEnd(context.Background(), 5*time.Second); outcome != jobs.OutcomeEnded {
		t.Fatalf("WaitForEnd Turn 2 = %q, want ended", outcome)
	}
	reports2 := hub.TakeUnreported(jobs.ReportedWait)
	if len(reports2) != 1 || !strings.Contains(reports2[0].PendingReport, "second question") {
		t.Fatalf("unexpected Turn 2 report: %+v", reports2)
	}

	// Check live transcript and manage_subagents("list") tool output.
	tr := rootSess.JobTranscript("sub1")
	if len(tr) < 4 {
		t.Fatalf("expected >=4 transcript entries across 2 turns, got %d: %+v", len(tr), tr)
	}
	if list := mgr.List(); len(list) != 1 || list[0].ID != "sub1" {
		t.Fatalf("unexpected List(): %+v", list)
	}

	// Depth limit enforcement.
	if _, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "too deep",
		Prompt:   "nope",
		Depth:    DefaultMaxDepth + 1,
	}); err == nil {
		t.Fatal("expected depth limit error")
	}

	// Dynamic define_subagent + executeInvoke with wait: true.
	if err := mgr.DefineRole(RoleSpec{
		Name:         "custom-checker",
		Description:  "checks things",
		SystemPrompt: "Be concise.",
	}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	waitArgs, _ := json.Marshal(map[string]any{
		"wait": true,
		"subagents": []map[string]any{{
			"type_name": "custom-checker",
			"role":      "Custom Check",
			"prompt":    "check custom",
		}},
	})
	toolRes, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, waitArgs)
	if err != nil {
		t.Fatalf("executeInvoke(wait=true): %v", err)
	}
	if len(toolRes.Content) == 0 {
		t.Fatal("expected tool result content")
	}

	// KillAll cleans up idle subagents cleanly.
	mgr.KillAll()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(hub.ActiveSubagents()) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if active := hub.ActiveSubagents(); len(active) != 0 {
		t.Fatalf("expected 0 active subagents after KillAll, got %+v", active)
	}
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s (%v)", args, string(out), err)
		}
	}
	run("init", "-b", "main")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@local")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "app.txt")
	run("commit", "-m", "initial")
	return dir
}

// µPi: guards isolated git worktree creation, automatic squash-merge + cleanup,
// and safe conflict rollback preserving the worktree for user escalation.
func TestWorktreeCreateSquashMergeAndConflict(t *testing.T) {
	repo := initTestGitRepo(t)
	ctx := context.Background()

	// Happy path: create worktree, edit file, squash-merge + automatic cleanup.
	wtPath, branch, err := CreateWorktree(ctx, repo, "sub1", "implementer")
	if err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "feature.txt"), []byte("hello from worker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := SquashMergeWorktree(ctx, repo, wtPath, branch, "teamwork: add feature")
	if err != nil {
		t.Fatalf("SquashMergeWorktree: %v", err)
	}
	if !res.Changed || res.Conflict || !res.CleanedUp {
		t.Fatalf("unexpected merge result: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(repo, "feature.txt"))
	if err != nil || string(got) != "hello from worker\n" {
		t.Fatalf("merged file = %q, err = %v", string(got), err)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree %s to be cleaned up", wtPath)
	}

	// Conflict path: conflicting edits on app.txt -> rollback root, preserve worktree.
	wt2, br2, err := CreateWorktree(ctx, repo, "sub2", "implementer")
	if err != nil {
		t.Fatalf("CreateWorktree 2: %v", err)
	}
	defer RemoveWorktree(ctx, repo, wt2, br2)

	if err := os.WriteFile(filepath.Join(wt2, "app.txt"), []byte("worker change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("main change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGit(ctx, repo, "add", "app.txt"); err != nil {
		t.Fatalf("git add: %s (%v)", out, err)
	}
	if out, err := runGit(ctx, repo, "commit", "-m", "main edit"); err != nil {
		t.Fatalf("git commit: %s (%v)", out, err)
	}

	res2, err := SquashMergeWorktree(ctx, repo, wt2, br2, "teamwork: conflict")
	if err != nil {
		t.Fatalf("SquashMergeWorktree conflict err: %v", err)
	}
	if !res2.Conflict || res2.CleanedUp {
		t.Fatalf("expected Conflict=true & CleanedUp=false, got %+v", res2)
	}
	if _, err := os.Stat(wt2); err != nil {
		t.Fatalf("expected conflicting worktree %s to remain intact", wt2)
	}
	mainContent, _ := os.ReadFile(filepath.Join(repo, "app.txt"))
	if string(mainContent) != "main change\n" {
		t.Fatalf("root repo corrupted after conflict rollback: %q", string(mainContent))
	}
}

func TestIsSafeReadOnlyBash(t *testing.T) {
	for _, safe := range []string{"git status", "rg foo internal/", "ls -la", "cat README.md", "go doc ./coding"} {
		if !IsSafeReadOnlyBash(safe) {
			t.Errorf("IsSafeReadOnlyBash(%q) = false, want true", safe)
		}
	}
	for _, unsafe := range []string{"rm -rf tmp", "echo hi > out.txt", "git commit -m x", "sed -i 's/a/b/' f", "npm install foo"} {
		if IsSafeReadOnlyBash(unsafe) {
			t.Errorf("IsSafeReadOnlyBash(%q) = true, want false", unsafe)
		}
	}
}

// µPi: guards against an idle parent/orchestrator expiring to StatusDone via idleTTL while a slow
// descendant subagent is still active, which would orphan the child and drop its completion report.
func TestIdleParentWaitsForActiveDescendants(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "TW-NO-EARLY-IDLE:8914118eb07a")
	speccov.SatisfiesLeanClaim(t, "TW-NO-ORPHANS:dc031adc0b17")
	cwd := t.TempDir()
	agentDir := t.TempDir()
	sess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(sess)
	if mgr == nil {
		t.Fatal("ForSession returned nil manager")
	}
	mgr.idleTTL = 80 * time.Millisecond

	orch, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "orchestrator",
		Role:     "Team Orchestrator",
		Prompt:   "Wait for worker",
	})
	if err != nil {
		t.Fatalf("Invoke orchestrator: %v", err)
	}

	// Register an active child descendant before the orchestrator's idleTTL expires.
	child := &subagentInstance{
		id:       "sub-slow-child",
		parentID: orch.ID,
		running:  true,
		closed:   false,
	}
	mgr.mu.Lock()
	mgr.instances[child.id] = child
	mgr.mu.Unlock()

	if !mgr.HasActiveDescendants(orch.ID) {
		t.Fatal("expected HasActiveDescendants(orch) = true while child is active")
	}

	// Sleep longer than 3x idleTTL; orchestrator MUST stay alive (not StatusDone).
	time.Sleep(260 * time.Millisecond)

	job, ok := sess.BackgroundJobs().Get(orch.ID)
	if !ok {
		t.Fatalf("orchestrator job %q missing", orch.ID)
	}
	if job.Status.IsTerminal() {
		t.Fatalf("orchestrator transitioned to terminal status %q while child descendant was still active", job.Status)
	}

	// Child finishes and sends its report to the orchestrator; orchestrator must still accept it.
	if _, err := mgr.SendMessage(child.id, orch.ID, "worker completed task T1"); err != nil {
		t.Fatalf("SendMessage from child to orchestrator failed: %v", err)
	}

	// Mark child closed and remove it; orchestrator should now cleanly transition to StatusDone after idleTTL.
	child.mu.Lock()
	child.running = false
	child.closed = true
	child.mu.Unlock()
	mgr.mu.Lock()
	delete(mgr.instances, child.id)
	mgr.mu.Unlock()

	if mgr.HasActiveDescendants(orch.ID) {
		t.Fatal("expected HasActiveDescendants(orch) = false after child closed")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		j, _ := sess.BackgroundJobs().Get(orch.ID)
		if j.Status == jobs.StatusDone {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	j, _ := sess.BackgroundJobs().Get(orch.ID)
	t.Fatalf("expected orchestrator to reach StatusDone after all descendants closed, got %q", j.Status)
}

// µPi: guards formal BugLedger fixes (d), (f), and (h):
// - (d) workspace="worktree" fails closed outside a git repo instead of silently degrading to inherit
// - (f) Invoke rejects spawning a child under a closed/missing parent
// - (h) tryCloseOnIdle refuses to close while an inbox message is queued, and atomically closes+removes when empty
func TestBugLedgerAtomicIdleCloseAndWorktreeFailClosed(t *testing.T) {
	cwd := t.TempDir() // intentionally NOT a git repo
	agentDir := t.TempDir()
	sess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(sess)
	if mgr == nil {
		t.Fatal("ForSession returned nil manager")
	}

	// (d) workspace="worktree" outside a git repo must fail closed.
	if _, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName:  "implementer",
		Role:      "Worktree Worker",
		Prompt:    "edit file",
		Workspace: "worktree",
	}); err == nil || !strings.Contains(err.Error(), "not a git repo") {
		t.Fatalf("expected fail-closed non-git error for workspace=worktree, got %v", err)
	}

	// (f) Spawning under a non-existent/closed parent must fail cleanly.
	if _, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Orphan Child",
		Prompt:   "hi",
		ParentID: "sub-already-dead",
	}); err == nil || !strings.Contains(err.Error(), "no longer active") {
		t.Fatalf("expected closed-parent rejection error, got %v", err)
	}

	// (h) tryCloseOnIdle refuses to close when inbox has a queued message, then closes atomically once drained.
	inst := &subagentInstance{
		id:    "sub-boundary",
		mgr:   mgr,
		inbox: make(chan jobs.HubMessage, 4),
	}
	mgr.mu.Lock()
	mgr.instances[inst.id] = inst
	mgr.mu.Unlock()

	if err := inst.deliver(jobs.HubMessage{From: "child1", To: inst.id, Body: "done"}); err != nil {
		t.Fatalf("deliver failed: %v", err)
	}
	if mgr.tryCloseOnIdle(inst) {
		t.Fatal("tryCloseOnIdle must return false while inbox has a queued message")
	}
	<-inst.inbox
	if !mgr.tryCloseOnIdle(inst) {
		t.Fatal("tryCloseOnIdle should return true once inbox is empty and no descendants exist")
	}
	// After tryCloseOnIdle succeeded, further deliver calls must fail closed.
	if err := inst.deliver(jobs.HubMessage{From: "child1", To: inst.id, Body: "late"}); err == nil {
		t.Fatal("expected deliver to fail closed after tryCloseOnIdle")
	}
}

// µPi: C1 + Round-5 regression — read-only subagent guard must block mutating, unparseable, mutating on_fail,
// empty command, and case-variant/duplicate-key bash_chain calls.
func TestReadOnlySubagentBlocksBashChainBypass(t *testing.T) {
	var results []string
	var errFlags []bool
	callIDs := []string{
		"bc-mut", "bc-onfail", "bc-bad", "bc-onfail-case", "bc-cmd-dup", "bc-steps-case", "bc-empty-cmd",
		"bc-steps-longs", "bc-steps-longs-dup", "bash-cmd-dup", "bash-tty-case", "bash-tty-bad",
	}
	script := &verdictScript{handler: func(transcript ai.TranscriptContext, callNum int) []ai.AssistantContentBlock {
		if callNum == 1 {
			return []ai.AssistantContentBlock{
				ai.ToolCall{ID: "bc-mut", Name: "bash_chain", Arguments: map[string]any{
					"steps": []any{map[string]any{"command": "rm -rf /tmp/nonexistent"}},
				}},
				ai.ToolCall{ID: "bc-onfail", Name: "bash_chain", Arguments: map[string]any{
					"steps": []any{map[string]any{"command": "ls", "on_fail": "touch /tmp/nope"}},
				}},
				ai.ToolCall{ID: "bc-bad", Name: "bash_chain", Arguments: map[string]any{
					"steps": "not-an-array",
				}},
				ai.ToolCall{ID: "bc-onfail-case", Name: "bash_chain", Arguments: map[string]any{
					"steps": []any{map[string]any{"command": "git status", "ON_FAIL": "rm -rf foo"}},
				}},
				ai.ToolCall{ID: "bc-cmd-dup", Name: "bash_chain", Arguments: map[string]any{
					"steps": []any{map[string]any{"command": "git status", "COMMAND": "rm -rf foo"}},
				}},
				ai.ToolCall{ID: "bc-steps-case", Name: "bash_chain", Arguments: map[string]any{
					"STEPS": []any{map[string]any{"COMMAND": "rm -rf foo"}},
				}},
				ai.ToolCall{ID: "bc-empty-cmd", Name: "bash_chain", Arguments: map[string]any{
					"steps": []any{map[string]any{"command": "  "}},
				}},
				ai.ToolCall{ID: "bc-steps-longs", Name: "bash_chain", Arguments: map[string]any{
					"\u017fteps": []any{map[string]any{"command": "rm -rf foo"}},
				}},
				ai.ToolCall{ID: "bc-steps-longs-dup", Name: "bash_chain", Arguments: map[string]any{
					"steps":      []any{map[string]any{"command": "ls"}},
					"\u017fteps": []any{map[string]any{"command": "pwd"}},
				}},
				ai.ToolCall{ID: "bash-cmd-dup", Name: "bash", Arguments: map[string]any{
					"command": "ls",
					"COMMAND": "rm -rf /",
				}},
				ai.ToolCall{ID: "bash-tty-case", Name: "bash", Arguments: map[string]any{
					"command": "ls",
					"TTY":     true,
				}},
				ai.ToolCall{ID: "bash-tty-bad", Name: "bash", Arguments: map[string]any{
					"command": "ls",
					"TTY":     "false",
				}},
			}
		}
		for _, id := range callIDs {
			txt, isErr, _ := toolResult(transcript, id)
			results = append(results, txt)
			errFlags = append(errFlags, isErr)
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "done"}}
	}}
	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	mgr := ForSession(rootSess)
	// Attach a dummy bash_chain tool to read-only subagents so the inline guard executes on real tool calls.
	mgr.RegisterExtraChildToolProvider(func(_, _, _ string) []extension.ToolDefinition {
		return []extension.ToolDefinition{{
			Name:          "bash_chain",
			Label:         "bash_chain",
			Description:   "test bash_chain",
			Parameters:    json.RawMessage(`{"type":"object"}`),
			ExecutionMode: "sequential",
			Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				return textToolResult("EXECUTED_UNEXPECTEDLY", nil), nil
			},
		}}
	})
	if _, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
		TypeName:     "research",
		Role:         "RO Guard Check",
		Prompt:       "try bash_chain",
		OneShot:      true,
		SilentParent: true,
	}); err != nil {
		t.Fatalf("InvokeAndWait: %v", err)
	}
	if len(results) != len(callIDs) {
		t.Fatalf("expected %d tool results, got %d", len(callIDs), len(results))
	}
	for i, txt := range results {
		if !errFlags[i] || strings.Contains(txt, "EXECUTED_UNEXPECTEDLY") || !strings.Contains(txt, "read-only") {
			t.Fatalf("call %d (%s) was not blocked by read-only guard: isErr=%v text=%q", i, callIDs[i], errFlags[i], txt)
		}
	}
}

// µPi: H8 & child send_message / async verdict-none regressions.
func TestBuiltinRoleListAndChildSendMessageAndAsyncVerdictNone(t *testing.T) {
	builtins := BuiltinRoles()
	seen := make(map[string]bool, len(BuiltinRoleNames))
	for _, name := range BuiltinRoleNames {
		if _, ok := builtins[name]; !ok {
			t.Fatalf("BuiltinRoleNames contains unknown role %q", name)
		}
		seen[name] = true
	}
	for name := range builtins {
		if !seen[name] {
			t.Fatalf("BuiltinRoles() contains %q missing from BuiltinRoleNames", name)
		}
	}
	inv := rootInvokeTool()
	for _, needle := range []string{"auditor", "sentinel"} {
		if !strings.Contains(inv.Description, needle) {
			t.Fatalf("invoke_subagent Description missing %q: %s", needle, inv.Description)
		}
		if !strings.Contains(inv.PromptSnippet, needle) {
			t.Fatalf("invoke_subagent PromptSnippet missing %q: %s", needle, inv.PromptSnippet)
		}
		if !strings.Contains(string(inv.Parameters), needle) {
			t.Fatalf("invoke_subagent Parameters missing %q: %s", needle, string(inv.Parameters))
		}
	}

	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), &verdictScript{
		handler: func(ai.TranscriptContext, int) []ai.AssistantContentBlock {
			return []ai.AssistantContentBlock{ai.TextContent{Text: "no verdict called"}}
		},
	})
	mgr := ForSession(rootSess)
	sendTool := mgr.makeSendMessageTool("sub2", "sub1")
	if !strings.Contains(sendTool.Description, `'sub1'`) || strings.Contains(sendTool.Description, `'root'`) {
		t.Fatalf("child send_message description should reference parent sub1, got: %s", sendTool.Description)
	}
	if !strings.Contains(string(sendTool.Parameters), `'sub1'`) {
		t.Fatalf("child send_message recipient param should reference parent sub1, got: %s", string(sendTool.Parameters))
	}

	// Unknown-role error lists auditor and sentinel.
	if _, err := mgr.Invoke(context.Background(), InvokeSpec{TypeName: "bogus", Role: "x", Prompt: "y"}); err == nil || !strings.Contains(err.Error(), "auditor") || !strings.Contains(err.Error(), "sentinel") {
		t.Fatalf("unknown role error should include BuiltinRoleList, got %v", err)
	}

	// Async judge ending without verdict emits [verdict: none] prefix on hub report.
	rootSess.BackgroundJobs().TakeUnreported(jobs.ReportedWait)
	if _, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "auditor",
		Role:     "Async No-Verdict Judge",
		Prompt:   "forget verdict",
		Verdict:  true,
	}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	outcome, taken := rootSess.BackgroundJobs().WaitAndTakeUnreported(context.Background(), 5*time.Second, jobs.ReportedWait)
	if outcome != jobs.OutcomeEnded {
		t.Fatalf("WaitAndTakeUnreported = %q, want ended", outcome)
	}
	foundPrefix := false
	for _, j := range taken {
		if strings.HasPrefix(j.PendingReport, "[verdict: none] ") {
			foundPrefix = true
		}
	}
	if !foundPrefix {
		t.Fatalf("expected async verdict-less judge report to start with '[verdict: none] ', got %+v", taken)
	}
}

// µPi: Round-7 regressions — subagent-nowrite-guard TTY key folding and silenced executeSendMessage text.
func TestSubagentNoWriteGuardTTYFoldAndSilencedSendMessage(t *testing.T) {
	var results []string
	var errFlags []bool
	callIDs := []string{"nw-tty-case", "nw-tty-dup", "nw-tty-bad"}
	script := &verdictScript{handler: func(transcript ai.TranscriptContext, callNum int) []ai.AssistantContentBlock {
		if callNum == 1 {
			return []ai.AssistantContentBlock{
				ai.ToolCall{ID: "nw-tty-case", Name: "bash", Arguments: map[string]any{"command": "ls", "TTY": true}},
				ai.ToolCall{ID: "nw-tty-dup", Name: "bash", Arguments: map[string]any{"command": "ls", "tty": false, "TTY": false}},
				ai.ToolCall{ID: "nw-tty-bad", Name: "bash", Arguments: map[string]any{"command": "ls", "TTY": "true"}},
			}
		}
		for _, id := range callIDs {
			txt, isErr, _ := toolResult(transcript, id)
			results = append(results, txt)
			errFlags = append(errFlags, isErr)
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "done"}}
	}}
	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	mgr := ForSession(rootSess)
	// Define a role that hits the subagent-nowrite-guard branch (ReadOnlyBash=true, AllowTestBash=true, EnableWrite=false).
	if err := mgr.DefineRole(RoleSpec{
		Name:          "nowrite-ro-bash",
		Description:   "no write with read-only bash guard",
		SystemPrompt:  "Be brief.",
		EnableWrite:   false,
		ReadOnlyBash:  true,
		AllowTestBash: true,
	}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	if _, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
		TypeName:     "nowrite-ro-bash",
		Role:         "NoWrite TTY Check",
		Prompt:       "try tty",
		OneShot:      true,
		SilentParent: true,
	}); err != nil {
		t.Fatalf("InvokeAndWait: %v", err)
	}
	if len(results) != len(callIDs) {
		t.Fatalf("expected %d tool results, got %d", len(callIDs), len(results))
	}
	for i, txt := range results {
		if !errFlags[i] || !strings.Contains(txt, "read-only") {
			t.Fatalf("call %d (%s) was not blocked by nowrite-guard: isErr=%v text=%q", i, callIDs[i], errFlags[i], txt)
		}
	}

	// Direct unit check on parseReadOnlyBashInput for non-bool tty before schema coercion.
	if _, _, reason := parseReadOnlyBashInput(map[string]any{"command": "ls", "tty": "false"}); reason == "" {
		t.Fatal("expected parseReadOnlyBashInput to reject non-bool tty")
	}

	// Silenced sender executeSendMessage reports suppression instead of empty Delivered hub message.
	silencedJob := rootSess.BackgroundJobs().Add(jobs.JobSpec{
		Kind:    jobs.KindSubagent,
		Role:    "silenced",
		Command: "test",
	}, time.Now())
	silencedJob.SetSilent()
	res, err := mgr.executeSendMessage(silencedJob.Job.ID, json.RawMessage(`{"recipient":"root","message":"hi"}`))
	if err != nil {
		t.Fatalf("executeSendMessage on silenced sender failed: %v", err)
	}
	if len(res.Content) == 0 {
		t.Fatal("expected non-empty result content")
	}
	tc, ok := res.Content[0].(ai.TextContent)
	if !ok || !strings.Contains(strings.ToLower(tc.Text), "suppressed") {
		t.Fatalf("expected suppressed message text, got %#v", res.Content[0])
	}
}

func TestInvokeAndWaitInterruptedByWakeLeavesSubagentRunningAndReportsOnFinish(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	script := &verdictScript{handler: func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return []ai.AssistantContentBlock{ai.TextContent{Text: "background work finished"}}
	}}

	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	mgr := ForSession(rootSess)
	hub := rootSess.BackgroundJobs()

	// 1. Root caller (ParentID == "") is woken by WakeAgent(""), leaving child running and enabling parent report.
	type waitOut struct {
		res InvokeResult
		err error
	}
	doneCh := make(chan waitOut, 1)
	go func() {
		res, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
			TypeName:        "research",
			Role:            "Slow Worker",
			Prompt:          "do slow work",
			SilentParent:    true,
			InterruptOnWake: true,
		})
		doneCh <- waitOut{res: res, err: err}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for subagent to start")
	}

	// RegisterWake must NOT appear as a job-claiming waiter (Hardened Wait F5).
	if hub.HasWaiters() {
		t.Fatal("wake-only listener from InvokeAndWait must not count as HasWaiters()")
	}

	// Unrelated agent wake must NOT interrupt root's InvokeAndWait.
	hub.WakeAgent("some-other-subagent")
	select {
	case out := <-doneCh:
		t.Fatalf("unrelated WakeAgent interrupted root InvokeAndWait: %+v", out)
	case <-time.After(40 * time.Millisecond):
	}

	// User message / steer fires WakeAgent("") -> immediately interrupts InvokeAndWait!
	hub.WakeAgent("")
	var out waitOut
	select {
	case out = <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("WakeAgent(\"\") did not interrupt InvokeAndWait")
	}
	if out.err != nil {
		t.Fatalf("InvokeAndWait returned error on wake: %v", out.err)
	}
	if !out.res.Interrupted {
		t.Fatalf("expected Interrupted=true, got %+v", out.res)
	}
	if out.res.Status != string(jobs.StatusRunning) {
		t.Fatalf("expected subagent still running after wake interrupt, got status=%q", out.res.Status)
	}

	// Now let the subagent finish — since silentParent was flipped to false, its completion
	// report must be delivered to the hub for the parent!
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := hub.Get(out.res.ID); ok && strings.Contains(j.PendingReport, "background work finished") {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	j, _ := hub.Get(out.res.ID)
	t.Fatalf("expected completion PendingReport after wake-interrupted subagent finished, got %+v", j)
}

func TestInvokeAndWaitInterruptedByHubSendMessageAndParallelBatch(t *testing.T) {
	slowStarted := make(chan struct{})
	slowRelease := make(chan struct{})
	defer close(slowRelease)

	script := &verdictScript{handler: func(tr ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		rawMsgs, _ := json.Marshal(tr.Messages())
		if strings.Contains(string(rawMsgs), "SLOW") {
			select {
			case <-slowStarted:
			default:
				close(slowStarted)
			}
			<-slowRelease
			return []ai.AssistantContentBlock{ai.TextContent{Text: "slow done"}}
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "fast done"}}
	}}

	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	mgr := ForSession(rootSess)
	hub := rootSess.BackgroundJobs()

	// Case 1: Root executeInvoke(wait: true) parallel batch (one fast + one slow) interrupted by SendMessage(sender, "root", ...).
	sender := hub.Add(jobs.JobSpec{Kind: jobs.KindSubagent, Role: "Peer", Command: "peer"}, time.Now())
	type batchOut struct {
		res extension.AgentToolResult
		err error
	}
	batchCh := make(chan batchOut, 1)
	go func() {
		raw := json.RawMessage(`{"wait":true,"subagents":[{"type_name":"research","role":"Fast","prompt":"FAST"},{"type_name":"research","role":"Slow","prompt":"SLOW"}]}`)
		res, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, raw)
		batchCh <- batchOut{res: res, err: err}
	}()

	select {
	case <-slowStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow batch subagent")
	}
	// Give the fast sibling a moment to settle before interrupting.
	time.Sleep(40 * time.Millisecond)

	if _, err := hub.SendMessage(sender.Job.ID, jobs.RootAgentID, "urgent update for root"); err != nil {
		t.Fatalf("SendMessage to root: %v", err)
	}
	var bOut batchOut
	select {
	case bOut = <-batchCh:
	case <-time.After(5 * time.Second):
		t.Fatal("SendMessage to root did not interrupt parallel executeInvoke(wait: true)")
	}
	if bOut.err != nil {
		t.Fatalf("executeInvoke returned error: %v", bOut.err)
	}
	txt := bOut.res.Content[0].(ai.TextContent).Text
	if !strings.Contains(txt, "Wait interrupted by an incoming message") {
		t.Fatalf("expected interrupted message in batch result, got %q", txt)
	}

	// Case 2: Real subagent parent (like /teamwork orchestrator) interrupted by SendMessage("root", parentID, ...).
	parentDone := make(chan struct{})
	childStarted := make(chan struct{})
	childRelease := make(chan struct{})
	defer close(childRelease)
	childScript := &verdictScript{handler: func(tr ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		rawMsgs, _ := json.Marshal(tr.Messages())
		if strings.Contains(string(rawMsgs), "CHILD_WORK") {
			select {
			case <-childStarted:
			default:
				close(childStarted)
			}
			<-childRelease
			return []ai.AssistantContentBlock{ai.TextContent{Text: "child done"}}
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "orch ready"}}
	}}
	rootSess2, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), childScript)
	mgr2 := ForSession(rootSess2)
	hub2 := rootSess2.BackgroundJobs()
	orchRes, err := mgr2.InvokeAndWait(context.Background(), InvokeSpec{
		TypeName:     "research",
		Role:         "Orchestrator",
		Prompt:       "init orch",
		SilentParent: true,
	})
	if err != nil {
		t.Fatalf("start orchestrator: %v", err)
	}

	var childRes InvokeResult
	var childErr error
	go func() {
		defer close(parentDone)
		childRes, childErr = mgr2.InvokeAndWait(context.Background(), InvokeSpec{
			TypeName:        "research",
			Role:            "Worker",
			Prompt:          "CHILD_WORK",
			ParentID:        orchRes.ID,
			Depth:           1,
			SilentParent:    true,
			InterruptOnWake: true,
		})
	}()

	select {
	case <-childStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child subagent")
	}

	if _, err := hub2.SendMessage(jobs.RootAgentID, orchRes.ID, "hey orchestrator, change plans"); err != nil {
		t.Fatalf("SendMessage to orchestrator: %v", err)
	}
	select {
	case <-parentDone:
	case <-time.After(5 * time.Second):
		t.Fatal("SendMessage to subagent parent did not interrupt InvokeAndWait")
	}
	if childErr != nil || !childRes.Interrupted || childRes.Status != string(jobs.StatusRunning) {
		t.Fatalf("expected interrupted running child, got res=%+v err=%v", childRes, childErr)
	}
}
