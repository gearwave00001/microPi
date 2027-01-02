package workflows

import (
	"context"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
)

func TestVibecodeAllowsOnlyHandsOffWorkflows(t *testing.T) {
	cfg := VibecodeConfig{}
	for _, wf := range []string{"hydra", "goal", "teamwork", "swarm"} {
		if !isAutonomousVibecodeWorkflow(wf) || !cfg.AllowsWorkflow(wf) {
			t.Fatalf("expected hands-off workflow %q allowed by default", wf)
		}
	}
	// autoresearch is autonomous but opt-in (default off).
	if !isAutonomousVibecodeWorkflow("autoresearch") || cfg.AllowsWorkflow("autoresearch") {
		t.Fatalf("expected autoresearch autonomous=true, default allow=false")
	}
	// Interactive workflows are hard-excluded by invariant.
	for _, wf := range []string{"architect", "grill-me", "plan"} {
		if isAutonomousVibecodeWorkflow(wf) || cfg.AllowsWorkflow(wf) {
			t.Fatalf("interactive workflow %q must never be allowed in Vibecode", wf)
		}
	}
}

func TestVibecodeAutoModeBlocksAskQuestionAndSupportsChainingWithCaps(t *testing.T) {
	pi := extensiontest.NewFake()
	registerVibeCommand(pi)
	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	// Default mode is off: ask_question allowed, dispatch rejected.
	if blocked, _ := ctrl.checkVibecodeAskQuestionToolCall("ask_question"); blocked {
		t.Fatal("ask_question should be allowed when Vibecode is off")
	}
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "hydra", "research", "topic"); err == nil {
		t.Fatal("expected dispatch rejected when off")
	}

	// Switch to auto via /vibe auto.
	ctrl.setVibecodeMode("auto", ui)
	if blocked, _ := ctrl.checkVibecodeAskQuestionToolCall("ask_question"); !blocked {
		t.Fatal("ask_question must be blocked fail-closed in Vibecode auto mode")
	}

	// Interactive workflow rejected even in auto mode.
	for _, inter := range []string{"architect", "grill-me", "plan"} {
		if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), inter, "plan", "topic"); err == nil {
			t.Fatalf("interactive workflow %q must be rejected in auto mode", inter)
		}
	}

	// Dispatch #1: hydra succeeds.
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "hydra", "research first", "AI papers"); err != nil {
		t.Fatalf("expected hydra dispatch to succeed, got %v", err)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "hydra" {
		t.Fatalf("ActiveMode = %q, want hydra", snap.ActiveMode)
	}

	// Nested dispatch while hydra is active must fail.
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "swarm", "nested", "work"); err == nil {
		t.Fatal("nested dispatch while hydra is active must be rejected")
	}

	// Finish hydra -> sequential chaining to swarm succeeds (#2, default cap=2).
	ctrl.stopHydra()
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "swarm", "fan-out", "implement slices"); err != nil {
		t.Fatalf("expected chained swarm dispatch to succeed, got %v", err)
	}

	// Finish swarm -> 3rd dispatch in same user turn blocked by default per-turn cap=2.
	ctrl.stopSwarm("done")
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "goal", "third", "wrap up"); err == nil {
		t.Fatal("3rd dispatch in same turn should be blocked by maxDispatchesPerTurn=2")
	}

	// Starting a new user turn resets per-turn counter.
	_ = ctrl.onVibecodeUserTurnStart()
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "goal", "next turn", "finish task"); err != nil {
		t.Fatalf("dispatch on next user turn should succeed, got %v", err)
	}
	ctrl.stopGoal("done")
}

