package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// µPi: clean-room /swarm workflow — flat, bounded-concurrency Fan-Out / Fan-In parallel worker pool.
// Unlike hierarchical gated /teamwork, /swarm splits broad independent tasks into N work units,
// fans out concurrently up to MaxConcurrent with automatic wave queueing and retry, persists per-unit
// results to disk, and aggregates them via swarm_collect for a final synthesis pass.

const (
	swarmPrompt = `[WORKFLOW: /swarm — SELF-MANAGING AGENT TEAM (SMAT, arXiv:2612.34628v1)]
You are launching a Self-Managing Agent Team (/swarm) where organizing belongs to the whole team:
1. Every peer (including you and every worker you dispatch or recruit) holds equal authority over team structure and shared context:
   - Team structure: team_recruit(role, handoff, fork?, workspace?, model?) to dynamically recruit equal peers (forked or fresh), wait when blocked on a peer, team_wake(peer_id, message) to wake waiting peers with intact context, team_retire(summary) when a peer finishes its slice (releasing its open claims), and team_peers to inspect the roster.
   - Curated shared board: board_post (use kind: "claim" before editing shared modules), board_search (pull only relevant notes), board_edit (revise any note in place even after its author retires), and board_delete (remove stale/duplicate entries).
2. For an initial parallel wave of independent units, you may still batch-dispatch via swarm_dispatch (or start small and let peers dynamically team_recruit as work unfolds). Do NOT poll swarm_status in a loop.
3. Once all work is complete and verified, call swarm_collect with your synthesis (which runs an independent RETRACE Swarm Auditor before concluding the swarm).
4. Work autonomously until every requirement of the immutable Original Objective is complete and verified with concrete evidence; never weaken, skip, or game tests or acceptance criteria.`

	swarmInvokeRetryBackoff = time.Second
)

// SwarmUnit tracks one independent work unit in a /swarm run.
type SwarmUnit struct {
	ID             string     `json:"id"`
	Title          string     `json:"title"`
	Prompt         string     `json:"prompt"`
	TypeName       string     `json:"typeName"`
	Workspace      string     `json:"workspace,omitempty"` // "inherit" | "worktree"
	Model          string     `json:"model,omitempty"`
	Status         string     `json:"status"` // "pending" | "running" | "done" | "failed"
	WorkerID       string     `json:"workerId,omitempty"`
	WorktreePath   string     `json:"worktreePath,omitempty"`
	WorktreeBranch string     `json:"worktreeBranch,omitempty"`
	ResultPath     string     `json:"resultPath,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	Error          string     `json:"error,omitempty"`
	Retries        int        `json:"retries,omitempty"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	CompletedAt    *time.Time `json:"completedAt,omitempty"`
}

// SwarmBoard is the persisted JSON state of a /swarm session.
type SwarmBoard struct {
	Active            bool               `json:"active"`
	Paused            bool               `json:"paused,omitempty"`
	OriginalObjective string             `json:"originalObjective,omitempty"`
	Objective         string             `json:"objective"`
	MaxConcurrent     int                `json:"maxConcurrent"`
	MaxRetries        int                `json:"maxRetries"`
	ArtifactPath      string             `json:"artifactPath,omitempty"`
	SynthesisPath     string             `json:"synthesisPath,omitempty"`
	Units             []SwarmUnit        `json:"units"`
	BoardNotes        []coding.BoardNote `json:"boardNotes,omitempty"`
	RetiredPeers      []smatRetiredPeer  `json:"retiredPeers,omitempty"`
}

type swarmState struct {
	board                  SwarmBoard
	synthesisMarkdown      string
	schedCtx               context.Context
	schedStop              context.CancelFunc
	schedDone              chan struct{}
	notified               bool
	settleNudges           int
	nextBoardNoteNum       int
	nextRetryAt            map[string]time.Time
	maxPeers               int
	inflightRecruits       int
	inflightForkRecruiters map[string]int
	activePeers            map[string]smatPeerInfo
	retiredPeers           map[string]smatRetiredPeer
}

const maxSwarmSettleNudges = 8

// onSwarmBeforeSettle prevents the /swarm coordinator from stopping with a plain text summary
// before dispatching units or after all units finish without calling swarm_collect(synthesis: ...) and passing the Swarm Auditor.
// µPi: /goal-level anti-early-stop hardening for /swarm.
func (c *Controller) onSwarmBeforeSettle(_ context.Context, evt *extension.AgentBeforeSettleEvent) (extension.AgentBeforeSettleEventResult, bool) {
	if evt == nil || evt.Outcome != extension.AgentActivityCompleted {
		return extension.AgentBeforeSettleEventResult{}, false
	}
	// Reap dead/expired SMAT peers first so pure-SMAT runs don't stall on crashed peers.
	c.reapDeadActivePeers()
	c.mu.Lock()
	if c.activeMode != "swarm" || c.swarm == nil || !c.swarm.board.Active {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	units := c.swarm.board.Units
	pending, running, done, failed := countSwarmUnits(units)
	activePeers := len(c.swarm.activePeers) + c.swarm.inflightRecruits
	retiredPeers := len(c.swarm.retiredPeers)
	if pending > 0 || running > 0 || activePeers > 0 || c.swarm.settleNudges >= maxSwarmSettleNudges {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	var failedIDs []string
	for _, u := range units {
		if u.Status == "failed" {
			failedIDs = append(failedIDs, u.ID)
		}
	}
	c.swarm.settleNudges++
	nudgeNum := c.swarm.settleNudges
	origObj := c.swarm.board.OriginalObjective
	if origObj == "" {
		origObj = c.swarm.board.Objective
	}
	c.mu.Unlock()

	var msg strings.Builder
	fmt.Fprintf(&msg, "[/swarm continuation — check %d/%d]\n", nudgeNum, maxSwarmSettleNudges)
	fmt.Fprintf(&msg, "The /swarm run is NOT complete yet because swarm_collect(synthesis: ...) has not passed the independent Swarm Auditor.\nOriginal Objective (immutable): %s\n", origObj)
	switch {
	case len(units) == 0 && retiredPeers == 0:
		msg.WriteString("Status: 0 work units or peers have been launched yet. Call team_recruit or swarm_dispatch now to launch peers for the Original Objective instead of stopping with prose.")
	case len(units) == 0 && retiredPeers > 0:
		fmt.Fprintf(&msg, "Status: all %d recruited peer(s) have retired. Call swarm_collect now with your full synthesis markdown so the independent Swarm Auditor can verify completeness and conclude the swarm.", retiredPeers)
	case failed > 0:
		fmt.Fprintf(&msg, "Status: %d done, %d failed (%s). Re-dispatch each failed unit via swarm_dispatch(..., replace_failed: true) using its failed unit ID, wait for completion, then call swarm_collect(synthesis: ...).", done, failed, strings.Join(failedIDs, ", "))
	default:
		fmt.Fprintf(&msg, "Status: all %d unit(s) finished (%d done, 0 failed). Call swarm_collect now with your full synthesis markdown so the independent Swarm Auditor can verify completeness and conclude the swarm.", len(units), done)
	}

	cont := true
	drafts := append([]extension.SessionBoundaryDraft(nil), evt.Entries...)
	drafts = append(drafts, extension.SessionBoundaryDraft{
		Type:       extension.SessionBoundaryDraftCustomMessage,
		CustomType: "micropi-swarm-continue",
		Content:    msg.String(),
		Display:    false,
	})
	return extension.AgentBeforeSettleEventResult{
		Entries:  &drafts,
		Continue: &cont,
	}, true
}

func (c *Controller) swarmRunDir() string {
	dir := c.artifactDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "swarm")
}

func (c *Controller) isSwarmActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.activeMode == "swarm" && c.swarm != nil && c.swarm.board.Active
}

func (c *Controller) swarmContextMessage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "swarm" || c.swarm == nil || !c.swarm.board.Active {
		return ""
	}
	b := c.swarm.board
	pending, running, done, failed := countSwarmUnits(b.Units)
	orig := b.OriginalObjective
	if orig == "" {
		orig = b.Objective
	}
	return fmt.Sprintf("%s\n\nOriginal Objective (immutable): %s\nMaxConcurrent: %d | MaxRetries: %d\nBoard: %s\nUnits: total=%d pending=%d running=%d done=%d failed=%d | Peers: active=%d retired=%d",
		swarmPrompt, orig, b.MaxConcurrent, b.MaxRetries, b.ArtifactPath, len(b.Units), pending, running, done, failed, len(c.swarm.activePeers), len(c.swarm.retiredPeers))
}

