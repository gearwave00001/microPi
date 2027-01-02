package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

const sentinelPrompt = `[WORKFLOW: /teamwork SENTINEL MODE — 4-PHASE GATED TOPOLOGY]
You are the lightweight Sentinel (User-Liaison) in a 4-phase gated /teamwork topology:
- Tier 1 (You / Sentinel): ORIGINAL_REQUEST.md is written automatically by the harness when /teamwork starts. Clarify ambiguous requirements via ask_question (unless [skip-interview]), report concise milestone updates to the user, relay instructions to the Orchestrator via send_message, and run an independent team_victory_audit BEFORE reporting completion. You NEVER edit project files or run mutating bash directly (blocked).
- Tier 2 (Orchestrator subagent): Runs Phase 0 Survey (parallel read-only research explorers -> task decomposition on the shared task board with exclusive file ownership per wave), Phase 1 implementation waves, Phase 2 adversarial verification gates (verifier as role="reviewer", challenger, and auditor recorded via team_gate_record; unanimous PASS required before team_merge_worktree), and Phase 3 handoff to Sentinel.
- Tier 3 (Workers): research, architect, implementer (isolated git worktrees), challenger, verifier, auditor.

CRITICAL: Work autonomously until every requirement is complete and verified; never weaken, skip, or game tests, evals, or acceptance criteria, and state real blockers honestly. Do NOT declare completion to the user until you have run team_victory_audit and its result reports VICTORY CONFIRMED. Do NOT poll the Orchestrator in a loop — reports arrive automatically over the Hub mailbox.`

const maxTeamworkRestarts = 3

func roleAllowsBashChain(spec subagents.RoleSpec, ok bool) bool {
	if !ok {
		return false
	}
	return !spec.ReadOnlyBash && (spec.EnableWrite || spec.AllowTestBash)
}

func (c *Controller) teamworkExtraChildTools(mgr *subagents.Manager, agentID, role, agentType string) []extension.ToolDefinition {
	author := strings.TrimSpace(role)
	if author == "" {
		author = agentID
	}
	rt := strings.ToLower(strings.TrimSpace(agentType))
	if rt == "" {
		rt = strings.ToLower(strings.TrimSpace(role))
	}
	var roleSpec subagents.RoleSpec
	roleOK := false
	if mgr != nil {
		roleSpec, roleOK = mgr.ResolveRole(rt)
	}
	canBashChain := roleAllowsBashChain(roleSpec, roleOK)

	// RETRACE Blind Diff Reader must stay strictly blind (no shared board or team tools).
	if strings.EqualFold(strings.TrimSpace(role), "RETRACE Blind Diff Reader") {
		return nil
	}

	// µPi: expose SMAT self-managing peer tools + curated board tools to /swarm workers,
	// and curated board tools to /teamwork workers.
	if c.isSwarmActive() {
		// Read-only Swarm Auditor must not receive mutating SMAT or board-write tools.
		if rt == "auditor" || strings.EqualFold(strings.TrimSpace(role), "Swarm Auditor") {
			return []extension.ToolDefinition{
				c.makeBoardReadTool(),
				c.makeBoardSearchTool(),
				c.makeTeamPeersTool(),
			}
		}
		return c.smatChildTools(mgr, agentID, role, canBashChain)
	}
	if !c.isTeamworkActive() {
		return nil
	}
	switch rt {
	case "orchestrator":
		tools := []extension.ToolDefinition{
			c.makeTeamTaskCreateTool(),
			c.makeTeamTaskUpdateTool(agentID),
			c.makeTeamTaskListTool(),
			c.makeTeamGateRecordTool(agentID),
			c.makeTeamMergeWorktreeTool(agentID),
			c.makeBoardPostTool("orchestrator"),
			c.makeBoardReadTool(),
			c.makeBoardSearchTool(),
			c.makeBoardEditTool("orchestrator"),
			c.makeBoardDeleteTool("orchestrator"),
		}
		if c.config().Tournament.Enabled {
			tools = append(tools, c.makeTournamentSolveTool(mgr, agentID))
		}
		return tools
	default:
		tools := []extension.ToolDefinition{
			c.makeTeamTaskListTool(),
			c.makeTeamTaskUpdateTool(agentID),
			c.makeBoardPostTool(author),
			c.makeBoardReadTool(),
			c.makeBoardSearchTool(),
			c.makeBoardEditTool(author),
			c.makeBoardDeleteTool(author),
		}
		if canBashChain {
			tools = append(tools, c.makeBashChainTool())
		}
		return tools
	}
}

func (c *Controller) ensureTeamworkChildToolsRegistered() {
	if c.sess == nil {
		return
	}
	mgr := subagents.ForSession(c.sess)
	if mgr == nil {
		return
	}
	c.teamworkToolsOnce.Do(func() {
		mgr.RegisterExtraChildToolProvider(func(agentID, role, agentType string) []extension.ToolDefinition {
			return c.teamworkExtraChildTools(mgr, agentID, role, agentType)
		})
	})
}

func (c *Controller) isTeamworkActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.activeMode == "teamwork" && c.teamwork != nil && c.teamwork.snap.Active
}

func (c *Controller) checkTeamworkSentinelToolCall(toolName string, input map[string]any) (bool, string) {
	if !c.isTeamworkActive() {
		return false, ""
	}
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "edit", "write", "powershell", "write_stdin":
		return true, fmt.Sprintf("Sentinel does not write code directly (%q blocked in /teamwork). Delegate implementation to the Orchestrator via send_message.", toolName)
	case "bash":
		cmd, tty, errReason := parseReadOnlyBashInput(input)
		if errReason != "" {
			return true, fmt.Sprintf("Sentinel bash call blocked in /teamwork (%s). Delegate execution to the Orchestrator.", errReason)
		}
		if tty {
			return true, "Sentinel cannot start interactive PTY sessions (bash tty:true blocked in /teamwork). Delegate execution to the Orchestrator."
		}
		if !subagents.IsSafeReadOnlyBash(cmd) {
			return true, fmt.Sprintf("Sentinel cannot run mutating bash (%q blocked in /teamwork). Delegate execution to the Orchestrator.", cmd)
		}
	case "bash_chain":
		if block, reason := checkBashChainReadOnly(input); block {
			return true, reason
		}
	}
	return false, ""
}

func (c *Controller) teamworkContextMessage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "teamwork" || c.teamwork == nil || !c.teamwork.snap.Active {
		return ""
	}
	tw := c.teamwork.snap
	skipLine := ""
	if c.teamwork.skipInterview {
		skipLine = "\nInterview mode: [skip-interview] is active — do NOT call ask_question; proceed directly."
	}
	origObj := tw.OriginalObjective
	if origObj == "" {
		origObj = tw.Objective
	}
	return fmt.Sprintf("%s\n\nOriginal Objective (immutable): %s%s\nOrchestrator ID: %s\nTask Board Artifact: %s\nRun Dir: %s\nTasks (%d):\n%s",
		sentinelPrompt, origObj, skipLine, tw.OrchestratorID, tw.ArtifactPath, c.teamworkRunDir(), len(tw.Tasks), formatTeamTasks(tw.Tasks))
}