func TestVibecodeSuggestModeConfirmDeclineCooldownAndHeadlessFailClosed(t *testing.T) {
	pi := extensiontest.NewFake()
	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)

	// 1. Headless (no UI) in suggest mode must fail closed and set turn cooldown.
	headlessSess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, nil, nil)
	headlessCtrl := forSession(headlessSess, pi)
	defer releaseSession(headlessSess)
	headlessCtrl.mu.Lock()
	headlessCtrl.lastUI = nil
	headlessCtrl.mu.Unlock()
	headlessCtrl.setVibecodeMode("suggest", nil)
	if res, err := headlessCtrl.executeVibecodeDispatch(t.Context(), "hydra", "research", "topic"); err == nil {
		t.Fatalf("suggest mode without UI must fail closed: res=%+v lastUI=%T mode=%q", res, headlessCtrl.lastUI, headlessCtrl.effectiveVibecodeMode())
	}

	// 2. With UI: Decline sets turn cooldown so a second proposal in the same turn is rejected.
	ctrl.setVibecodeMode("suggest", ui)
	_ = ctrl.onVibecodeUserTurnStart()
	ctrl.rememberUI(ui)
	ui.askFn = func(_ extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{ID: "vibecode-confirm", Selected: []string{"Decline"}}},
		}
	}
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "hydra", "research", "topic"); err != nil || ctrl.Snapshot().ActiveMode != "" {
		t.Fatalf("declined suggest should return clean non-error and stay idle, got err=%v mode=%q", err, ctrl.Snapshot().ActiveMode)
	}
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "goal", "retry", "topic"); err == nil {
		t.Fatal("second suggest proposal in same turn after decline must be blocked by cooldown")
	}

	// 3. New turn: "Run & switch to auto" starts workflow and switches mode to auto.
	_ = ctrl.onVibecodeUserTurnStart()
	ui.askFn = func(_ extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{ID: "vibecode-confirm", Selected: []string{"Run & switch to auto"}}},
		}
	}
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "hydra", "research", "topic"); err != nil || ctrl.Snapshot().ActiveMode != "hydra" {
		t.Fatalf("expected hydra active after accept, got err=%v mode=%q", err, ctrl.Snapshot().ActiveMode)
	}
	if got := ctrl.effectiveVibecodeMode(); got != "auto" {
		t.Fatalf("effectiveVibecodeMode = %q, want auto", got)
	}
	ctrl.stopHydra()
}

func TestVibecodeModelLeaseRestoreAndManualOverridePreservation(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	origModel := sess.Model()
	wfModel := &ai.Model{ID: "wf-model", ProviderMeta: ai.ProviderMetadata{ProviderID: "faux"}}
	userModel := &ai.Model{ID: "user-manual-model", ProviderMeta: ai.ProviderMetadata{ProviderID: "faux"}}

	// Case 1: Normal workflow end restores origModel.
	sess.Agent().SetModel(wfModel)
	ctrl.mu.Lock()
	ctrl.vibecodeWorkflowLease = &vibecodeModelLease{savedModel: origModel, switchedModel: wfModel}
	ctrl.mu.Unlock()
	ctrl.releaseVibecodeWorkflowLease()
	if !sameAIModel(sess.Model(), origModel) {
		t.Fatalf("expected model restored to %q, got %q", origModel.ID, sess.Model().ID)
	}

	// Case 2: Manual user switch during workflow is preserved when workflow ends.
	sess.Agent().SetModel(userModel)
	ctrl.mu.Lock()
	ctrl.vibecodeWorkflowLease = &vibecodeModelLease{savedModel: origModel, switchedModel: wfModel}
	ctrl.mu.Unlock()
	ctrl.releaseVibecodeWorkflowLease()
	if !sameAIModel(sess.Model(), userModel) {
		t.Fatalf("expected manual user model %q preserved, got %q", userModel.ID, sess.Model().ID)
	}
}

func TestVibecodeDeltaPromptInjectionPreservesPrefixCache(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	// Off -> no prompt injected.
	if got := ctrl.onVibecodeUserTurnStart(); got != "" {
		t.Fatalf("expected empty delta when off, got %q", got)
	}

	// Transition off -> suggest emits <vibecode_mode> once.
	ctrl.setVibecodeMode("suggest", nil)
	first := ctrl.onVibecodeUserTurnStart()
	if !strings.Contains(first, `<vibecode_mode mode="suggest">`) {
		t.Fatalf("expected suggest block, got %q", first)
	}
	// Second turn with unchanged mode emits nothing (prefix-cache preserved!).
	if second := ctrl.onVibecodeUserTurnStart(); second != "" {
		t.Fatalf("expected empty delta on unchanged mode, got %q", second)
	}

	// Transition suggest -> auto emits replacement notice + auto block.
	ctrl.setVibecodeMode("auto", nil)
	switched := ctrl.onVibecodeUserTurnStart()
	if !strings.Contains(switched, vibecodeReplacementNotice) || !strings.Contains(switched, `<vibecode_mode mode="auto">`) {
		t.Fatalf("expected replacement + auto block, got %q", switched)
	}

	// Transition auto -> off emits 1-line removal notice.
	ctrl.setVibecodeMode("off", nil)
	removed := ctrl.onVibecodeUserTurnStart()
	if removed != vibecodeRemovalNotice {
		t.Fatalf("expected removal notice, got %q", removed)
	}
	if afterOff := ctrl.onVibecodeUserTurnStart(); afterOff != "" {
		t.Fatalf("expected empty delta after off notice, got %q", afterOff)
	}
}

