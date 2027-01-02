package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

func (c *Controller) startGoal(objective string) {
	c.startGoalWithCriteria(objective, nil, nil)
}

func (c *Controller) startGoalWithCriteria(objective string, criteria []coding.GoalCriterionSnapshot, verifyCmds []string) {
	c.deactivateOtherModes("goal")
	cfg := c.config().Goal
	var baseCost float64
	var baseTokens int
	if c.sess != nil {
		stats := c.sess.GetSessionStats()
		baseCost = stats.Cost
		baseTokens = stats.Tokens.Total
	}
	now := time.Now()
	c.mu.Lock()
	c.activeMode = "goal"
	trimmedObj := strings.TrimSpace(objective)
	c.goal = &goalState{
		snap: coding.GoalSnapshot{
			Active:            true,
			OriginalObjective: trimmedObj,
			Objective:         trimmedObj,
			Round:             1,
			MaxRounds:         cfg.MaxRounds,
			MaxDurationMin:    cfg.MaxDurationMin,
			MaxCostUSD:        cfg.MaxCostUSD,
			MaxTokens:         cfg.MaxTokens,
			StartedAt:         &now,
			InitialCostUSD:    baseCost,
			InitialTokens:     baseTokens,
			VerifyCommands:    verifyCmds,
			Criteria:          criteria,
		},
		startedAt:     now,
		initialCost:   baseCost,
		initialTokens: baseTokens,
	}
	if lp := c.artifactPath("goal-audit-ledger.json"); lp != "" {
		_ = os.Remove(lp)
	}
	c.persistGoalLocked()
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) stopGoal(reason string) {
	c.mu.Lock()
	if c.goal != nil {
		c.goal.snap.Active = false
		if reason != "" {
			c.goal.snap.VerifierSummary = reason
		}
		c.persistGoalLocked()
	}
	if c.activeMode == "goal" {
		c.activeMode = ""
	}
	ui := c.lastUI
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil && reason != "" {
		ui.Notify("Goal stopped: "+reason, "info")
	}
}

func (c *Controller) goalPinnedPrompt() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "goal" || c.goal == nil || !c.goal.snap.Active {
		return ""
	}
	prompt := formatGoalPrompt(c.goal.snap)
	if c.effectiveVibecodeModeLocked() != "off" {
		prompt += "\n5. Vibecode non-destructive autonomy: on any non-destructive design choice, ambiguity, or trade-off, NEVER emit [GOAL_BLOCKED] or ask the user how to proceed — immediately execute your own recommended non-destructive option and briefly note the assumption."
	}
	return prompt
}

func formatGoalRound(round, maxRounds int) string {
	if maxRounds > 0 {
		return fmt.Sprintf("Round %d/%d", round, maxRounds)
	}
	return fmt.Sprintf("Round %d", round)
}

// goalDurationExceeded reports whether elapsedMs has reached or exceeded maxDurationMin minutes
// without overflowing 64-bit integer multiplication.
func goalDurationExceeded(elapsedMs, maxDurationMin uint64) bool {
	return maxDurationMin > 0 && elapsedMs/60000 >= maxDurationMin
}

func formatGoalPrompt(g coding.GoalSnapshot) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[WORKFLOW: /goal AUTONOMOUS LOOP — %s]\n", formatGoalRound(g.Round, g.MaxRounds))
	orig := strings.TrimSpace(g.OriginalObjective)
	if orig == "" {
		orig = strings.TrimSpace(g.Objective)
	}
	fmt.Fprintf(&b, "Original User Request (IMMUTABLE): %s\n", orig)
	if strings.TrimSpace(g.Objective) != "" && strings.TrimSpace(g.Objective) != orig {
		fmt.Fprintf(&b, "Current Focus: %s\n", g.Objective)
	}
	if g.ArtifactPath != "" {
		fmt.Fprintf(&b, "Artifact: %s\n", g.ArtifactPath)
	}
	if len(g.Criteria) > 0 {
		b.WriteString("Acceptance Criteria:\n")
		for _, cr := range g.Criteria {
			mark := "[ ]"
			if cr.Done {
				mark = "[x]"
			}
			fmt.Fprintf(&b, "- %s (%s) %s\n", mark, cr.ID, cr.Text)
		}
	}
	if len(g.VerifyCommands) > 0 {
		fmt.Fprintf(&b, "Verification Commands: %s\n", strings.Join(g.VerifyCommands, " ; "))
	}
	b.WriteString(`Rules:
1. Keep working autonomously until EVERY part of the Original User Request is fully implemented and verified — NEVER stop early because "the core is done", "far enough", or "remaining items can be follow-ups".
2. Use goal_update to track concrete acceptance criteria and verification commands (tests, linters, builds). Do NOT narrow scope, drop incomplete criteria, weaken/skip tests, or bend verification commands to make checks pass.
3. Before calling goal_complete, map EVERY requirement from the Original User Request to concrete evidence (command outputs, test logs, diffs) and mark each criterion done: true via goal_update only after it is genuinely verified. goal_complete runs verification commands plus an adversarial auditor that rejects partial work, TODOs, stubs, gamed checks, or deferred items.
4. Do NOT ask the user for permission to continue or defer work. Only put [GOAL_BLOCKED] on its own line for a genuine external blocker (missing credentials, unreachable external system, or irreversible destructive decision).`)
	return b.String()
}