func (c *Controller) startTeamwork(ctx context.Context, objective string, seedSteps []coding.PlanStepSnapshot, planPath string) error {
	if c.sess == nil {
		return errors.New("teamwork requires an active session")
	}
	mgr := subagents.ForSession(c.sess)
	if mgr == nil {
		return errors.New("subagent hub is unavailable")
	}
	c.deactivateOtherModes("teamwork")
	c.ensureTeamworkChildToolsRegistered()
	cfg := c.config().Teamwork

	// Stop any prior watchdog before starting a new teamwork session.
	c.stopTeamworkWatchdog()

	tasks := make([]coding.TeamTaskSnapshot, 0, len(seedSteps))
	for _, st := range seedSteps {
		status := "pending"
		if st.Completed {
			status = "done"
		}
		tasks = append(tasks, coding.TeamTaskSnapshot{
			ID:     fmt.Sprintf("T%d", st.Step),
			Title:  st.Text,
			Status: status,
			Role:   "implementer",
		})
	}

	trimmedObj := strings.TrimSpace(objective)
	c.mu.Lock()
	if c.disposed || ctx.Err() != nil {
		c.mu.Unlock()
		return errors.New("teamwork is no longer active")
	}
	c.activeMode = "teamwork"
	c.teamwork = &teamworkState{
		snap: coding.TeamworkSnapshot{
			Active:            true,
			OriginalObjective: trimmedObj,
			Objective:         trimmedObj,
			HeartbeatSec:      cfg.HeartbeatSec,
			StallSec:          cfg.StallSec,
			Tasks:             tasks,
		},
		gates:        &TeamworkGateLedger{},
		nextTaskNum:  maxTaskNum(tasks),
		lastProgress: time.Now(),
	}
	twPtr := c.teamwork
	c.writeOriginalRequestLocked(trimmedObj)
	c.persistTeamworkLocked()
	c.persistTeamworkGatesLocked()
	boardPath := c.teamwork.snap.ArtifactPath
	runDir := c.teamworkRunDir()
	if runDir != "" {
		_ = os.Remove(filepath.Join(runDir, "AUDIT_LEDGER.json"))
	}
	c.mu.Unlock()
	c.syncActiveWorkflowTools()

	orchPrompt := appendTournamentOrchestratorNote(
		buildOrchestratorPrompt(trimmedObj, boardPath, runDir, planPath, tasks, cfg, false),
		c.config(),
	)
	res, err := mgr.Invoke(ctx, subagents.InvokeSpec{
		TypeName: "orchestrator",
		Role:     "Team Orchestrator",
		Prompt:   orchPrompt,
	})
	if err != nil {
		c.mu.Lock()
		rollback := c.teamwork == twPtr && c.teamwork.snap.Active
		c.mu.Unlock()
		if rollback {
			c.stopTeamwork("Failed to launch orchestrator: " + err.Error())
		}
		return err
	}

	now := time.Now()
	c.mu.Lock()
	stillActive := !c.disposed && c.activeMode == "teamwork" && c.teamwork == twPtr && c.teamwork.snap.Active
	if stillActive {
		c.teamwork.snap.OrchestratorID = res.ID
		c.trackTeamworkOrchLocked(res.ID)
		c.teamwork.snap.LastHeartbeat = &now
		c.teamwork.lastProgress = now
		c.persistTeamworkLocked()
	}
	c.mu.Unlock()
	if !stillActive {
		_ = mgr.KillSilent(res.ID)
		return errors.New("teamwork is no longer active")
	}
	c.notify()

	c.startTeamworkWatchdog()
	return nil
}

func appendTournamentOrchestratorNote(prompt string, cfg Config) string {
	if !cfg.Tournament.Enabled {
		return prompt
	}
	return prompt + fmt.Sprintf(
		"\n- Hard-Bug Escalation (Opt-in Tournament Best-of-N enabled, up to %d candidates): For unusually hard/ambiguous bugs or after a failed worker attempt, you may call tournament_solve(task, verify_command) to run parallel forked worktree candidates, filter by tests, and pick the cleanest RETRACE-verified winner; then integrate the winner's subagent_id via team_merge_worktree after Phase 2 gates.",
		cfg.Tournament.EffectiveCandidates(),
	)
}

func buildOrchestratorPrompt(objective, boardPath, runDir, planPath string, tasks []coding.TeamTaskSnapshot, cfg TeamworkConfig, restarted bool) string {
	var b strings.Builder
	if restarted {
		b.WriteString("You are a restarted Team Orchestrator taking over an in-progress /teamwork session.\n")
	} else {
		b.WriteString("You are the Team Orchestrator in a 4-phase gated /teamwork session.\n")
	}
	fmt.Fprintf(&b, "Original Objective (immutable — deliver EVERY requirement, do NOT shrink scope): %s\n", objective)
	fmt.Fprintf(&b, "Shared Task Board Artifact: %s\n", boardPath)
	if runDir != "" {
		fmt.Fprintf(&b, "Run Directory (ORIGINAL_REQUEST.md, GATE_STATUS.md): %s\n", runDir)
	}
	if strings.TrimSpace(planPath) != "" {
		fmt.Fprintf(&b, "Approved Plan Artifact (read this first instead of re-exploring from scratch): %s\n", strings.TrimSpace(planPath))
	}
	fmt.Fprintf(&b, "Max parallel workers guideline: %d\n", cfg.MaxWorkers)
	if len(tasks) > 0 {
		b.WriteString("Existing tasks on board:\n" + formatTeamTasks(tasks) + "\n")
	}
	b.WriteString(`4-Phase Protocol:
- Phase 0 (Survey & Plan): If no approved plan exists, spawn parallel read-only research explorers to inspect the codebase, then decompose work into small vertical slices with exclusive file ownership per wave using team_task_create. Post any shared interfaces, invariants, or cross-slice contracts via board_post before launching Phase 1 (for high-risk concurrency/protocol changes, run a quick pre-code challenger check on the contract first).
- Phase 1 (Implementation Waves): Spawn parallel implementer workers (workspace: "worktree" for isolated edits; use a fresh worker on retry iterations). Instruct workers: before changing shared types, interfaces, or signatures that other slices rely on, post a brief 1-2 line contract via board_post; check board_read before editing shared interfaces or finalizing (skip board posts for completely self-contained slices).
- Phase 2 (Adversarial Verification Gate): For each milestone, invoke three independent judges with verdict: true and wait: true:
  * invoke_subagent(type_name: "verifier", verdict: true, wait: true) — record via team_gate_record with role: "reviewer" (pass -> "APPROVE", fail or no verdict -> "REJECT").
  * invoke_subagent(type_name: "challenger", verdict: true, wait: true) — record via team_gate_record with role: "challenger" (pass -> "APPROVE", fail or no verdict -> "REJECT").
  * invoke_subagent(type_name: "auditor", verdict: true, wait: true) — record via team_gate_record with role: "auditor" (pass -> "CLEAN", fail or no verdict -> "FAIL").
  Only integrate via team_merge_worktree(subagent_id: ..., milestone: "<M#>", skip_verify: true, ...) after unanimous 3-role gate PASS for that milestone.
- Phase 3 (Handoff to Sentinel): Ensure every task on the board is marked "done", then report concise milestone updates and the final verified completion claim back to the Sentinel via send_message(recipient: "root", ...) so the Sentinel can run the independent Victory Audit.
- Integrity: Work autonomously until every requirement is complete and verified with concrete evidence; never weaken, skip, or game tests, evals, or acceptance criteria, and state real blockers honestly.`)
	return b.String()
}

// nudgeTeamworkOrchestrator sends an explicit wake-up message to an active idle/stalled orchestrator.
// µPi: prevents orchestrators from sitting idle with open tasks and backs the Desktop "Nudge" button.
func (c *Controller) nudgeTeamworkOrchestrator(customMsg string) error {
	if c.sess == nil {
		return errors.New("no active session")
	}
	mgr := subagents.ForSession(c.sess)
	if mgr == nil {
		return errors.New("subagent hub is unavailable")
	}
	c.mu.Lock()
	if c.activeMode != "teamwork" || c.teamwork == nil || !c.teamwork.snap.Active {
		c.mu.Unlock()
		return errors.New("no active /teamwork session")
	}
	orchID := c.teamwork.snap.OrchestratorID
	tasks := append([]coding.TeamTaskSnapshot(nil), c.teamwork.snap.Tasks...)
	now := time.Now()
	c.teamwork.idleNudgedAt = now
	c.mu.Unlock()

	if orchID == "" {
		return errors.New("teamwork orchestrator has not been launched yet")
	}
	msg := strings.TrimSpace(customMsg)
	if msg == "" {
		msg = fmt.Sprintf("Sentinel wake-up nudge: no worker subagents are currently running, and open tasks remain on the board.\nTasks:\n%s\nInspect worker results / shared board (board_read), dispatch the next wave or verification gate, or hand off to root if all tasks are verified and done.", formatTeamTasks(tasks))
	}
	if _, err := mgr.SendMessage("root", orchID, msg); err != nil {
		return err
	}
	c.notify()
	return nil
}