func TestVibecodeSubagentCannotDispatch(t *testing.T) {
	_, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), map[string]any{
		"vibecode": map[string]any{"mode": "auto"},
	})
	sm, err := coding.SessionManagerFor(svcs, coding.SessionStartOptions{})
	if err != nil {
		t.Fatalf("SessionManagerFor: %v", err)
	}
	created, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{
		Services:       svcs,
		SessionManager: sm,
		HubAgentID:     "sub-worker-1",
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionFromServices: %v", err)
	}
	defer created.Session.Close()

	ctrl := forSession(created.Session, extensiontest.NewFake())
	defer releaseSession(created.Session)

	if !ctrl.vibecodeIsSubagent {
		t.Fatal("expected vibecodeIsSubagent=true for session with non-empty HubAgentID")
	}
	if got := ctrl.effectiveVibecodeMode(); got != "off" {
		t.Fatalf("subagent effectiveVibecodeMode = %q, want off even when global setting is auto", got)
	}
	ctrl.setVibecodeMode("auto", nil)
	if got := ctrl.effectiveVibecodeMode(); got != "off" {
		t.Fatalf("setVibecodeMode on subagent must remain off, got %q", got)
	}
	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(created.Session), "hydra", "research", "topic"); err == nil {
		t.Fatal("subagent must never be allowed to dispatch Vibecode workflows")
	}
}

func TestVibecodeSwarmDispatchRetainsWorkflowLeaseUntilStop(t *testing.T) {
	pi := extensiontest.NewFake()
	ui := newFakeAskUI()
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, map[string]any{
		"vibecode": map[string]any{
			"mode":   "auto",
			"models": map[string]any{"swarm": "swarmprov/swarm-model"},
		},
	})
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	origModel := sess.Model()
	swarmModel := &ai.Model{
		ID:          "swarm-model",
		DisplayName: "Swarm Model",
		Provider:    origModel.Provider,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: "swarmprov",
		},
	}
	if err := svcs.ModelRuntime().RegisterProvider("swarmprov", coding.ProviderConfigInput{
		BaseURL: "https://example.test/v1",
		API:     ai.APIOpenAICompletions,
		APIKey:  "test-key",
		Models:  []ai.AnyModel{swarmModel},
	}); err != nil {
		t.Fatalf("RegisterProvider: %v", err)
	}

	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "swarm", "parallel slices", "implement slices"); err != nil {
		t.Fatalf("swarm dispatch failed: %v", err)
	}
	if !sameAIModel(sess.Model(), swarmModel) {
		t.Fatalf("expected active swarm model %q to be retained across startSwarm, got %q", swarmModel.ID, sess.Model().ID)
	}
	ctrl.mu.Lock()
	hasLease := ctrl.vibecodeWorkflowLease != nil
	ctrl.mu.Unlock()
	if !hasLease {
		t.Fatal("expected vibecodeWorkflowLease to remain held while swarm is active")
	}

	ctrl.stopSwarm("done")
	if !sameAIModel(sess.Model(), origModel) {
		t.Fatalf("expected model restored to %q after stopSwarm, got %q", origModel.ID, sess.Model().ID)
	}
}

