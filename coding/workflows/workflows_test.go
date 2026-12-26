package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/speccov"
)

// scriptedProvider returns scripted assistant messages (text and/or tool calls) for deterministic workflow tests.
type scriptedProvider struct {
	id      string
	mu      sync.Mutex
	handler func(transcript ai.TranscriptContext, callNum int) []ai.AssistantContentBlock
	calls   int
}

func (p *scriptedProvider) ID() string   { return p.id }
func (p *scriptedProvider) Close() error { return nil }

func (p *scriptedProvider) Stream(_ context.Context, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	h := p.handler
	p.mu.Unlock()

	blocks := h(transcript, n)
	stopReason := ai.StopReasonStop
	for _, b := range blocks {
		if _, ok := b.(ai.ToolCall); ok {
			stopReason = ai.StopReasonToolUse
			break
		}
	}
	msg := &ai.AssistantMessage{
		Provider:   p.id,
		Model:      "test-model",
		StopReason: stopReason,
		Content:    blocks,
	}
	s := ai.NewAssistantMessageEventStream()
	_ = s.Push(ai.StartEvent{Partial: msg})
	for i, b := range blocks {
		switch v := b.(type) {
		case ai.TextContent:
			_ = s.Push(ai.TextStartEvent{ContentIndex: i})
			_ = s.Push(ai.TextDeltaEvent{ContentIndex: i, Delta: v.Text})
			_ = s.Push(ai.TextEndEvent{ContentIndex: i, Content: v.Text})
		case ai.ToolCall:
			_ = s.Push(ai.ToolCallStartEvent{ContentIndex: i})
			_ = s.Push(ai.ToolCallEndEvent{ContentIndex: i, ToolCall: v})
		}
	}
	_ = s.Push(ai.DoneEvent{Reason: stopReason, Message: msg})
	return s, nil
}

type fakeAskUI struct {
	extension.UIContext
	askFn    func(req extension.AskQuestionsRequest) extension.AskQuestionsResponse
	selectFn func(title string, options []string) string
	notices  []string
	statuses map[string]string
	mu       sync.Mutex
}

func newFakeAskUI() *fakeAskUI {
	return &fakeAskUI{
		UIContext: extension.NoopUIContext,
		statuses:  make(map[string]string),
	}
}

func (f *fakeAskUI) AskQuestions(_ context.Context, req extension.AskQuestionsRequest) (extension.AskQuestionsResponse, error) {
	if f.askFn != nil {
		return f.askFn(req), nil
	}
	return extension.AskQuestionsResponse{Cancelled: true}, nil
}

func (f *fakeAskUI) Select(_ context.Context, title string, options []string, _ extension.ExtensionUIDialogOptions) (string, error) {
	if f.selectFn != nil {
		return f.selectFn(title, options), nil
	}
	if len(options) > 0 {
		return options[0], nil
	}
	return "", context.Canceled
}

func (f *fakeAskUI) Notify(msg, _ string) {
	f.mu.Lock()
	f.notices = append(f.notices, msg)
	f.mu.Unlock()
}

func (f *fakeAskUI) SetStatus(k, v string) {
	f.mu.Lock()
	f.statuses[k] = v
	f.mu.Unlock()
}

