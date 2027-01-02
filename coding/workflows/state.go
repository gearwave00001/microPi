package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent/smt"
)

const workflowStatusKey = "micropi-workflow"

// Controller owns the live state of /grill-me, /plan, /goal, /deep, and /teamwork
// for one coding.Session and implements coding.WorkflowController.
type Controller struct {
	sess *coding.Session
	pi   extension.API

	mu                 sync.Mutex
	activeMode         string // "" | "grill" | "plan" | "sketchpad" | "formal-design" | "verify" | "goal" | "teamwork" | "swarm" | "hydra" | "autoresearch"
	grillTopic         string
	hydraTopic         string
	hydraPeers         int
	hydraFanOut        fanOutShape
	formalDesignPeers  int
	formalDesignFanOut fanOutShape
	sketchpadPeers     int
	sketchpadFast      bool
	sketchpadFanOut    fanOutShape
	formalDesignOrigin bool
	formalGraph        *FormalDesignGraph
	verify             *VerifyReport
	smtMgr             *smt.Manager
	z3DownloadDeclined bool

	// Vibecode autonomous orchestration state (`formal/Vibecode.lean`, ADR-0002).
	vibecodeMode               string // "off" | "suggest" | "auto" (session override)
	vibecodeModeSet            bool
	vibecodeIsSubagent         bool
	vibecodeLastInjectedMode   string
	vibecodeDispatchesThisTurn int
	vibecodeDispatchesSession  int
	vibecodeDeclinedThisTurn   bool
	vibecodeWorkflowLease      *vibecodeModelLease
	vibecodeCoordLease         *vibecodeModelLease
	vibecodeStartingWorkflow   bool

	plan     *coding.PlanSnapshot
	goal     *goalState
	teamwork *teamworkState
	// teamworkOrchIDs tracks orchestrator subagent IDs launched by /teamwork so stop/pause/resume
	// never kills unrelated user-invoked subagents by matching generic Type/Role strings.
	teamworkOrchIDs map[string]struct{}
	swarm           *swarmState
	steps           []coding.StepSnapshot
	// autoresearch holds the /autoresearch loop state (coding/workflows/autoresearch.go).
	autoresearch         *AutoresearchState
	autoresearchPlanning bool
	autoresearchPlanGoal string

	swarmTickMu               sync.Mutex
	teamworkToolsOnce         sync.Once
	updateStepsDisabledByMode bool
	lastUI                    extension.UIContext
	lastStatus                string
	subscribers               map[int]func(coding.WorkflowSnapshot)
	nextSubID                 int
	disposed                  bool
}

type goalState struct {
	snap              coding.GoalSnapshot
	startedAt         time.Time
	initialCost       float64
	initialTokens     int
	vibeBlockerNudges int
}

type teamworkState struct {
	snap             coding.TeamworkSnapshot
	gates            *TeamworkGateLedger
	skipInterview    bool
	victoryConfirmed bool
	nextTaskNum      int
	nextBoardNoteNum int
	lastProgress     time.Time
	idleNudgedAt     time.Time
	settleNudges     int
	watchdogStop     context.CancelFunc
	watchdogDone     chan struct{}
	lastWorkMsgID    string
}

var _ coding.WorkflowController = (*Controller)(nil)

func newController(sess *coding.Session, pi extension.API) *Controller {
	c := &Controller{
		sess:               sess,
		pi:                 pi,
		vibecodeIsSubagent: sess != nil && strings.TrimSpace(sess.HubAgentID()) != "",
		subscribers:        make(map[int]func(coding.WorkflowSnapshot)),
	}
	c.loadArtifacts()
	return c
}

func (c *Controller) config() Config {
	if c == nil || c.sess == nil || c.sess.Services() == nil {
		return DefaultConfig()
	}
	return LoadConfig(c.sess.Services().SettingsManager())
}

func (c *Controller) artifactDir() string {
	if c == nil || c.sess == nil {
		return ""
	}
	agentDir := coding.DefaultAgentDir()
	if svcs := c.sess.Services(); svcs != nil && svcs.AgentDir() != "" {
		agentDir = svcs.AgentDir()
	}
	id := c.sess.ID()
	if id == "" {
		id = "ephemeral"
	}
	return filepath.Join(agentDir, "artifacts", id)
}

func (c *Controller) artifactPath(name string) string {
	dir := c.artifactDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, name)
}

func writeAtomicFile(path string, data []byte) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func maxTaskNum(tasks []coding.TeamTaskSnapshot) int {
	maxN := len(tasks)
	for _, t := range tasks {
		id := strings.TrimSpace(t.ID)
		if len(id) > 1 && (id[0] == 'T' || id[0] == 't') {
			if n, err := strconv.Atoi(id[1:]); err == nil && n > maxN {
				maxN = n
			}
		}
	}
	return maxN
}