func TestVibecodeOffFoldsCoordLeaseDuringActiveWorkflowAndReleasesWhenIdle(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	baseModel := sess.Model()
	coordModel := &ai.Model{ID: "coord-model", ProviderMeta: ai.ProviderMetadata{ProviderID: "openai"}}
	wfModel := &ai.Model{ID: "wf-model", ProviderMeta: ai.ProviderMetadata{ProviderID: "openai"}}

	// Case 1: Idle /vibe off releases coordLease and restores baseModel immediately.
	sess.Agent().SetModel(coordModel)
	ctrl.mu.Lock()
	ctrl.vibecodeMode = "auto"
	ctrl.vibecodeModeSet = true
	ctrl.vibecodeCoordLease = &vibecodeModelLease{savedModel: baseModel, switchedModel: coordModel}
	ctrl.mu.Unlock()
	ctrl.setVibecodeMode("off", nil)
	if !sameAIModel(sess.Model(), baseModel) {
		t.Fatalf("expected idle /vibe off to restore baseModel %q, got %q", baseModel.ID, sess.Model().ID)
	}

	// Case 2: /vibe off during chained active workflow (base -> coord -> wf) folds coordLease
	// into workflowLease so endWorkflow restores baseModel (not coordModel).
	sess.Agent().SetModel(wfModel)
	ctrl.mu.Lock()
	ctrl.vibecodeMode = "auto"
	ctrl.vibecodeModeSet = true
	ctrl.activeMode = "hydra"
	ctrl.vibecodeCoordLease = &vibecodeModelLease{savedModel: baseModel, switchedModel: coordModel}
	ctrl.vibecodeWorkflowLease = &vibecodeModelLease{savedModel: coordModel, switchedModel: wfModel}
	ctrl.mu.Unlock()

	ctrl.setVibecodeMode("off", nil)
	if !sameAIModel(sess.Model(), wfModel) {
		t.Fatalf("expected wfModel %q to stay active while workflow runs, got %q", wfModel.ID, sess.Model().ID)
	}
	ctrl.mu.Lock()
	ctrl.activeMode = ""
	ctrl.mu.Unlock()
	ctrl.syncActiveWorkflowTools()
	if !sameAIModel(sess.Model(), baseModel) {
		t.Fatalf("expected endWorkflow after /vibe off to restore baseModel %q, got %q", baseModel.ID, sess.Model().ID)
	}
}

func TestVibecodeUnavailableModelFallbackWarnsWithNoLease(t *testing.T) {
	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	origModel := sess.Model()
	lease := ctrl.acquireVibecodeModelLease("nonexistent-provider/missing-model-xyz", ui)
	if lease != nil {
		t.Fatalf("expected nil lease for unavailable model, got %+v", lease)
	}
	if !sameAIModel(sess.Model(), origModel) {
		t.Fatalf("expected current model %q untouched on unavailable fallback, got %q", origModel.ID, sess.Model().ID)
	}
	ui.mu.Lock()
	notices := append([]string(nil), ui.notices...)
	ui.mu.Unlock()
	if len(notices) == 0 || !strings.Contains(notices[0], "unavailable") {
		t.Fatalf("expected warning notice about unavailable model, got %v", notices)
	}
}

func TestVibecodeSyntheticFollowUpDoesNotResetTurnCap(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	ctrl.setVibecodeMode("auto", nil)
	if _, err := ctrl.executeVibecodeDispatch(context.Background(), "hydra", "research", "topic"); err != nil {
		t.Fatalf("hydra dispatch failed: %v", err)
	}
	// Synthetic follow-up while hydra is active must NOT reset vibecodeDispatchesThisTurn.
	_ = ctrl.onVibecodeUserTurnStart()
	ctrl.mu.Lock()
	countDuring := ctrl.vibecodeDispatchesThisTurn
	ctrl.mu.Unlock()
	if countDuring != 1 {
		t.Fatalf("dispatchesThisTurn during active workflow = %d, want 1", countDuring)
	}

	// Once idle, a real user turn resets dispatchesThisTurn to 0.
	ctrl.stopHydra()
	_ = ctrl.onVibecodeUserTurnStart()
	ctrl.mu.Lock()
	countAfter := ctrl.vibecodeDispatchesThisTurn
	ctrl.mu.Unlock()
	if countAfter != 0 {
		t.Fatalf("dispatchesThisTurn after idle user turn = %d, want 0", countAfter)
	}
}

