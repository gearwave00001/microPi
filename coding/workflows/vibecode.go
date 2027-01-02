package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

const (
	vibecodeRemovalNotice     = "[WORKFLOW: VIBECODE OFF] Previous Vibecode mode instructions no longer apply."
	vibecodeReplacementNotice = "These Vibecode mode instructions replace all previously provided Vibecode mode instructions."
)

// vibecodeModelLease records a temporary model switch performed by Vibecode.
// Restored on exit/end iff the session's current model still equals switchedModel.
type vibecodeModelLease struct {
	savedModel    *ai.Model
	switchedModel *ai.Model
}

// vibecodeWithinCapU32 reports whether count is below limit (0 = unlimited).
// Verified by gpi.json and formal/Vibecode.lean (`Vibecode.withinCap`).
func vibecodeWithinCapU32(count, limit uint32) bool {
	return limit == 0 || count < limit
}

// isAutonomousVibecodeWorkflow reports whether wf is in the closed set of hands-off
// workflows eligible for Vibecode dispatch. Interactive workflows (architect, grill-me,
// plan) are hard-excluded by invariant (`formal/Vibecode.lean`).
func isAutonomousVibecodeWorkflow(wf string) bool {
	switch strings.ToLower(strings.TrimSpace(wf)) {
	case "hydra", "goal", "teamwork", "swarm", "autoresearch":
		return true
	default:
		return false
	}
}

func (c *Controller) effectiveVibecodeModeLocked() string {
	if c.vibecodeIsSubagent {
		return "off"
	}
	if c.vibecodeModeSet {
		return c.vibecodeMode
	}
	return c.configLocked().Vibecode.EffectiveMode()
}

func (c *Controller) effectiveVibecodeMode() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.effectiveVibecodeModeLocked()
}

func (c *Controller) configLocked() Config {
	if c == nil || c.sess == nil {
		return DefaultConfig()
	}
	return LoadConfig(c.sess.SettingsManager())
}

// checkVibecodeAskQuestionToolCall enforces the `auto_mode_blocks_ask_question` invariant
// (`formal/Vibecode.lean`): in `auto` mode, `ask_question` is blocked fail-closed so the
// agent works 100% autonomously without stalling on user input.
func (c *Controller) checkVibecodeAskQuestionToolCall(toolName string) (bool, string) {
	if strings.ToLower(strings.TrimSpace(toolName)) != "ask_question" {
		return false, ""
	}
	if c.effectiveVibecodeMode() == "auto" {
		return true, "ask_question is blocked while Vibecode mode is set to 'auto' (fully autonomous). Pick sensible defaults, document your assumptions, and keep going without waiting for user input."
	}
	return false, ""
}

// onVibecodeUserTurnStart resets per-turn dispatch counters and cooldowns (`step .startUserTurn`),
// syncs coordinator model lease & tool loadout when the effective mode changes (e.g. via
// settings.json), and returns a prefix-cache-friendly delta instruction block ONLY when the
// effective Vibecode mode changed since the last injected block (Codex Persistent Mode pattern).
func (c *Controller) onVibecodeUserTurnStart() string {
	c.mu.Lock()
	if c.activeMode == "" {
		c.vibecodeDispatchesThisTurn = 0
		c.vibecodeDeclinedThisTurn = false
	}

	mode := c.effectiveVibecodeModeLocked()
	prev := c.vibecodeLastInjectedMode
	if mode == prev || (mode == "off" && prev == "") {
		c.mu.Unlock()
		return ""
	}
	c.vibecodeLastInjectedMode = mode
	cfg := c.configLocked().Vibecode
	ui := c.lastUI
	var releaseWf, releaseCoord *vibecodeModelLease
	needAcquireCoord := false
	if mode == "off" {
		releaseWf, releaseCoord = c.detachVibecodeLeasesForOffLocked()
	} else if (prev == "" || prev == "off") && c.activeMode == "" && !c.vibecodeStartingWorkflow && c.vibecodeCoordLease == nil {
		needAcquireCoord = true
	}
	c.mu.Unlock()

	if releaseWf != nil {
		c.releaseModelLease(releaseWf)
	}
	if releaseCoord != nil {
		c.releaseModelLease(releaseCoord)
	}
	if needAcquireCoord {
		c.tryAcquireVibecodeCoordLease(cfg, ui)
	}
	c.syncActiveWorkflowTools()

	if mode == "off" {
		return vibecodeRemovalNotice
	}
	body := buildVibecodePrompt(mode, cfg)
	if prev != "" && prev != "off" {
		return vibecodeReplacementNotice + "\n\n" + body
	}
	return body
}