func newWorkflowTestSession(t *testing.T, handler func(transcript ai.TranscriptContext, callNum int) []ai.AssistantContentBlock, ui extension.UIContext, extraSettings map[string]any) (*coding.Session, *coding.AgentSessionServices) {
	t.Helper()
	agentDir := t.TempDir()
	cwd := t.TempDir()
	authJSON := `{"openai":{"type":"api_key","key":"test-key"}}`
	if err := os.WriteFile(filepath.Join(agentDir, "auth.json"), []byte(authJSON), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	if extraSettings != nil {
		raw, err := json.Marshal(extraSettings)
		if err != nil {
			t.Fatalf("marshal settings: %v", err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), raw, 0o644); err != nil {
			t.Fatalf("write settings.json: %v", err)
		}
	}

	prov := &scriptedProvider{id: "openai", handler: handler}
	model := &ai.Model{
		ID:          "test-model",
		DisplayName: "Test Model",
		Provider:    prov,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: prov.ID(),
			Reasoning:  true,
		},
		Capabilities: ai.ModelCapabilities{
			ContextWindow: 128000,
			MaxThinking:   ai.ThinkingLevelHigh,
		},
	}
	svcs, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      cwd,
		AgentDir: agentDir,
		ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
			NoExtensions:             true,
			NoSkills:                 true,
			NoPromptTemplates:        true,
			NoThemes:                 true,
			ExtensionFactories:       []extension.InlineExtension{subagents.InlineExtension(), InlineExtension()},
			AdditionalExtensionPaths: []string{"builtin:subagents", "builtin:workflows"},
		},
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionServices: %v", err)
	}
	if err := svcs.ModelRuntime().SetRuntimeApiKey(context.Background(), "openai", "test-key"); err != nil {
		svcs.Close()
		t.Fatalf("SetRuntimeApiKey: %v", err)
	}
	sm, err := coding.SessionManagerFor(svcs, coding.SessionStartOptions{})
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
	if err := res.Session.ValidatePromptModelAuth(context.Background()); err != nil {
		t.Fatalf("ValidatePromptModelAuth failed: %v", err)
	}
	if ui == nil {
		ui = extension.NoopUIContext
	}
	if err := res.Session.BindExtensions(context.Background(), coding.ExtensionBindings{
		UIContext: ui,
		Mode:      extension.ModeRPC,
	}); err != nil {
		_ = res.Session.Close()
		svcs.Close()
		t.Fatalf("BindExtensions: %v", err)
	}
	t.Cleanup(func() {
		releaseSession(res.Session)
		subagents.ReleaseSession(res.Session)
		_ = res.Session.Close()
		svcs.Close()
	})
	return res.Session, svcs
}

func promptAndWaitSettled(t *testing.T, sess *coding.Session, prompt string) {
	t.Helper()
	settled := make(chan struct{}, 4)
	var seen []string
	var mu sync.Mutex
	unsub := sess.Subscribe(func(ev agent.AgentEvent) {
		mu.Lock()
		seen = append(seen, fmt.Sprintf("%T", ev))
		mu.Unlock()
		if _, ok := ev.(agent.AgentSettledEvent); ok {
			select {
			case settled <- struct{}{}:
			default:
			}
		}
	})
	defer unsub()
	if err := sess.Prompt(context.Background(), prompt); err != nil {
		t.Fatalf("Prompt(%q) failed: %v", prompt, err)
	}
	select {
	case <-settled:
	case <-time.After(3 * time.Second):
		mu.Lock()
		evList := append([]string(nil), seen...)
		mu.Unlock()
		t.Fatalf("Prompt(%q) timed out waiting for AgentSettledEvent (events=%v, lastErr=%q)", prompt, evList, sess.Agent().ErrorMessage())
	}
}

func promptContains(transcript ai.TranscriptContext, needle string) bool {
	for _, m := range transcript.Messages() {
		if msg, ok := m.(ai.UserMessage); ok {
			switch c := msg.Content.(type) {
			case ai.UserText:
				if strings.Contains(string(c), needle) {
					return true
				}
			case ai.UserContentBlocks:
				for _, b := range c {
					if tc, ok := b.(ai.TextContent); ok && strings.Contains(tc.Text, needle) {
						return true
					}
				}
			}
		}
	}
	return false
}

// verdictTurn is a judge subagent's scripted reply: it records the decision, and the call ends its turn.
func verdictTurn(id, decision, summary string) []ai.AssistantContentBlock {
	return []ai.AssistantContentBlock{ai.ToolCall{ID: id, Name: "verdict", Arguments: map[string]any{"decision": decision, "summary": summary}}}
}

// toolResultText is the text content of a tool result.
func toolResultText(res extension.AgentToolResult) string {
	var text string
	for _, b := range res.Content {
		if tc, ok := b.(ai.TextContent); ok {
			text += tc.Text
		}
	}
	return text
}