func TestVibecodeGoalBlockedAutoDecidesNonDestructiveBeforePausing(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "[GOAL_BLOCKED]\nShould I use Option A (recommended) or Option B?"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	// Record an assistant message containing [GOAL_BLOCKED] in the session.
	if _, err := sess.Send(context.Background(), "work on goal"); err != nil {
		t.Fatalf("sess.Send: %v", err)
	}

	ctrl.setVibecodeMode("auto", nil)
	ctrl.startGoal("Implement feature X")

	// 1st [GOAL_BLOCKED] in Vibecode mode: must NOT pause — must nudge with [VIBECODE AUTO-DECIDE] and continue!
	res1, handled1 := ctrl.onGoalBeforeSettle(context.Background(), &extension.AgentBeforeSettleEvent{
		Outcome: extension.AgentActivityCompleted,
	})
	if !handled1 || res1.Continue == nil || !*res1.Continue {
		t.Fatalf("expected 1st [GOAL_BLOCKED] in Vibecode mode to continue with auto-decide nudge, got handled=%v res=%+v", handled1, res1)
	}
	var draftContent string
	if res1.Entries != nil && len(*res1.Entries) > 0 {
		draftContent, _ = (*res1.Entries)[len(*res1.Entries)-1].Content.(string)
	}
	if !strings.Contains(draftContent, "[VIBECODE AUTO-DECIDE]") {
		t.Fatalf("expected [VIBECODE AUTO-DECIDE] draft, got %q", draftContent)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "goal" {
		t.Fatalf("expected goal to remain active after 1st blocker nudge, got ActiveMode=%q", snap.ActiveMode)
	}

	// 2nd consecutive [GOAL_BLOCKED] (confirmed genuine destructive/external blocker): must pause cleanly.
	res2, handled2 := ctrl.onGoalBeforeSettle(context.Background(), &extension.AgentBeforeSettleEvent{
		Outcome: extension.AgentActivityCompleted,
	})
	if handled2 || (res2.Continue != nil && *res2.Continue) {
		t.Fatalf("expected 2nd consecutive [GOAL_BLOCKED] to pause cleanly, got handled=%v res=%+v", handled2, res2)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "" {
		t.Fatalf("expected goal paused after 2nd confirmed blocker, got ActiveMode=%q", snap.ActiveMode)
	}
}

func TestVibecodeConfigNegativeCapsFallbackToDefaults(t *testing.T) {
	neg1, neg5, zero := -1, -5, 0
	cfg := VibecodeConfig{
		MaxDispatchesPerTurn:    &neg1,
		MaxDispatchesPerSession: &neg5,
		Models:                  VibecodeModelsConfig{Coordinator: " (INHERIT) "},
	}
	if got := cfg.EffectiveMaxPerTurn(); got != DefaultVibecodeMaxPerTurn {
		t.Fatalf("negative MaxDispatchesPerTurn = %d, want default %d (must not become 0/unlimited)", got, DefaultVibecodeMaxPerTurn)
	}
	if got := cfg.EffectiveMaxPerSession(); got != DefaultVibecodeMaxPerSession {
		t.Fatalf("negative MaxDispatchesPerSession = %d, want default %d (must not become 0/unlimited)", got, DefaultVibecodeMaxPerSession)
	}
	if got := cfg.ModelFor("coordinator"); got != "" {
		t.Fatalf("ModelFor('(INHERIT)') = %q, want empty", got)
	}
	unlimited := VibecodeConfig{
		MaxDispatchesPerTurn:    &zero,
		MaxDispatchesPerSession: &zero,
	}
	if got := unlimited.EffectiveMaxPerTurn(); got != 0 {
		t.Fatalf("explicit 0 MaxDispatchesPerTurn = %d, want 0 (unlimited)", got)
	}
	if got := unlimited.EffectiveMaxPerSession(); got != 0 {
		t.Fatalf("explicit 0 MaxDispatchesPerSession = %d, want 0 (unlimited)", got)
	}
}

func TestVibecodeStartingWorkflowBlocksConcurrentDispatch(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	ctrl.setVibecodeMode("auto", nil)
	ctrl.mu.Lock()
	ctrl.vibecodeStartingWorkflow = true
	ctrl.mu.Unlock()

	if _, err := ctrl.executeVibecodeDispatch(sessionTestCtx(sess), "hydra", "race", "topic"); err == nil {
		t.Fatal("expected dispatch rejected while another dispatch is already starting")
	}
}

func TestVibecodeSettingsDrivenModeSyncsCoordLeaseAndTools(t *testing.T) {
	pi := extensiontest.NewFake()
	ui := newFakeAskUI()
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, map[string]any{
		"vibecode": map[string]any{
			"mode":   "auto",
			"models": map[string]any{"coordinator": "coordprov/coord-model"},
		},
	})
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	origModel := sess.Model()
	coordModel := &ai.Model{
		ID:          "coord-model",
		DisplayName: "Coord Model",
		Provider:    origModel.Provider,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: "coordprov",
		},
	}
	if err := svcs.ModelRuntime().RegisterProvider("coordprov", coding.ProviderConfigInput{
		BaseURL: "https://example.test/v1",
		API:     ai.APIOpenAICompletions,
		APIKey:  "test-key",
		Models:  []ai.AnyModel{coordModel},
	}); err != nil {
		t.Fatalf("RegisterProvider: %v", err)
	}

	// First user turn with settings-driven vibecode.mode="auto" acquires coordLease and injects prompt.
	delta := ctrl.onVibecodeUserTurnStart()
	if !strings.Contains(delta, `<vibecode_mode mode="auto">`) {
		t.Fatalf("expected auto prompt delta, got %q", delta)
	}
	if !sameAIModel(sess.Model(), coordModel) {
		t.Fatalf("expected settings-driven coordinator model %q acquired on first turn, got %q", coordModel.ID, sess.Model().ID)
	}

	// Turning off via settings.json releases coordLease on next user turn.
	if err := svcs.SettingsManager().SetExtraPath("off", "vibecode", "mode"); err != nil {
		t.Fatalf("SetExtraPath off: %v", err)
	}
	removed := ctrl.onVibecodeUserTurnStart()
	if removed != vibecodeRemovalNotice {
		t.Fatalf("expected removal notice, got %q", removed)
	}
	if !sameAIModel(sess.Model(), origModel) {
		t.Fatalf("expected origModel %q restored after settings-driven off, got %q", origModel.ID, sess.Model().ID)
	}
}