func buildVibecodePrompt(mode string, cfg VibecodeConfig) string {
	var allowed []string
	for _, wf := range []string{"hydra", "goal", "teamwork", "swarm", "autoresearch"} {
		if cfg.AllowsWorkflow(wf) {
			allowed = append(allowed, wf)
		}
	}
	allowedStr := strings.Join(allowed, ", ")
	if allowedStr == "" {
		allowedStr = "(none currently enabled in /settings -> Vibecode)"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<vibecode_mode mode=%q>\n", mode)
	fmt.Fprintf(&b, "Vibecode autonomous orchestration is active (mode=%s). Allowed hands-off workflows: %s.\n", mode, allowedStr)
	b.WriteString("Use vibecode_dispatch(workflow, reason, task) when a task genuinely benefits from a specialized workflow:\n")
	if cfg.AllowsWorkflow("hydra") {
		b.WriteString("- hydra: parallel read-only web/codebase research before making decisions.\n")
	}
	if cfg.AllowsWorkflow("goal") {
		b.WriteString("- goal: autonomous end-to-end execution with verification until fully complete.\n")
	}
	if cfg.AllowsWorkflow("teamwork") {
		b.WriteString("- teamwork: complex multi-file engineering needing Architect/Coder/Reviewer gates.\n")
	}
	if cfg.AllowsWorkflow("swarm") {
		b.WriteString("- swarm: large tasks that decompose cleanly into independent parallel slices.\n")
	}
	if cfg.AllowsWorkflow("autoresearch") {
		b.WriteString("- autoresearch: unattended iterative experiment/optimization loops.\n")
	}
	b.WriteString("Rules:\n")
	b.WriteString("1. Do NOT call vibecode_dispatch for trivial single-file edits or quick questions — handle those directly.\n")
	b.WriteString("2. You may chain workflows sequentially (e.g. hydra -> swarm or teamwork) once the prior workflow finishes.\n")
	b.WriteString("3. Persistence & scope discipline: a pending, running, or unverified change is not completion. Close open loops quietly within the user's authorized scope and report only verified outcomes or genuine blockers.\n")
	if mode == "auto" {
		b.WriteString("4. Fully autonomous (auto): ask_question is disabled. Whenever you hit an ambiguity, design choice, or non-destructive trade-off, NEVER pause, NEVER emit [GOAL_BLOCKED], and NEVER ask the user how to proceed — immediately pick your own recommended non-destructive approach, briefly document the assumption, and keep working until verified complete. Only stop/emit [GOAL_BLOCKED] for genuinely destructive/irreversible actions (data loss, force-push, dropping databases, deleting user data) or impossible external blockers (missing credentials/offline service).\n")
	} else {
		b.WriteString("4. Suggest mode: vibecode_dispatch asks the user for confirmation before starting a workflow. If declined, continue normally without re-proposing in the same turn. For non-destructive implementation choices inside a task, prefer taking your own recommended non-destructive path rather than pausing with [GOAL_BLOCKED].\n")
	}
	b.WriteString("</vibecode_mode>")
	return b.String()
}

func sameAIModel(a, b *ai.Model) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ID == b.ID && a.ProviderMeta.ProviderID == b.ProviderMeta.ProviderID
}

// acquireVibecodeModelLease temporarily switches the session to targetSpec (if non-empty and
// available) and returns a lease recording (savedModel, switchedModel). If targetSpec is
// unavailable, warns via ui and returns nil lease (leaving the current session model untouched).
func (c *Controller) acquireVibecodeModelLease(targetSpec string, ui extension.UIContext) *vibecodeModelLease {
	targetSpec = strings.TrimSpace(targetSpec)
	if targetSpec == "" || c == nil || c.sess == nil {
		return nil
	}
	cur := c.sess.Model()
	svcs := c.sess.Services()
	if svcs == nil {
		return nil
	}
	target := subagents.ResolveModel(svcs.ModelRuntime(), subagents.Config{}, "", targetSpec, "", nil)
	if target == nil {
		if ui != nil {
			ui.Notify(fmt.Sprintf("Vibecode: configured model %q is unavailable; falling back to current session model.", targetSpec), "warning")
		}
		return nil
	}
	if sameAIModel(cur, target) {
		return nil
	}
	if err := c.sess.SetModel(target); err != nil {
		if ui != nil {
			ui.Notify(fmt.Sprintf("Vibecode: could not switch to model %q (%v); falling back to current session model.", targetSpec, err), "warning")
		}
		return nil
	}
	return &vibecodeModelLease{savedModel: cur, switchedModel: target}
}