// µPi: guards ask_question tool (native AskQuestionsUIContext + Select/Input fallback) and /grill-me mode.
func TestAskQuestionAndGrillMe(t *testing.T) {
	ui := newFakeAskUI()
	ui.askFn = func(req extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{
				ID:       req.Questions[0].ID,
				Question: req.Questions[0].Question,
				Selected: []string{req.Questions[0].Options[0].Label},
			}},
		}
	}

	var sawGrillContext bool
	sess, _ := newWorkflowTestSession(t, func(req ai.TranscriptContext, n int) []ai.AssistantContentBlock {
		if promptContains(req, "[WORKFLOW: /grill-me ACTIVE]") {
			sawGrillContext = true
		}
		if n == 1 {
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:   "tc-ask",
					Name: "ask_question",
					Arguments: map[string]any{
						"title": "Architecture",
						"questions": []any{
							map[string]any{
								"question": "Which DB?",
								"options": []any{
									map[string]any{"label": "SQLite", "recommended": true},
									map[string]any{"label": "Postgres"},
								},
							},
						},
					},
				},
			}
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "Locked SQLite."}}
	}, ui, nil)

	promptAndWaitSettled(t, sess, "/grill-me cache layer")
	if !sawGrillContext {
		t.Fatal("expected /grill-me instructions injected into prompt context")
	}
	if snap := sess.WorkflowSnapshot(); snap.ActiveMode != "grill" {
		t.Fatalf("activeMode = %q, want grill", snap.ActiveMode)
	}
	if err := sess.Prompt(context.Background(), "/grill-me stop"); err != nil {
		t.Fatalf("/grill-me stop failed: %v", err)
	}
	if snap := sess.WorkflowSnapshot(); snap.ActiveMode != "" {
		t.Fatalf("after stop activeMode = %q, want empty", snap.ActiveMode)
	}
}

// µPi: guards /plan strict read-only tool blocking, session artifact persistence, and approval gate execution.
func TestPlanReadOnlyGuardAndArtifactPersistence(t *testing.T) {
	var sawWriteBlocked bool
	sess, _ := newWorkflowTestSession(t, func(req ai.TranscriptContext, n int) []ai.AssistantContentBlock {
		switch n {
		case 1:
			// Attempt write in read-only /plan mode (must be blocked by OnToolCall) AND call plan_update.
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:        "tc-write",
					Name:      "write",
					Arguments: map[string]any{"path": "bad.txt", "content": "nope"},
				},
				ai.ToolCall{
					ID:   "tc-plan",
					Name: "plan_update",
					Arguments: map[string]any{
						"title":    "Add Auth",
						"markdown": "# Add Auth\n1. Token\n2. Middleware\n",
						"steps":    []any{"Add token parser", "Wire middleware"},
					},
				},
			}
		case 2:
			// Check that tool result reported write was blocked.
			for _, m := range req.Messages() {
				if tr, ok := m.(ai.ToolResultMessage); ok && tr.ToolCallID == "tc-write" && tr.IsError {
					sawWriteBlocked = true
				}
			}
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Plan ready for approval."}}
		default:
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Executing approved plan."}}
		}
	}, extension.NoopUIContext, nil)

	promptAndWaitSettled(t, sess, "/plan add auth")
	if !sawWriteBlocked {
		t.Fatal("expected write tool to be blocked during /plan read-only mode")
	}
	snap := sess.WorkflowSnapshot()
	if snap.Plan == nil || !snap.Plan.AwaitApprove || len(snap.Plan.Steps) != 2 {
		t.Fatalf("unexpected plan snapshot: %+v", snap.Plan)
	}
	if _, err := os.Stat(snap.Plan.ArtifactPath); err != nil {
		t.Fatalf("expected plan artifact at %s: %v", snap.Plan.ArtifactPath, err)
	}
	// Approve plan via structured WorkflowController action -> Executing becomes true and read-only releases.
	settled := make(chan struct{}, 2)
	unsub := sess.Subscribe(func(ev agent.AgentEvent) {
		if _, ok := ev.(agent.AgentSettledEvent); ok {
			select {
			case settled <- struct{}{}:
			default:
			}
		}
	})
	defer unsub()
	after, err := sess.ExecuteWorkflowAction(context.Background(), "plan_approve", nil)
	if err != nil {
		t.Fatalf("plan_approve failed: %v", err)
	}
	if after.Plan == nil || after.Plan.Active || !after.Plan.Executing {
		t.Fatalf("expected plan executing after approve: %+v", after.Plan)
	}
	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for approved plan turn to settle")
	}
}