func (c *Controller) onGoalBeforeSettle(ctx context.Context, evt *extension.AgentBeforeSettleEvent) (extension.AgentBeforeSettleEventResult, bool) {
	c.mu.Lock()
	if c.activeMode != "goal" || c.goal == nil || !c.goal.snap.Active {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	if evt.Outcome == extension.AgentActivityAborted {
		summary := "Aborted by user"
		if c.sess != nil && c.sess.MaxTokens() > 0 && c.sess.GetSessionStats().Tokens.Total >= c.sess.MaxTokens() {
			summary = "reached session token budget"
		}
		c.goal.snap.Active = false
		c.goal.snap.VerifierSummary = summary
		c.activeMode = ""
		c.persistGoalLocked()
		c.mu.Unlock()
		c.syncActiveWorkflowTools()
		c.notify()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	if evt.Outcome != extension.AgentActivityCompleted {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}

	// Check if assistant explicitly flagged a blocker on its own line (not incidental prose mentioning the token).
	lastText := ""
	if c.sess != nil {
		if ptr := c.sess.LastAssistantText(); ptr != nil {
			lastText = *ptr
		}
	}
	if isGoalBlockedReply(lastText) {
		// In Vibecode mode, do not immediately pause on a model's first non-destructive
		// [GOAL_BLOCKED] — nudge it once to proceed with its own recommended non-destructive
		// path, provided no guardrail (rounds/duration/cost/tokens) has been reached and the
		// blocker is not explicitly destructive/irreversible or an external credential blocker.
		if c.effectiveVibecodeModeLocked() != "off" &&
			c.goal.vibeBlockerNudges < 1 &&
			!isDestructiveOrExternalGoalBlocker(lastText) &&
			c.goalGuardrailReasonLocked() == "" {
			c.goal.vibeBlockerNudges++
			c.goal.snap.Round++
			c.persistGoalLocked()
			c.mu.Unlock()
			c.notify()
			cont := true
			drafts := append([]extension.SessionBoundaryDraft(nil), evt.Entries...)
			drafts = append(drafts, extension.SessionBoundaryDraft{
				Type:       extension.SessionBoundaryDraftCustomMessage,
				CustomType: "micropi-goal-continue",
				Content:    "[VIBECODE AUTO-DECIDE] Vibecode mode is active: do NOT pause or ask the user how to proceed on non-destructive choices or ambiguities. Immediately execute your own recommended non-destructive approach, note your assumption briefly, and finish the goal. Only emit [GOAL_BLOCKED] again if proceeding is genuinely destructive/irreversible (data loss, force-push, deleting user data) or requires missing external credentials.",
				Display:    false,
			})
			return extension.AgentBeforeSettleEventResult{
				Continue: &cont,
				Entries:  &drafts,
			}, true
		}
		c.goal.snap.Active = false
		c.goal.snap.VerifierSummary = "Paused on blocker"
		c.activeMode = ""
		c.persistGoalLocked()
		ui := c.lastUI
		c.mu.Unlock()
		c.syncActiveWorkflowTools()
		c.notify()
		if ui != nil {
			ui.Notify("Goal paused: agent reported a blocker.", "warning")
		}
		return extension.AgentBeforeSettleEventResult{}, false
	}

	// Evaluate guardrails (rounds, duration, cost, tokens).
	g := &c.goal.snap
	if reason := c.goalGuardrailReasonLocked(); reason != "" {
		g.Active = false
		g.VerifierSummary = reason
		c.activeMode = ""
		c.persistGoalLocked()
		ui := c.lastUI
		c.mu.Unlock()
		c.syncActiveWorkflowTools()
		c.notify()
		if ui != nil {
			ui.Notify("Goal paused: "+reason, "warning")
		}
		return extension.AgentBeforeSettleEventResult{}, false
	}

	g.Round++
	snapCopy := *g
	snapCopy.Criteria = append([]coding.GoalCriterionSnapshot(nil), g.Criteria...)
	snapCopy.VerifyCommands = append([]string(nil), g.VerifyCommands...)
	c.persistGoalLocked()
	c.mu.Unlock()
	c.notify()

	orig := strings.TrimSpace(snapCopy.OriginalObjective)
	if orig == "" {
		orig = strings.TrimSpace(snapCopy.Objective)
	}
	doneCount := 0
	var openItems []string
	for _, cr := range snapCopy.Criteria {
		if cr.Done {
			doneCount++
		} else {
			openItems = append(openItems, fmt.Sprintf("- [ ] (%s) %s", cr.ID, cr.Text))
		}
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "[/goal continuation — %s]\nThe goal is NOT complete yet (goal_complete has not passed independent verification).\nOriginal Objective (immutable): %s\n", formatGoalRound(snapCopy.Round, snapCopy.MaxRounds), orig)
	if len(snapCopy.Criteria) == 0 {
		msg.WriteString("Status: 0 acceptance criteria registered. Define criteria and verify_commands via goal_update first.\n")
	} else if len(openItems) > 0 {
		fmt.Fprintf(&msg, "Progress: %d/%d criteria done. Remaining:\n%s\n", doneCount, len(snapCopy.Criteria), strings.Join(openItems, "\n"))
	} else {
		fmt.Fprintf(&msg, "Progress: all %d criteria marked done. Run goal_complete to verify and finish.\n", doneCount)
	}
	if len(snapCopy.VerifyCommands) > 0 {
		fmt.Fprintf(&msg, "Verify Commands: %s\n", strings.Join(snapCopy.VerifyCommands, " ; "))
	}
	if snapCopy.ArtifactPath != "" {
		fmt.Fprintf(&msg, "Artifact: %s\n", snapCopy.ArtifactPath)
	}
	msg.WriteString("Continue autonomously without narrowing scope or deferring remaining work; update progress via goal_update and call goal_complete once verified (or emit [GOAL_BLOCKED] on its own line only for a genuine external blocker).")

	cont := true
	drafts := append([]extension.SessionBoundaryDraft(nil), evt.Entries...)
	drafts = append(drafts, extension.SessionBoundaryDraft{
		Type:       extension.SessionBoundaryDraftCustomMessage,
		CustomType: "micropi-goal-continue",
		Content:    msg.String(),
		Display:    false,
	})
	return extension.AgentBeforeSettleEventResult{
		Entries:  &drafts,
		Continue: &cont,
	}, true
}

func goalUpdateTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "goal_update",
		Label:         "goal_update",
		Description:   "Update the active /goal acceptance criteria, mark criteria completed, or set verification shell commands.",
		PromptSnippet: "Update /goal acceptance criteria and verification commands.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"objective": { "type": "string", "description": "Optional refined goal objective." },
				"criteria": {
					"type": "array",
					"items": {
						"type": "object",
						"properties": {
							"id": { "type": "string" },
							"text": { "type": "string" },
							"done": { "type": "boolean" }
						},
						"required": ["text"]
					}
				},
				"verify_commands": {
					"type": "array",
					"items": { "type": "string" },
					"description": "Shell commands executed by goal_complete (e.g. go test ./..., npm test)."
				}
			}
		}`),
		ExecutionMode: "sequential",
		DefaultActive: new(false),
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			var input struct {
				Objective      string                         `json:"objective"`
				Criteria       []coding.GoalCriterionSnapshot `json:"criteria"`
				VerifyCommands []string                       `json:"verify_commands"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid goal_update arguments: %w", err)
			}
			if len(input.Criteria) > 0 {
				for i := range input.Criteria {
					if strings.TrimSpace(input.Criteria[i].ID) == "" {
						input.Criteria[i].ID = fmt.Sprintf("c%d", i+1)
					}
				}
			}
			var verifyCmds []string
			if input.VerifyCommands != nil {
				verifyCmds = make([]string, 0, len(input.VerifyCommands))
				for _, cmd := range input.VerifyCommands {
					if trimmed := strings.TrimSpace(cmd); trimmed != "" {
						verifyCmds = append(verifyCmds, trimmed)
					}
				}
			}

			autoInit := false
			ctrl.mu.Lock()
			var prevCriteria []coding.GoalCriterionSnapshot
			var prevVerifyCmds []string
			if ctrl.goal != nil && ctrl.goal.snap.Active {
				prevCriteria = ctrl.goal.snap.Criteria
				prevVerifyCmds = ctrl.goal.snap.VerifyCommands
			}
			// µPi: validate criteria and verify_commands BEFORE mutating ctrl.goal / ctrl.activeMode / Objective / Criteria.
			if len(input.Criteria) > 0 {
				if dropped := droppedIncompleteCriteria(prevCriteria, input.Criteria); len(dropped) > 0 {
					ctrl.mu.Unlock()
					var fb strings.Builder
					fb.WriteString("goal_update REJECTED: cannot drop incomplete acceptance criteria:\n")
					for _, cr := range dropped {
						fmt.Fprintf(&fb, "- [ ] (%s) %s\n", cr.ID, cr.Text)
					}
					fb.WriteString("Keep every incomplete criterion in the list until it is genuinely implemented and verified.")
					return textResult(fb.String(), map[string]any{"rejected": true, "droppedCriteria": dropped}), nil
				}
			}
			if input.VerifyCommands != nil && len(verifyCmds) == 0 && len(prevVerifyCmds) > 0 {
				ctrl.mu.Unlock()
				return textResult(
					"goal_update REJECTED: cannot wipe non-empty verify_commands to an empty list. Keep existing verification commands or replace them with valid commands.",
					map[string]any{"rejected": true, "reason": "empty_verify_commands"},
				), nil
			}
			if ctrl.goal == nil {
				cfg := ctrl.config().Goal
				now := time.Now()
				var baseCost float64
				var baseTokens int
				if ctrl.sess != nil {
					stats := ctrl.sess.GetSessionStats()
					baseCost = stats.Cost
					baseTokens = stats.Tokens.Total
				}
				ctrl.goal = &goalState{
					snap: coding.GoalSnapshot{
						Active:         true,
						Round:          1,
						MaxRounds:      cfg.MaxRounds,
						MaxDurationMin: cfg.MaxDurationMin,
						MaxCostUSD:     cfg.MaxCostUSD,
						MaxTokens:      cfg.MaxTokens,
						StartedAt:      &now,
						InitialCostUSD: baseCost,
						InitialTokens:  baseTokens,
					},
					startedAt:     now,
					initialCost:   baseCost,
					initialTokens: baseTokens,
				}
				ctrl.activeMode = "goal"
				autoInit = true
			}
			if strings.TrimSpace(input.Objective) != "" {
				trimmedObj := strings.TrimSpace(input.Objective)
				ctrl.goal.snap.Objective = trimmedObj
				// µPi: preserve OriginalObjective once set so the agent cannot silently shrink its goal.
				if strings.TrimSpace(ctrl.goal.snap.OriginalObjective) == "" {
					ctrl.goal.snap.OriginalObjective = trimmedObj
				}
			}
			if len(input.Criteria) > 0 {
				ctrl.goal.snap.Criteria = input.Criteria
			}
			if input.VerifyCommands != nil {
				ctrl.goal.snap.VerifyCommands = verifyCmds
			}
			ctrl.syncPlanProgressFromGoalLocked()
			ctrl.persistGoalLocked()
			snap := ctrl.goal.snap
			ctrl.mu.Unlock()
			if autoInit {
				ctrl.syncActiveWorkflowTools()
			}
			ctrl.notify()
			return textResult("Updated goal state:\n"+marshalJSON(snap), snap), nil
		},
	}
}