// releaseModelLease restores lease.savedModel iff the session's current model still matches
// lease.switchedModel. Manual user overrides during the workflow are preserved.
func (c *Controller) releaseModelLease(lease *vibecodeModelLease) {
	if lease == nil || lease.savedModel == nil || c == nil || c.sess == nil {
		return
	}
	if sameAIModel(c.sess.Model(), lease.switchedModel) {
		_ = c.sess.SetModel(lease.savedModel)
	}
}

func (c *Controller) releaseVibecodeWorkflowLease() {
	c.mu.Lock()
	lease := c.vibecodeWorkflowLease
	c.vibecodeWorkflowLease = nil
	c.mu.Unlock()
	c.releaseModelLease(lease)
}

// detachVibecodeLeasesForOffLocked prepares lease release or folding when Vibecode
// transitions to "off". Caller must hold c.mu and release returned leases after unlocking.
func (c *Controller) detachVibecodeLeasesForOffLocked() (releaseWf, releaseCoord *vibecodeModelLease) {
	if c.activeMode == "" && !c.vibecodeStartingWorkflow {
		releaseWf = c.vibecodeWorkflowLease
		c.vibecodeWorkflowLease = nil
		releaseCoord = c.vibecodeCoordLease
		c.vibecodeCoordLease = nil
		return releaseWf, releaseCoord
	}
	if c.vibecodeCoordLease != nil {
		// Active workflow is still running: fold coordLease into workflowLease so
		// endWorkflow restores the original base model instead of coordModel.
		if c.vibecodeWorkflowLease != nil && sameAIModel(c.vibecodeWorkflowLease.savedModel, c.vibecodeCoordLease.switchedModel) {
			c.vibecodeWorkflowLease.savedModel = c.vibecodeCoordLease.savedModel
		} else if c.vibecodeWorkflowLease == nil {
			c.vibecodeWorkflowLease = c.vibecodeCoordLease
		} else {
			releaseCoord = c.vibecodeCoordLease
		}
		c.vibecodeCoordLease = nil
	}
	return nil, releaseCoord
}