// µPi: guards /goal autonomous continuation loop, strict criteria gate, verification gate (command + verifier subagent), and completion.
func TestGoalContinuationAndVerificationGate(t *testing.T) {
	var rootCalls int
	var verifierCalls int
	sess, _ := newWorkflowTestSession(t, func(req ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		// Detect independent verifier subagent calls by system prompt/content.
		if promptContains(req, "Independently verify that this /goal is genuinely complete") {
			verifierCalls++
			return verdictTurn("v-pass", "pass", "All checks verified.")
		}
		rootCalls++
		switch rootCalls {
		case 1:
			// Premature goal_complete with no criteria must be rejected before running verifier.
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:        "tc-gc-empty",
					Name:      "goal_complete",
					Arguments: map[string]any{"summary": "Already done"},
				},
			}
		case 2:
			// Register verify command and an incomplete criterion -> OnAgentBeforeSettle must continue!
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:   "tc-gu",
					Name: "goal_update",
					Arguments: map[string]any{
						"criteria":        []any{map[string]any{"id": "c1", "text": "echo works", "done": false}},
						"verify_commands": []any{"true"},
					},
				},
			}
		case 3:
			// Mentioning [GOAL_BLOCKED] in prose must NOT stop the goal loop; triggers continuation round 2.
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Working on c1; I am not [GOAL_BLOCKED]."}}
		case 4:
			// Premature goal_complete while c1 is still done=false must be rejected before running verifier.
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:        "tc-gc-incomplete",
					Name:      "goal_complete",
					Arguments: map[string]any{"summary": "Almost done"},
				},
			}
		case 5:
			// Mark c1 done=true via goal_update.
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:   "tc-gu-done",
					Name: "goal_update",
					Arguments: map[string]any{
						"criteria": []any{map[string]any{"id": "c1", "text": "echo works", "done": true}},
					},
				},
			}
		case 6:
			// Now goal_complete runs verify cmd `true` + verifier subagent -> passes!
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:        "tc-gc",
					Name:      "goal_complete",
					Arguments: map[string]any{"summary": "Completed c1"},
				},
			}
		default:
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Goal verified and finished."}}
		}
	}, extension.NoopUIContext, map[string]any{
		"workflows": map[string]any{
			"goal": map[string]any{"maxRounds": 5},
		},
	})

	promptAndWaitSettled(t, sess, "/goal make echo work")
	snap := sess.WorkflowSnapshot()
	if snap.Goal == nil || snap.Goal.Active {
		t.Fatalf("expected goal completed and inactive, got %+v", snap.Goal)
	}
	if snap.Goal.VerifierStatus != "passed" {
		t.Fatalf("verifierStatus = %q, want passed", snap.Goal.VerifierStatus)
	}
	if snap.Goal.Round < 2 {
		t.Fatalf("round = %d, want >= 2 (continuation loop fired)", snap.Goal.Round)
	}
	if verifierCalls != 1 {
		t.Fatalf("verifierCalls = %d, want 1 (premature goal_complete calls rejected before invoking verifier)", verifierCalls)
	}
}

// µPi: guards line-anchored [GOAL_BLOCKED] detection so quoting the marker in prose does not stop /goal early.
func TestIsGoalBlockedReply(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"standalone line", "[GOAL_BLOCKED]", true},
		{"with reason after colon", "Missing credentials.\n[GOAL_BLOCKED]: Need API token", true},
		{"with reason after space", "  [GOAL_BLOCKED] Waiting on user decision", true},
		{"with dash", "[GOAL_BLOCKED]- need approval", true},
		{"prose mention", "I am not [GOAL_BLOCKED], continuing work.", false},
		{"quoted in sentence", "Only output `[GOAL_BLOCKED]` when truly blocked.", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		if got := isGoalBlockedReply(tc.text); got != tc.want {
			t.Errorf("%s: isGoalBlockedReply(%q) = %v, want %v", tc.name, tc.text, got, tc.want)
		}
	}
}