// syncPlanProgressFromGoalLocked mirrors goal criteria completion onto matching plan steps so
// transitioning from /plan directly into /goal keeps the Plan checklist in sync without needing plan_update.
func (c *Controller) syncPlanProgressFromGoalLocked() {
	if c.plan == nil || c.goal == nil || len(c.plan.Steps) == 0 || len(c.goal.snap.Criteria) == 0 {
		return
	}
	byText := make(map[string]bool, len(c.goal.snap.Criteria))
	for _, cr := range c.goal.snap.Criteria {
		key := strings.TrimSpace(cr.Text)
		if key != "" {
			byText[key] = cr.Done
		}
	}
	sameLen := len(c.plan.Steps) == len(c.goal.snap.Criteria)
	changed := false
	for i := range c.plan.Steps {
		if done, ok := byText[strings.TrimSpace(c.plan.Steps[i].Text)]; ok {
			if c.plan.Steps[i].Completed != done {
				c.plan.Steps[i].Completed = done
				changed = true
			}
		} else if sameLen {
			done := c.goal.snap.Criteria[i].Done
			if c.plan.Steps[i].Completed != done {
				c.plan.Steps[i].Completed = done
				changed = true
			}
		}
	}
	if changed {
		c.persistPlanLocked()
	}
}

func verifyShellCommand(ctx context.Context, cmdStr string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd", "/C", cmdStr) //nolint:gosec // G204: executes configured /goal verification command inside session CWD
	}
	return exec.CommandContext(ctx, "sh", "-c", cmdStr) //nolint:gosec // G204: executes configured /goal verification command inside session CWD
}

func goalCompleteTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "goal_complete",
		Label:         "goal_complete",
		Description:   "Attempt to finalize the active /goal. Runs all configured verification commands and invokes an independent auditor subagent before marking the goal achieved.",
		PromptSnippet: "Verify and finalize the active /goal (runs verify commands + independent auditor subagent).",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"summary": { "type": "string", "description": "Concise summary of what was implemented and verified." }
			},
			"required": ["summary"]
		}`),
		ExecutionMode: "sequential",
		DefaultActive: new(false),
		Execute: func(ctx context.Context, _ string, args json.RawMessage, onUpdate extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			emitUpdate := func(msg string) {
				if onUpdate != nil {
					onUpdate(textResult(msg, nil))
				}
			}
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			var input struct {
				Summary string `json:"summary"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid goal_complete arguments: %w", err)
			}

			ctrl.mu.Lock()
			if ctrl.disposed || ctrl.goal == nil || !ctrl.goal.snap.Active {
				ctrl.mu.Unlock()
				return textResult("No active /goal to complete.", nil), nil
			}
			goalPtr := ctrl.goal
			goalStillActiveLocked := func() bool {
				return !ctrl.disposed && ctrl.goal == goalPtr && ctrl.goal != nil && ctrl.goal.snap.Active
			}
			objective := ctrl.goal.snap.Objective
			origObjective := strings.TrimSpace(ctrl.goal.snap.OriginalObjective)
			if origObjective == "" {
				origObjective = strings.TrimSpace(objective)
			}
			criteria := append([]coding.GoalCriterionSnapshot(nil), ctrl.goal.snap.Criteria...)
			verifyCmds := append([]string(nil), ctrl.goal.snap.VerifyCommands...)
			planArtifactPath := ""
			if ctrl.plan != nil && strings.TrimSpace(ctrl.plan.ArtifactPath) != "" {
				planArtifactPath = ctrl.plan.ArtifactPath
			}

			// µPi: reject premature goal_complete when no criteria exist or any criterion is still incomplete.
			if len(criteria) == 0 {
				const reason = "No acceptance criteria registered"
				ctrl.goal.snap.VerifierStatus = "failed"
				ctrl.goal.snap.VerifierSummary = reason
				ctrl.persistGoalLocked()
				ctrl.mu.Unlock()
				ctrl.notify()
				return textResult("goal_complete REJECTED: no acceptance criteria are registered yet.\nCall goal_update to define concrete acceptance criteria (and verify_commands where applicable), complete and verify every criterion, mark them done: true, and retry goal_complete.", map[string]any{"passed": false, "reason": "no_criteria"}), nil
			}
			var incomplete []coding.GoalCriterionSnapshot
			var incompleteIDs []string
			for _, cr := range criteria {
				if !cr.Done {
					incomplete = append(incomplete, cr)
					incompleteIDs = append(incompleteIDs, cr.ID)
				}
			}
			if len(incomplete) > 0 {
				var fb strings.Builder
				fmt.Fprintf(&fb, "goal_complete REJECTED: %d acceptance criteria are still incomplete:\n", len(incomplete))
				for _, cr := range incomplete {
					fmt.Fprintf(&fb, "- [ ] (%s) %s\n", cr.ID, cr.Text)
				}
				fb.WriteString("Complete and verify every criterion above, mark them done: true via goal_update, and retry goal_complete.")
				ctrl.goal.snap.VerifierStatus = "failed"
				ctrl.goal.snap.VerifierSummary = fmt.Sprintf("%d acceptance criteria still incomplete", len(incomplete))
				ctrl.persistGoalLocked()
				ctrl.mu.Unlock()
				ctrl.notify()
				return textResult(fb.String(), map[string]any{"passed": false, "reason": "incomplete_criteria", "incompleteCriteria": incompleteIDs}), nil
			}

			ctrl.goal.snap.VerifierStatus = "running"
			ctrl.goal.snap.VerifierSummary = "Running verification gate..."
			ctrl.persistGoalLocked()
			ctrl.mu.Unlock()
			ctrl.notify()
			emitUpdate("Running /goal verification gate...")

			cwd := ""
			if ctrl.sess != nil {
				cwd = ctrl.sess.CWD()
			}

			// Step 1: Execute configured verification commands.
			var cmdOutputs []string
			for i, cmdStr := range verifyCmds {
				status := fmt.Sprintf("Running verification command (%d/%d): %s", i+1, len(verifyCmds), cmdStr)
				emitUpdate(status)
				ctrl.mu.Lock()
				if !goalStillActiveLocked() {
					ctrl.mu.Unlock()
					return textResult("goal_complete aborted: /goal changed or was stopped while verification was running.", map[string]any{"passed": false, "reason": "goal_changed"}), nil
				}
				ctrl.goal.snap.VerifierSummary = truncateText(status, 240)
				ctrl.mu.Unlock()
				ctrl.notify()

				runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				cmd := verifyShellCommand(runCtx, cmdStr)
				if cwd != "" {
					cmd.Dir = cwd
				}
				out, runErr := cmd.CombinedOutput()
				cancel()
				trimmedOut := strings.TrimSpace(string(out))
				if runes := []rune(trimmedOut); len(runes) > 1500 {
					trimmedOut = string(runes[len(runes)-1500:])
				}
				if runErr != nil {
					failMsg := fmt.Sprintf("Verification command failed: %s\nError: %v\nOutput:\n%s", cmdStr, runErr, trimmedOut)
					ctrl.mu.Lock()
					if !goalStillActiveLocked() {
						ctrl.mu.Unlock()
						return textResult("goal_complete aborted: /goal changed or was stopped while verification was running.", map[string]any{"passed": false, "reason": "goal_changed"}), nil
					}
					ctrl.goal.snap.VerifierStatus = "failed"
					ctrl.goal.snap.VerifierSummary = fmt.Sprintf("Command failed: %s", cmdStr)
					ctrl.persistGoalLocked()
					ctrl.mu.Unlock()
					ctrl.notify()
					return textResult("goal_complete REJECTED.\n"+failMsg+"\nFix the failure and retry goal_complete.", map[string]any{"passed": false, "failedCommand": cmdStr}), nil
				}
				cmdOutputs = append(cmdOutputs, fmt.Sprintf("PASS: %s", cmdStr))
			}

			// Step 2: Run independent adversarial auditor subagent when enabled (fail closed when unavailable or on error).
			cfg := ctrl.config().Goal
			verifierNote := "Verifier commands passed."
			if cfg.VerifierEnabled() {
				mgr := subagents.ForSession(ctrl.sess)
				if mgr == nil {
					const errMsg = "Independent verifier subagent is enabled but subagents manager is unavailable"
					ctrl.mu.Lock()
					if !goalStillActiveLocked() {
						ctrl.mu.Unlock()
						return textResult("goal_complete aborted: /goal changed or was stopped while verification was running.", map[string]any{"passed": false, "reason": "goal_changed"}), nil
					}
					ctrl.goal.snap.VerifierStatus = "failed"
					ctrl.goal.snap.VerifierSummary = errMsg
					ctrl.persistGoalLocked()
					ctrl.mu.Unlock()
					ctrl.notify()
					return textResult("goal_complete REJECTED: "+errMsg+"\nEnsure subagents are available or disable workflows.goal.runVerifierAgent.", map[string]any{"passed": false, "verifierError": errMsg}), nil
				}
				const verifierMsg = "Running independent adversarial goal auditor..."
				emitUpdate(verifierMsg)
				ctrl.mu.Lock()
				if !goalStillActiveLocked() {
					ctrl.mu.Unlock()
					return textResult("goal_complete aborted: /goal changed or was stopped while verification was running.", map[string]any{"passed": false, "reason": "goal_changed"}), nil
				}
				ctrl.goal.snap.VerifierSummary = verifierMsg
				ctrl.mu.Unlock()
				ctrl.notify()

				ledgerPath := ctrl.artifactPath("goal-audit-ledger.json")
				ledger := loadAuditLedger(ledgerPath, "goal")
				planRubric := ctrl.loadSessionPlanRubric()
				_, diffHash, _ := ctrl.captureWorkspaceDiff(ctx, "")

				var vp strings.Builder
				fmt.Fprintf(&vp, "Independently verify that this /goal is genuinely complete against the frozen contract and real workspace evidence.\nOriginal User Request (IMMUTABLE — every requirement here must be satisfied): %s\n", origObjective)
				if strings.TrimSpace(objective) != "" && strings.TrimSpace(objective) != origObjective {
					fmt.Fprintf(&vp, "Agent's rewritten focus (compare strictly against Original User Request for scope shrinkage): %s\n", objective)
				}
				vp.WriteString("\n")
				vp.WriteString(formatAuditContinuitySection(ledger, planRubric))
				vp.WriteString("\n")
				fmt.Fprintf(&vp, "Claimed summary (Do NOT trust the claimed summary alone — audit against the frozen contract and real workspace evidence, not broad adjectives here): %s\n", input.Summary)
				if planArtifactPath != "" {
					fmt.Fprintf(&vp, "Plan artifact (read if present): %s\n", planArtifactPath)
				}
				if len(criteria) > 0 {
					vp.WriteString("Acceptance criteria:\n")
					for _, cr := range criteria {
						fmt.Fprintf(&vp, "- (%s) %s [marked done=%v]\n", cr.ID, cr.Text, cr.Done)
					}
				}
				if len(cmdOutputs) > 0 {
					vp.WriteString("Verification command results:\n" + strings.Join(cmdOutputs, "\n") + "\n")
				} else {
					vp.WriteString("Verification commands: NONE registered — you MUST independently run relevant build/test/lint checks and inspect git status/diff and modified files to verify every requirement.\n")
				}
				if ctrl.config().RetraceAuditEnabled() && ctrl.sess != nil {
					if retraceSummary := runRetraceBlindDiffSummary(ctx, mgr, ctrl.sess.CWD()); retraceSummary != "" {
						fmt.Fprintf(&vp, "\nRETRACE Blind Backward Diff Reconstruction (computed from the diff alone without seeing the user request — reconcile against the Original User Request to catch confirmation bias or drift):\n%s\n", retraceSummary)
					}
				}
				vp.WriteString("Audit checklist:\n1. Compare the workspace directly against EVERY requirement in the Original User Request and frozen plan (respecting explicit Out of Scope exclusions).\n2. Inspect git status, git diff, and modified/created files without editing source files.\n3. Check for shortcuts, stubs, TODO/FIXME placeholders, skipped/weakened tests, or scope shrinkage.\n4. Put optional hardening notes in advisory_findings (non-blocking) and record decision \"fail\" only with clause-traced blocking_findings.\nFinish by calling the verdict tool.")

				res, vErr := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
					TypeName:     "auditor",
					Role:         "Goal Auditor",
					Prompt:       vp.String(),
					SilentParent: true,
					OneShot:       true,
					Verdict:       true,
				})
				if vErr != nil {
					errMsg := fmt.Sprintf("Independent verifier failed to run: %v", vErr)
					ctrl.mu.Lock()
					if !goalStillActiveLocked() {
						ctrl.mu.Unlock()
						return textResult("goal_complete aborted: /goal changed or was stopped while verification was running.", map[string]any{"passed": false, "reason": "goal_changed"}), nil
					}
					ctrl.goal.snap.VerifierStatus = "failed"
					ctrl.goal.snap.VerifierSummary = truncateText(errMsg, 240)
					ctrl.persistGoalLocked()
					ctrl.mu.Unlock()
					ctrl.notify()
					return textResult("goal_complete REJECTED: "+errMsg+"\nRetry goal_complete once the verifier can execute.", map[string]any{"passed": false, "verifierError": vErr.Error()}), nil
				}
				recordAuditRound(ledger, res.ID, diffHash, res.Verdict)
				saveAuditLedger(ledgerPath, ledger)
				if !res.Verdict.Passed() {
					explanation := res.VerdictExplanation()
					ctrl.mu.Lock()
					if !goalStillActiveLocked() {
						ctrl.mu.Unlock()
						return textResult("goal_complete aborted: /goal changed or was stopped while verification was running.", map[string]any{"passed": false, "reason": "goal_changed"}), nil
					}
					ctrl.goal.snap.VerifierStatus = "failed"
					ctrl.goal.snap.VerifierSummary = truncateText(explanation, 240)
					ctrl.persistGoalLocked()
					ctrl.mu.Unlock()
					ctrl.notify()
					return textResult("goal_complete REJECTED by independent verifier:\n"+explanation+"\nAddress ONLY the blocking findings above and retry goal_complete.", map[string]any{"passed": false, "verdict": res.Verdict, "verifierOutput": strings.TrimSpace(res.Output)}), nil
				}
				verifierNote = res.Verdict.Summary
			}

			// Passed all gates!
			ctrl.mu.Lock()
			if !goalStillActiveLocked() {
				ctrl.mu.Unlock()
				return textResult("goal_complete aborted: /goal changed or was stopped while verification was running.", map[string]any{"passed": false, "reason": "goal_changed"}), nil
			}
			ctrl.goal.snap.Active = false
			ctrl.goal.snap.VerifierStatus = "passed"
			ctrl.goal.snap.VerifierSummary = truncateText(verifierNote, 240)
			ctrl.syncPlanProgressFromGoalLocked()
			ctrl.persistGoalLocked()
			verifyStarted, verifyObj := ctrl.triggerPostFormalVerifyLocked()
			if !verifyStarted && ctrl.activeMode == "goal" {
				ctrl.activeMode = ""
			}
			ui := ctrl.lastUI
			snap := ctrl.goal.snap
			ctrl.mu.Unlock()
			ctrl.syncActiveWorkflowTools()
			ctrl.notify()
			if verifyStarted {
				ctrl.sendPostFormalVerifyFollowUp(verifyObj)
			} else if ui != nil {
				ui.Notify("Goal achieved and verified.", "info")
			}
			return textResult("goal_complete ACCEPTED. Goal is verified and finished.\n"+verifierNote, snap), nil
		},
	}
}