func (c *Controller) tryAcquireVibecodeCoordLease(cfg VibecodeConfig, ui extension.UIContext) {
	coordSpec := cfg.ModelFor("coordinator")
	if coordSpec == "" {
		return
	}
	lease := c.acquireVibecodeModelLease(coordSpec, ui)
	if lease == nil {
		return
	}
	c.mu.Lock()
	if c.effectiveVibecodeModeLocked() != "off" && c.activeMode == "" && !c.vibecodeStartingWorkflow && c.vibecodeCoordLease == nil {
		c.vibecodeCoordLease = lease
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	c.releaseModelLease(lease)
}

// setVibecodeMode changes the session-local Vibecode mode in memory (never mutates settings.json).
func (c *Controller) setVibecodeMode(newMode string, ui extension.UIContext) {
	norm := strings.ToLower(strings.TrimSpace(newMode))
	switch norm {
	case "off", "suggest", "auto":
	default:
		return
	}

	c.mu.Lock()
	if c.vibecodeIsSubagent {
		c.mu.Unlock()
		return
	}
	prev := c.effectiveVibecodeModeLocked()
	c.vibecodeMode = norm
	c.vibecodeModeSet = true
	c.vibecodeDeclinedThisTurn = false
	cfg := c.configLocked().Vibecode
	var releaseWf, releaseCoord *vibecodeModelLease
	needAcquireCoord := false
	if norm == "off" {
		releaseWf, releaseCoord = c.detachVibecodeLeasesForOffLocked()
	} else if prev == "off" && c.activeMode == "" && !c.vibecodeStartingWorkflow && c.vibecodeCoordLease == nil {
		needAcquireCoord = true
	}
	c.mu.Unlock()

	if releaseWf != nil {
		c.releaseModelLease(releaseWf)
	}
	if releaseCoord != nil {
		c.releaseModelLease(releaseCoord)
	}
	if needAcquireCoord {
		c.tryAcquireVibecodeCoordLease(cfg, ui)
	}

	c.syncActiveWorkflowTools()
	c.notify()
}

var vibecodeDispatchParamsSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"workflow": {
			"type": "string",
			"enum": ["hydra", "goal", "teamwork", "swarm", "autoresearch"],
			"description": "Hands-off autonomous workflow to launch (interactive workflows architect/grill-me/plan are not allowed)."
		},
		"reason": {
			"type": "string",
			"description": "Concise explanation of why this workflow is the right fit for the current task."
		},
		"task": {
			"type": "string",
			"description": "Concrete, self-contained goal or research question for the workflow."
		}
	},
	"required": ["workflow", "reason", "task"],
	"additionalProperties": false
}`)

type vibecodeDispatchArgs struct {
	Workflow string `json:"workflow"`
	Reason   string `json:"reason"`
	Task     string `json:"task"`
}

func vibecodeRejectResult(msg string) (extension.AgentToolResult, error) {
	return textResult(msg, map[string]any{"rejected": true}), errors.New(msg)
}

func vibecodeDispatchTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "vibecode_dispatch",
		Label:         "Vibecode dispatch",
		Description:   "Dispatch an allowed autonomous workflow (hydra, goal, teamwork, swarm, or opt-in autoresearch) according to the active Vibecode mode (suggest asks user confirmation; auto runs immediately with configured per-workflow model routing).",
		PromptSnippet: "Dispatch an autonomous workflow (hydra, goal, teamwork, swarm) in Vibecode mode.",
		Parameters:    vibecodeDispatchParamsSchema,
		ExecutionMode: "sequential",
		DefaultActive: new(false),
		Execute: func(ctx context.Context, _ string, raw json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return vibecodeRejectResult("vibecode_dispatch: no active session")
			}
			var args vibecodeDispatchArgs
			if err := json.Unmarshal(raw, &args); err != nil {
				return vibecodeRejectResult(fmt.Sprintf("vibecode_dispatch: invalid arguments: %v", err))
			}
			wf := strings.ToLower(strings.TrimSpace(args.Workflow))
			reason := strings.TrimSpace(args.Reason)
			task := strings.TrimSpace(args.Task)
			if task == "" {
				return vibecodeRejectResult("vibecode_dispatch: task is required")
			}
			return ctrl.executeVibecodeDispatch(ctx, wf, reason, task)
		},
	}
}

func (c *Controller) validateVibecodeDispatchLocked(wf string) (mode string, cfg VibecodeConfig, reject string) {
	mode = c.effectiveVibecodeModeLocked()
	cfg = c.configLocked().Vibecode
	if mode == "off" {
		return mode, cfg, "vibecode_dispatch rejected: Vibecode mode is off."
	}
	if c.vibecodeIsSubagent {
		return mode, cfg, "vibecode_dispatch rejected: subagents cannot dispatch Vibecode workflows."
	}
	if !isAutonomousVibecodeWorkflow(wf) {
		return mode, cfg, fmt.Sprintf("vibecode_dispatch rejected: workflow %q is interactive or unknown; only hands-off workflows (hydra, goal, teamwork, swarm, autoresearch) are allowed.", wf)
	}
	if !cfg.AllowsWorkflow(wf) {
		return mode, cfg, fmt.Sprintf("vibecode_dispatch rejected: workflow %q is disabled in /settings -> Vibecode.", wf)
	}
	if c.activeMode != "" {
		return mode, cfg, fmt.Sprintf("vibecode_dispatch rejected: workflow %q is already active (nesting is not allowed).", c.activeMode)
	}
	if c.vibecodeStartingWorkflow {
		return mode, cfg, "vibecode_dispatch rejected: another workflow dispatch is already starting (nesting is not allowed)."
	}
	if c.vibecodeDeclinedThisTurn {
		return mode, cfg, "vibecode_dispatch rejected: user already declined a Vibecode proposal in this turn; continue normally."
	}
	maxTurn := cfg.EffectiveMaxPerTurn()
	if !vibecodeWithinCapU32(clampIntToUint32(c.vibecodeDispatchesThisTurn), clampIntToUint32(maxTurn)) {
		return mode, cfg, fmt.Sprintf("vibecode_dispatch rejected: per-turn dispatch limit (%d) reached.", maxTurn)
	}
	maxSess := cfg.EffectiveMaxPerSession()
	if !vibecodeWithinCapU32(clampIntToUint32(c.vibecodeDispatchesSession), clampIntToUint32(maxSess)) {
		return mode, cfg, fmt.Sprintf("vibecode_dispatch rejected: per-session dispatch limit (%d) reached.", maxSess)
	}
	return mode, cfg, ""
}

func (c *Controller) executeVibecodeDispatch(ctx context.Context, wf, reason, task string) (extension.AgentToolResult, error) {
	c.mu.Lock()
	mode, cfg, reject := c.validateVibecodeDispatchLocked(wf)
	c.mu.Unlock()
	if reject != "" {
		return vibecodeRejectResult(reject)
	}

	ui := c.uiContext(ctx)
	switchToAuto := false
	if mode == "suggest" {
		if !isRealUI(ui) {
			c.mu.Lock()
			c.vibecodeDeclinedThisTurn = true
			c.mu.Unlock()
			return vibecodeRejectResult("vibecode_dispatch rejected: suggest mode requires interactive UI (headless fail-closed); continue normally or switch to /vibe auto.")
		}
		targetModel := cfg.ModelFor(wf)
		modelDesc := "current session model"
		if targetModel != "" {
			modelDesc = targetModel
		}
		qText := fmt.Sprintf("Vibecode suggests launching /%s (model: %s)\nReason: %s\nTask: %s", wf, modelDesc, reason, task)
		resp, err := askStructured(ctx, ui, extension.AskQuestionsRequest{
			Questions: []extension.AskQuestionItem{{
				ID:       "vibecode-confirm",
				Question: qText,
				Options: []extension.AskQuestionOption{
					{Label: "Run now", Description: fmt.Sprintf("Start /%s for this task", wf), Recommended: true},
					{Label: "Run & switch to auto", Description: fmt.Sprintf("Start /%s and enable fully autonomous Vibecode for this session", wf)},
					{Label: "Decline", Description: "Continue normally without launching a workflow"},
				},
			}},
		})
		if errors.Is(err, extension.ErrUIUnavailable) {
			c.mu.Lock()
			c.vibecodeDeclinedThisTurn = true
			c.mu.Unlock()
			return vibecodeRejectResult("vibecode_dispatch rejected: suggest mode requires interactive UI (headless fail-closed); continue normally or switch to /vibe auto.")
		}
		if err != nil || resp.Cancelled || len(resp.Answers) == 0 || len(resp.Answers[0].Selected) == 0 {
			c.mu.Lock()
			c.vibecodeDeclinedThisTurn = true
			c.mu.Unlock()
			return textResult("User declined or cancelled the Vibecode workflow suggestion. Continue handling the task directly without proposing another workflow this turn.", map[string]any{"accepted": false}), nil
		}
		picked := strings.ToLower(strings.TrimSpace(resp.Answers[0].Selected[0]))
		switch {
		case strings.HasPrefix(picked, "run & switch"):
			switchToAuto = true
		case strings.HasPrefix(picked, "run now"):
		default:
			c.mu.Lock()
			c.vibecodeDeclinedThisTurn = true
			c.mu.Unlock()
			return textResult("User declined the Vibecode workflow suggestion. Continue handling the task directly without proposing another workflow this turn.", map[string]any{"accepted": false}), nil
		}

		// Atomicity Assumption 1 (`formal/Correspondence.md`): re-verify state under c.mu
		// after the blocking UI dialog returns before acquiring the model lease.
		c.mu.Lock()
		_, cfg, reject = c.validateVibecodeDispatchLocked(wf)
		c.mu.Unlock()
		if reject != "" {
			return vibecodeRejectResult(reject)
		}
	}

	// Acquire per-workflow model lease (warns & falls back cleanly if unavailable).
	lease := c.acquireVibecodeModelLease(cfg.ModelFor(wf), ui)

	// Commit mode transition, dispatch counters, and lease atomically before starting the workflow.
	c.mu.Lock()
	if _, _, reject = c.validateVibecodeDispatchLocked(wf); reject != "" {
		c.mu.Unlock()
		c.releaseModelLease(lease)
		return vibecodeRejectResult(reject)
	}
	if switchToAuto {
		c.vibecodeMode = "auto"
		c.vibecodeModeSet = true
	}
	c.vibecodeDispatchesThisTurn++
	c.vibecodeDispatchesSession++
	c.vibecodeWorkflowLease = lease
	c.vibecodeStartingWorkflow = true
	c.mu.Unlock()
	if switchToAuto {
		c.notify()
	}
	defer func() {
		c.mu.Lock()
		c.vibecodeStartingWorkflow = false
		c.mu.Unlock()
	}()

	// Start the selected autonomous workflow.
	var startErr error
	switch wf {
	case "hydra":
		peers := c.config().Hydra.DefaultPeers
		if peers < minHydraPeers || peers > maxHydraPeers {
			peers = defaultHydraPeers
		}
		c.startHydra(task, peers, fanOutVaried)
	case "goal":
		c.startGoal(task)
	case "teamwork":
		startErr = c.startTeamwork(ctx, task, nil, "")
		if startErr == nil && (switchToAuto || mode == "auto") {
			c.mu.Lock()
			if c.teamwork != nil {
				c.teamwork.skipInterview = true
			}
			c.mu.Unlock()
		}
	case "swarm":
		c.startSwarm(task)
	case "autoresearch":
		startErr = c.startAutoresearch(task)
	}
	if startErr != nil {
		c.mu.Lock()
		if c.vibecodeDispatchesThisTurn > 0 {
			c.vibecodeDispatchesThisTurn--
		}
		if c.vibecodeDispatchesSession > 0 {
			c.vibecodeDispatchesSession--
		}
		c.mu.Unlock()
		c.releaseVibecodeWorkflowLease()
		return vibecodeRejectResult(fmt.Sprintf("vibecode_dispatch: failed to start /%s: %v", wf, startErr))
	}

	if ui != nil {
		modelNote := ""
		if lease != nil && lease.switchedModel != nil {
			modelNote = fmt.Sprintf(" [model: %s]", lease.switchedModel.ID)
		}
		ui.Notify(fmt.Sprintf("Vibecode dispatched /%s%s: %s", wf, modelNote, reason), "info")
	}

	return textResult(fmt.Sprintf("Dispatched /%s workflow (task: %s). Proceed immediately with the active /%s workflow.", wf, task, wf), map[string]any{
		"accepted": true,
		"workflow": wf,
		"autoMode": switchToAuto || mode == "auto",
	}), nil
}

func registerVibeCommand(pi extension.API) {
	pi.RegisterCommand("vibe", extension.CommandOptions{
		Description: "Session-local Vibecode autonomous orchestration mode (/vibe [off|suggest|auto|status])",
		Group:       "Workflow",
		Handler: func(ctx context.Context, args string) error {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return err
			}
			ui := ctrl.uiContext(ctx)
			trimmed := strings.ToLower(strings.TrimSpace(args))
			switch trimmed {
			case "", "status":
				ctrl.mu.Lock()
				mode := ctrl.effectiveVibecodeModeLocked()
				cfg := ctrl.configLocked().Vibecode
				turnCount := ctrl.vibecodeDispatchesThisTurn
				sessCount := ctrl.vibecodeDispatchesSession
				hasWfLease := ctrl.vibecodeWorkflowLease != nil
				hasCoordLease := ctrl.vibecodeCoordLease != nil
				ctrl.mu.Unlock()
				var allowed []string
				for _, wf := range []string{"hydra", "goal", "teamwork", "swarm", "autoresearch"} {
					if cfg.AllowsWorkflow(wf) {
						allowed = append(allowed, wf)
					}
				}
				msg := fmt.Sprintf("Vibecode mode: %s | allowed: [%s] | dispatches: %d/turn (cap %d), %d/session (cap %d) | leases: coord=%v, workflow=%v",
					mode, strings.Join(allowed, ", "),
					turnCount, cfg.EffectiveMaxPerTurn(),
					sessCount, cfg.EffectiveMaxPerSession(),
					hasCoordLease, hasWfLease)
				if ui != nil {
					ui.Notify(msg, "info")
				}
				return nil

			case "off", "stop", "disable":
				ctrl.setVibecodeMode("off", ui)
				if ui != nil {
					ui.Notify("Vibecode mode set to off (session-only; global default is in /settings -> Vibecode).", "info")
				}
				return nil

			case "suggest":
				ctrl.setVibecodeMode("suggest", ui)
				if ui != nil {
					ui.Notify("Vibecode mode set to suggest (session-only; confirms before launching workflows).", "info")
				}
				return nil

			case "auto", "on":
				ctrl.setVibecodeMode("auto", ui)
				if ui != nil {
					ui.Notify("Vibecode mode set to auto (session-only; fully autonomous, ask_question blocked).", "info")
				}
				return nil

			default:
				if ui != nil {
					ui.Notify(fmt.Sprintf("Unknown /vibe option %q. Usage: /vibe [off|suggest|auto|status]", trimmed), "warning")
				}
				return nil
			}
		},
	})
}