func (c *Controller) startTeamworkWatchdog() {
	c.mu.Lock()
	if c.teamwork == nil || !c.teamwork.snap.Active {
		c.mu.Unlock()
		return
	}
	intervalSec := c.teamwork.snap.HeartbeatSec
	if intervalSec <= 0 {
		intervalSec = DefaultTeamworkHeartbeatSec
	}
	wdCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c.teamwork.watchdogStop = cancel
	c.teamwork.watchdogDone = done
	c.mu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Duration(intervalSec) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-wdCtx.Done():
				return
			case <-ticker.C:
				if stop := c.watchdogTick(wdCtx); stop {
					return
				}
			}
		}
	}()
}

const maxTeamworkSettleNudges = 8

// onTeamworkBeforeSettle prevents the /teamwork Sentinel from stopping with prose when no
// orchestrator or worker is actively running and team_victory_audit has not yet confirmed completion.
// µPi: /goal-level anti-early-stop hardening for /teamwork.
func (c *Controller) onTeamworkBeforeSettle(_ context.Context, evt *extension.AgentBeforeSettleEvent) (extension.AgentBeforeSettleEventResult, bool) {
	if evt == nil || evt.Outcome != extension.AgentActivityCompleted {
		return extension.AgentBeforeSettleEventResult{}, false
	}
	c.mu.Lock()
	if c.disposed || c.activeMode != "teamwork" || c.teamwork == nil || !c.teamwork.snap.Active || c.teamwork.victoryConfirmed {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	if c.teamwork.settleNudges >= maxTeamworkSettleNudges {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	orchID := c.teamwork.snap.OrchestratorID
	origObj := c.teamwork.snap.OriginalObjective
	if origObj == "" {
		origObj = c.teamwork.snap.Objective
	}
	tasks := append([]coding.TeamTaskSnapshot(nil), c.teamwork.snap.Tasks...)
	sess := c.sess
	c.mu.Unlock()

	hasOpenTasks := len(tasks) == 0
	for _, t := range tasks {
		if t.Status == "blocked" {
			return extension.AgentBeforeSettleEventResult{}, false
		}
		if t.Status != "done" {
			hasOpenTasks = true
		}
	}

	orchAlive := false
	orchRunning := false
	if sess != nil && sess.BackgroundJobs() != nil && orchID != "" {
		if job, found := sess.BackgroundJobs().Get(orchID); found && !job.Status.IsTerminal() {
			orchAlive = true
			orchRunning = job.Status == jobs.StatusRunning
		}
		if mgr := subagents.ForSession(sess); mgr != nil && orchAlive && (orchRunning || mgr.HasRunningDescendants(orchID)) {
			// Orchestrator or worker descendants are actively running; Sentinel should wait for notifications.
			return extension.AgentBeforeSettleEventResult{}, false
		}
	}

	c.mu.Lock()
	if c.disposed || c.activeMode != "teamwork" || c.teamwork == nil || !c.teamwork.snap.Active || c.teamwork.victoryConfirmed || c.teamwork.settleNudges >= maxTeamworkSettleNudges {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	c.teamwork.settleNudges++
	nudgeNum := c.teamwork.settleNudges
	c.mu.Unlock()

	var msg strings.Builder
	fmt.Fprintf(&msg, "[/teamwork continuation — check %d/%d]\n", nudgeNum, maxTeamworkSettleNudges)
	fmt.Fprintf(&msg, "The /teamwork run is NOT complete yet because team_victory_audit has not confirmed completion.\nOriginal Objective (immutable): %s\n", origObj)
	switch {
	case !hasOpenTasks:
		msg.WriteString("Status: all board tasks are marked done, and no orchestrator/workers are actively running. Call team_victory_audit now to verify the work and conclude /teamwork.")
	case !orchAlive:
		msg.WriteString("Status: no live orchestrator is running and open tasks remain. Inspect team_task_list and restart or invoke the orchestrator to complete the remaining work.")
	default:
		msg.WriteString("Status: the orchestrator is idle with 0 running workers while open tasks remain. Send a wake-up message via send_message to keep the orchestrator executing until all tasks are verified.")
	}

	cont := true
	drafts := append([]extension.SessionBoundaryDraft(nil), evt.Entries...)
	drafts = append(drafts, extension.SessionBoundaryDraft{
		Type:       extension.SessionBoundaryDraftCustomMessage,
		CustomType: "micropi-teamwork-continue",
		Content:    msg.String(),
		Display:    false,
	})
	return extension.AgentBeforeSettleEventResult{
		Entries:  &drafts,
		Continue: &cont,
	}, true
}

// watchdogTick returns true when the watchdog loop should terminate cleanly.
func (c *Controller) watchdogTick(ctx context.Context) bool {
	if c.sess == nil || c.sess.BackgroundJobs() == nil {
		return false
	}
	mgr := subagents.ForSession(c.sess)
	if mgr == nil {
		return false
	}

	c.mu.Lock()
	if c.disposed || c.activeMode != "teamwork" || c.teamwork == nil || !c.teamwork.snap.Active {
		c.mu.Unlock()
		return true
	}
	twPtr := c.teamwork
	orchID := twPtr.snap.OrchestratorID
	restarts := c.teamwork.snap.Restarts
	stallSec := c.teamwork.snap.StallSec
	if stallSec <= 0 {
		stallSec = DefaultTeamworkStallSec
	}
	heartbeatSec := c.teamwork.snap.HeartbeatSec
	if heartbeatSec <= 0 {
		heartbeatSec = DefaultTeamworkHeartbeatSec
	}
	lastProgress := c.teamwork.lastProgress
	idleNudgedAt := c.teamwork.idleNudgedAt
	victoryConfirmed := c.teamwork.victoryConfirmed
	objective := c.teamwork.snap.OriginalObjective
	if objective == "" {
		objective = c.teamwork.snap.Objective
	}
	boardPath := c.teamwork.snap.ArtifactPath
	tasks := append([]coding.TeamTaskSnapshot(nil), c.teamwork.snap.Tasks...)
	hasOpenTasks := len(tasks) == 0
	hasBlockedTasks := false
	for _, t := range tasks {
		if t.Status != "done" {
			hasOpenTasks = true
		}
		if t.Status == "blocked" {
			hasBlockedTasks = true
		}
	}
	now := time.Now()
	c.teamwork.snap.LastHeartbeat = &now
	c.mu.Unlock()

	// µPi: only terminate the watchdog once Victory Audit has confirmed completion
	// (not merely when tasks are marked done before Sentinel handoff).
	if victoryConfirmed {
		c.mu.Lock()
		if c.teamwork != nil {
			c.teamwork.watchdogStop = nil
			c.teamwork.watchdogDone = nil
		}
		c.mu.Unlock()
		c.notify()
		return true
	}

	// µPi: inspect orchestrator status BEFORE deferring for running descendants so a crashed/terminal
	// orchestrator is never ignored while workers are still running.
	job, found := c.sess.BackgroundJobs().Get(orchID)
	orchAlive := found && !job.Status.IsTerminal()

	// Do not nudge or restart a live orchestrator while waiting on a user-blocked task or active worker descendants.
	if orchAlive && (hasBlockedTasks || mgr.HasRunningDescendants(orchID)) {
		c.mu.Lock()
		if c.teamwork != nil {
			c.teamwork.lastProgress = now
		}
		c.mu.Unlock()
		c.notify()
		return false
	}

	msgs := c.sess.BackgroundJobs().Messages(orchID)
	latestMsgID := ""
	if len(msgs) > 0 {
		latestMsgID = msgs[len(msgs)-1].ID
	}

	c.mu.Lock()
	if c.teamwork != nil && latestMsgID != "" && latestMsgID != c.teamwork.lastWorkMsgID {
		c.teamwork.lastWorkMsgID = latestMsgID
		c.teamwork.lastProgress = now
		lastProgress = now
	}
	c.mu.Unlock()

	// µPi: when the Orchestrator sits idle with zero running workers, send wake-up nudges
	// after one heartbeat interval and repeat every 2 heartbeats until progress resumes or StallSec triggers restart.
	nudgeCooldown := time.Duration(heartbeatSec*2) * time.Second
	if orchAlive && job.Status == jobs.StatusIdle &&
		time.Since(lastProgress) >= time.Duration(heartbeatSec)*time.Second &&
		time.Since(lastProgress) < time.Duration(stallSec)*time.Second &&
		(idleNudgedAt.IsZero() || time.Since(idleNudgedAt) >= nudgeCooldown) {
		if hasOpenTasks {
			_ = c.nudgeTeamworkOrchestrator("")
		} else {
			_ = c.nudgeTeamworkOrchestrator("Sentinel wake-up nudge: all tasks on the board are marked done, but Victory Audit has not been completed yet. Send your final verified completion summary to Sentinel via send_message(recipient: \"root\", ...) so team_victory_audit can run.")
		}
		return false
	}

	stalled := false
	if !orchAlive {
		stalled = true
	} else if job.Status == jobs.StatusIdle && time.Since(lastProgress) >= time.Duration(stallSec)*time.Second {
		stalled = true
	}

	if !stalled {
		c.notify()
		return false
	}

	// Enforce restart cap to avoid infinite restart loops on persistent failures.
	if restartCapReached(restarts) {
		c.mu.Lock()
		if c.teamwork != nil {
			c.teamwork.snap.Active = false
			c.teamwork.watchdogStop = nil
			c.teamwork.watchdogDone = nil
			c.persistTeamworkLocked()
		}
		if c.activeMode == "teamwork" {
			c.activeMode = ""
		}
		ui := c.lastUI
		c.mu.Unlock()
		c.syncActiveWorkflowTools()
		c.notify()
		if ui != nil {
			ui.Notify(fmt.Sprintf("Sentinel stopped /teamwork after %d Orchestrator restarts without completion.", maxTeamworkRestarts), "warning")
		}
		return true
	}

	// Orchestrator stalled or terminated prematurely — kill old tree (including any surviving descendants
	// even if orchID itself is already terminal, BugLedger g-2a), count the restart attempt BEFORE Invoke
	// so repeated Invoke failures cannot bypass maxTeamworkRestarts (BugLedger e/g-2b), and clear the dead ID (g-2c).
	if orchID != "" {
		mgr.Kill(orchID)
	}
	c.mu.Lock()
	if c.disposed || ctx.Err() != nil || c.activeMode != "teamwork" || c.teamwork != twPtr || !twPtr.snap.Active {
		c.mu.Unlock()
		return true
	}
	twPtr.snap.Restarts++
	if twPtr.snap.OrchestratorID == orchID {
		twPtr.snap.OrchestratorID = ""
	}
	c.persistTeamworkLocked()
	c.mu.Unlock()

	cfg := c.config().Teamwork
	res, err := mgr.Invoke(ctx, subagents.InvokeSpec{
		TypeName: "orchestrator",
		Role:     "Team Orchestrator (restarted)",
		Prompt:   appendTournamentOrchestratorNote(buildOrchestratorPrompt(objective, boardPath, c.teamworkRunDir(), "", tasks, cfg, true), c.config()),
	})
	if err != nil {
		c.notify()
		return false
	}

	c.mu.Lock()
	stillActive := !c.disposed && ctx.Err() == nil && c.activeMode == "teamwork" && twPtr != nil && c.teamwork == twPtr && c.teamwork.snap.Active
	if stillActive {
		c.teamwork.snap.OrchestratorID = res.ID
		c.trackTeamworkOrchLocked(res.ID)
		c.teamwork.lastProgress = time.Now()
		c.teamwork.idleNudgedAt = time.Time{}
		c.persistTeamworkLocked()
	}
	ui := c.lastUI
	c.mu.Unlock()
	if !stillActive {
		_ = mgr.KillSilent(res.ID)
		return true
	}
	c.notify()
	if ui != nil {
		ui.Notify(fmt.Sprintf("Sentinel restarted stalled Orchestrator -> %s", res.ID), "warning")
	}
	return false
}

func (c *Controller) stopTeamworkWatchdog() {
	c.mu.Lock()
	var stop context.CancelFunc
	var done chan struct{}
	if c.teamwork != nil {
		stop = c.teamwork.watchdogStop
		done = c.teamwork.watchdogDone
		c.teamwork.watchdogStop = nil
		c.teamwork.watchdogDone = nil
	}
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

func (c *Controller) trackTeamworkOrchLocked(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	if c.teamworkOrchIDs == nil {
		c.teamworkOrchIDs = make(map[string]struct{})
	}
	c.teamworkOrchIDs[id] = struct{}{}
}

func (c *Controller) snapshotTeamworkOrchIDsLocked() []string {
	if len(c.teamworkOrchIDs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(c.teamworkOrchIDs))
	for id := range c.teamworkOrchIDs {
		ids = append(ids, id)
	}
	return ids
}

func killTeamworkSubagentsSilent(mgr *subagents.Manager, orchID string, trackedIDs []string, preserveWorktrees bool) {
	if mgr == nil {
		return
	}
	killOne := func(id string) {
		if preserveWorktrees {
			_ = mgr.KillPreservingWorktreesSilent(id)
			return
		}
		_ = mgr.KillSilent(id)
	}
	killed := make(map[string]struct{})
	killTracked := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, already := killed[id]; already {
			return
		}
		killed[id] = struct{}{}
		killOne(id)
	}
	killTracked(orchID)
	for _, id := range trackedIDs {
		killTracked(id)
	}
}

func (c *Controller) stopTeamwork(reason string) {
	c.stopTeamworkWatchdog()
	var orchID string
	var trackedIDs []string
	c.mu.Lock()
	if c.teamwork != nil {
		orchID = c.teamwork.snap.OrchestratorID
		c.teamwork.snap.Active = false
		c.teamwork.snap.Paused = false
		c.persistTeamworkLocked()
	}
	trackedIDs = c.snapshotTeamworkOrchIDsLocked()
	c.teamworkOrchIDs = nil
	if c.activeMode == "teamwork" {
		c.activeMode = ""
	}
	ui := c.lastUI
	c.mu.Unlock()

	if c.sess != nil {
		if mgr := subagents.ForSession(c.sess); mgr != nil {
			killTeamworkSubagentsSilent(mgr, orchID, trackedIDs, false)
		}
	}
	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil && reason != "" {
		ui.Notify("Teamwork stopped: "+reason, "info")
	}
}

// pauseTeamwork suspends an active /teamwork session without losing its task board, gate ledger,
// shared board notes, or worker git worktrees. While paused, no watchdog ticks or LLM turns run,
// so the user can restart their inference backend, switch models, or restart upi and later run
// /teamwork resume.
// µPi: pause/resume support for /teamwork.
func (c *Controller) pauseTeamwork(reason string) error {
	c.mu.Lock()
	if c.teamwork == nil || !c.teamwork.snap.Active {
		c.mu.Unlock()
		return errors.New("no active /teamwork session to pause")
	}
	c.mu.Unlock()

	c.stopTeamworkWatchdog()

	var orchID string
	var trackedIDs []string
	c.mu.Lock()
	if c.teamwork != nil {
		orchID = c.teamwork.snap.OrchestratorID
		c.teamwork.snap.Active = false
		c.teamwork.snap.Paused = true
		c.teamwork.snap.OrchestratorID = ""
		for i := range c.teamwork.snap.Tasks {
			if c.teamwork.snap.Tasks[i].Status == "in_progress" {
				c.teamwork.snap.Tasks[i].Status = "pending"
				c.teamwork.snap.Tasks[i].Assignee = ""
			}
		}
		c.persistTeamworkLocked()
	}
	trackedIDs = c.snapshotTeamworkOrchIDsLocked()
	if c.activeMode == "teamwork" {
		c.activeMode = ""
	}
	ui := c.lastUI
	c.mu.Unlock()

	if c.sess != nil {
		if mgr := subagents.ForSession(c.sess); mgr != nil {
			killTeamworkSubagentsSilent(mgr, orchID, trackedIDs, true)
		}
	}
	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil {
		msg := "Teamwork paused. Board, gates, notes, and worktrees preserved. Run /teamwork resume to continue."
		if reason != "" {
			msg = "Teamwork paused (" + reason + "). Board, gates, notes, and worktrees preserved. Run /teamwork resume to continue."
		}
		ui.Notify(msg, "info")
	}
	return nil
}

// resumeTeamwork resumes a paused or previously persisted /teamwork session by launching a fresh
// Orchestrator seeded with the saved objective, task board, gate ledger, and shared board notes.
// Works both in-session after /teamwork pause and after a cold restart/reload from team-board.json.
// µPi: pause/resume support for /teamwork.
func (c *Controller) resumeTeamwork(ctx context.Context) error {
	if c.sess == nil {
		return errors.New("teamwork requires an active session")
	}
	mgr := subagents.ForSession(c.sess)
	if mgr == nil {
		return errors.New("subagent hub is unavailable")
	}

	c.mu.Lock()
	if c.teamwork == nil {
		c.mu.Unlock()
		return errors.New("no paused or saved /teamwork board to resume")
	}
	if c.teamwork.snap.Active {
		c.mu.Unlock()
		return errors.New("teamwork is already active")
	}
	if c.teamwork.victoryConfirmed {
		c.mu.Unlock()
		return errors.New("teamwork already concluded (victory confirmed); start a new run with /teamwork <objective>")
	}
	objective := strings.TrimSpace(c.teamwork.snap.OriginalObjective)
	if objective == "" {
		objective = strings.TrimSpace(c.teamwork.snap.Objective)
	}
	if objective == "" {
		c.mu.Unlock()
		return errors.New("no paused or saved /teamwork objective to resume")
	}
	twPtr := c.teamwork
	orchID := twPtr.snap.OrchestratorID
	trackedIDs := c.snapshotTeamworkOrchIDsLocked()
	c.mu.Unlock()

	c.deactivateOtherModes("teamwork")
	c.ensureTeamworkChildToolsRegistered()
	c.stopTeamworkWatchdog()
	// Ensure no stale teamwork-owned Orchestrator subagents survive before launching the resumed Orchestrator,
	// without killing unrelated user subagents (even those with Type/Role == "orchestrator").
	// Preserve paused worker worktrees on resume.
	killTeamworkSubagentsSilent(mgr, orchID, trackedIDs, true)
	cfg := c.config().Teamwork

	c.mu.Lock()
	if c.disposed || ctx.Err() != nil || c.teamwork != twPtr || c.teamwork == nil || c.teamwork.victoryConfirmed {
		c.mu.Unlock()
		return errors.New("teamwork is no longer resumable")
	}
	c.activeMode = "teamwork"
	c.teamwork.snap.Active = true
	c.teamwork.snap.Paused = false
	c.teamwork.snap.Restarts = 0
	c.teamwork.snap.OrchestratorID = ""
	if c.teamwork.snap.HeartbeatSec <= 0 {
		c.teamwork.snap.HeartbeatSec = cfg.HeartbeatSec
	}
	if c.teamwork.snap.StallSec <= 0 {
		c.teamwork.snap.StallSec = cfg.StallSec
	}
	for i := range c.teamwork.snap.Tasks {
		if c.teamwork.snap.Tasks[i].Status == "in_progress" {
			c.teamwork.snap.Tasks[i].Status = "pending"
			c.teamwork.snap.Tasks[i].Assignee = ""
		}
	}
	c.teamwork.settleNudges = 0
	c.teamwork.idleNudgedAt = time.Time{}
	c.teamwork.lastProgress = time.Now()
	c.persistTeamworkLocked()
	boardPath := c.teamwork.snap.ArtifactPath
	runDir := c.teamworkRunDir()
	tasks := append([]coding.TeamTaskSnapshot(nil), c.teamwork.snap.Tasks...)
	boardNotes := append([]coding.BoardNote(nil), c.teamwork.snap.BoardNotes...)
	gates := c.teamwork.gates
	c.mu.Unlock()
	c.syncActiveWorkflowTools()

	orchPrompt := appendTournamentOrchestratorNote(buildTeamworkResumePrompt(objective, boardPath, runDir, tasks, boardNotes, gates, cfg), c.config())
	res, err := mgr.Invoke(ctx, subagents.InvokeSpec{
		TypeName: "orchestrator",
		Role:     "Team Orchestrator",
		Prompt:   orchPrompt,
	})
	if err != nil {
		c.mu.Lock()
		changed := false
		if c.teamwork == twPtr && c.teamwork.snap.Active {
			c.teamwork.snap.Active = false
			c.teamwork.snap.Paused = true
			c.persistTeamworkLocked()
			if c.activeMode == "teamwork" {
				c.activeMode = ""
			}
			changed = true
		}
		c.mu.Unlock()
		if changed {
			c.syncActiveWorkflowTools()
			c.notify()
		}
		return err
	}

	now := time.Now()
	c.mu.Lock()
	stillActive := !c.disposed && c.activeMode == "teamwork" && c.teamwork == twPtr && c.teamwork.snap.Active
	if stillActive {
		c.teamwork.snap.OrchestratorID = res.ID
		c.trackTeamworkOrchLocked(res.ID)
		c.teamwork.snap.LastHeartbeat = &now
		c.teamwork.lastProgress = now
		c.persistTeamworkLocked()
	}
	c.mu.Unlock()
	if !stillActive {
		_ = mgr.KillSilent(res.ID)
		return errors.New("teamwork is no longer active")
	}
	c.notify()

	c.startTeamworkWatchdog()
	return nil
}

func buildTeamworkResumePrompt(objective, boardPath, runDir string, tasks []coding.TeamTaskSnapshot, boardNotes []coding.BoardNote, gates *TeamworkGateLedger, cfg TeamworkConfig) string {
	var b strings.Builder
	b.WriteString(buildOrchestratorPrompt(objective, boardPath, runDir, "", tasks, cfg, true))
	b.WriteString("\n\nResumed session notes:\n- This /teamwork session was paused and resumed (possibly after a backend restart, model switch, or cold reload).\n- Do NOT redo tasks already marked \"done\" unless verification shows a regression. Inspect any preserved worktree branches or existing files on disk before dispatching workers.")
	if notesCtx := formatBoardNotesContext(boardNotes, 15); notesCtx != "" {
		b.WriteString("\n\nRecent Shared Board Notes:\n")
		b.WriteString(notesCtx)
	}
	if gates != nil && len(gates.Verdicts) > 0 {
		b.WriteString("\n\nRecorded Gate Verdicts:\n")
		b.WriteString(renderGateStatusMarkdown(gates))
	}
	return b.String()
}

func formatTeamTasks(tasks []coding.TeamTaskSnapshot) string {
	if len(tasks) == 0 {
		return "(no tasks yet)"
	}
	var b strings.Builder
	for _, t := range tasks {
		assignee := t.Assignee
		if assignee == "" {
			assignee = "unassigned"
		}
		deps := ""
		if len(t.DependsOn) > 0 {
			deps = " deps=[" + strings.Join(t.DependsOn, ",") + "]"
		}
		branch := ""
		if t.WorktreeBranch != "" {
			branch = " wt=" + t.WorktreeBranch
		}
		fmt.Fprintf(&b, "- [%s] %s (%s, role=%s, assignee=%s%s%s)\n", t.Status, t.ID, t.Title, t.Role, assignee, deps, branch)
	}
	return strings.TrimSpace(b.String())
}

// ─── Shared Task Board & Worktree Merge Tools ────────────────────────────────

func (c *Controller) makeTeamTaskCreateTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_task_create",
		Label:         "team_task_create",
		Description:   "Create one or more tasks on the shared /teamwork task board.",
		PromptSnippet: "Add tasks with optional dependencies to the shared /teamwork task board.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"tasks": {
					"type": "array",
					"minItems": 1,
					"items": {
						"type": "object",
						"properties": {
							"title": { "type": "string" },
							"description": { "type": "string" },
							"role": { "type": "string" },
							"depends_on": { "type": "array", "items": { "type": "string" } }
						},
						"required": ["title"]
					}
				}
			},
			"required": ["tasks"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Tasks []struct {
					Title       string   `json:"title"`
					Description string   `json:"description"`
					Role        string   `json:"role"`
					DependsOn   []string `json:"depends_on"`
				} `json:"tasks"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid team_task_create arguments: %w", err)
			}
			c.mu.Lock()
			if c.teamwork == nil {
				c.teamwork = &teamworkState{lastProgress: time.Now()}
			}
			created := make([]coding.TeamTaskSnapshot, 0, len(input.Tasks))
			for _, item := range input.Tasks {
				c.teamwork.nextTaskNum++
				t := coding.TeamTaskSnapshot{
					ID:          fmt.Sprintf("T%d", c.teamwork.nextTaskNum),
					Title:       strings.TrimSpace(item.Title),
					Description: strings.TrimSpace(item.Description),
					Status:      "pending",
					Role:        strings.TrimSpace(item.Role),
					DependsOn:   item.DependsOn,
				}
				c.teamwork.snap.Tasks = append(c.teamwork.snap.Tasks, t)
				created = append(created, t)
			}
			c.teamwork.lastProgress = time.Now()
			c.persistTeamworkLocked()
			c.mu.Unlock()
			c.notify()
			return textResult("Created tasks:\n"+marshalJSON(created), created), nil
		},
	}
}

func (c *Controller) makeTeamTaskUpdateTool(callerID string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_task_update",
		Label:         "team_task_update",
		Description:   "Update a task's status (pending|in_progress|review|done|blocked), assignee, worktree_branch, or notes on the shared /teamwork board.",
		PromptSnippet: "Update task status, assignee, or notes on the shared /teamwork board.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": { "type": "string" },
				"status": { "type": "string", "enum": ["pending", "in_progress", "review", "done", "blocked"] },
				"assignee": { "type": "string" },
				"worktree_branch": { "type": "string" },
				"notes": { "type": "string" }
			},
			"required": ["id"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				ID             string `json:"id"`
				Status         string `json:"status"`
				Assignee       string `json:"assignee"`
				WorktreeBranch string `json:"worktree_branch"`
				Notes          string `json:"notes"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid team_task_update arguments: %w", err)
			}
			c.mu.Lock()
			if c.teamwork == nil {
				c.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("no active teamwork board")
			}
			var updated *coding.TeamTaskSnapshot
			for i := range c.teamwork.snap.Tasks {
				if strings.EqualFold(c.teamwork.snap.Tasks[i].ID, strings.TrimSpace(input.ID)) {
					t := &c.teamwork.snap.Tasks[i]
					// µPi: guard against marking a task done while its dependencies are still unfinished.
					if input.Status == "done" && !depsSatisfied(c.teamwork.snap.Tasks, *t) {
						// Rebuild the unfinished list (same traversal as depsSatisfied) for the error message.
						var unfinished []string
						for _, depID := range t.DependsOn {
							for _, other := range c.teamwork.snap.Tasks {
								if strings.EqualFold(other.ID, strings.TrimSpace(depID)) && other.Status != "done" {
									unfinished = append(unfinished, fmt.Sprintf("%s (%s)", other.ID, other.Status))
								}
							}
						}
						c.mu.Unlock()
						return extension.AgentToolResult{}, fmt.Errorf("cannot mark task %s done while dependencies are unfinished: %s", t.ID, strings.Join(unfinished, ", "))
					}
					if input.Status != "" {
						t.Status = input.Status
					}
					if input.Assignee != "" {
						t.Assignee = input.Assignee
					} else if callerID != "" && t.Assignee == "" && input.Status == "in_progress" {
						t.Assignee = callerID
					}
					if input.WorktreeBranch != "" {
						t.WorktreeBranch = input.WorktreeBranch
					}
					if input.Notes != "" {
						t.Notes = input.Notes
					}
					cp := *t
					updated = &cp
					break
				}
			}
			if updated == nil {
				c.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("task %q not found", input.ID)
			}
			c.teamwork.lastProgress = time.Now()
			c.persistTeamworkLocked()
			c.mu.Unlock()
			c.notify()
			return textResult("Updated task:\n"+marshalJSON(updated), updated), nil
		},
	}
}