// µPi: droppedIncompleteCriteria returns any incomplete criterion from prev that is missing
// from next. Matching requires normalized Text so an agent cannot rewrite an incomplete
// criterion's requirement simply by reusing its ID.
func droppedIncompleteCriteria(prev, next []coding.GoalCriterionSnapshot) []coding.GoalCriterionSnapshot {
	if len(prev) == 0 {
		return nil
	}
	nextIDs := make(map[string]bool, len(next))
	nextTexts := make(map[string]bool, len(next))
	for _, cr := range next {
		if id := strings.ToLower(strings.TrimSpace(cr.ID)); id != "" {
			nextIDs[id] = true
		}
		if txt := strings.ToLower(strings.TrimSpace(cr.Text)); txt != "" {
			nextTexts[txt] = true
		}
	}
	var dropped []coding.GoalCriterionSnapshot
	for _, cr := range prev {
		if cr.Done {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(cr.ID))
		txt := strings.ToLower(strings.TrimSpace(cr.Text))
		if txt != "" {
			if nextTexts[txt] {
				continue
			}
		} else if id != "" && nextIDs[id] {
			continue
		}
		dropped = append(dropped, cr)
	}
	return dropped
}

// goalGuardrailReasonLocked returns a non-empty pause reason if any /goal guardrail
// (rounds, duration, cost, tokens) has been reached. Caller must hold c.mu.
func (c *Controller) goalGuardrailReasonLocked() string {
	if c.goal == nil {
		return ""
	}
	g := &c.goal.snap
	if g.MaxRounds > 0 && g.Round >= g.MaxRounds {
		return fmt.Sprintf("reached max rounds (%d/%d)", g.Round, g.MaxRounds)
	}
	elapsed := time.Since(c.goal.startedAt)
	var elapsedMs uint64
	if elapsed > 0 {
		elapsedMs = uint64(elapsed.Milliseconds())
	}
	var maxDurationMin uint64
	if g.MaxDurationMin > 0 {
		maxDurationMin = uint64(g.MaxDurationMin)
	}
	if goalDurationExceeded(elapsedMs, maxDurationMin) {
		return fmt.Sprintf("reached max duration (%dm)", g.MaxDurationMin)
	}
	if g.MaxCostUSD > 0 && c.sess != nil {
		spent := c.sess.GetSessionStats().Cost - c.goal.initialCost
		if spent >= g.MaxCostUSD {
			return fmt.Sprintf("reached max cost budget ($%.2f / $%.2f)", spent, g.MaxCostUSD)
		}
	}
	if g.MaxTokens > 0 && c.sess != nil {
		spentTokens := c.sess.GetSessionStats().Tokens.Total - c.goal.initialTokens
		if spentTokens >= g.MaxTokens {
			return fmt.Sprintf("reached max token budget (%d / %d tokens)", spentTokens, g.MaxTokens)
		}
	}
	return ""
}