func (c *Controller) loadArtifacts() {
	dir := c.artifactDir()
	if dir == "" {
		return
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "plan.json")); err == nil {
		var p coding.PlanSnapshot
		if json.Unmarshal(raw, &p) == nil {
			p.ArtifactPath = filepath.Join(dir, "plan.md")
			c.plan = &p
			if p.Active || p.Executing {
				c.activeMode = "plan"
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "goal.json")); err == nil {
		var g coding.GoalSnapshot
		if json.Unmarshal(raw, &g) == nil {
			g.ArtifactPath = filepath.Join(dir, "goal.json")
			startedAt := time.Now()
			if g.StartedAt != nil && !g.StartedAt.IsZero() {
				startedAt = *g.StartedAt
			}
			goalReconciled := false
			if g.VerifierStatus == "running" {
				g.VerifierStatus = "failed"
				g.VerifierSummary = "interrupted: session restarted while verification was running"
				goalReconciled = true
			}
			c.goal = &goalState{
				snap:          g,
				startedAt:     startedAt,
				initialCost:   g.InitialCostUSD,
				initialTokens: g.InitialTokens,
			}
			if goalReconciled {
				c.persistGoalLocked()
			}
			if g.Active {
				c.activeMode = "goal"
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "team-board.json")); err == nil {
		var tw coding.TeamworkSnapshot
		if json.Unmarshal(raw, &tw) == nil {
			tw.ArtifactPath = filepath.Join(dir, "team-board.json")
			gates := &TeamworkGateLedger{}
			if gateRaw, gErr := os.ReadFile(filepath.Join(dir, "teamwork", "gates.json")); gErr == nil {
				_ = json.Unmarshal(gateRaw, gates)
			}
			twReconciled := false
			// Do not auto-restart orphaned watchdog loops on cold reload without user prompt.
			if tw.Active {
				tw.Active = false
				tw.Paused = true
				twReconciled = true
			}
			if tw.OrchestratorID != "" {
				tw.OrchestratorID = ""
				twReconciled = true
			}
			for i := range tw.Tasks {
				if tw.Tasks[i].Status == "in_progress" {
					tw.Tasks[i].Status = "pending"
					tw.Tasks[i].Assignee = ""
					twReconciled = true
				}
			}
			c.teamwork = &teamworkState{
				snap:             tw,
				gates:            gates,
				victoryConfirmed: tw.VictoryConfirmed,
				nextTaskNum:      maxTaskNum(tw.Tasks),
				lastProgress:     time.Now(),
			}
			if twReconciled {
				c.persistTeamworkLocked()
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "swarm", "board.json")); err == nil {
		var sb SwarmBoard
		if json.Unmarshal(raw, &sb) == nil {
			sb.ArtifactPath = filepath.Join(dir, "swarm", "SWARM_BOARD.md")
			// Do not auto-restart orphaned swarm schedulers on cold reload; keep board readable for /swarm status.
			wasActive := sb.Active
			sb.Active = false
			synthMD := ""
			if sb.SynthesisPath != "" {
				if data, readErr := os.ReadFile(sb.SynthesisPath); readErr == nil {
					synthMD = strings.TrimSpace(string(data))
				}
			}
			reconciled := reconcileInterruptedSwarmUnits(
				&sb,
				time.Now().UTC(),
				"interrupted: listener terminated or restarted before unit completed",
			)
			if wasActive {
				// No subagent peers survive a cold restart; drop stale open claims so they don't wedge resumed sessions.
				kept := make([]coding.BoardNote, 0, len(sb.BoardNotes))
				for _, n := range sb.BoardNotes {
					if strings.EqualFold(n.Kind, "claim") {
						continue
					}
					kept = append(kept, n)
				}
				sb.BoardNotes = kept
				reconciled = true
			}
			retiredPeers := make(map[string]smatRetiredPeer, len(sb.RetiredPeers))
			for _, rp := range sb.RetiredPeers {
				if rp.ID != "" {
					retiredPeers[rp.ID] = rp
				}
			}
			maxPeers := max(sb.MaxConcurrent, defaultSMATMaxActivePeers)
			c.swarm = &swarmState{
				board:             sb,
				synthesisMarkdown: synthMD,
				nextRetryAt:       make(map[string]time.Time),
				maxPeers:          maxPeers,
				activePeers:       make(map[string]smatPeerInfo),
				retiredPeers:      retiredPeers,
			}
			if reconciled {
				c.persistSwarmLocked()
			}
		}
	}
	// µPi: /autoresearch resumes on restart: the loop is settle-hook-driven (no
	// orphaned background scheduler like swarm's), so a persisted open session
	// re-enters the mode. Baseline and run ledger replay verbatim (single-writer
	// rule, AR-BASELINE-STABLE); pendingInput is not persisted.
	if st, ok := readAutoresearchBoard(filepath.Join(dir, "autoresearch")); ok {
		// µPi M1 (B2 gate): only adopt the autoresearch mode when no other mode
		// is active; a tampered or stale board.json must not hijack a plan/goal
		// activeMode. The refusal path must leave a CONSISTENT state: the record
		// is still loaded for /autoresearch status, but SessionOpened is
		// normalized to false so the tool guards, the active-mode tool list and
		// startAutoresearch (which would otherwise claim "already active") all
		// agree the mode is off.
		if st.SessionOpened && c.activeMode == "" {
			c.activeMode = "autoresearch"
		} else {
			st.SessionOpened = false
		}
		c.autoresearch = st
	}
	c.loadFormalGraphFromDiskLocked(dir)
	c.loadVerifyFromDiskLocked(dir)
}

// µPi: sync external edits made to plan.md on disk (e.g. during /grill-me) before persisting
// so re-entering, refining, exiting, or approving /plan never rolls back plan.md to a stale in-memory snapshot.
func (c *Controller) syncPlanFromDiskLocked() {
	if c.plan == nil {
		return
	}
	mdPath := c.artifactPath("plan.md")
	if mdPath == "" {
		return
	}
	if raw, err := os.ReadFile(mdPath); err == nil {
		diskMD := strings.TrimSpace(string(raw))
		if diskMD != "" && diskMD != strings.TrimSpace(c.plan.Markdown) {
			c.plan.Markdown = string(raw)
		}
	}
}

func (c *Controller) persistPlanLocked() {
	if c.plan == nil {
		return
	}
	mdPath := c.artifactPath("plan.md")
	jsonPath := c.artifactPath("plan.json")
	c.plan.ArtifactPath = mdPath
	if c.plan.Markdown != "" {
		_ = writeAtomicFile(mdPath, []byte(c.plan.Markdown))
	}
	if raw, err := json.MarshalIndent(c.plan, "", "  "); err == nil {
		_ = writeAtomicFile(jsonPath, raw)
	}
}

func (c *Controller) persistGoalLocked() {
	if c.goal == nil {
		return
	}
	path := c.artifactPath("goal.json")
	c.goal.snap.ArtifactPath = path
	if raw, err := json.MarshalIndent(c.goal.snap, "", "  "); err == nil {
		_ = writeAtomicFile(path, raw)
	}
}

func (c *Controller) persistTeamworkLocked() {
	if c.teamwork == nil {
		return
	}
	path := c.artifactPath("team-board.json")
	c.teamwork.snap.ArtifactPath = path
	if raw, err := json.MarshalIndent(c.teamwork.snap, "", "  "); err == nil {
		_ = writeAtomicFile(path, raw)
	}
}

func isRealUI(ui extension.UIContext) bool {
	return ui != nil && ui != extension.NoopUIContext
}

func (c *Controller) rememberUI(ui extension.UIContext) {
	if !isRealUI(ui) {
		return
	}
	c.mu.Lock()
	c.lastUI = ui
	c.mu.Unlock()
}

func (c *Controller) uiContext(ctx context.Context) extension.UIContext {
	if extCtx := extension.FromContext(ctx); extCtx != nil {
		if has, err := extCtx.HasUI(); err == nil && has {
			if ui, err := extCtx.UI(); err == nil && isRealUI(ui) {
				c.rememberUI(ui)
				return ui
			}
		}
	}
	if tc := extension.ToolContextFromContext(ctx); tc != nil {
		if has, err := tc.HasUI(); err == nil && has {
			if ui, err := tc.UI(); err == nil && isRealUI(ui) {
				c.rememberUI(ui)
				return ui
			}
		}
	}
	if cc := extension.CommandContextFromContext(ctx); cc != nil {
		if has, err := cc.HasUI(); err == nil && has {
			if ui, err := cc.UI(); err == nil && isRealUI(ui) {
				c.rememberUI(ui)
				return ui
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastUI
}

func (c *Controller) hasUI(ctx context.Context) bool {
	if extCtx := extension.FromContext(ctx); extCtx != nil {
		if ok, err := extCtx.HasUI(); err == nil && ok {
			return true
		}
	}
	if tc := extension.ToolContextFromContext(ctx); tc != nil {
		if ok, err := tc.HasUI(); err == nil && ok {
			return true
		}
	}
	if cc := extension.CommandContextFromContext(ctx); cc != nil {
		if ok, err := cc.HasUI(); err == nil && ok {
			return true
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return isRealUI(c.lastUI)
}

// deactivateOtherModes cleanly stops any active workflow other than keepMode so switching
// workflows never leaves stale watchdogs, orchestrators, or conflicting mode flags running.
func (c *Controller) deactivateOtherModes(keepMode string) {
	c.mu.Lock()
	prev := c.activeMode
	if keepMode != "autoresearch" {
		c.autoresearchPlanning = false
		c.autoresearchPlanGoal = ""
	}
	c.mu.Unlock()
	if prev == "" || prev == keepMode {
		return
	}
	switch prev {
	case "grill":
		c.stopGrill()
	case "plan":
		c.exitPlan()
	case "sketchpad":
		c.exitSketchpad()
	case "formal-design":
		c.exitFormalDesign()
	case "verify":
		c.stopVerify("")
	case "goal":
		c.stopGoal("")
	case "teamwork":
		c.stopTeamwork("")
	case "swarm":
		c.stopSwarm("")
	case "hydra":
		c.stopHydra()
	case "autoresearch":
		c.stopAutoresearch("")
	}
}

func modeDisablesUpdateSteps(mode string) bool {
	switch mode {
	case "plan", "sketchpad", "formal-design", "verify", "goal", "teamwork", "swarm", "autoresearch":
		return true
	default:
		return false
	}
}

var modeGatedWorkflowTools = []string{"plan_update", "spec_graph", "smt_check", "formal_clarify", "formal_discuss", "formal_roundtrip", "verify_roundtrip", "goal_update", "goal_complete", "team_task_list", "team_victory_audit", "swarm_dispatch", "swarm_status", "swarm_collect", "board_post", "board_read", "board_search", "board_edit", "board_delete", "bash_chain", "init_experiment", "run_experiment", "log_experiment", "escalate", "update_notes", "tournament_solve", "vibecode_dispatch", "team_recruit", "team_wake", "team_peers"}

// syncActiveWorkflowTools enables only the workflow tools needed for the currently active mode.
func (c *Controller) syncActiveWorkflowTools() {
	if c == nil || c.pi == nil {
		return
	}
	c.mu.Lock()
	mode := c.activeMode
	vibeMode := c.effectiveVibecodeModeLocked()
	isSub := c.vibecodeIsSubagent
	restoreSteps := c.updateStepsDisabledByMode
	var expiredLease *vibecodeModelLease
	if mode == "" && !c.vibecodeStartingWorkflow && c.vibecodeWorkflowLease != nil {
		expiredLease = c.vibecodeWorkflowLease
		c.vibecodeWorkflowLease = nil
	}
	c.mu.Unlock()
	if expiredLease != nil {
		c.releaseModelLease(expiredLease)
	}

	want := map[string]bool{}
	if c.config().Tournament.Enabled && (mode == "" || mode == "goal" || mode == "swarm") {
		want["tournament_solve"] = true
	}
	if vibeMode != "off" && !isSub {
		want["vibecode_dispatch"] = true
	}
	switch mode {
	case "plan", "sketchpad":
		want["plan_update"] = true
	case "formal-design":
		// µPi: formal-design tools are injected ONLY while /formal-design is active.
		want["plan_update"] = true
		want["spec_graph"] = true
		want["smt_check"] = true
		want["formal_clarify"] = true
		want["formal_discuss"] = true
		want["formal_roundtrip"] = true
	case "verify":
		// µPi: roundtrip verification tools are injected ONLY while /verify is active.
		want["verify_roundtrip"] = true
		want["spec_graph"] = true
		want["smt_check"] = true
	case "goal":
		want["goal_update"] = true
		want["goal_complete"] = true
		want["bash_chain"] = true
	case "teamwork":
		want["team_task_list"] = true
		want["team_victory_audit"] = true
		want["board_post"] = true
		want["board_read"] = true
		want["board_search"] = true
		want["board_edit"] = true
		want["board_delete"] = true
	case "swarm":
		want["swarm_dispatch"] = true
		want["swarm_status"] = true
		want["swarm_collect"] = true
		want["team_recruit"] = true
		want["team_wake"] = true
		want["team_peers"] = true
		want["board_post"] = true
		want["board_read"] = true
		want["board_search"] = true
		want["board_edit"] = true
		want["board_delete"] = true
		want["bash_chain"] = true
	case "autoresearch":
		// Autoresearch experiment tools are active only while the mode is on
		// (OMP init/run/log/update_notes mirror, B2).
		want["init_experiment"] = true
		want["run_experiment"] = true
		want["log_experiment"] = true
		want["escalate"] = true
		want["update_notes"] = true
	}

	shouldDisableSteps := modeDisablesUpdateSteps(mode)
	current := c.pi.GetActiveTools()
	next := make([]string, 0, len(current)+len(want)+1)
	present := make(map[string]bool, len(current))
	disabledSteps := false
	for _, name := range current {
		if name == "update_steps" && shouldDisableSteps {
			// Deactivate generic update_steps while a workflow mode with its own progress tool is active.
			disabledSteps = true
			continue
		}
		if slices.Contains(modeGatedWorkflowTools, name) {
			if !want[name] {
				continue
			}
		}
		if !present[name] {
			present[name] = true
			next = append(next, name)
		}
	}
	if shouldDisableSteps && disabledSteps {
		c.mu.Lock()
		c.updateStepsDisabledByMode = true
		c.mu.Unlock()
	} else if !shouldDisableSteps && restoreSteps {
		if !present["update_steps"] {
			present["update_steps"] = true
			next = append(next, "update_steps")
		}
		c.mu.Lock()
		c.updateStepsDisabledByMode = false
		c.mu.Unlock()
	}
	for _, name := range modeGatedWorkflowTools {
		if want[name] && !present[name] {
			next = append(next, name)
		}
	}
	if !slices.Equal(current, next) {
		c.pi.SetActiveTools(next)
	}
}

// Snapshot returns a deep copy of the session's current workflow state.
func (c *Controller) Snapshot() coding.WorkflowSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked()
}

func (c *Controller) snapshotLocked() coding.WorkflowSnapshot {
	snap := coding.WorkflowSnapshot{
		ActiveMode: c.activeMode,
		GrillTopic: c.grillTopic,
		HydraTopic: c.hydraTopic,
		HydraPeers: c.hydraPeers,
		Steps:      slices.Clone(c.steps),
	}
	if c.plan != nil {
		cp := *c.plan
		cp.Steps = slices.Clone(c.plan.Steps)
		snap.Plan = &cp
	}
	if c.goal != nil {
		cg := c.goal.snap
		if cg.Active && !c.goal.startedAt.IsZero() {
			cg.ElapsedSec = int(time.Since(c.goal.startedAt).Seconds())
		}
		if cg.StartedAt != nil {
			ts := *cg.StartedAt
			cg.StartedAt = &ts
		}
		cg.VerifyCommands = slices.Clone(c.goal.snap.VerifyCommands)
		cg.Criteria = slices.Clone(c.goal.snap.Criteria)
		snap.Goal = &cg
	}
	if c.teamwork != nil {
		ct := c.teamwork.snap
		ct.Tasks = make([]coding.TeamTaskSnapshot, len(c.teamwork.snap.Tasks))
		for i, t := range c.teamwork.snap.Tasks {
			t.DependsOn = slices.Clone(t.DependsOn)
			ct.Tasks[i] = t
		}
		ct.BoardNotes = slices.Clone(c.teamwork.snap.BoardNotes)
		if c.teamwork.snap.LastHeartbeat != nil {
			ts := *c.teamwork.snap.LastHeartbeat
			ct.LastHeartbeat = &ts
		}
		snap.Teamwork = &ct
	}
	if c.swarm != nil {
		b := c.swarm.board
		units := make([]coding.SwarmUnitSnapshot, len(b.Units))
		for i, u := range b.Units {
			su := coding.SwarmUnitSnapshot{
				ID:             u.ID,
				Title:          u.Title,
				TypeName:       u.TypeName,
				Workspace:      u.Workspace,
				Model:          u.Model,
				Status:         u.Status,
				WorkerID:       u.WorkerID,
				WorktreeBranch: u.WorktreeBranch,
				ResultPath:     u.ResultPath,
				Summary:        u.Summary,
				Error:          u.Error,
				Retries:        u.Retries,
			}
			if u.StartedAt != nil {
				ts := *u.StartedAt
				su.StartedAt = &ts
			}
			if u.CompletedAt != nil {
				ts := *u.CompletedAt
				su.CompletedAt = &ts
			}
			units[i] = su
		}
		snap.Swarm = &coding.SwarmSnapshot{
			Active:            b.Active,
			Paused:            b.Paused,
			OriginalObjective: b.OriginalObjective,
			Objective:         b.Objective,
			MaxConcurrent:     b.MaxConcurrent,
			MaxRetries:        b.MaxRetries,
			ArtifactPath:      b.ArtifactPath,
			SynthesisPath:     b.SynthesisPath,
			SynthesisMarkdown: c.swarm.synthesisMarkdown,
			Units:             units,
			BoardNotes:        slices.Clone(b.BoardNotes),
		}
	}
	return snap
}

// Subscribe listens for live workflow state updates.
func (c *Controller) Subscribe(fn func(coding.WorkflowSnapshot)) func() {
	if c == nil || fn == nil {
		return func() {}
	}
	c.mu.Lock()
	id := c.nextSubID
	c.nextSubID++
	c.subscribers[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.subscribers, id)
		c.mu.Unlock()
	}
}

func (c *Controller) notify() {
	c.mu.Lock()
	snap := c.snapshotLocked()
	ui := c.lastUI
	label := formatStatusPill(snap)
	statusChanged := ui != nil && label != c.lastStatus
	if statusChanged {
		c.lastStatus = label
	}
	subs := make([]func(coding.WorkflowSnapshot), 0, len(c.subscribers))
	for _, fn := range c.subscribers {
		subs = append(subs, fn)
	}
	c.mu.Unlock()

	if statusChanged {
		if label == "" {
			if clearer, ok := ui.(extension.StatusClearer); ok {
				clearer.ClearStatus(workflowStatusKey)
			} else {
				ui.SetStatus(workflowStatusKey, "")
			}
		} else {
			ui.SetStatus(workflowStatusKey, label)
		}
	}
	for _, fn := range subs {
		fn(snap)
	}
}

func formatStatusPill(s coding.WorkflowSnapshot) string {
	var parts []string
	switch s.ActiveMode {
	case "grill":
		parts = append(parts, "grill-me")
	case "plan":
		switch {
		case s.Plan != nil && s.Plan.Executing:
			done := 0
			for _, st := range s.Plan.Steps {
				if st.Completed {
					done++
				}
			}
			parts = append(parts, fmt.Sprintf("plan %d/%d", done, len(s.Plan.Steps)))
		case s.Plan != nil && s.Plan.AwaitApprove:
			parts = append(parts, "plan (awaiting approval)")
		default:
			parts = append(parts, "plan (read-only)")
		}
	case "sketchpad":
		switch {
		case s.Plan != nil && s.Plan.Executing:
			done := 0
			for _, st := range s.Plan.Steps {
				if st.Completed {
					done++
				}
			}
			parts = append(parts, fmt.Sprintf("sketchpad %d/%d", done, len(s.Plan.Steps)))
		case s.Plan != nil && s.Plan.AwaitApprove:
			parts = append(parts, "sketchpad (awaiting approval)")
		default:
			parts = append(parts, "sketchpad (read-only)")
		}
	case "formal-design":
		switch {
		case s.Plan != nil && s.Plan.Executing:
			done := 0
			for _, st := range s.Plan.Steps {
				if st.Completed {
					done++
				}
			}
			parts = append(parts, fmt.Sprintf("formal-design %d/%d", done, len(s.Plan.Steps)))
		case s.Plan != nil && s.Plan.AwaitApprove:
			parts = append(parts, "formal-design (awaiting approval)")
		default:
			parts = append(parts, "formal-design (read-only)")
		}
	case "verify":
		parts = append(parts, "verify (roundtrip)")
	case "goal":
		if s.Goal != nil {
			parts = append(parts, "goal "+strings.TrimPrefix(formatGoalRound(s.Goal.Round, s.Goal.MaxRounds), "Round "))
		} else {
			parts = append(parts, "goal")
		}
	case "teamwork":
		if s.Teamwork != nil {
			done := 0
			for _, t := range s.Teamwork.Tasks {
				if t.Status == "done" {
					done++
				}
			}
			parts = append(parts, fmt.Sprintf("teamwork %d/%d", done, len(s.Teamwork.Tasks)))
		} else {
			parts = append(parts, "teamwork")
		}
	case "swarm":
		if s.Swarm != nil && len(s.Swarm.Units) > 0 {
			done := 0
			for _, u := range s.Swarm.Units {
				if u.Status == "done" {
					done++
				}
			}
			parts = append(parts, fmt.Sprintf("swarm %d/%d", done, len(s.Swarm.Units)))
		} else {
			parts = append(parts, "swarm")
		}
	case "hydra":
		if s.HydraPeers > 0 {
			parts = append(parts, fmt.Sprintf("hydra (%d peers)", s.HydraPeers))
		} else {
			parts = append(parts, "hydra")
		}
	case "autoresearch":
		parts = append(parts, "autoresearch")
	}
	if len(s.Steps) > 0 && s.ActiveMode == "" {
		done := 0
		for _, st := range s.Steps {
			if st.Status == "done" || st.Status == "skipped" {
				done++
			}
		}
		parts = append(parts, fmt.Sprintf("steps %d/%d", done, len(s.Steps)))
	}
	return strings.Join(parts, " | ")
}

// Action dispatches structured UI workflow controls (e.g. from Desktop Workflow tab or Composer chips).
func (c *Controller) Action(ctx context.Context, action string, payload map[string]any) (coding.WorkflowSnapshot, error) {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "plan_approve":
		if err := c.approvePlan(ctx, "execute"); err != nil {
			return c.Snapshot(), err
		}
	case "plan_execute_goal":
		if err := c.approvePlan(ctx, "goal"); err != nil {
			return c.Snapshot(), err
		}
	case "plan_execute_teamwork":
		if err := c.approvePlan(ctx, "teamwork"); err != nil {
			return c.Snapshot(), err
		}
	case "plan_execute_swarm":
		if err := c.approvePlan(ctx, "swarm"); err != nil {
			return c.Snapshot(), err
		}
	case "plan_refine":
		feedback := ""
		if payload != nil {
			if s, ok := payload["feedback"].(string); ok {
				feedback = strings.TrimSpace(s)
			}
		}
		c.refinePlan(feedback)
	case "plan_exit":
		c.exitPlan()
	case "goal_stop":
		c.stopGoal("Stopped by user")
	case "teamwork_stop":
		c.stopTeamwork("Stopped by user")
	case "teamwork_pause":
		if err := c.pauseTeamwork("Paused by user"); err != nil {
			return c.Snapshot(), err
		}
	case "teamwork_resume":
		if err := c.resumeTeamwork(ctx); err != nil {
			return c.Snapshot(), err
		}
	case "teamwork_nudge":
		msg := ""
		if payload != nil {
			if s, ok := payload["message"].(string); ok {
				msg = strings.TrimSpace(s)
			}
		}
		if err := c.nudgeTeamworkOrchestrator(msg); err != nil {
			return c.Snapshot(), err
		}
	case "board_post":
		kind, topic, body := "user", "Direction", ""
		if payload != nil {
			if s, ok := payload["kind"].(string); ok && strings.TrimSpace(s) != "" {
				kind = s
			}
			if s, ok := payload["topic"].(string); ok && strings.TrimSpace(s) != "" {
				topic = s
			}
			if s, ok := payload["body"].(string); ok {
				body = s
			}
		}
		if _, err := c.postBoardNote(kind, topic, body, "user"); err != nil {
			return c.Snapshot(), err
		}
	case "swarm_start":
		objective := ""
		if payload != nil {
			if s, ok := payload["objective"].(string); ok {
				objective = strings.TrimSpace(s)
			}
		}
		if objective == "" {
			return c.Snapshot(), errors.New("swarm objective must not be empty")
		}
		c.startSwarm(objective)
		if c.pi != nil {
			c.pi.SendUserMessage(fmt.Sprintf("Start /swarm for: %s", objective), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
		}
	case "swarm_retry_failed":
		unitID := ""
		if payload != nil {
			if s, ok := payload["unitId"].(string); ok {
				unitID = strings.TrimSpace(s)
			}
		}
		c.retrySwarmUnits(unitID)
	case "swarm_stop":
		c.stopSwarm("Stopped by user")
	case "swarm_pause":
		if err := c.pauseSwarm("Paused by user"); err != nil {
			return c.Snapshot(), err
		}
	case "swarm_resume":
		if err := c.resumeSwarm(); err != nil {
			return c.Snapshot(), err
		}
	case "grill_stop":
		c.stopGrill()
	case "hydra_stop":
		c.stopHydra()
	default:
		return c.Snapshot(), fmt.Errorf("unknown workflow action %q", action)
	}
	return c.Snapshot(), nil
}

// Dispose stops background goroutines (e.g. teamwork watchdog, swarm scheduler) on session shutdown.
func (c *Controller) Dispose() {
	c.mu.Lock()
	if c.disposed {
		c.mu.Unlock()
		return
	}
	c.disposed = true
	var stop, swarmStop context.CancelFunc
	var done, swarmDone chan struct{}
	if c.teamwork != nil {
		stop = c.teamwork.watchdogStop
		done = c.teamwork.watchdogDone
		c.teamwork.watchdogStop = nil
	}
	var swarmWasActive bool
	if c.swarm != nil {
		swarmWasActive = c.swarm.board.Active
		swarmStop = c.swarm.schedStop
		swarmDone = c.swarm.schedDone
		c.swarm.schedStop = nil
		c.swarm.board.Active = false
	}
	wfLease := c.vibecodeWorkflowLease
	coordLease := c.vibecodeCoordLease
	c.vibecodeWorkflowLease = nil
	c.vibecodeCoordLease = nil
	sess := c.sess
	c.mu.Unlock()

	if wfLease != nil {
		c.releaseModelLease(wfLease)
	}
	if coordLease != nil {
		c.releaseModelLease(coordLease)
	}

	if stop != nil {
		stop()
	}
	if swarmStop != nil {
		swarmStop()
	}
	for _, ch := range []chan struct{}{done, swarmDone} {
		if ch != nil {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
			}
		}
	}

	// Reconcile and persist orphaned workflow states after background loops have drained.
	c.mu.Lock()
	if c.goal != nil && c.goal.snap.VerifierStatus == "running" {
		c.goal.snap.VerifierStatus = "failed"
		c.goal.snap.VerifierSummary = "interrupted: session disposed while verification was running"
		c.persistGoalLocked()
	}
	if c.teamwork != nil {
		twChanged := false
		if c.teamwork.snap.Active {
			c.teamwork.snap.Active = false
			c.teamwork.snap.Paused = true
			twChanged = true
		}
		if c.teamwork.snap.OrchestratorID != "" {
			c.teamwork.snap.OrchestratorID = ""
			twChanged = true
		}
		if c.teamwork.victoryConfirmed && !c.teamwork.snap.VictoryConfirmed {
			c.teamwork.snap.VictoryConfirmed = true
			twChanged = true
		}
		for i := range c.teamwork.snap.Tasks {
			if c.teamwork.snap.Tasks[i].Status == "in_progress" {
				c.teamwork.snap.Tasks[i].Status = "pending"
				c.teamwork.snap.Tasks[i].Assignee = ""
				twChanged = true
			}
		}
		if twChanged {
			c.persistTeamworkLocked()
		}
	}
	c.teamworkOrchIDs = nil
	if c.swarm != nil {
		c.swarm.board.Active = false
		if len(c.swarm.activePeers) > 0 {
			activePeerIDs := make([]string, 0, len(c.swarm.activePeers))
			for id := range c.swarm.activePeers {
				activePeerIDs = append(activePeerIDs, id)
			}
			c.releaseBoardClaimsByAuthorLocked(activePeerIDs...)
			c.swarm.activePeers = make(map[string]smatPeerInfo)
		}
		if reconcileInterruptedSwarmUnits(
			&c.swarm.board,
			time.Now().UTC(),
			"interrupted: session disposed before unit completed",
		) || swarmStop != nil || swarmWasActive {
			c.persistSwarmLocked()
		}
	}
	c.mu.Unlock()

	if sess != nil {
		ctrlMu.Lock()
		if controllers[sess] == c {
			delete(controllers, sess)
		}
		ctrlMu.Unlock()
	}
}

func textResult(text string, details any) extension.AgentToolResult {
	return extension.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}},
		Details: details,
	}
}

func marshalJSON(v any) string {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// controllerRegistry attaches one Controller per *coding.Session so tools, commands, and hooks share state cleanly.
var (
	ctrlMu      sync.Mutex
	controllers = map[*coding.Session]*Controller{}
)

func forSession(sess *coding.Session, pi extension.API) *Controller {
	if sess == nil {
		return nil
	}
	ctrlMu.Lock()
	defer ctrlMu.Unlock()
	if c, ok := controllers[sess]; ok {
		return c
	}
	c := newController(sess, pi)
	controllers[sess] = c
	sess.SetWorkflowController(c)
	return c
}

func releaseSession(sess *coding.Session) {
	if sess == nil {
		return
	}
	ctrlMu.Lock()
	c := controllers[sess]
	delete(controllers, sess)
	ctrlMu.Unlock()
	if c != nil {
		c.Dispose()
	}
}

func controllerFromCtx(ctx context.Context, pi extension.API) (*Controller, error) {
	sess := coding.SessionFromContext(ctx)
	if sess == nil {
		return nil, errors.New("workflows require an active coding.Session")
	}
	return forSession(sess, pi), nil
}

// reconcileInterruptedSwarmUnits resets any units left in "running" state back to "pending"
// with stale worker/worktree handles cleared so orphaned swarm boards never report dead workers
// as running forever and remain cleanly resumable via /swarm resume.
func reconcileInterruptedSwarmUnits(sb *SwarmBoard, _ time.Time, reason string) bool {
	if sb == nil {
		return false
	}
	changed := false
	for i := range sb.Units {
		if sb.Units[i].Status == "running" {
			sb.Units[i].Status = "pending"
			sb.Units[i].WorkerID = ""
			sb.Units[i].WorktreeBranch = ""
			sb.Units[i].WorktreePath = ""
			sb.Units[i].StartedAt = nil
			sb.Units[i].CompletedAt = nil
			sb.Units[i].Error = reason
			changed = true
		}
	}
	return changed
}