func (c *Controller) makeTeamTaskListTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_task_list",
		Label:         "team_task_list",
		Description:   "List all tasks on the shared /teamwork task board.",
		PromptSnippet: "Inspect tasks and dependencies on the shared /teamwork board.",
		Parameters:    json.RawMessage(`{"type":"object","properties":{}}`),
		ExecutionMode: "parallel",
		Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			c.mu.Lock()
			var tasks []coding.TeamTaskSnapshot
			if c.teamwork != nil {
				tasks = append([]coding.TeamTaskSnapshot(nil), c.teamwork.snap.Tasks...)
			}
			c.mu.Unlock()
			return textResult(formatTeamTasks(tasks)+"\n\n"+marshalJSON(tasks), map[string]any{"tasks": tasks}), nil
		},
	}
}

func (c *Controller) makeTeamMergeWorktreeTool(callerID string) extension.ToolDefinition {
	senderID := strings.TrimSpace(callerID)
	if senderID == "" {
		senderID = jobs.RootAgentID
	}
	return extension.ToolDefinition{
		Name:          "team_merge_worktree",
		Label:         "team_merge_worktree",
		Description:   "Verify and squash-merge an implementer subagent's isolated git worktree branch back into the main branch, then clean up the worktree. On merge conflict, preserves the worktree and prompts the user interactively (when UI is available).",
		PromptSnippet: "Verify and squash-merge a worker subagent's git worktree branch into main.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"subagent_id": { "type": "string", "description": "Subagent ID (e.g. sub2) owning the worktree." },
				"task_id": { "type": "string", "description": "Optional task board ID (e.g. T1) to mark done on clean merge or blocked on conflict." },
				"milestone": { "type": "string", "description": "Milestone ID (e.g. M1) whose passed 3-role gate authorizes skip_verify (required when skip_verify is true)." },
				"commit_message": { "type": "string", "description": "Commit message for the squash merge." },
				"skip_verify": { "type": "boolean", "description": "Skip running verifier subagent before merging (ONLY allowed with a non-empty milestone that has a unanimous passed 3-role gate in GATE_STATUS.md)." }
			},
			"required": ["subagent_id"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				SubagentID    string `json:"subagent_id"`
				TaskID        string `json:"task_id"`
				Milestone     string `json:"milestone"`
				CommitMessage string `json:"commit_message"`
				SkipVerify    bool   `json:"skip_verify"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid team_merge_worktree arguments: %w", err)
			}
			if c.sess == nil {
				return extension.AgentToolResult{}, errors.New("no active session")
			}
			mgr := subagents.ForSession(c.sess)
			if mgr == nil {
				return extension.AgentToolResult{}, errors.New("subagent manager unavailable")
			}
			wtPath, branch, ok := mgr.WorktreeInfo(input.SubagentID)
			if !ok {
				return extension.AgentToolResult{}, fmt.Errorf("subagent %q does not have an active worktree", input.SubagentID)
			}

			// µPi: guard against merging and completing a task while its dependencies are still unfinished.
			if strings.TrimSpace(input.TaskID) != "" {
				c.mu.Lock()
				depErr := c.checkTaskDepsForMergeLocked(input.TaskID)
				c.mu.Unlock()
				if depErr != nil {
					return extension.AgentToolResult{}, depErr
				}
			}

			// µPi: Option A — skip_verify=true requires an explicit non-empty milestone with a unanimous
			// passed 3-role gate (reviewer APPROVE + challenger APPROVE + auditor CLEAN) in GATE_STATUS.md.
			if input.SkipVerify {
				ms := strings.TrimSpace(input.Milestone)
				if ms == "" {
					c.updateTaskStatus(input.TaskID, "review", "Merge blocked: skip_verify requires a non-empty milestone")
					return textResult(
						"Merge blocked: skip_verify=true requires a non-empty milestone whose unanimous passed 3-role gate (reviewer APPROVE + challenger APPROVE + auditor CLEAN) is recorded via team_gate_record. Specify milestone or omit skip_verify so the merge verifier runs.",
						map[string]any{"verified": false, "reason": "missing_milestone"},
					), nil
				}
				c.mu.Lock()
				hasGate := c.teamwork != nil && c.teamwork.gates != nil && c.teamwork.gates.HasPassedGate(ms)
				c.mu.Unlock()
				if !hasGate {
					c.updateTaskStatus(input.TaskID, "review", fmt.Sprintf("Merge blocked: skip_verify requires a passed 3-role gate for milestone %s in GATE_STATUS.md", ms))
					return textResult(
						fmt.Sprintf("Merge blocked: skip_verify=true requires a unanimous passed 3-role gate for milestone %s (reviewer APPROVE + challenger APPROVE + auditor CLEAN) recorded via team_gate_record. Record the gate verdicts first or omit skip_verify so the merge verifier runs.", ms),
						map[string]any{"verified": false, "reason": "missing_passed_gate"},
					), nil
				}
			}

			// Capture active teamwork pointer so an unlocked verifier cannot merge after /teamwork stopped or changed.
			c.mu.Lock()
			twPtr := c.teamwork
			twActive := !c.disposed && twPtr != nil && twPtr.snap.Active
			c.mu.Unlock()

			// Optional verifier gate before merging (runs in worktree CWD and fails closed).
			if !input.SkipVerify {
				vres, vErr := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
					TypeName:     "verifier",
					Role:         "Merge Verifier",
					Prompt:       fmt.Sprintf("Verify changes in worktree %s (branch %s) before squash-merge into %s. Run relevant read-only checks/tests, then call the verdict tool with your decision and evidence.", wtPath, branch, c.sess.CWD()),
					CWD:          wtPath,
					SilentParent: true,
					OneShot:      true,
					Verdict:      true,
				})
				if vErr != nil {
					c.updateTaskStatus(input.TaskID, "review", "Verifier failed to run: "+truncateText(vErr.Error(), 180))
					return textResult("Merge blocked: verifier failed to execute: "+vErr.Error(), map[string]any{"verified": false, "verifierError": vErr.Error()}), nil
				}
				if !vres.Verdict.Passed() {
					c.updateTaskStatus(input.TaskID, "review", "Verifier rejected merge: "+truncateText(vres.VerdictExplanation(), 180))
					return textResult("Merge blocked by verifier:\n"+vres.VerdictExplanation(), map[string]any{"verified": false, "verdict": vres.Verdict}), nil
				}
				if twActive {
					c.mu.Lock()
					stillActive := !c.disposed && c.teamwork == twPtr && c.teamwork != nil && c.teamwork.snap.Active
					c.mu.Unlock()
					if !stillActive {
						return textResult("Merge aborted: /teamwork session changed or stopped while merge verifier was running.", map[string]any{"verified": true, "merged": false, "reason": "teamwork_changed"}), nil
					}
				}
			}

			if !c.config().Teamwork.AutoMergeEnabled() {
				mgr.PreserveWorktree(input.SubagentID, true)
				c.updateTaskStatus(input.TaskID, "review", "Verified; autoSquashMerge disabled (worktree preserved at "+wtPath+")")
				return textResult(fmt.Sprintf("Auto squash-merge is disabled by settings. Worktree preserved at %s (branch %s) for manual merge.", wtPath, branch), map[string]any{
					"verified":  true,
					"merged":    false,
					"preserved": true,
					"worktree":  wtPath,
					"branch":    branch,
				}), nil
			}

			res, err := subagents.SquashMergeWorktree(ctx, c.sess.CWD(), wtPath, branch, input.CommitMessage)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			if res.Conflict {
				mgr.PreserveWorktree(input.SubagentID, true)
				c.updateTaskStatus(input.TaskID, "blocked", "Merge conflict on "+branch+" (worktree preserved at "+wtPath+")")
				userDecision := "Worktree preserved for manual conflict resolution."
				if ui := c.uiContext(ctx); ui != nil {
					resp, askErr := askStructured(ctx, ui, extension.AskQuestionsRequest{
						Title: "Worktree Merge Conflict",
						Questions: []extension.AskQuestionItem{{
							ID:           "merge_conflict",
							Question:     fmt.Sprintf("Squash-merging %s caused a conflict. Worktree preserved at %s. How should /teamwork proceed?", branch, wtPath),
							AllowWriteIn: true,
							Options: []extension.AskQuestionOption{
								{Label: "Keep worktree for manual resolution", Recommended: true},
								{Label: "Ask implementer to rebase and retry"},
								{Label: "Discard worktree changes"},
							},
						}},
					})
					if askErr == nil && !resp.Cancelled && len(resp.Answers) > 0 {
						ans := resp.Answers[0]
						if ans.WriteIn != "" {
							userDecision = "User instruction: " + ans.WriteIn
						} else if len(ans.Selected) > 0 {
							userDecision = "User chose: " + ans.Selected[0]
							switch ans.Selected[0] {
							case "Discard worktree changes":
								subagents.RemoveWorktree(ctx, c.sess.CWD(), wtPath, branch)
								mgr.ClearWorktree(input.SubagentID)
							case "Ask implementer to rebase and retry":
								rebaseMsg := fmt.Sprintf("Squash-merge of branch %s into main conflicted:\n%s\nPlease rebase/resolve conflicts inside worktree %s, re-run verification, and report back when ready.", branch, truncateText(res.ConflictOutput, 1200), wtPath)
								if _, sendErr := mgr.SendMessage(senderID, input.SubagentID, rebaseMsg); sendErr != nil {
									userDecision += " (failed to notify implementer: " + sendErr.Error() + ")"
								} else {
									c.updateTaskStatus(input.TaskID, "in_progress", "Rebase requested on "+branch)
								}
							}
						}
					}
				}
				return textResult(fmt.Sprintf("Merge conflict on branch %s.\n%s\n%s", branch, res.ConflictOutput, userDecision), res), nil
			}

			mgr.ClearWorktree(input.SubagentID)
			if err := c.markTaskDoneIfDepsSatisfied(input.TaskID, "Squash-merged "+branch); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("squash-merged branch %s, but %w", branch, err)
			}
			return textResult(fmt.Sprintf("Squash-merged branch %s cleanly (changed=%v, cleanedUp=%v).", res.Branch, res.Changed, res.CleanedUp), res), nil
		},
	}
}

func unfinishedTaskDeps(tasks []coding.TeamTaskSnapshot, task coding.TeamTaskSnapshot) []string {
	var unfinished []string
	for _, depID := range task.DependsOn {
		for _, other := range tasks {
			if strings.EqualFold(other.ID, strings.TrimSpace(depID)) && other.Status != "done" {
				unfinished = append(unfinished, fmt.Sprintf("%s (%s)", other.ID, other.Status))
			}
		}
	}
	return unfinished
}

func (c *Controller) checkTaskDepsForMergeLocked(taskID string) error {
	tid := strings.TrimSpace(taskID)
	if tid == "" || c.teamwork == nil {
		return nil
	}
	for i := range c.teamwork.snap.Tasks {
		t := &c.teamwork.snap.Tasks[i]
		if strings.EqualFold(t.ID, tid) {
			if !depsSatisfied(c.teamwork.snap.Tasks, *t) {
				return fmt.Errorf("cannot mark task %s done while dependencies are unfinished: %s", t.ID, strings.Join(unfinishedTaskDeps(c.teamwork.snap.Tasks, *t), ", "))
			}
			return nil
		}
	}
	return nil
}

func (c *Controller) markTaskDoneIfDepsSatisfied(taskID, notes string) error {
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return nil
	}
	var depErr error
	c.mu.Lock()
	if c.teamwork != nil {
		for i := range c.teamwork.snap.Tasks {
			t := &c.teamwork.snap.Tasks[i]
			if strings.EqualFold(t.ID, tid) {
				if !depsSatisfied(c.teamwork.snap.Tasks, *t) {
					depErr = fmt.Errorf("cannot mark task %s done while dependencies are unfinished: %s", t.ID, strings.Join(unfinishedTaskDeps(c.teamwork.snap.Tasks, *t), ", "))
					t.Status = "review"
					t.Notes = notes + " (" + depErr.Error() + ")"
				} else {
					t.Status = "done"
					if notes != "" {
						t.Notes = notes
					}
				}
				c.teamwork.lastProgress = time.Now()
				c.persistTeamworkLocked()
				break
			}
		}
	}
	c.mu.Unlock()
	c.notify()
	return depErr
}

func (c *Controller) updateTaskStatus(taskID, status, notes string) {
	if strings.TrimSpace(taskID) == "" {
		return
	}
	c.mu.Lock()
	if c.teamwork != nil {
		for i := range c.teamwork.snap.Tasks {
			if strings.EqualFold(c.teamwork.snap.Tasks[i].ID, strings.TrimSpace(taskID)) {
				c.teamwork.snap.Tasks[i].Status = status
				if notes != "" {
					c.teamwork.snap.Tasks[i].Notes = notes
				}
				c.teamwork.lastProgress = time.Now()
				c.persistTeamworkLocked()
				break
			}
		}
	}
	c.mu.Unlock()
	c.notify()
}

func registerTeamworkCommand(pi extension.API) {
	pi.RegisterCommand("teamwork", extension.CommandOptions{
		Description: "3-tier multi-agent team orchestration: Sentinel -> Orchestrator -> Workers (/teamwork [objective|status|pause|resume|stop])",
		Group:       "Workflow",
		Handler: func(ctx context.Context, args string) error {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return err
			}
			ui := ctrl.uiContext(ctx)
			trimmed := strings.TrimSpace(args)
			skipInterview := false
			if len(trimmed) >= len("[skip-interview]") && strings.EqualFold(trimmed[:len("[skip-interview]")], "[skip-interview]") {
				skipInterview = true
				trimmed = strings.TrimSpace(trimmed[len("[skip-interview]"):])
			}
			switch strings.ToLower(trimmed) {
			case "stop", "off", "exit", "cancel":
				ctrl.stopTeamwork("Stopped by user")
				return nil
			case "pause":
				if err := ctrl.pauseTeamwork("Paused by user"); err != nil && ui != nil {
					ui.Notify("Cannot pause /teamwork: "+err.Error(), "warning")
				}
				return nil
			case "resume":
				if err := ctrl.resumeTeamwork(ctx); err != nil {
					if ui != nil {
						ui.Notify("Cannot resume /teamwork: "+err.Error(), "error")
					}
					return nil
				}
				snap := ctrl.Snapshot()
				orchID := ""
				obj := ""
				if snap.Teamwork != nil {
					orchID = snap.Teamwork.OrchestratorID
					obj = snap.Teamwork.OriginalObjective
					if obj == "" {
						obj = snap.Teamwork.Objective
					}
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Resumed /teamwork (Sentinel -> Orchestrator %s).", orchID), "info")
				}
				pi.SendUserMessage(fmt.Sprintf("Teamwork resumed for objective: %s\nFresh Orchestrator %s has been launched on the Hub with the saved task board, gate ledger, and shared board notes. Team tools (team_task_list, team_victory_audit, board_post, board_read) are active again. Acknowledge concisely and await Orchestrator reports over the Hub.", obj, orchID), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
				return nil
			case "status", "":
				snap := ctrl.Snapshot()
				if snap.Teamwork == nil || !snap.Teamwork.Active {
					if snap.Teamwork != nil && snap.Teamwork.Paused {
						doneCount := 0
						for _, t := range snap.Teamwork.Tasks {
							if t.Status == "done" {
								doneCount++
							}
						}
						if ui != nil {
							ui.Notify(fmt.Sprintf("Teamwork paused (tasks=%d, done=%d). Run /teamwork resume to continue.",
								len(snap.Teamwork.Tasks), doneCount), "info")
						}
						return nil
					}
					if ui != nil {
						ui.Notify("No active /teamwork team. Usage: /teamwork <objective|pause|resume|stop>", "info")
					}
					return nil
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Teamwork active (orchestrator=%s, tasks=%d, restarts=%d)",
						snap.Teamwork.OrchestratorID, len(snap.Teamwork.Tasks), snap.Teamwork.Restarts), "info")
				}
				return nil
			}
			if err := ctrl.startTeamwork(ctx, trimmed, nil, ""); err != nil {
				if ui != nil {
					ui.Notify("Failed to start /teamwork: "+err.Error(), "error")
				}
				return nil
			}
			if skipInterview {
				ctrl.mu.Lock()
				if ctrl.teamwork != nil {
					ctrl.teamwork.skipInterview = true
				}
				ctrl.mu.Unlock()
			}
			snap := ctrl.Snapshot()
			orchID := ""
			if snap.Teamwork != nil {
				orchID = snap.Teamwork.OrchestratorID
			}
			if ui != nil {
				ui.Notify(fmt.Sprintf("Started /teamwork (Sentinel -> Orchestrator %s).", orchID), "info")
			}
			skipNote := ""
			if skipInterview {
				skipNote = " ([skip-interview] active: do not ask clarifying questions)"
			}
			pi.SendUserMessage(fmt.Sprintf("Teamwork started for objective: %s%s\nOrchestrator %s has been launched on the Hub with the shared task board. Acknowledge to the user concisely and await Orchestrator reports over the Hub.", trimmed, skipNote, orchID), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
			return nil
		},
	})
}