// isDestructiveOrExternalGoalBlocker reports whether a [GOAL_BLOCKED] reply explicitly
// cites a destructive/irreversible action or missing external credentials/service so
// Vibecode auto-decide pauses immediately instead of nudging the agent to proceed.
func isDestructiveOrExternalGoalBlocker(text string) bool {
	lower := strings.ToLower(text)
	// Strip "non-destructive" / "nondestructive" so safe phrasing does not trigger "destructive".
	sanitized := strings.NewReplacer("non-destructive", "", "nondestructive", "").Replace(lower)
	for _, kw := range []string{
		"force-push",
		"force push",
		"git push --force",
		"git push -f",
		"drop database",
		"drop table",
		"truncate table",
		"wipe database",
		"production database",
		"rm -rf",
		"delete user data",
		"data loss",
		"irreversible",
		"destructive",
		"missing credentials",
		"missing api key",
		"no api key",
		"need credentials",
		"requires credentials",
		"missing token",
		"missing secret",
		"authentication required",
		"unreachable external",
		"service is offline",
	} {
		if strings.Contains(sanitized, kw) {
			return true
		}
	}
	return false
}

// µPi: isGoalBlockedReply reports whether an assistant reply explicitly placed [GOAL_BLOCKED]
// at the start of a line, avoiding false positives when the model merely quotes the marker in prose.
func isGoalBlockedReply(text string) bool {
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "[GOAL_BLOCKED]") {
			continue
		}
		rest := line[len("[GOAL_BLOCKED]"):]
		if rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == ':' || rest[0] == '-' {
			return true
		}
	}
	return false
}