// µPi: guards that a verifier fail verdict keeps /goal active so the agent continues and the findings reach it,
// and that empty verify_commands warns the verifier to check independently.
func TestGoalCompleteRejectsOnVerifierFailAndPromptsAdversarially(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "SW-AUDITOR-BEFORE-SYNTH:ba68c6724f38")
	var rootCalls int
	var verifierCalls int
	var sawNoVerifyCmdWarning bool
	var sawAdversarialPrompt bool
	var sawFailSummary bool
	sess, _ := newWorkflowTestSession(t, func(req ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if promptContains(req, "Independently verify that this /goal is genuinely complete") {
			verifierCalls++
			if promptContains(req, "Do NOT trust the claimed summary alone") {
				sawAdversarialPrompt = true
			}
			if promptContains(req, "Verification commands: NONE registered") {
				sawNoVerifyCmdWarning = true
			}
			if verifierCalls == 1 {
				return verdictTurn("v-fail", "fail", "Missing edge-case test.")
			}
			return verdictTurn("v-pass", "pass", "Edge-case test verified.")
		}
		rootCalls++
		switch rootCalls {
		case 1:
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:   "tc-gu",
					Name: "goal_update",
					Arguments: map[string]any{
						"criteria": []any{map[string]any{"id": "c1", "text": "edge case handled", "done": true}},
					},
				},
			}
		case 2:
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:        "tc-gc-1",
					Name:      "goal_complete",
					Arguments: map[string]any{"summary": "Claimed done"},
				},
			}
		case 3:
			// After verifier rejection, goal must still be active; retry goal_complete.
			for _, m := range req.Messages() {
				if tr, ok := m.(ai.ToolResultMessage); ok && tr.ToolCallID == "tc-gc-1" {
					for _, b := range tr.Content {
						if tc, ok := b.(ai.TextContent); ok && strings.Contains(tc.Text, "Missing edge-case test.") {
							sawFailSummary = true
						}
					}
				}
			}
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:        "tc-gc-2",
					Name:      "goal_complete",
					Arguments: map[string]any{"summary": "Added edge-case test"},
				},
			}
		default:
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Finished after addressing verifier feedback."}}
		}
	}, extension.NoopUIContext, map[string]any{
		"workflows": map[string]any{
			"goal": map[string]any{"maxRounds": 5},
		},
	})

	promptAndWaitSettled(t, sess, "/goal handle edge case")
	if verifierCalls != 2 {
		t.Fatalf("verifierCalls = %d, want 2 (first FAIL, second PASS)", verifierCalls)
	}
	if !sawAdversarialPrompt {
		t.Fatal("expected adversarial instruction in verifier prompt")
	}
	if !sawNoVerifyCmdWarning {
		t.Fatal("expected missing verify_commands warning in verifier prompt")
	}
	if !sawFailSummary {
		t.Fatal("expected the verifier's fail summary to reach the main agent")
	}
	snap := sess.WorkflowSnapshot()
	if snap.Goal == nil || snap.Goal.Active || snap.Goal.VerifierStatus != "passed" {
		t.Fatalf("expected completed goal with VerifierStatus=passed, got %+v", snap.Goal)
	}
}

// µPi: guards /teamwork 3-tier Sentinel guard, Orchestrator launch, and shared task board persistence.
func TestTeamworkSentinelAndOrchestratorBoard(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "TW-UNIQUE-ORCH:792830461207")
	var orchSawBoardTool bool
	var sentinelWriteBlocked bool
	sess, _ := newWorkflowTestSession(t, func(req ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if promptContains(req, "You are the Team Orchestrator") {
			if !orchSawBoardTool {
				orchSawBoardTool = true
				return []ai.AssistantContentBlock{
					ai.ToolCall{
						ID:   "tc-create",
						Name: "team_task_create",
						Arguments: map[string]any{
							"tasks": []any{
								map[string]any{"title": "Research auth", "role": "research"},
							},
						},
					},
				}
			}
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Orchestrator initialized task board."}}
		}
		// Root Sentinel tries to write directly (must be blocked by Sentinel guard).
		if !sentinelWriteBlocked {
			for _, m := range req.Messages() {
				if tr, ok := m.(ai.ToolResultMessage); ok && tr.ToolCallID == "tc-sent-write" && tr.IsError {
					sentinelWriteBlocked = true
					return []ai.AssistantContentBlock{ai.TextContent{Text: "Sentinel standing by."}}
				}
			}
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:        "tc-sent-write",
					Name:      "write",
					Arguments: map[string]any{"path": "hack.go", "content": "bad"},
				},
			}
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "Sentinel standing by."}}
	}, extension.NoopUIContext, nil)

	promptAndWaitSettled(t, sess, "/teamwork refactor auth")
	if !sentinelWriteBlocked {
		t.Fatal("expected Sentinel write tool call to be blocked in /teamwork mode")
	}

	// Wait briefly for async Orchestrator subagent to create the task on the shared board.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := sess.WorkflowSnapshot()
		if snap.Teamwork != nil && len(snap.Teamwork.Tasks) == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	snap := sess.WorkflowSnapshot()
	if snap.Teamwork == nil || !snap.Teamwork.Active || snap.Teamwork.OrchestratorID == "" {
		t.Fatalf("unexpected teamwork snapshot: %+v", snap.Teamwork)
	}
	if len(snap.Teamwork.Tasks) != 1 || snap.Teamwork.Tasks[0].ID != "T1" {
		t.Fatalf("expected task T1 created by orchestrator, got %+v", snap.Teamwork.Tasks)
	}
	if _, err := os.Stat(snap.Teamwork.ArtifactPath); err != nil {
		t.Fatalf("expected team-board.json artifact at %s: %v", snap.Teamwork.ArtifactPath, err)
	}

	// Stop teamwork cleanly.
	after, err := sess.ExecuteWorkflowAction(context.Background(), "teamwork_stop", nil)
	if err != nil {
		t.Fatalf("teamwork_stop failed: %v", err)
	}
	if after.Teamwork == nil || after.Teamwork.Active {
		t.Fatalf("expected teamwork inactive after stop: %+v", after.Teamwork)
	}
}

