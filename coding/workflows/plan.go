package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

const planReadOnlyPrompt = `[WORKFLOW: /plan MODE — STRICT READ-ONLY (LEAN PLANNING)]
You are in read-only planning mode. File modifications (edit, write, mutating bash, write-enabled subagents) are BLOCKED.
Workflow:
1. Explore the codebase thoroughly using read, grep, find, project_search, read-only bash, or read-only research/architect subagents.
2. Ask clarifying questions via ask_question if key requirements are ambiguous.
3. Apply Lean Software Development principles in your plan:
   - Eliminate waste: include an explicit "Out of Scope / Waste" section listing what NOT to build or refactor.
   - Small vertical slices: break work into small, independently verifiable slices with explicit file ownership per slice so parallel workers do not collide.
   - Build quality in: specify concrete verification commands/tests per slice.
   - Defer irreversible commitments until facts are verified from the codebase.
4. Call plan_update with a clear title, full Markdown plan, and concrete ordered implementation steps.
   The plan is stored in session artifacts (not inside the git repository).
5. Keep your final summary concise — the user will review and approve the plan before execution begins.`

func (c *Controller) startPlan(task string) {
	c.deactivateOtherModes("plan")
	c.mu.Lock()
	c.activeMode = "plan"
	if c.plan == nil {
		c.plan = &coding.PlanSnapshot{}
	}
	c.syncPlanFromDiskLocked()
	c.plan.Active = true
	c.plan.Executing = false
	c.plan.AwaitApprove = false
	if task != "" && c.plan.Title == "" {
		c.plan.Title = task
	}
	c.persistPlanLocked()
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) exitPlan() {
	c.mu.Lock()
	if c.plan != nil {
		c.syncPlanFromDiskLocked()
		c.plan.Active = false
		c.plan.Executing = false
		c.plan.AwaitApprove = false
		c.persistPlanLocked()
	}
	if c.activeMode == "plan" {
		c.activeMode = ""
	}
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) refinePlan(feedback string) {
	c.deactivateOtherModes("plan")
	c.mu.Lock()
	if c.plan == nil {
		c.plan = &coding.PlanSnapshot{}
	}
	c.syncPlanFromDiskLocked()
	c.plan.Active = true
	c.plan.Executing = false
	c.plan.AwaitApprove = false
	c.activeMode = "plan"
	c.persistPlanLocked()
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()

	if feedback != "" && c.pi != nil {
		c.pi.SendUserMessage("Refine the current plan based on this feedback and update it with plan_update:\n"+feedback, &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
	}
}

func (c *Controller) approvePlan(ctx context.Context, mode string) error {
	c.mu.Lock()
	c.syncPlanFromDiskLocked()
	if c.plan == nil || (len(c.plan.Steps) == 0 && strings.TrimSpace(c.plan.Markdown) == "") {
		c.mu.Unlock()
		return errors.New("no plan has been drafted yet; run /plan <task> first")
	}
	if err := c.validateFormalDesignApprovalLocked(c.hasUILocked()); err != nil {
		c.mu.Unlock()
		return err
	}
	planTitle := c.plan.Title
	planPath := c.plan.ArtifactPath
	fromFormal := c.activeMode == "formal-design"
	steps := append([]coding.PlanStepSnapshot(nil), c.plan.Steps...)
	c.plan.Active = false
	c.plan.AwaitApprove = false

	switch mode {
	case "goal":
		c.plan.Executing = false
		c.persistPlanLocked()
		c.mu.Unlock()
		criteria := make([]coding.GoalCriterionSnapshot, 0, len(steps))
		for _, st := range steps {
			criteria = append(criteria, coding.GoalCriterionSnapshot{
				ID:   fmt.Sprintf("step-%d", st.Step),
				Text: st.Text,
				Done: st.Completed,
			})
		}
		obj := planTitle
		if obj == "" {
			obj = "Execute approved plan (" + planPath + ")"
		}
		c.startGoalWithCriteria(obj, criteria, nil)
		if fromFormal {
			c.mu.Lock()
			c.formalDesignOrigin = true
			c.mu.Unlock()
		}
		if c.pi != nil {
			c.pi.SendUserMessage(fmt.Sprintf("Plan approved. Execute the plan autonomously under /goal mode. Plan artifact: %s\n\n%s", planPath, formatPlanSteps(steps)), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
		}
		return nil

	case "teamwork":
		c.plan.Executing = false
		c.persistPlanLocked()
		c.mu.Unlock()
		obj := planTitle
		if obj == "" {
			obj = "Execute approved plan (" + planPath + ")"
		}
		err := c.startTeamwork(ctx, obj, steps, planPath)
		if err == nil && fromFormal {
			c.mu.Lock()
			c.formalDesignOrigin = true
			c.mu.Unlock()
		}
		return err

	case "swarm":
		c.plan.Executing = false
		c.persistPlanLocked()
		c.mu.Unlock()
		obj := planTitle
		if obj == "" {
			obj = "Execute approved plan (" + planPath + ")"
		}
		c.startSwarm(obj)
		if fromFormal {
			c.mu.Lock()
			c.formalDesignOrigin = true
			c.mu.Unlock()
		}
		if c.pi != nil {
			c.pi.SendUserMessage(fmt.Sprintf("Plan approved. Execute the plan in parallel under /swarm mode using swarm_dispatch, then synthesize with swarm_collect. Plan artifact: %s\n\n%s", planPath, formatPlanSteps(steps)), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
		}
		return nil

	default: // "execute"
		c.plan.Executing = true
		c.activeMode = "plan"
		c.formalDesignOrigin = fromFormal
		c.persistPlanLocked()
		c.mu.Unlock()
		c.syncActiveWorkflowTools()
		c.notify()
		if c.pi != nil {
			c.pi.SendUserMessage(fmt.Sprintf("Plan approved. Execute the steps in order and mark each completed step via plan_update(completed_steps: [...]).\nPlan artifact: %s\n\n%s", planPath, formatPlanSteps(steps)), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
		}
		return nil
	}
}

func formatPlanSteps(steps []coding.PlanStepSnapshot) string {
	var b strings.Builder
	for _, st := range steps {
		mark := "[ ]"
		if st.Completed {
			mark = "[x]"
		}
		fmt.Fprintf(&b, "%d. %s %s\n", st.Step, mark, st.Text)
	}
	return strings.TrimSpace(b.String())
}

func (c *Controller) isPlanReadOnly() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return (c.activeMode == "plan" || c.activeMode == "sketchpad" || c.activeMode == "formal-design") && c.plan != nil && c.plan.Active && !c.plan.Executing
}

func (c *Controller) planContextMessage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "plan" || c.plan == nil {
		return ""
	}
	if c.plan.Active && !c.plan.Executing {
		msg := planReadOnlyPrompt
		if c.plan.Title != "" {
			msg += "\n\nCurrent plan topic: " + c.plan.Title
		}
		if len(c.plan.Steps) > 0 {
			msg += "\nCurrent drafted steps:\n" + formatPlanSteps(c.plan.Steps)
		}
		return msg
	}
	if c.plan.Executing {
		return fmt.Sprintf("[WORKFLOW: EXECUTING APPROVED PLAN]\nTitle: %s\nArtifact: %s\nSteps:\n%s\n\nUpdate completed steps using plan_update(completed_steps: [...]).",
			c.plan.Title, c.plan.ArtifactPath, formatPlanSteps(c.plan.Steps))
	}
	return ""
}

// parseReadOnlyBashInput folds command and tty keys with strings.EqualFold to align with
func parseReadOnlyBashInput(input map[string]any) (cmd string, tty bool, errReason string) {
	return subagents.ParseReadOnlyBashInput(input)
}

func (c *Controller) checkPlanToolCall(toolName string, input map[string]any) (block bool, reason string) {
	if !c.isPlanReadOnly() {
		return false, ""
	}
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "edit", "write", "powershell", "write_stdin":
		return true, fmt.Sprintf("Tool %q is blocked while /plan read-only mode is active. Finalize your plan with plan_update and wait for user approval.", toolName)
	case "define_subagent":
		// µPi: allow defining strictly read-only ad-hoc subagent roles during /plan (and /plan + /deep);
		// match keys with strings.EqualFold to align with Go json.Unmarshal Unicode case folding and block
		// any role requesting write, nested-subagent, or MCP tool permissions.
		for k, v := range input {
			if v == nil {
				continue
			}
			b, isBool := v.(bool)
			if isBool && !b {
				continue
			}
			trimmed := strings.TrimSpace(k)
			switch {
			case strings.EqualFold(trimmed, "enable_write_tools"):
				return true, "Defining write-capable subagent roles (enable_write_tools: true) is blocked while /plan read-only mode is active. Omit enable_write_tools (or set it to false) to define a read-only subagent."
			case strings.EqualFold(trimmed, "enable_subagent_tools"):
				return true, "Defining subagent-spawning roles (enable_subagent_tools: true) is blocked while /plan read-only mode is active."
			case strings.EqualFold(trimmed, "enable_mcp_tools"):
				return true, "Defining MCP-enabled subagent roles (enable_mcp_tools: true) is blocked while /plan read-only mode is active."
			}
		}
	case "bash":
		cmd, tty, errReason := parseReadOnlyBashInput(input)
		if errReason != "" {
			return true, fmt.Sprintf("Invalid bash call (%s) is blocked while /plan read-only mode is active.", errReason)
		}
		if tty {
			return true, "Interactive PTY sessions (bash tty:true) are blocked while /plan read-only mode is active. Only read-only inspection commands are allowed."
		}
		if !subagents.IsSafeReadOnlyBash(cmd) {
			return true, fmt.Sprintf("Mutating bash command %q is blocked in /plan read-only mode. Only read-only inspection commands are allowed.", cmd)
		}
	case "bash_chain":
		if block, reason := checkBashChainReadOnly(input); block {
			return true, reason
		}
	case "send_message":
		var (
			recipientCount int
			recipient      string
			recipientBad   bool
		)
		for k, v := range input {
			if strings.EqualFold(strings.TrimSpace(k), "recipient") {
				recipientCount++
				s, ok := v.(string)
				if !ok {
					recipientBad = true
					continue
				}
				recipient = s
			}
		}
		if recipientCount > 1 {
			return true, "Duplicate send_message recipient keys are blocked while /plan read-only mode is active."
		}
		if recipientBad {
			return true, "Invalid send_message recipient value is blocked while /plan read-only mode is active."
		}
		if recipient != "" && !strings.EqualFold(strings.TrimSpace(recipient), "root") {
			mgr := subagents.ForSession(c.sess)
			if mgr == nil || !mgr.IsSubagentReadOnly(recipient) {
				return true, fmt.Sprintf("Sending messages to write-capable subagent %q is blocked while /plan read-only mode is active.", recipient)
			}
		}
	case "manage_subagents":
		// Match action, id, and ids with strings.EqualFold to align with Go json.Unmarshal Unicode case folding.
		var (
			hasAction      bool
			firstAction    string
			actionConflict bool
			isMigrate      bool
			idCount        int
			idInvalid      bool
			targetID       string
			idsCount       int
			idsInvalid     bool
			idsFirst       string
		)
		for k, v := range input {
			trimmed := strings.TrimSpace(k)
			switch {
			case strings.EqualFold(trimmed, "action"):
				s, ok := v.(string)
				if !ok {
					actionConflict = true
					continue
				}
				norm := strings.ToLower(strings.TrimSpace(s))
				if !hasAction {
					hasAction = true
					firstAction = norm
				} else if norm != firstAction {
					actionConflict = true
				}
				if norm == "migrate" {
					isMigrate = true
				}
			case strings.EqualFold(trimmed, "id"):
				idCount++
				s, ok := v.(string)
				if !ok {
					idInvalid = true
					continue
				}
				targetID = strings.TrimSpace(s)
			case strings.EqualFold(trimmed, "ids"):
				idsCount++
				var first string
				var ok bool
				if rawIDs, isAny := v.([]any); isAny {
					if len(rawIDs) > 0 {
						first, ok = rawIDs[0].(string)
					} else {
						ok = true
					}
				} else if strIDs, isStr := v.([]string); isStr {
					if len(strIDs) > 0 {
						first, ok = strIDs[0], true
					} else {
						ok = true
					}
				}
				if !ok {
					idsInvalid = true
					continue
				}
				idsFirst = strings.TrimSpace(first)
			}
		}
		if actionConflict {
			return true, "Ambiguous or invalid manage_subagents action keys are blocked while /plan read-only mode is active."
		}
		if isMigrate {
			if idCount > 1 || idsCount > 1 {
				return true, "Duplicate manage_subagents id/ids keys are blocked while /plan read-only mode is active."
			}
			if idInvalid || idsInvalid {
				return true, "Invalid manage_subagents id/ids value is blocked while /plan read-only mode is active."
			}
			effectiveID := targetID
			if effectiveID == "" {
				effectiveID = idsFirst
			} else if idsFirst != "" && idsFirst != effectiveID {
				return true, "Conflicting manage_subagents id and ids values are blocked while /plan read-only mode is active."
			}
			mgr := subagents.ForSession(c.sess)
			if mgr == nil || effectiveID == "" || !mgr.IsSubagentReadOnly(effectiveID) {
				return true, fmt.Sprintf("Migrating write-capable subagent %q is blocked while /plan read-only mode is active.", effectiveID)
			}
		}
	case "invoke_subagent":
		mgr := subagents.ForSession(c.sess)
		var subagentsVal any
		subagentsCount := 0
		for k, v := range input {
			if strings.EqualFold(strings.TrimSpace(k), "subagents") {
				subagentsCount++
				subagentsVal = v
			}
		}
		if subagentsCount > 1 {
			return true, "Duplicate invoke_subagent subagents keys are blocked while /plan read-only mode is active."
		}
		if subagentsCount == 0 {
			return false, ""
		}
		list, ok := subagentsVal.([]any)
		if !ok {
			return true, "Malformed invoke_subagent subagents parameter is blocked while /plan read-only mode is active."
		}
		for _, raw := range list {
			m, ok := raw.(map[string]any)
			if !ok {
				return true, "Malformed invoke_subagent entry is blocked while /plan read-only mode is active."
			}
			var roleName string
			typeNameCount := 0
			typeNameValid := false
			for k, v := range m {
				if strings.EqualFold(strings.TrimSpace(k), "type_name") {
					typeNameCount++
					if s, ok := v.(string); ok {
						roleName = s
						typeNameValid = true
					}
				}
			}
			if typeNameCount != 1 || !typeNameValid {
				return true, "Malformed or duplicate invoke_subagent type_name is blocked while /plan read-only mode is active."
			}
			if mgr != nil {
				if !mgr.IsRoleReadOnly(roleName) {
					return true, fmt.Sprintf("Subagent role %q is blocked in /plan read-only mode (only strictly read-only roles are allowed).", roleName)
				}
			} else {
				switch strings.ToLower(strings.TrimSpace(roleName)) {
				case "research", "architect", "challenger":
				default:
					return true, fmt.Sprintf("Subagent role %q is blocked in /plan read-only mode (only research, architect, challenger are allowed).", roleName)
				}
			}
		}
	}
	return false, ""
}

func (c *Controller) onPlanAgentSettled(ctx context.Context) {
	c.mu.Lock()
	shouldPrompt := (c.activeMode == "plan" || c.activeMode == "sketchpad" || c.activeMode == "formal-design") && c.plan != nil && c.plan.Active && !c.plan.Executing && !c.plan.AwaitApprove &&
		(len(c.plan.Steps) > 0 || strings.TrimSpace(c.plan.Markdown) != "")
	if shouldPrompt && c.activeMode == "formal-design" {
		// µPi: never offer approval for /formal-design until all SMT and roundtrip gates pass.
		if c.validateFormalDesignApprovalLocked(c.hasUILocked()) != nil {
			shouldPrompt = false
		}
	}
	title := ""
	stepCount := 0
	if shouldPrompt {
		c.plan.AwaitApprove = true
		title = c.plan.Title
		stepCount = len(c.plan.Steps)
		c.persistPlanLocked()
	}
	c.mu.Unlock()
	if !shouldPrompt {
		return
	}
	c.notify()

	if !c.hasUI(ctx) {
		return
	}
	ui := c.uiContext(ctx)
	if ui == nil {
		return
	}
	qTitle := "Plan Ready for Approval"
	if title != "" {
		qTitle = "Approve Plan: " + title
	}
	resp, err := askStructured(ctx, ui, extension.AskQuestionsRequest{
		Title: qTitle,
		Questions: []extension.AskQuestionItem{{
			ID:           "plan_approval",
			Question:     fmt.Sprintf("Plan drafted (%d steps). How would you like to proceed?", stepCount),
			AllowWriteIn: true,
			Options: []extension.AskQuestionOption{
				{Label: "Execute now", Description: "Exit read-only mode and execute steps sequentially", Recommended: true},
				{Label: "Run as /goal", Description: "Execute autonomously with verification loop and guardrails"},
				{Label: "Run as /teamwork", Description: "Delegate to Sentinel -> Orchestrator -> parallel Workers"},
				{Label: "Run as /swarm", Description: "Fan out independent parallel workers and synthesize results"},
				{Label: "Stay in plan mode", Description: "Keep reviewing or editing the plan"},
			},
		}},
	})
	if err != nil || resp.Cancelled || len(resp.Answers) == 0 {
		return
	}
	ans := resp.Answers[0]
	if ans.Skipped {
		return
	}
	if ans.WriteIn != "" {
		c.refinePlan(ans.WriteIn)
		return
	}
	if len(ans.Selected) == 0 {
		return
	}
	switch ans.Selected[0] {
	case "Execute now":
		_ = c.approvePlan(ctx, "execute")
	case "Run as /goal":
		_ = c.approvePlan(ctx, "goal")
	case "Run as /teamwork":
		_ = c.approvePlan(ctx, "teamwork")
	case "Run as /swarm":
		_ = c.approvePlan(ctx, "swarm")
	default:
		// Stay in plan mode with AwaitApprove=true so user can click Approve later or send follow-up feedback.
	}
}

func planUpdateTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "plan_update",
		Label:         "plan_update",
		Description:   "Create or update the persisted session plan artifact (title, Markdown spec, ordered steps) or mark completed step numbers during plan execution.",
		PromptSnippet: "Persist structured /plan markdown and checklist steps, or mark steps completed.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"title": { "type": "string", "description": "Short plan title." },
				"markdown": { "type": "string", "description": "Full Markdown plan document." },
				"steps": {
					"type": "array",
					"items": { "type": "string" },
					"description": "Ordered list of concise implementation steps."
				},
				"completed_steps": {
					"type": "array",
					"items": { "type": "integer" },
					"description": "1-based step numbers to mark completed."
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
				Title          string   `json:"title"`
				Markdown       string   `json:"markdown"`
				Steps          []string `json:"steps"`
				CompletedSteps []int    `json:"completed_steps"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid plan_update arguments: %w", err)
			}

			ctrl.mu.Lock()
			if ctrl.plan == nil {
				ctrl.plan = &coding.PlanSnapshot{}
			}
			if strings.TrimSpace(input.Title) != "" {
				ctrl.plan.Title = strings.TrimSpace(input.Title)
			}
			if strings.TrimSpace(input.Markdown) != "" {
				ctrl.plan.Markdown = input.Markdown
			}
			if len(input.Steps) > 0 {
				steps := make([]coding.PlanStepSnapshot, 0, len(input.Steps))
				for i, text := range input.Steps {
					t := strings.TrimSpace(text)
					if t == "" {
						continue
					}
					steps = append(steps, coding.PlanStepSnapshot{
						Step: i + 1,
						Text: t,
					})
				}
				ctrl.plan.Steps = steps
				ctrl.plan.AwaitApprove = false
			}
			if len(input.CompletedSteps) > 0 {
				doneSet := make(map[int]bool, len(input.CompletedSteps))
				for _, n := range input.CompletedSteps {
					doneSet[n] = true
				}
				for i := range ctrl.plan.Steps {
					if doneSet[ctrl.plan.Steps[i].Step] {
						ctrl.plan.Steps[i].Completed = true
					}
				}
			}
			modeCleared := false
			verifyStarted := false
			verifyObjective := ""
			if ctrl.plan.Executing && len(ctrl.plan.Steps) > 0 {
				allDone := true
				for _, st := range ctrl.plan.Steps {
					if !st.Completed {
						allDone = false
						break
					}
				}
				if allDone {
					ctrl.plan.Executing = false
					if started, obj := ctrl.triggerPostFormalVerifyLocked(); started {
						verifyStarted = true
						verifyObjective = obj
						modeCleared = true
					} else if ctrl.activeMode == "plan" || ctrl.activeMode == "sketchpad" || ctrl.activeMode == "formal-design" {
						ctrl.activeMode = ""
						modeCleared = true
					}
				}
			}
			ctrl.persistPlanLocked()
			snap := *ctrl.plan
			ctrl.mu.Unlock()
			if modeCleared {
				ctrl.syncActiveWorkflowTools()
			}
			ctrl.notify()
			if verifyStarted {
				ctrl.sendPostFormalVerifyFollowUp(verifyObjective)
			}

			return textResult(fmt.Sprintf("Updated plan artifact (%s): %d steps.\n%s", snap.ArtifactPath, len(snap.Steps), formatPlanSteps(snap.Steps)), snap), nil
		},
	}
}

func registerPlanCommand(pi extension.API) {
	pi.RegisterCommand("plan", extension.CommandOptions{
		Description: "Strict read-only planning mode with persisted plan artifact and approval gate (/plan [task|status|approve|exit])",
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
			case "exit", "off", "stop", "cancel":
				ctrl.exitPlan()
				if ui != nil {
					ui.Notify("Exited /plan mode.", "info")
				}
				return nil
			case "approve", "execute":
				if err := ctrl.approvePlan(ctx, "execute"); err != nil {
					if ui != nil {
						ui.Notify(err.Error(), "warning")
					}
					return nil
				}
				return nil
			case "status":
				snap := ctrl.Snapshot()
				if snap.Plan == nil {
					if ui != nil {
						ui.Notify("No plan in this session.", "info")
					}
					return nil
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Plan %q: %d steps (active=%v, executing=%v, artifact=%s)",
						snap.Plan.Title, len(snap.Plan.Steps), snap.Plan.Active, snap.Plan.Executing, snap.Plan.ArtifactPath), "info")
				}
				return nil
			}
			ctrl.startPlan(trimmed)
			if ui != nil {
				ui.Notify("Entered /plan mode (strict read-only).", "info")
			}
			if trimmed != "" {
				pi.SendUserMessage(fmt.Sprintf("Create a thorough implementation plan for: %s\n\nExplore the codebase read-only first, clarify ambiguities via ask_question if needed, then persist your plan using plan_update.", trimmed), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
			}
			return nil
		},
	})
}