func countSwarmUnits(units []SwarmUnit) (pending, running, done, failed int) {
	for _, u := range units {
		switch u.Status {
		case "pending":
			pending++
		case "running":
			running++
		case "done":
			done++
		case "failed":
			failed++
		}
	}
	return
}

func (c *Controller) syncSwarmRetiredPeersLocked() {
	if c.swarm == nil {
		return
	}
	if len(c.swarm.retiredPeers) == 0 {
		c.swarm.board.RetiredPeers = nil
		return
	}
	list := make([]smatRetiredPeer, 0, len(c.swarm.retiredPeers))
	for _, rp := range c.swarm.retiredPeers {
		list = append(list, rp)
	}
	slices.SortFunc(list, func(a, b smatRetiredPeer) int {
		if a.RetiredAt.Before(b.RetiredAt) {
			return -1
		}
		if a.RetiredAt.After(b.RetiredAt) {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	c.swarm.board.RetiredPeers = list
}

func (c *Controller) persistSwarmLocked() {
	if c.swarm == nil {
		return
	}
	dir := c.swarmRunDir()
	if dir == "" {
		return
	}
	boardMD := filepath.Join(dir, "SWARM_BOARD.md")
	c.swarm.board.ArtifactPath = boardMD
	if raw, err := json.MarshalIndent(c.swarm.board, "", "  "); err == nil {
		_ = writeAtomicFile(filepath.Join(dir, "board.json"), raw)
	}
	_ = writeAtomicFile(boardMD, []byte(renderSwarmBoardMarkdown(c.swarm.board)))
}

func renderSwarmBoardMarkdown(b SwarmBoard) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Swarm Board\n\nObjective: %s\nMaxConcurrent: %d | MaxRetries: %d\n\n", b.Objective, b.MaxConcurrent, b.MaxRetries)
	if len(b.Units) == 0 {
		sb.WriteString("_No work units dispatched yet._\n")
	} else {
		for _, u := range b.Units {
			extra := ""
			if u.WorkerID != "" {
				extra += " worker=" + u.WorkerID
			}
			if u.WorktreeBranch != "" {
				extra += " wt=" + u.WorktreeBranch
			}
			if u.Retries > 0 {
				extra += fmt.Sprintf(" retries=%d", u.Retries)
			}
			if u.Error != "" {
				extra += " err=" + u.Error
			}
			fmt.Fprintf(&sb, "- [%s] **%s** (%s, role=%s%s)\n", u.Status, u.ID, u.Title, u.TypeName, extra)
		}
	}
	if len(b.RetiredPeers) > 0 {
		sb.WriteString("\n## Retired Peers\n\n")
		for _, rp := range b.RetiredPeers {
			fmt.Fprintf(&sb, "- **%s** (%s): %s\n", rp.ID, rp.Role, rp.Summary)
		}
	}
	if len(b.BoardNotes) > 0 {
		sb.WriteString("\n## Shared Agent Board\n\n")
		for _, n := range b.BoardNotes {
			fmt.Fprintf(&sb, "- [%s | %s | @%s]: %s\n", strings.ToUpper(n.Kind), n.Topic, n.Author, n.Body)
		}
	}
	if b.SynthesisPath != "" {
		fmt.Fprintf(&sb, "\nSynthesis: `%s`\n", b.SynthesisPath)
	}
	return sb.String()
}

func (c *Controller) startSwarm(objective string) {
	c.deactivateOtherModes("swarm")
	c.ensureTeamworkChildToolsRegistered()
	// Stop any previously active swarm and kill its running workers before replacing c.swarm (B3).
	c.stopSwarm("")
	cfg := c.config().Swarm
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = DefaultSwarmMaxConcurrent
	}
	maxRetries := cfg.EffectiveMaxRetries()
	trimmedObj := strings.TrimSpace(objective)

	c.mu.Lock()
	c.activeMode = "swarm"
	maxPeers := max(cfg.MaxConcurrent, defaultSMATMaxActivePeers)
	c.swarm = &swarmState{
		board: SwarmBoard{
			Active:            true,
			OriginalObjective: trimmedObj,
			Objective:         trimmedObj,
			MaxConcurrent:     cfg.MaxConcurrent,
			MaxRetries:        maxRetries,
		},
		nextRetryAt:  make(map[string]time.Time),
		maxPeers:     maxPeers,
		activePeers:  make(map[string]smatPeerInfo),
		retiredPeers: make(map[string]smatRetiredPeer),
	}
	if dir := c.swarmRunDir(); dir != "" {
		_ = os.Remove(filepath.Join(dir, "AUDIT_LEDGER.json"))
		_ = writeAtomicFile(filepath.Join(dir, "SWARM_OBJECTIVE.md"), []byte("# Swarm Objective\n\n"+trimmedObj+"\n"))
	}
	c.persistSwarmLocked()
	c.mu.Unlock()

	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) stopSwarmScheduler() {
	c.mu.Lock()
	var stop context.CancelFunc
	var done chan struct{}
	if c.swarm != nil {
		stop = c.swarm.schedStop
		done = c.swarm.schedDone
		c.swarm.schedStop = nil
		c.swarm.schedDone = nil
		c.swarm.schedCtx = nil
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

func (c *Controller) stopSwarm(reason string) {
	c.stopSwarmScheduler()
	var runningWorkers []string
	var retiredPeerIDs []string
	var orphanedWorktrees []struct{ path, branch string }
	c.mu.Lock()
	if c.swarm != nil {
		for i := range c.swarm.board.Units {
			u := &c.swarm.board.Units[i]
			if u.Status == "running" && u.WorkerID != "" {
				runningWorkers = append(runningWorkers, u.WorkerID)
			} else if u.Status != "done" && u.WorkerID == "" && (u.WorktreePath != "" || u.WorktreeBranch != "") {
				orphanedWorktrees = append(orphanedWorktrees, struct{ path, branch string }{path: u.WorktreePath, branch: u.WorktreeBranch})
				u.WorktreePath = ""
				u.WorktreeBranch = ""
			}
		}
		var activePeerIDs []string
		for id := range c.swarm.activePeers {
			if id != "" && id != jobs.RootAgentID {
				runningWorkers = append(runningWorkers, id)
				activePeerIDs = append(activePeerIDs, id)
			}
		}
		for id := range c.swarm.retiredPeers {
			if id != "" && id != jobs.RootAgentID {
				retiredPeerIDs = append(retiredPeerIDs, id)
			}
		}
		if len(activePeerIDs) > 0 && c.activeMode == "swarm" {
			c.releaseBoardClaimsByAuthorLocked(activePeerIDs...)
		}
		c.swarm.activePeers = make(map[string]smatPeerInfo)
		c.swarm.board.Active = false
		c.swarm.board.Paused = false
		c.persistSwarmLocked()
	}
	if c.activeMode == "swarm" {
		c.activeMode = ""
	}
	ui := c.lastUI
	c.mu.Unlock()

	if c.sess != nil {
		if mgr := subagents.ForSession(c.sess); mgr != nil {
			for _, id := range runningWorkers {
				mgr.PreserveWorktree(id, false)
				_ = mgr.KillSilent(id)
			}
			// Preserve verified worktrees of already-retired peers when terminating their idle sessions.
			for _, id := range retiredPeerIDs {
				_ = mgr.KillPreservingWorktreesSilent(id)
			}
		}
		for _, wt := range orphanedWorktrees {
			subagents.RemoveWorktree(context.Background(), c.sess.CWD(), wt.path, wt.branch)
		}
	}
	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil && reason != "" {
		ui.Notify("Swarm stopped: "+reason, "info")
	}
}

// pauseSwarm suspends an active /swarm run without losing its unit board, completed results,
// shared board notes, or worker worktrees. Running units are reset to "pending" and their
// workers are terminated cleanly so no scheduler ticks or LLM turns run while paused.
// µPi: pause/resume support for /swarm.
func (c *Controller) pauseSwarm(reason string) error {
	c.mu.Lock()
	if c.swarm == nil || !c.swarm.board.Active {
		c.mu.Unlock()
		return errors.New("no active /swarm run to pause")
	}
	c.mu.Unlock()

	c.stopSwarmScheduler()

	var runningWorkers []string
	var mgr *subagents.Manager
	if c.sess != nil {
		mgr = subagents.ForSession(c.sess)
	}
	c.mu.Lock()
	if c.swarm != nil {
		for i := range c.swarm.board.Units {
			if c.swarm.board.Units[i].Status == "running" {
				if id := c.swarm.board.Units[i].WorkerID; id != "" {
					runningWorkers = append(runningWorkers, id)
					if mgr != nil && c.swarm.board.Units[i].WorktreePath == "" {
						if wtPath, wtBranch, ok := mgr.WorktreeInfo(id); ok {
							c.swarm.board.Units[i].WorktreePath = wtPath
							if c.swarm.board.Units[i].WorktreeBranch == "" {
								c.swarm.board.Units[i].WorktreeBranch = wtBranch
							}
						}
					}
				}
				c.swarm.board.Units[i].Status = "pending"
				c.swarm.board.Units[i].WorkerID = ""
				c.swarm.board.Units[i].StartedAt = nil
			}
		}
		var activePeerIDs []string
		for id := range c.swarm.activePeers {
			if id != "" && id != jobs.RootAgentID {
				runningWorkers = append(runningWorkers, id)
				activePeerIDs = append(activePeerIDs, id)
			}
		}
		for id := range c.swarm.retiredPeers {
			if id != "" && id != jobs.RootAgentID {
				runningWorkers = append(runningWorkers, id)
			}
		}
		if len(activePeerIDs) > 0 && c.activeMode == "swarm" {
			c.releaseBoardClaimsByAuthorLocked(activePeerIDs...)
		}
		c.swarm.activePeers = make(map[string]smatPeerInfo)
		c.swarm.board.Active = false
		c.swarm.board.Paused = true
		c.persistSwarmLocked()
	}
	if c.activeMode == "swarm" {
		c.activeMode = ""
	}
	ui := c.lastUI
	c.mu.Unlock()

	if mgr != nil {
		for _, id := range runningWorkers {
			_ = mgr.KillPreservingWorktreesSilent(id)
		}
	}
	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil {
		msg := "Swarm paused. Board, completed units, notes, and worktrees preserved. Run /swarm resume to continue."
		if reason != "" {
			msg = "Swarm paused (" + reason + "). Board, completed units, notes, and worktrees preserved. Run /swarm resume to continue."
		}
		ui.Notify(msg, "info")
	}
	return nil
}

// resumeSwarm resumes a paused or previously persisted /swarm board, resetting any stale running
// units to pending and restarting the scheduler if pending units exist.
// µPi: pause/resume support for /swarm.
func (c *Controller) resumeSwarm() error {
	c.mu.Lock()
	if c.swarm == nil {
		c.mu.Unlock()
		return errors.New("no paused or saved /swarm board to resume")
	}
	if c.swarm.board.Active {
		c.mu.Unlock()
		return errors.New("swarm is already active")
	}
	objective := strings.TrimSpace(c.swarm.board.OriginalObjective)
	if objective == "" {
		objective = strings.TrimSpace(c.swarm.board.Objective)
	}
	if objective == "" {
		c.mu.Unlock()
		return errors.New("no paused or saved /swarm objective to resume")
	}
	pending, running, done, failed := countSwarmUnits(c.swarm.board.Units)
	if pending == 0 && running == 0 && failed == 0 && strings.TrimSpace(c.swarm.board.SynthesisPath) != "" &&
		((len(c.swarm.board.Units) > 0 && done == len(c.swarm.board.Units)) || (len(c.swarm.board.Units) == 0 && len(c.swarm.board.RetiredPeers) > 0)) {
		c.mu.Unlock()
		return errors.New("swarm already completed and synthesized; start a new run with /swarm <objective>")
	}
	c.mu.Unlock()

	c.deactivateOtherModes("swarm")
	c.ensureTeamworkChildToolsRegistered()
	c.stopSwarmScheduler()

	hasPending := false
	c.mu.Lock()
	c.activeMode = "swarm"
	c.swarm.board.Active = true
	c.swarm.board.Paused = false
	for i := range c.swarm.board.Units {
		if c.swarm.board.Units[i].Status == "running" {
			c.swarm.board.Units[i].Status = "pending"
			c.swarm.board.Units[i].WorkerID = ""
			c.swarm.board.Units[i].WorktreeBranch = ""
			c.swarm.board.Units[i].WorktreePath = ""
			c.swarm.board.Units[i].StartedAt = nil
		}
		if c.swarm.board.Units[i].Status == "pending" {
			hasPending = true
		}
	}
	c.swarm.settleNudges = 0
	c.swarm.notified = false
	c.swarm.nextRetryAt = make(map[string]time.Time)
	if c.swarm.activePeers == nil {
		c.swarm.activePeers = make(map[string]smatPeerInfo)
	}
	if c.swarm.retiredPeers == nil {
		c.swarm.retiredPeers = make(map[string]smatRetiredPeer)
	}
	c.persistSwarmLocked()
	c.mu.Unlock()

	c.syncActiveWorkflowTools()
	c.notify()
	if hasPending {
		c.ensureSwarmSchedulerRunning()
	}
	return nil
}

func (c *Controller) ensureSwarmSchedulerRunning() context.Context {
	c.mu.Lock()
	if c.disposed || c.activeMode != "swarm" || c.swarm == nil || !c.swarm.board.Active {
		c.mu.Unlock()
		return nil
	}
	if c.swarm.schedStop != nil && c.swarm.schedCtx != nil {
		ctx := c.swarm.schedCtx
		c.mu.Unlock()
		return ctx
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c.swarm.schedCtx = ctx
	c.swarm.schedStop = cancel
	c.swarm.schedDone = done
	c.mu.Unlock()

	go func() {
		defer func() {
			c.mu.Lock()
			if c.swarm != nil && c.swarm.schedDone == done {
				c.swarm.schedStop = nil
				c.swarm.schedDone = nil
				c.swarm.schedCtx = nil
			}
			c.mu.Unlock()
			close(done)
		}()
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if stop := c.swarmTick(ctx); stop {
					// Re-check under c.mu before exiting so a second-wave swarm_dispatch / retry-failed
					// that raced with the drain notification cannot be left without a running scheduler (B2).
					c.mu.Lock()
					shouldExit := true
					if !c.disposed && c.activeMode == "swarm" && c.swarm != nil && c.swarm.board.Active && c.swarm.schedDone == done {
						pending, running, _, _ := countSwarmUnits(c.swarm.board.Units)
						if pending > 0 || running > 0 {
							shouldExit = false
						}
					}
					if shouldExit && c.swarm != nil && c.swarm.schedDone == done {
						c.swarm.schedStop = nil
						c.swarm.schedDone = nil
						c.swarm.schedCtx = nil
					}
					c.mu.Unlock()
					if shouldExit {
						return
					}
				}
			}
		}
	}()
	return ctx
}

// effectiveSwarmConcurrency clamps requested swarm concurrency to [0, hardCap] and unitCount,
// treating requested == 0 as hardCap before clamping to unitCount.
func effectiveSwarmConcurrency(requested, unitCount, hardCap uint32) uint32 {
	if unitCount == 0 {
		return 0
	}
	if requested == 0 || (hardCap > 0 && requested > hardCap) {
		if hardCap > unitCount {
			return unitCount
		}
		return hardCap
	}
	if requested > unitCount {
		return unitCount
	}
	return requested
}

// canRetryUnit reports whether a unit with attempts retries so far may be retried under maxRetries.
func canRetryUnit(attempts, maxRetries uint32) bool {
	return attempts < maxRetries
}

// hasLiveForkedPeer reports whether any currently active SMAT peer (or in-flight forked recruit)
// is a direct or transitive forked descendant of workerID, so killing workerID would cascade-kill it.
func (c *Controller) hasLiveForkedPeer(workerID string) bool {
	if workerID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.swarm == nil {
		return false
	}
	if c.swarm.inflightForkRecruiters[workerID] > 0 {
		return true
	}
	for _, p := range c.swarm.activePeers {
		curParent := p.RecruitedBy
		curForked := p.Forked
		visited := make(map[string]bool)
		for curForked && curParent != "" {
			if curParent == workerID {
				return true
			}
			if visited[curParent] {
				break
			}
			visited[curParent] = true
			if ap, ok := c.swarm.activePeers[curParent]; ok {
				curParent = ap.RecruitedBy
				curForked = ap.Forked
			} else if rp, ok := c.swarm.retiredPeers[curParent]; ok {
				curParent = rp.RecruitedBy
				curForked = rp.Forked
			} else {
				break
			}
		}
	}
	return false
}

// reapDeadActivePeers removes any active SMAT peers whose background subagent has terminated
// unexpectedly (done/failed/timed out/killed/missing) without calling team_retire, releasing their
// open board claims so they cannot wedge swarm_collect or consume maxPeers slots.
func (c *Controller) reapDeadActivePeers() {
	if c.sess == nil || c.sess.BackgroundJobs() == nil {
		return
	}
	c.mu.Lock()
	sw := c.swarm
	if c.activeMode != "swarm" || sw == nil || !sw.board.Active || len(sw.activePeers) == 0 {
		c.mu.Unlock()
		return
	}
	peerIDs := make([]string, 0, len(sw.activePeers))
	for id := range sw.activePeers {
		peerIDs = append(peerIDs, id)
	}
	c.mu.Unlock()

	var dead []string
	for _, id := range peerIDs {
		job, ok := c.sess.BackgroundJobs().Get(id)
		if !ok || job.Status.IsTerminal() {
			dead = append(dead, id)
		}
	}
	if len(dead) == 0 {
		return
	}
	changed := false
	c.mu.Lock()
	if c.activeMode == "swarm" && c.swarm == sw && sw != nil && sw.board.Active {
		var actuallyRemoved []string
		for _, id := range dead {
			if _, ok := sw.activePeers[id]; ok {
				delete(sw.activePeers, id)
				actuallyRemoved = append(actuallyRemoved, id)
			}
		}
		if len(actuallyRemoved) > 0 {
			c.releaseBoardClaimsByAuthorLocked(actuallyRemoved...)
			c.persistSwarmLocked()
			changed = true
		}
	}
	c.mu.Unlock()
	if changed {
		c.notify()
	}
}

// swarmTick reconciles running swarm workers against the job hub, captures completed results,
// retries failed units up to MaxRetries, and dispatches queued pending units up to MaxConcurrent.
// Serialized by c.swarmTickMu and merges updates back by unit ID so concurrent swarm_dispatch /
// retry-failed mutations are never overwritten.
func (c *Controller) swarmTick(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return true
	}
	if c.sess == nil || c.sess.BackgroundJobs() == nil {
		return true
	}
	mgr := subagents.ForSession(c.sess)
	if mgr == nil {
		return true
	}

	c.swarmTickMu.Lock()
	defer c.swarmTickMu.Unlock()

	c.mu.Lock()
	if c.disposed || c.activeMode != "swarm" || c.swarm == nil || !c.swarm.board.Active {
		c.mu.Unlock()
		return true
	}
	sw := c.swarm
	unitsSnap := slices.Clone(sw.board.Units)
	boardNotesSnap := slices.Clone(sw.board.BoardNotes)
	maxConcurrent := sw.board.MaxConcurrent
	maxRetries := sw.board.MaxRetries
	runDir := c.swarmRunDir()
	retryAfter := make(map[string]time.Time, len(sw.nextRetryAt))
	for k, v := range sw.nextRetryAt {
		retryAfter[k] = v
	}
	c.mu.Unlock()

	clampNonNegUint32 := func(n int) uint32 {
		if n <= 0 {
			return 0
		}
		if uint64(n) > math.MaxUint32 {
			return math.MaxUint32
		}
		return uint32(n)
	}
	var reqConc, hardCap uint32
	if maxConcurrent > 0 {
		reqConc = clampNonNegUint32(maxConcurrent)
	} else {
		hardCap = DefaultSwarmMaxConcurrent
	}
	maxConcurrent = int(effectiveSwarmConcurrency(reqConc, clampNonNegUint32(len(unitsSnap)), hardCap))

	updates := make(map[string]SwarmUnit)
	newRetryAfter := make(map[string]time.Time)
	clearRetryAfter := make(map[string]struct{})
	now := time.Now().UTC()

	failOrRetryUnit := func(u *SwarmUnit, errMsg string, clearWorktree bool) {
		attempts := clampNonNegUint32(u.Retries)
		maxRet := clampNonNegUint32(maxRetries)
		if canRetryUnit(attempts, maxRet) {
			u.Retries++
			u.Status = "pending"
			u.WorkerID = ""
			if clearWorktree {
				u.WorktreePath = ""
				u.WorktreeBranch = ""
			}
			u.Error = errMsg
			backoffUntil := now.Add(swarmInvokeRetryBackoff)
			newRetryAfter[u.ID] = backoffUntil
			// Update local retryAfter too so Step 2 in the same tick honors the backoff (M2).
			retryAfter[u.ID] = backoffUntil
		} else {
			u.Status = "failed"
			u.WorkerID = ""
			if clearWorktree {
				u.WorktreePath = ""
				u.WorktreeBranch = ""
			}
			u.Error = errMsg
			u.CompletedAt = &now
			clearRetryAfter[u.ID] = struct{}{}
		}
		updates[u.ID] = *u
	}

	// 0. Reap any SMAT activePeers whose subagent died without calling team_retire.
	c.reapDeadActivePeers()

	// 1. Reconcile running units against jobs.Manager.
	for i := range unitsSnap {
		u := &unitsSnap[i]
		if u.Status != "running" || u.WorkerID == "" {
			continue
		}
		job, ok := c.sess.BackgroundJobs().Get(u.WorkerID)
		if !ok {
			u.Status = "failed"
			u.Error = "worker disappeared from hub"
			u.CompletedAt = &now
			updates[u.ID] = *u
			continue
		}
		switch job.Status {
		case jobs.StatusIdle, jobs.StatusDone:
			// Subagent runLoop transitions to StatusIdle with StateDetail="error: ..." on turn errors (B1).
			if strings.HasPrefix(job.StateDetail, "error:") {
				errMsg := strings.TrimSpace(strings.TrimPrefix(job.StateDetail, "error:"))
				if errMsg == "" {
					errMsg = strings.TrimSpace(job.Tail)
				}
				if errMsg == "" {
					errMsg = job.StateDetail
				}
				mgr.PreserveWorktree(u.WorkerID, false)
				if !c.hasLiveForkedPeer(u.WorkerID) {
					mgr.Kill(u.WorkerID)
				}
				failOrRetryUnit(u, errMsg, true)
				continue
			}
			summary := extractLastAssistantText(c.sess.BackgroundJobs().Transcript(u.WorkerID))
			if summary == "" {
				summary = strings.TrimSpace(job.Tail)
			}
			u.Status = "done"
			u.Summary = summary
			u.CompletedAt = &now
			if runDir != "" {
				resPath := filepath.Join(runDir, "units", sanitizeSwarmID(u.ID)+".md")
				_ = writeAtomicFile(resPath, []byte(fmt.Sprintf("# Swarm Unit %s: %s\n\nWorker: %s\nStatus: done\n\n%s\n", u.ID, u.Title, u.WorkerID, summary)))
				u.ResultPath = resPath
			}
			// Preserve worktree + branch only on successful completion before releasing the idle worker slot (M1).
			if u.WorktreeBranch != "" {
				mgr.PreserveWorktree(u.WorkerID, true)
			}
			if !c.hasLiveForkedPeer(u.WorkerID) {
				mgr.Kill(u.WorkerID)
			}
			clearRetryAfter[u.ID] = struct{}{}
			updates[u.ID] = *u
		case jobs.StatusFailed, jobs.StatusTimedOut, jobs.StatusKilled:
			errMsg := strings.TrimSpace(job.Tail)
			if errMsg == "" {
				errMsg = "worker ended with status " + string(job.Status)
			}
			mgr.PreserveWorktree(u.WorkerID, false)
			failOrRetryUnit(u, errMsg, true)
		}
	}

	// 2. Dispatch queued pending units while below MaxConcurrent.
	sharedBoardCtx := formatBoardNotesContext(boardNotesSnap, 15)
	_, runningCount, _, _ := countSwarmUnits(unitsSnap)
	for i := range unitsSnap {
		if runningCount >= maxConcurrent || ctx.Err() != nil {
			break
		}
		u := &unitsSnap[i]
		if u.Status != "pending" {
			continue
		}
		if until, ok := retryAfter[u.ID]; ok && now.Before(until) {
			continue
		}
		typeName := u.TypeName
		if typeName == "" {
			if strings.EqualFold(strings.TrimSpace(u.Workspace), "worktree") {
				typeName = "implementer"
			} else {
				typeName = "research"
			}
		}
		priorWTPath := u.WorktreePath
		priorWTBranch := u.WorktreeBranch
		workerPrompt := u.Prompt
		if priorWTBranch != "" || priorWTPath != "" {
			workerPrompt += fmt.Sprintf("\n\nNote: a previous paused attempt for this unit preserved worktree %q (branch %q). Inspect it and carry over any useful changes.", priorWTPath, priorWTBranch)
		}
		workerPrompt += "\n\nShared swarm board coordination (board_read / board_post): before changing shared types, interfaces, or signatures that other units may rely on, post a brief 1-2 line contract via board_post; check board_read before editing shared interfaces or finalizing. Skip board posts if your slice is completely self-contained."
		if sharedBoardCtx != "" {
			workerPrompt += "\nCurrent peer notes:\n" + sharedBoardCtx
		}
		res, err := mgr.Invoke(ctx, subagents.InvokeSpec{
			TypeName:     typeName,
			Role:         fmt.Sprintf("Swarm %s: %s", u.ID, u.Title),
			Prompt:       workerPrompt,
			Model:        u.Model,
			Workspace:    u.Workspace,
			KeepWorktree: false, // Preserved explicitly on Status=="done" so failed/stopped workers clean up worktrees (M1).
			SilentParent: true,
		})
		if err != nil {
			if strings.Contains(err.Error(), "subagent concurrency limit reached") {
				// Global concurrency saturation is backpressure, not a unit failure: stay pending with backoff.
				newRetryAfter[u.ID] = now.Add(swarmInvokeRetryBackoff)
				retryAfter[u.ID] = newRetryAfter[u.ID]
				break
			}
			failOrRetryUnit(u, err.Error(), false)
			continue
		}
		// Guard against shutdown/stop/replacement racing with mgr.Invoke: kill orphaned worker immediately (B3).
		c.mu.Lock()
		stillActive := !c.disposed && c.activeMode == "swarm" && c.swarm == sw && sw.board.Active && ctx.Err() == nil
		c.mu.Unlock()
		if !stillActive {
			mgr.PreserveWorktree(res.ID, false)
			_ = mgr.KillSilent(res.ID)
			return true
		}
		if priorWTPath != "" && priorWTPath != res.WorktreePath && c.sess != nil {
			// Avoid leaking the old paused worktree once a replacement worker owns a fresh one.
			// Keep the branch ref if it differs from the new one? RemoveWorktree only if explicitly clean is safer,
			// so only remove the old dir if it was empty/already gone; leave dirty branch for inspection.
			if _, statErr := os.Stat(priorWTPath); statErr == nil && priorWTBranch == "" {
				subagents.RemoveWorktree(context.Background(), c.sess.CWD(), priorWTPath, "")
			}
		}
		u.Status = "running"
		u.WorkerID = res.ID
		u.WorktreePath = res.WorktreePath
		u.WorktreeBranch = res.WorktreeBranch
		started := time.Now().UTC()
		u.StartedAt = &started
		u.CompletedAt = nil
		u.Error = ""
		delete(newRetryAfter, u.ID)
		clearRetryAfter[u.ID] = struct{}{}
		updates[u.ID] = *u
		runningCount++
	}

	// 3. Merge updates by unit ID under c.mu so concurrently added/re-queued units are preserved.
	var ui extension.UIContext
	shouldNotifyDrain := false
	allDrained := false
	totalUnits, doneCount, failedCount := 0, 0, 0
	changed := len(updates) > 0

	c.mu.Lock()
	if !c.disposed && c.activeMode == "swarm" && c.swarm == sw && sw.board.Active {
		if sw.nextRetryAt == nil {
			sw.nextRetryAt = make(map[string]time.Time)
		}
		for id := range clearRetryAfter {
			delete(sw.nextRetryAt, id)
		}
		for id, until := range newRetryAfter {
			sw.nextRetryAt[id] = until
		}
		for i := range sw.board.Units {
			if upd, ok := updates[sw.board.Units[i].ID]; ok {
				sw.board.Units[i] = upd
			}
		}
		if changed {
			c.persistSwarmLocked()
		}
		pending, running, done, failed := countSwarmUnits(sw.board.Units)
		totalUnits, doneCount, failedCount = len(sw.board.Units), done, failed
		allDrained = totalUnits > 0 && pending == 0 && running == 0
		if allDrained && !sw.notified {
			sw.notified = true
			shouldNotifyDrain = true
		}
		ui = c.lastUI
	}
	c.mu.Unlock()

	if changed {
		c.notify()
	}
	if shouldNotifyDrain {
		drainMsg := fmt.Sprintf("All %d swarm unit(s) finished (%d done, %d failed). Call swarm_collect now to read all results and write the final synthesis.", totalUnits, doneCount, failedCount)
		if failedCount > 0 {
			drainMsg = fmt.Sprintf("All %d swarm unit(s) finished (%d done, %d failed). Inspect failures with swarm_collect or re-dispatch failed units with swarm_dispatch(..., replace_failed: true).", totalUnits, doneCount, failedCount)
		}
		if ui != nil {
			ui.Notify(fmt.Sprintf("Swarm wave complete: %d done, %d failed. Call swarm_collect to synthesize.", doneCount, failedCount), "info")
		}
		if c.sess.BackgroundJobs() != nil {
			_, _ = c.sess.BackgroundJobs().SendMessage("swarm", jobs.RootAgentID, drainMsg)
		}
		// µPi: BackgroundJobs().SendMessage("swarm", root, ...) only appends to the hub feed because
		// "swarm" is not a registered job and does not trigger JobReporter. Trigger the root wakeup
		// turn directly so the coordinator wakes automatically once SilentParent workers finish.
		if c.sess != nil {
			_ = c.sess.SendMessage(extension.CustomMessageRef{
				CustomType: jobs.BackgroundJobMessageType,
				Content:    "[Automatic µPi message: swarm wave complete]\n" + drainMsg,
				Display:    true,
				Details: map[string]any{
					"source": "swarm",
					"total":  totalUnits,
					"done":   doneCount,
					"failed": failedCount,
				},
			}, &extension.SendMessageOptions{
				TriggerTurn: new(true),
				DeliverAs:   extension.DeliverAsSteer,
			})
		}
	}
	return allDrained
}

func extractLastAssistantText(entries []jobs.TranscriptEntry) string {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Role == "assistant" && strings.TrimSpace(entries[i].Text) != "" {
			return strings.TrimSpace(entries[i].Text)
		}
	}
	return ""
}