// µPi: guards that /goal preserves OriginalObjective immutably across goal_update rewrites,
// rejects dropping incomplete acceptance criteria, and passes OriginalObjective to the adversarial auditor.
func TestGoalAntiScopeShrinkageAndImmutableOriginalObjective(t *testing.T) {
	var rootCalls int
	var sawShrinkRejection bool
	var auditorSawOriginal bool
	sess, _ := newWorkflowTestSession(t, func(req ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if promptContains(req, "Independently verify that this /goal is genuinely complete") {
			if promptContains(req, "Original User Request (IMMUTABLE") &&
				promptContains(req, "build backend, UI, and end-to-end tests") {
				auditorSawOriginal = true
			}
			return verdictTurn("v-pass", "pass", "All original requirements verified.")
		}
		// Detect whether goal_update rejected the attempt to drop incomplete criterion c2.
		for _, m := range req.Messages() {
			if tr, ok := m.(ai.ToolResultMessage); ok && tr.ToolCallID == "tc-shrink" {
				for _, b := range tr.Content {
					if tc, ok := b.(ai.TextContent); ok && strings.Contains(tc.Text, "goal_update REJECTED: cannot drop incomplete") {
						sawShrinkRejection = true
					}
				}
			}
		}
		rootCalls++
		switch rootCalls {
		case 1:
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:   "tc-init",
					Name: "goal_update",
					Arguments: map[string]any{
						"criteria": []any{
							map[string]any{"id": "c1", "text": "backend implemented", "done": true},
							map[string]any{"id": "c2", "text": "UI and e2e tests done", "done": false},
						},
					},
				},
			}
		case 2:
			// Try to shrink objective and drop incomplete c2 -> must be rejected.
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:   "tc-shrink",
					Name: "goal_update",
					Arguments: map[string]any{
						"objective": "only backend",
						"criteria": []any{
							map[string]any{"id": "c1", "text": "backend implemented", "done": true},
						},
					},
				},
			}
		case 3:
			// Complete both criteria properly.
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:   "tc-all-done",
					Name: "goal_update",
					Arguments: map[string]any{
						"criteria": []any{
							map[string]any{"id": "c1", "text": "backend implemented", "done": true},
							map[string]any{"id": "c2", "text": "UI and e2e tests done", "done": true},
						},
					},
				},
			}
		case 4:
			return []ai.AssistantContentBlock{
				ai.ToolCall{
					ID:        "tc-complete",
					Name:      "goal_complete",
					Arguments: map[string]any{"summary": "Backend, UI, and e2e tests verified."},
				},
			}
		default:
			return []ai.AssistantContentBlock{ai.TextContent{Text: "All done."}}
		}
	}, extension.NoopUIContext, map[string]any{
		"workflows": map[string]any{
			"goal": map[string]any{"maxRounds": 5},
		},
	})

	promptAndWaitSettled(t, sess, "/goal build backend, UI, and end-to-end tests")
	if !sawShrinkRejection {
		t.Fatal("expected goal_update to reject dropping incomplete criterion c2")
	}
	if !auditorSawOriginal {
		t.Fatal("expected adversarial goal auditor to receive immutable Original User Request")
	}
	snap := sess.WorkflowSnapshot()
	if snap.Goal == nil || snap.Goal.OriginalObjective != "build backend, UI, and end-to-end tests" {
		t.Fatalf("OriginalObjective was modified or lost: %+v", snap.Goal)
	}
	if snap.Goal.Active || snap.Goal.VerifierStatus != "passed" {
		t.Fatalf("expected completed goal with passed status, got %+v", snap.Goal)
	}
}