func truncateText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}

func registerGoalCommand(pi extension.API) {
	pi.RegisterCommand("goal", extension.CommandOptions{
		Description: "Autonomous goal loop with verification gate and guardrails (/goal [objective|status|stop])",
		Group:       "Workflow",
		Handler: func(ctx context.Context, args string) error {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return err
			}
			ui := ctrl.uiContext(ctx)
			trimmed := strings.TrimSpace(args)
			lower := strings.ToLower(trimmed)
			switch lower {
			case "stop", "off", "exit", "cancel":
				ctrl.stopGoal("Stopped by user")
				return nil
			case "status", "":
				snap := ctrl.Snapshot()
				if snap.Goal == nil || !snap.Goal.Active {
					if ui != nil {
						ui.Notify("No active /goal. Usage: /goal <objective>", "info")
					}
					return nil
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Active /goal (%s): %s", strings.ToLower(formatGoalRound(snap.Goal.Round, snap.Goal.MaxRounds)), snap.Goal.Objective), "info")
				}
				return nil
			}
			ctrl.startGoal(trimmed)
			if ui != nil {
				ui.Notify("Started autonomous /goal loop.", "info")
			}
			pi.SendUserMessage(fmt.Sprintf("Autonomous /goal started.\nObjective: %s\n\nFirst define concrete acceptance criteria and verification commands via goal_update, then work until everything is verified and call goal_complete.", trimmed), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
			return nil
		},
	})
}