func TestVibecodeGoalBlockedDestructivePausesImmediately(t *testing.T) {
	if isDestructiveOrExternalGoalBlocker("[GOAL_BLOCKED]\nShould I take Option A (non-destructive) or Option B?") {
		t.Fatal("non-destructive phrasing must not be misclassified as destructive")
	}

	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "[GOAL_BLOCKED]\nCannot proceed without running git push --force to main (destructive)."}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	if _, err := sess.Send(context.Background(), "work on goal"); err != nil {
		t.Fatalf("sess.Send: %v", err)
	}

	ctrl.setVibecodeMode("auto", nil)
	ctrl.startGoal("Deploy changes")

	res, handled := ctrl.onGoalBeforeSettle(context.Background(), &extension.AgentBeforeSettleEvent{
		Outcome: extension.AgentActivityCompleted,
	})
	if handled || (res.Continue != nil && *res.Continue) {
		t.Fatalf("destructive [GOAL_BLOCKED] must pause immediately without auto-decide nudge, got handled=%v res=%+v", handled, res)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "" {
		t.Fatalf("expected goal paused on destructive blocker, got ActiveMode=%q", snap.ActiveMode)
	}
}

func TestVibecodeGoalBlockedRespectsGuardrailsAndPreventsAlternatingLoop(t *testing.T) {
	turn := 0
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		turn++
		if turn > 6 {
			return []ai.AssistantContentBlock{ai.TextContent{Text: "[GOAL_BLOCKED]\nsafety stop"}}
		}
		if turn%2 == 1 {
			return []ai.AssistantContentBlock{ai.TextContent{Text: "[GOAL_BLOCKED]\nShould I pick Option A or Option B?"}}
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "Still thinking about Option A..."}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	ctrl.setVibecodeMode("auto", nil)

	// 1. Guardrail check: if MaxRounds is already reached, [GOAL_BLOCKED] must NOT auto-continue past MaxRounds.
	if _, err := sess.Send(context.Background(), "turn 1"); err != nil {
		t.Fatalf("sess.Send turn 1: %v", err)
	}
	ctrl.startGoal("Bounded goal")
	ctrl.mu.Lock()
	ctrl.goal.snap.MaxRounds = 1
	ctrl.goal.snap.Round = 1
	ctrl.mu.Unlock()
	resCap, handledCap := ctrl.onGoalBeforeSettle(context.Background(), &extension.AgentBeforeSettleEvent{
		Outcome: extension.AgentActivityCompleted,
	})
	if handledCap || (resCap.Continue != nil && *resCap.Continue) {
		t.Fatalf("expected [GOAL_BLOCKED] at MaxRounds=1 to pause instead of bypassing guardrail, got handled=%v res=%+v", handledCap, resCap)
	}

	// 2. Alternating loop guard: [GOAL_BLOCKED] -> non-blocked turn -> [GOAL_BLOCKED] must pause on 2nd blocker
	// instead of resetting vibeBlockerNudges on the intermediate non-blocked turn.
	turn = 0
	ctrl.startGoal("Alternating loop test")
	if _, err := sess.Send(context.Background(), "work on alternating goal"); err != nil {
		t.Fatalf("sess.Send alternating: %v", err)
	}
	if turn != 3 {
		t.Fatalf("expected alternating [GOAL_BLOCKED] -> normal -> [GOAL_BLOCKED] to stop at turn 3, got turn=%d", turn)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "" {
		t.Fatalf("expected goal paused after 2nd blocker, got ActiveMode=%q", snap.ActiveMode)
	}
}