func sanitizeSwarmID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "unit"
	}
	return b.String()
}

// ─── Swarm Tools ─────────────────────────────────────────────────────────────

func swarmDispatchTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "swarm_dispatch",
		Label:         "swarm_dispatch",
		Description:   "Dispatch N independent work units to the /swarm parallel fan-out pool. Units run concurrently up to MaxConcurrent with automatic wave queueing and retries.",
		PromptSnippet: "Fan out independent parallel work units in /swarm.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"units": {
					"type": "array",
					"minItems": 1,
					"items": {
						"type": "object",
						"properties": {
							"id": { "type": "string", "description": "Short unique unit ID (e.g. U1)." },
							"title": { "type": "string", "description": "Short unit title." },
							"prompt": { "type": "string", "description": "Self-contained task prompt for this worker." },
							"type_name": { "type": "string", "description": "Subagent role (defaults to implementer when workspace is worktree, otherwise research)." },
							"workspace": { "type": "string", "enum": ["inherit", "worktree"], "description": "Optional worktree isolation." },
							"model": { "type": "string", "description": "Optional model or tier override." }
						},
						"required": ["title", "prompt"]
					}
				},
				"replace_failed": {
					"type": "boolean",
					"description": "When true, an explicit unit id matching an existing failed unit supersedes it in place and resets it to pending."
				}
			},
			"required": ["units"]
		}`),
		ExecutionMode: "sequential",
		DefaultActive: new(false),
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			var input struct {
				Units []struct {
					ID        string `json:"id"`
					Title     string `json:"title"`
					Prompt    string `json:"prompt"`
					TypeName  string `json:"type_name"`
					Workspace string `json:"workspace"`
					Model     string `json:"model"`
				} `json:"units"`
				ReplaceFailed bool `json:"replace_failed"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid swarm_dispatch arguments: %w", err)
			}
			if len(input.Units) == 0 {
				return extension.AgentToolResult{}, errors.New("units list must not be empty")
			}

			var mgr *subagents.Manager
			if ctrl.sess != nil {
				mgr = subagents.ForSession(ctrl.sess)
			}
			// Pre-resolve roles outside ctrl.mu.
			resolvedTypes := make([]string, len(input.Units))
			for i, u := range input.Units {
				typeName := strings.TrimSpace(u.TypeName)
				if typeName == "" {
					if strings.EqualFold(strings.TrimSpace(u.Workspace), "worktree") {
						typeName = "implementer"
					} else {
						typeName = "research"
					}
				}
				if mgr != nil {
					if _, ok := mgr.ResolveRole(typeName); !ok {
						return extension.AgentToolResult{}, fmt.Errorf("unknown subagent type %q for swarm unit[%d]", typeName, i)
					}
				}
				resolvedTypes[i] = typeName
			}

			ctrl.mu.Lock()
			if ctrl.activeMode != "swarm" || ctrl.swarm == nil || !ctrl.swarm.board.Active {
				ctrl.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("no active /swarm session (start with /swarm <objective>)")
			}
			existingIdxByID := make(map[string]int, len(ctrl.swarm.board.Units))
			existingRaw := make(map[string]struct{}, len(ctrl.swarm.board.Units)+len(input.Units))
			existingSafe := make(map[string]struct{}, len(ctrl.swarm.board.Units)+len(input.Units))
			for idx, u := range ctrl.swarm.board.Units {
				existingIdxByID[u.ID] = idx
				existingRaw[u.ID] = struct{}{}
				existingSafe[strings.ToLower(sanitizeSwarmID(u.ID))] = struct{}{}
			}
			batchSeenRaw := make(map[string]struct{}, len(input.Units))
			batchSeenSafe := make(map[string]struct{}, len(input.Units))
			// Pre-validate fields and pre-register explicit IDs (case-insensitive sanitized filenames for macOS/Windows) (L2).
			for i, u := range input.Units {
				if strings.TrimSpace(u.Title) == "" {
					ctrl.mu.Unlock()
					return extension.AgentToolResult{}, fmt.Errorf("swarm unit[%d] title must not be empty", i)
				}
				if strings.TrimSpace(u.Prompt) == "" {
					ctrl.mu.Unlock()
					return extension.AgentToolResult{}, fmt.Errorf("swarm unit[%d] prompt must not be empty", i)
				}
				if id := strings.TrimSpace(u.ID); id != "" {
					safeKey := strings.ToLower(sanitizeSwarmID(id))
					if _, dup := batchSeenRaw[id]; dup {
						ctrl.mu.Unlock()
						return extension.AgentToolResult{}, fmt.Errorf("duplicate swarm unit id %q", id)
					}
					if _, dup := batchSeenSafe[safeKey]; dup {
						ctrl.mu.Unlock()
						return extension.AgentToolResult{}, fmt.Errorf("swarm unit id %q collides with sanitized filename %q", id, safeKey)
					}
					if idx, exists := existingIdxByID[id]; exists && input.ReplaceFailed && ctrl.swarm.board.Units[idx].Status == "failed" {
						batchSeenRaw[id] = struct{}{}
						batchSeenSafe[safeKey] = struct{}{}
						continue
					}
					if _, dup := existingRaw[id]; dup {
						ctrl.mu.Unlock()
						return extension.AgentToolResult{}, fmt.Errorf("duplicate swarm unit id %q", id)
					}
					if _, dup := existingSafe[safeKey]; dup {
						ctrl.mu.Unlock()
						return extension.AgentToolResult{}, fmt.Errorf("swarm unit id %q collides with sanitized filename %q", id, safeKey)
					}
					existingRaw[id] = struct{}{}
					existingSafe[safeKey] = struct{}{}
					batchSeenRaw[id] = struct{}{}
					batchSeenSafe[safeKey] = struct{}{}
				}
			}
			staged := make([]SwarmUnit, 0, len(input.Units))
			replacedIndices := make(map[int]SwarmUnit)
			nextAuto := len(ctrl.swarm.board.Units) + 1
			for i, u := range input.Units {
				id := strings.TrimSpace(u.ID)
				if id == "" {
					for {
						cand := fmt.Sprintf("U%d", nextAuto)
						nextAuto++
						safeKey := strings.ToLower(sanitizeSwarmID(cand))
						if _, dupRaw := existingRaw[cand]; !dupRaw {
							if _, dupSafe := existingSafe[safeKey]; !dupSafe {
								id = cand
								existingRaw[id] = struct{}{}
								existingSafe[safeKey] = struct{}{}
								break
							}
						}
					}
				}
				unit := SwarmUnit{
					ID:        id,
					Title:     strings.TrimSpace(u.Title),
					Prompt:    strings.TrimSpace(u.Prompt),
					TypeName:  resolvedTypes[i],
					Workspace: strings.TrimSpace(u.Workspace),
					Model:     strings.TrimSpace(u.Model),
					Status:    "pending",
				}
				staged = append(staged, unit)
				if idx, exists := existingIdxByID[id]; exists && input.ReplaceFailed && ctrl.swarm.board.Units[idx].Status == "failed" {
					replacedIndices[idx] = unit
				}
			}
			// Commit validated batch atomically.
			if ctrl.swarm.nextRetryAt == nil {
				ctrl.swarm.nextRetryAt = make(map[string]time.Time)
			}
			for _, unit := range staged {
				if idx, exists := existingIdxByID[unit.ID]; exists && input.ReplaceFailed && ctrl.swarm.board.Units[idx].Status == "failed" {
					ctrl.swarm.board.Units[idx] = replacedIndices[idx]
					delete(ctrl.swarm.nextRetryAt, unit.ID)
				} else {
					ctrl.swarm.board.Units = append(ctrl.swarm.board.Units, unit)
				}
			}
			ctrl.swarm.notified = false
			ctrl.swarm.settleNudges = 0
			ctrl.persistSwarmLocked()
			maxC := ctrl.swarm.board.MaxConcurrent
			ctrl.mu.Unlock()

			// Start background scheduler first and run one immediate scheduling pass on its context.
			if schedCtx := ctrl.ensureSwarmSchedulerRunning(); schedCtx != nil {
				ctrl.swarmTick(schedCtx)
			}
			ctrl.notify()

			return textResult(
				fmt.Sprintf("Dispatched %d swarm unit(s) (maxConcurrent=%d; do not poll — wait for automatic wave completion message):\n%s", len(staged), maxC, marshalJSON(staged)),
				map[string]any{"added": staged, "maxConcurrent": maxC},
			), nil
		},
	}
}

func swarmStatusTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "swarm_status",
		Label:         "swarm_status",
		Description:   "Inspect the live /swarm board (pending, running, done, failed units).",
		PromptSnippet: "Inspect live /swarm unit statuses.",
		Parameters:    json.RawMessage(`{"type":"object","properties":{}}`),
		ExecutionMode: "parallel",
		DefaultActive: new(false),
		Execute: func(ctx context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			ctrl.mu.Lock()
			if ctrl.swarm == nil {
				ctrl.mu.Unlock()
				return textResult("No /swarm session.", nil), nil
			}
			board := ctrl.swarm.board
			board.Units = slices.Clone(board.Units)
			ctrl.mu.Unlock()
			return textResult(marshalJSON(board), board), nil
		},
	}
}

func swarmCollectTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "swarm_collect",
		Label:         "swarm_collect",
		Description:   "Collect results from all completed /swarm units for synthesis. Pass optional synthesis markdown to persist SWARM_SYNTHESIS.md and conclude the /swarm run once all units have finished.",
		PromptSnippet: "Collect completed /swarm unit results and optionally record final synthesis.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"synthesis": { "type": "string", "description": "Optional final synthesis markdown. When provided (only after all units are done with zero failed units), writes SWARM_SYNTHESIS.md, runs the independent Swarm Auditor (when enabled), and marks the /swarm run complete." }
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
				Synthesis string `json:"synthesis"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &input); err != nil {
					return extension.AgentToolResult{}, fmt.Errorf("invalid swarm_collect arguments: %w", err)
				}
			}

			// Reap dead/expired SMAT peers before checking activePeersCount so crashed peers don't block pure-SMAT collect.
			ctrl.reapDeadActivePeers()

			ctrl.mu.Lock()
			if ctrl.swarm == nil {
				ctrl.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("no /swarm session")
			}
			swPtr := ctrl.swarm
			units := slices.Clone(ctrl.swarm.board.Units)
			boardNotes := slices.Clone(ctrl.swarm.board.BoardNotes)
			activePeersCount := len(ctrl.swarm.activePeers) + ctrl.swarm.inflightRecruits
			retiredPeers := make([]smatRetiredPeer, 0, len(ctrl.swarm.retiredPeers))
			for _, rp := range ctrl.swarm.retiredPeers {
				retiredPeers = append(retiredPeers, rp)
			}
			origObjective := ctrl.swarm.board.OriginalObjective
			if origObjective == "" {
				origObjective = ctrl.swarm.board.Objective
			}
			runDir := ctrl.swarmRunDir()
			ctrl.mu.Unlock()

			synthText := strings.TrimSpace(input.Synthesis)
			pending, running, _, failed := countSwarmUnits(units)
			if synthText != "" {
				if len(units) == 0 && len(retiredPeers) == 0 && activePeersCount == 0 {
					return extension.AgentToolResult{}, errors.New("cannot finalize /swarm synthesis with 0 dispatched units or recruited peers")
				}
				if pending > 0 || running > 0 || activePeersCount > 0 {
					return extension.AgentToolResult{}, fmt.Errorf("cannot finalize /swarm synthesis while %d unit(s) and %d recruited peer(s) are still active (wait for them to finish or retire)", pending+running, activePeersCount)
				}
				// µPi: /goal-level hardening — do not conclude /swarm while failed units remain unresolved.
				if failed > 0 {
					return extension.AgentToolResult{}, fmt.Errorf("cannot finalize /swarm synthesis while %d unit(s) have status=failed (retry failed units or fix and re-dispatch before finalizing)", failed)
				}
			}

			type collectedUnit struct {
				ID             string `json:"id"`
				Title          string `json:"title"`
				Status         string `json:"status"`
				WorktreeBranch string `json:"worktreeBranch,omitempty"`
				ResultPath     string `json:"resultPath,omitempty"`
				Summary        string `json:"summary,omitempty"`
				Error          string `json:"error,omitempty"`
			}
			out := make([]collectedUnit, 0, len(units))
			for _, u := range units {
				summary := u.Summary
				if summary == "" && u.ResultPath != "" {
					if data, err := os.ReadFile(u.ResultPath); err == nil {
						summary = strings.TrimSpace(string(data))
					}
				}
				out = append(out, collectedUnit{
					ID:             u.ID,
					Title:          u.Title,
					Status:         u.Status,
					WorktreeBranch: u.WorktreeBranch,
					ResultPath:     u.ResultPath,
					Summary:        summary,
					Error:          u.Error,
				})
			}

			// µPi: run independent scoped auditor (with Round 1 full rubric + Round 2+ delta continuity)
			// before accepting final /swarm synthesis.
			if synthText != "" && ctrl.config().Swarm.AuditorEnabled() {
				mgr := subagents.ForSession(ctrl.sess)
				if mgr == nil {
					return textResult("swarm_collect REJECTED: independent swarm auditor is enabled but subagents manager is unavailable.", map[string]any{"passed": false, "reason": "auditor_unavailable"}), nil
				}
				ledgerPath := ""
				if runDir != "" {
					ledgerPath = filepath.Join(runDir, "AUDIT_LEDGER.json")
				}
				ledger := loadAuditLedger(ledgerPath, "swarm")
				planRubric := ctrl.loadSessionPlanRubric()
				_, diffHash, _ := ctrl.captureWorkspaceDiff(ctx, "")

				var auditPrompt strings.Builder
				auditPrompt.WriteString("Perform an independent scoped audit of this /swarm run before allowing completion.\n")
				auditPrompt.WriteString("Verify the work the swarm was tasked with against the frozen scope and real test evidence.\n\n")
				fmt.Fprintf(&auditPrompt, "Original Objective (immutable): %s\n\n", origObjective)
				auditPrompt.WriteString(formatAuditContinuitySection(ledger, planRubric))
				auditPrompt.WriteString("\n")
				fmt.Fprintf(&auditPrompt, "Completed Units (%d):\n", len(out))
				for _, u := range out {
					fmt.Fprintf(&auditPrompt, "- [%s] %s (%s): %s\n", u.Status, u.ID, u.Title, truncateText(u.Summary, 400))
				}
				if len(retiredPeers) > 0 {
					fmt.Fprintf(&auditPrompt, "\nRetired Self-Managing Peers (%d):\n", len(retiredPeers))
					for _, rp := range retiredPeers {
						fmt.Fprintf(&auditPrompt, "- %s (%s): %s\n", rp.ID, rp.Role, truncateText(rp.Summary, 400))
					}
				}
				if bctx := formatBoardNotesContext(boardNotes, 20); bctx != "" {
					fmt.Fprintf(&auditPrompt, "\nShared Agent Board Notes:\n%s\n", bctx)
				}
				fmt.Fprintf(&auditPrompt, "\nCoordinator Synthesis (informational summary — audit against the Frozen Contract / Original Objective, NOT rhetorical adjectives here):\n%s\n\n", synthText)
				if ctrl.config().RetraceAuditEnabled() && ctrl.sess != nil {
					if retraceSummary := runRetraceBlindDiffSummary(ctx, mgr, ctrl.sess.CWD()); retraceSummary != "" {
						fmt.Fprintf(&auditPrompt, "RETRACE Blind Backward Diff Reconstruction (computed from the diff alone without seeing the objective — reconcile against the Original Objective):\n%s\n\n", retraceSummary)
					}
				}
				auditPrompt.WriteString("Finish by calling the verdict tool: decision \"pass\" (with any optional hardening notes in advisory_findings) when all required scope is verified and open blockers are resolved, or \"fail\" with clause-traced blocking_findings.")

				ares, aErr := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
					TypeName:      "auditor",
					Role:         "Swarm Auditor",
					Prompt:       auditPrompt.String(),
					OneShot:      true,
					SilentParent: true,
					Verdict:       true,
				})
				if aErr != nil {
					return textResult("swarm_collect REJECTED: independent swarm auditor failed to execute: "+aErr.Error(), map[string]any{"passed": false, "auditorError": aErr.Error()}), nil
				}
				recordAuditRound(ledger, ares.ID, diffHash, ares.Verdict)
				saveAuditLedger(ledgerPath, ledger)
				if !ares.Verdict.Passed() {
					return textResult("swarm_collect REJECTED by independent swarm auditor (round "+fmt.Sprintf("%d", len(ledger.Rounds))+").\nAddress ONLY the blocking findings below (do NOT expand scope for non-blocking advisories) and retry swarm_collect:\n\n"+ares.VerdictExplanation(), map[string]any{"passed": false, "round": len(ledger.Rounds), "auditorId": ares.ID, "verdict": ares.Verdict, "auditorOutput": strings.TrimSpace(ares.Output)}), nil
				}
			}

			synthPath := ""
			if synthText != "" {
				ctrl.mu.Lock()
				if ctrl.disposed || ctrl.swarm != swPtr || ctrl.swarm == nil || !ctrl.swarm.board.Active {
					ctrl.mu.Unlock()
					return extension.AgentToolResult{}, errors.New("/swarm session changed while swarm auditor was running")
				}
				ctrl.mu.Unlock()
				if runDir != "" {
					synthPath = filepath.Join(runDir, "SWARM_SYNTHESIS.md")
					_ = writeAtomicFile(synthPath, []byte(synthText+"\n"))
				}
				ctrl.stopSwarmScheduler()
				var activePeerIDs []string
				var preservePeerIDs []string
				ctrl.mu.Lock()
				if !ctrl.disposed && ctrl.swarm == swPtr && ctrl.swarm != nil && ctrl.swarm.board.Active {
					if synthPath != "" {
						ctrl.swarm.board.SynthesisPath = synthPath
					}
					ctrl.swarm.synthesisMarkdown = synthText
					ctrl.swarm.board.Active = false
					for id := range ctrl.swarm.activePeers {
						if id != "" && id != jobs.RootAgentID {
							activePeerIDs = append(activePeerIDs, id)
						}
					}
					for id := range ctrl.swarm.retiredPeers {
						if id != "" && id != jobs.RootAgentID {
							preservePeerIDs = append(preservePeerIDs, id)
						}
					}
					for _, u := range ctrl.swarm.board.Units {
						if u.Status == "done" && u.WorkerID != "" && u.WorkerID != jobs.RootAgentID {
							preservePeerIDs = append(preservePeerIDs, u.WorkerID)
						}
					}
					if len(activePeerIDs) > 0 && ctrl.activeMode == "swarm" {
						ctrl.releaseBoardClaimsByAuthorLocked(activePeerIDs...)
					}
					ctrl.swarm.activePeers = make(map[string]smatPeerInfo)
					ctrl.persistSwarmLocked()
				}
				verifyStarted := false
				verifyObj := ""
				if ctrl.activeMode == "swarm" && ctrl.swarm == swPtr {
					if started, obj := ctrl.triggerPostFormalVerifyLocked(); started {
						verifyStarted = true
						verifyObj = obj
					} else {
						ctrl.activeMode = ""
					}
				}
				ctrl.mu.Unlock()
				if mgr := subagents.ForSession(ctrl.sess); mgr != nil {
					for _, id := range activePeerIDs {
						mgr.PreserveWorktree(id, false)
						_ = mgr.KillSilent(id)
					}
					for _, id := range preservePeerIDs {
						_ = mgr.KillPreservingWorktreesSilent(id)
					}
				}
				ctrl.syncActiveWorkflowTools()
				ctrl.notify()
				if verifyStarted {
					ctrl.sendPostFormalVerifyFollowUp(verifyObj)
				}
			}

			payload := map[string]any{
				"units":         out,
				"boardNotes":    boardNotes,
				"synthesisPath": synthPath,
			}
			if len(retiredPeers) > 0 {
				payload["retiredPeers"] = retiredPeers
			}
			if synthText != "" {
				if synthPath != "" {
					return textResult(fmt.Sprintf("Swarm complete. Synthesis saved to %s.\n%s", synthPath, marshalJSON(payload)), payload), nil
				}
				return textResult(fmt.Sprintf("Swarm complete.\n%s", marshalJSON(payload)), payload), nil
			}
			return textResult(marshalJSON(payload), payload), nil
		},
	}
}

// ─── /swarm Slash Command ────────────────────────────────────────────────────

func registerSwarmCommand(pi extension.API) {
	pi.RegisterCommand("swarm", extension.CommandOptions{
		Description: "Start a Self-Managing Agent Team (/swarm <objective> | status | pause | resume | stop | retry-failed)",
		Group:       "Workflow",
		Handler: func(ctx context.Context, args string) error {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return err
			}
			ui := ctrl.uiContext(ctx)
			trimmed := strings.TrimSpace(args)
			lower := strings.ToLower(trimmed)

			switch {
			case lower == "stop" || lower == "off":
				ctrl.stopSwarm("Stopped by user")
				return nil
			case lower == "pause":
				if err := ctrl.pauseSwarm("Paused by user"); err != nil && ui != nil {
					ui.Notify("Cannot pause /swarm: "+err.Error(), "warning")
				}
				return nil
			case lower == "resume":
				if err := ctrl.resumeSwarm(); err != nil {
					if ui != nil {
						ui.Notify("Cannot resume /swarm: "+err.Error(), "error")
					}
					return nil
				}
				snap := ctrl.Snapshot()
				p, r, d, f := 0, 0, 0, 0
				obj := ""
				if snap.Swarm != nil {
					obj = snap.Swarm.OriginalObjective
					if obj == "" {
						obj = snap.Swarm.Objective
					}
					for _, u := range snap.Swarm.Units {
						switch u.Status {
						case "pending":
							p++
						case "running":
							r++
						case "done":
							d++
						case "failed":
							f++
						}
					}
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Resumed /swarm (%s): pending=%d, running=%d, done=%d, failed=%d.", obj, p, r, d, f), "info")
				}
				pi.SendUserMessage(fmt.Sprintf("Swarm resumed for objective: %s (pending=%d, running=%d, done=%d, failed=%d). The scheduler will dispatch pending units automatically; if 0 units are queued or all units are done, enqueue remaining units or run swarm_collect.", obj, p, r, d, f), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
				return nil
			case lower == "status" || trimmed == "":
				ctrl.mu.Lock()
				var msg string
				switch {
				case ctrl.swarm == nil:
					msg = "No active /swarm run. Start one with: /swarm <objective>"
				case ctrl.swarm.board.Active:
					p, r, d, f := countSwarmUnits(ctrl.swarm.board.Units)
					msg = fmt.Sprintf("Swarm active (%s): %d units (pending=%d, running=%d, done=%d, failed=%d)",
						ctrl.swarm.board.Objective, len(ctrl.swarm.board.Units), p, r, d, f)
				case ctrl.swarm.board.Paused:
					p, r, d, f := countSwarmUnits(ctrl.swarm.board.Units)
					msg = fmt.Sprintf("Swarm paused (%s): %d units (pending=%d, running=%d, done=%d, failed=%d). Run /swarm resume to continue.",
						ctrl.swarm.board.Objective, len(ctrl.swarm.board.Units), p, r, d, f)
				default:
					p, r, d, f := countSwarmUnits(ctrl.swarm.board.Units)
					msg = fmt.Sprintf("Last /swarm (%s, inactive): %d units (pending=%d, running=%d, done=%d, failed=%d)",
						ctrl.swarm.board.Objective, len(ctrl.swarm.board.Units), p, r, d, f)
				}
				ui := ctrl.lastUI
				ctrl.mu.Unlock()
				if ui != nil {
					ui.Notify(msg, "info")
				}
				return nil
			case lower == "retry-failed":
				requeued := ctrl.retrySwarmUnits("")
				ctrl.mu.Lock()
				ui := ctrl.lastUI
				ctrl.mu.Unlock()
				if ui != nil {
					ui.Notify(fmt.Sprintf("Re-queued %d failed swarm unit(s).", requeued), "info")
				}
				return nil
			default:
				ctrl.startSwarm(trimmed)
				pi.SendUserMessage(fmt.Sprintf("Start /swarm for: %s", trimmed), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
				return nil
			}
		},
	})
}

// retrySwarmUnits re-queues failed swarm units (all failed units when unitID == "", or a single matching unit).
// µPi: shared by /swarm retry-failed and Desktop UI swarm_retry_failed action.
func (c *Controller) retrySwarmUnits(unitID string) int {
	targetID := strings.TrimSpace(unitID)

	c.mu.Lock()
	if c.disposed || c.swarm == nil {
		c.mu.Unlock()
		return 0
	}
	hasMatch := false
	for _, u := range c.swarm.board.Units {
		if u.Status == "failed" && (targetID == "" || u.ID == targetID) {
			hasMatch = true
			break
		}
	}
	var prevMode string
	needDeactivate := hasMatch && c.activeMode != "" && c.activeMode != "swarm"
	if needDeactivate {
		prevMode = c.activeMode
	}
	c.mu.Unlock()

	if !hasMatch {
		return 0
	}
	deactivatedMode := ""
	if needDeactivate {
		deactivatedMode = prevMode
		c.deactivateOtherModes("swarm")
	}
	c.ensureTeamworkChildToolsRegistered()

	requeued := 0
	reactivated := false
	for {
		c.mu.Lock()
		if c.disposed || c.swarm == nil {
			c.mu.Unlock()
			return 0
		}
		if deactivatedMode != "" && c.activeMode == deactivatedMode {
			c.mu.Unlock()
			return 0
		}
		hasMatch = false
		for _, u := range c.swarm.board.Units {
			if u.Status == "failed" && (targetID == "" || u.ID == targetID) {
				hasMatch = true
				break
			}
		}
		if !hasMatch {
			c.mu.Unlock()
			return 0
		}
		if c.activeMode != "" && c.activeMode != "swarm" {
			prevMode := c.activeMode
			deactivatedMode = prevMode
			c.mu.Unlock()
			c.deactivateOtherModes("swarm")
			continue
		}
		deactivatedMode = ""
		if c.swarm.nextRetryAt == nil {
			c.swarm.nextRetryAt = make(map[string]time.Time)
		}
		type staleWT struct {
			path   string
			branch string
		}
		var staleWorktrees []staleWT
		for i := range c.swarm.board.Units {
			u := &c.swarm.board.Units[i]
			if u.Status != "failed" {
				continue
			}
			if targetID != "" && u.ID != targetID {
				continue
			}
			if u.WorktreePath != "" || u.WorktreeBranch != "" {
				staleWorktrees = append(staleWorktrees, staleWT{path: u.WorktreePath, branch: u.WorktreeBranch})
			}
			u.Status = "pending"
			u.WorkerID = ""
			u.WorktreePath = ""
			u.WorktreeBranch = ""
			u.Error = ""
			u.StartedAt = nil
			u.CompletedAt = nil
			u.Retries = 0
			delete(c.swarm.nextRetryAt, u.ID)
			requeued++
		}
		if requeued > 0 {
			if !c.swarm.board.Active || c.activeMode != "swarm" {
				c.swarm.board.Active = true
				c.swarm.board.Paused = false
				c.activeMode = "swarm"
				reactivated = true
			}
			c.swarm.notified = false
			c.swarm.settleNudges = 0
			c.persistSwarmLocked()
		}
		c.mu.Unlock()
		if c.sess != nil {
			cwd := c.sess.CWD()
			for _, wt := range staleWorktrees {
				subagents.RemoveWorktree(context.Background(), cwd, wt.path, wt.branch)
			}
		}
		break
	}

	if requeued > 0 {
		if reactivated {
			c.syncActiveWorkflowTools()
		}
		if schedCtx := c.ensureSwarmSchedulerRunning(); schedCtx != nil {
			c.swarmTick(schedCtx)
		}
		c.notify()
	}
	return requeued
}
