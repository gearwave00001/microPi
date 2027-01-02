package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// µPi: Self-Managing Agent Team (SMAT, arXiv:2612.34628v1) primitives powering /swarm.
// Every /swarm member holds equal authority to shape the team (team_recruit, wait,
// team_wake, team_retire, team_peers) and curate shared context (board_post with "claim",
// board_search, board_edit, board_delete).

const defaultSMATMaxActivePeers = 12

type smatPeerInfo struct {
	ID             string    `json:"id"`
	Role           string    `json:"role"`
	RecruitedBy    string    `json:"recruitedBy"`
	Workspace      string    `json:"workspace,omitempty"`
	WorktreePath   string    `json:"worktreePath,omitempty"`
	WorktreeBranch string    `json:"worktreeBranch,omitempty"`
	Forked         bool      `json:"forked,omitempty"`
	JoinedAt       time.Time `json:"joinedAt"`
}

type smatRetiredPeer struct {
	ID          string    `json:"id"`
	Role        string    `json:"role"`
	RecruitedBy string    `json:"recruitedBy,omitempty"`
	Forked      bool      `json:"forked,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	RetiredAt   time.Time `json:"retiredAt"`
}

func (c *Controller) isSwarmPeerRetiredLocked(peerID string) bool {
	if c.swarm == nil || strings.TrimSpace(peerID) == "" || peerID == jobs.RootAgentID {
		return false
	}
	_, retired := c.swarm.retiredPeers[peerID]
	return retired
}

func (c *Controller) isSwarmPeerRetired(peerID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "swarm" {
		return false
	}
	return c.isSwarmPeerRetiredLocked(peerID)
}

func (c *Controller) smatChildTools(mgr *subagents.Manager, agentID, role string, canBashChain bool) []extension.ToolDefinition {
	author := strings.TrimSpace(agentID)
	if author == "" {
		author = strings.TrimSpace(role)
	}
	tools := []extension.ToolDefinition{
		c.makeTeamRecruitTool(mgr, agentID),
		c.makeTeamWakeTool(mgr, agentID),
		c.makeTeamRetireTool(mgr, agentID, role),
		c.makeTeamPeersTool(),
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

func (c *Controller) makeTeamRecruitTool(mgr *subagents.Manager, recruiterID string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_recruit",
		Label:         "team_recruit",
		Description:   "Recruit a new equal-authority peer into the active /swarm self-managing team with a handoff note and choice of forked or fresh context (SMAT Table 6).",
		PromptSnippet: "Recruit an equal-authority teammate (forked or fresh) with a handoff note.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"role": { "type": "string", "description": "Short focus/role for the new peer (e.g. 'Parser Engineer', 'Test Verifier')." },
				"handoff": { "type": "string", "description": "Concise handoff note explaining what the peer owns, relevant contracts, and what done looks like." },
				"fork": { "type": "boolean", "description": "If true, inherit the recruiter's conversation history prefix (KV-cache fork); if false (default), start fresh." },
				"workspace": { "type": "string", "enum": ["worktree", "inherit"], "description": "Workspace mode: 'worktree' (default, isolated git worktree for safe parallel edits) or 'inherit'." },
				"model": { "type": "string", "description": "Optional model override for the new peer." }
			},
			"required": ["role", "handoff"],
			"additionalProperties": false
		}`),
		ExecutionMode: "sequential",
		Execute: func(ctx context.Context, _ string, raw json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			if mgr == nil && c.sess != nil {
				mgr = subagents.ForSession(c.sess)
			}
			if mgr == nil {
				return extension.AgentToolResult{}, errors.New("team_recruit: subagent manager unavailable")
			}
			var input struct {
				Role      string `json:"role"`
				Handoff   string `json:"handoff"`
				Fork      bool   `json:"fork"`
				Workspace string `json:"workspace"`
				Model     string `json:"model"`
			}
			if err := json.Unmarshal(raw, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid team_recruit arguments: %w", err)
			}
			role := strings.TrimSpace(input.Role)
			handoff := strings.TrimSpace(input.Handoff)
			if role == "" || handoff == "" {
				return extension.AgentToolResult{}, errors.New("team_recruit: role and handoff are required")
			}
			workspace := strings.ToLower(strings.TrimSpace(input.Workspace))
			if workspace == "" {
				workspace = "worktree"
			}
			if workspace != "worktree" && workspace != "inherit" {
				return extension.AgentToolResult{}, fmt.Errorf("team_recruit: invalid workspace %q (must be 'worktree' or 'inherit')", workspace)
			}

			recruiter := strings.TrimSpace(recruiterID)
			if recruiter == "" {
				recruiter = jobs.RootAgentID
			}

			// Reap any dead/expired peers before checking the maxPeers cap so crashed peers do not wedge recruiting.
			c.reapDeadActivePeers()

			c.mu.Lock()
			sw := c.swarm
			if c.activeMode != "swarm" || sw == nil || !sw.board.Active {
				c.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("team_recruit requires an active /swarm session")
			}
			if c.isSwarmPeerRetiredLocked(recruiter) {
				c.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("team_recruit rejected: peer %s has already retired", recruiter)
			}
			if sw.activePeers == nil {
				sw.activePeers = make(map[string]smatPeerInfo)
			}
			if sw.retiredPeers == nil {
				sw.retiredPeers = make(map[string]smatRetiredPeer)
			}
			maxPeers := sw.maxPeers
			if maxPeers <= 0 {
				maxPeers = max(sw.board.MaxConcurrent, defaultSMATMaxActivePeers)
				sw.maxPeers = maxPeers
			}
			if maxPeers > 0 && len(sw.activePeers)+sw.inflightRecruits >= maxPeers {
				c.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("team_recruit: active /swarm peer cap (%d) reached; retire finished peers before recruiting more", maxPeers)
			}
			sw.inflightRecruits++
			if input.Fork && recruiter != jobs.RootAgentID {
				if sw.inflightForkRecruiters == nil {
					sw.inflightForkRecruiters = make(map[string]int)
				}
				sw.inflightForkRecruiters[recruiter]++
			}
			objective := sw.board.Objective
			notesSnap := slices.Clone(sw.board.BoardNotes)
			c.mu.Unlock()

			reserved := true
			releaseReservationLocked := func() {
				if sw.inflightRecruits > 0 {
					sw.inflightRecruits--
				}
				if input.Fork && recruiter != jobs.RootAgentID && sw.inflightForkRecruiters != nil {
					if sw.inflightForkRecruiters[recruiter] <= 1 {
						delete(sw.inflightForkRecruiters, recruiter)
					} else {
						sw.inflightForkRecruiters[recruiter]--
					}
				}
			}
			defer func() {
				if reserved {
					c.mu.Lock()
					releaseReservationLocked()
					c.mu.Unlock()
				}
			}()

			var prompt strings.Builder
			fmt.Fprintf(&prompt, "You have been recruited into a Self-Managing Agent Team (/swarm) as %q by %s.\n", role, recruiter)
			if objective != "" {
				fmt.Fprintf(&prompt, "Team Objective: %s\n", objective)
			}
			fmt.Fprintf(&prompt, "\nHandoff from %s:\n%s\n", recruiter, handoff)
			prompt.WriteString("\nYou hold EQUAL team authority:\n")
			prompt.WriteString("- Use board_search / board_post (kind: \"claim\" before editing) / board_edit / board_delete to keep shared context crisp and accurate.\n")
			prompt.WriteString("- Use team_recruit to bring in help if your work fans out, wait when blocked on a peer, team_wake to wake a waiting peer, and team_retire(summary) once your part is verified complete (releases your open claims).\n")
			if len(notesSnap) > 0 {
				prompt.WriteString("\nRecent Shared Board Notes:\n" + formatBoardNotesContext(notesSnap, 12))
			}

			// Only set ParentID when forking context from the recruiter; fresh peers are
			// independent so killing a finished swarm_dispatch unit never cascade-kills them.
			parentID := ""
			if input.Fork && recruiter != jobs.RootAgentID {
				parentID = recruiter
			}
			// Flat equal-authority peer: keep Depth=1 so chained peer-to-peer recruiting
			// is bounded by maxPeers / MaxConcurrent rather than failing on depth nesting.
			res, err := mgr.Invoke(ctx, subagents.InvokeSpec{
				TypeName:     "implementer",
				Role:         role,
				Prompt:       prompt.String(),
				Model:        strings.TrimSpace(input.Model),
				Workspace:    workspace,
				Fork:         input.Fork,
				ParentID:     parentID,
				Depth:        1,
				KeepWorktree: workspace == "worktree",
			})
			if err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("team_recruit failed: %w", err)
			}

			peer := smatPeerInfo{
				ID:             res.ID,
				Role:           role,
				RecruitedBy:    recruiter,
				Workspace:      res.Workspace,
				WorktreePath:   res.WorktreePath,
				WorktreeBranch: res.WorktreeBranch,
				Forked:         input.Fork,
				JoinedAt:       time.Now().UTC(),
			}
			c.mu.Lock()
			releaseReservationLocked()
			reserved = false
			stillSameSwarm := !c.disposed && c.activeMode == "swarm" && c.swarm == sw && sw.board.Active
			if stillSameSwarm {
				sw.activePeers[res.ID] = peer
				sw.settleNudges = 0
				c.persistSwarmLocked()
			}
			c.mu.Unlock()
			if !stillSameSwarm {
				// /swarm was stopped or restarted while mgr.Invoke was in flight — clean up orphan immediately.
				mgr.PreserveWorktree(res.ID, false)
				_ = mgr.KillSilent(res.ID)
				return extension.AgentToolResult{}, errors.New("team_recruit aborted: /swarm session was stopped or restarted while recruiting")
			}
			c.notify()

			return textResult(
				fmt.Sprintf("Recruited equal peer %s (%s, workspace=%s, fork=%v, branch=%s). Use team_wake(%q, ...) or board_post to coordinate.",
					res.ID, role, res.Workspace, input.Fork, res.WorktreeBranch, res.ID),
				peer,
			), nil
		},
	}
}

func (c *Controller) makeTeamWakeTool(mgr *subagents.Manager, senderID string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_wake",
		Label:         "team_wake",
		Description:   "Wake a waiting teammate with a message so it resumes immediately with its context intact (SMAT Table 6: Wake).",
		PromptSnippet: "Wake a waiting teammate with a message and intact context.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"peer_id": { "type": "string", "description": "Subagent ID of the peer to wake (e.g. 'sub2') or 'root'." },
				"message": { "type": "string", "description": "Concise update explaining why you are waking the peer (e.g. dependency ready, review requested)." }
			},
			"required": ["peer_id", "message"],
			"additionalProperties": false
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, raw json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			if mgr == nil && c.sess != nil {
				mgr = subagents.ForSession(c.sess)
			}
			if mgr == nil {
				return extension.AgentToolResult{}, errors.New("team_wake: subagent manager unavailable")
			}
			var input struct {
				PeerID  string `json:"peer_id"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(raw, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid team_wake arguments: %w", err)
			}
			peerID := strings.TrimSpace(input.PeerID)
			msg := strings.TrimSpace(input.Message)
			if peerID == "" || msg == "" {
				return extension.AgentToolResult{}, errors.New("team_wake: peer_id and message are required")
			}
			from := strings.TrimSpace(senderID)
			if from == "" {
				from = jobs.RootAgentID
			}
			c.mu.Lock()
			if c.activeMode != "swarm" || c.swarm == nil || !c.swarm.board.Active {
				c.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("team_wake requires an active /swarm session")
			}
			if c.isSwarmPeerRetiredLocked(from) {
				c.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("team_wake rejected: peer %s has already retired", from)
			}
			if c.isSwarmPeerRetiredLocked(peerID) {
				c.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("team_wake rejected: target peer %s has already retired", peerID)
			}
			c.mu.Unlock()
			delivered, err := mgr.SendMessage(from, peerID, msg)
			if err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("team_wake(%s): %w", peerID, err)
			}
			return textResult(fmt.Sprintf("Woke peer %s (message %s delivered).", peerID, delivered.ID), delivered), nil
		},
	}
}

func (c *Controller) makeTeamRetireTool(mgr *subagents.Manager, selfID, selfRole string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_retire",
		Label:         "team_retire",
		Description:   "Retire permanently from the /swarm team after finishing your slice: releases all your open board claims and posts a concise handoff note (SMAT Table 6: Retire).",
		PromptSnippet: "Retire cleanly from the team and release all open board claims.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"summary": { "type": "string", "description": "Concise handoff summary of what you completed, verified, and left in your worktree/branch." }
			},
			"required": ["summary"],
			"additionalProperties": false
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, raw json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Summary string `json:"summary"`
			}
			if err := json.Unmarshal(raw, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid team_retire arguments: %w", err)
			}
			summary := strings.TrimSpace(input.Summary)
			if summary == "" {
				return extension.AgentToolResult{}, errors.New("team_retire: summary is required")
			}

			peerID := strings.TrimSpace(selfID)
			if peerID == "" || peerID == jobs.RootAgentID {
				return extension.AgentToolResult{}, errors.New("team_retire is for recruited peer subagents; use /swarm stop or swarm_collect from root")
			}

			if mgr == nil && c.sess != nil {
				mgr = subagents.ForSession(c.sess)
			}
			var worktreeNote string
			var recruitedBy string
			var forked bool
			c.mu.Lock()
			if c.activeMode != "swarm" || c.swarm == nil || !c.swarm.board.Active {
				c.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("team_retire requires an active /swarm session")
			}
			if c.isSwarmPeerRetiredLocked(peerID) {
				c.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("team_retire: peer %s has already retired", peerID)
			}
			if c.swarm.retiredPeers == nil {
				c.swarm.retiredPeers = make(map[string]smatRetiredPeer)
			}
			if info, ok := c.swarm.activePeers[peerID]; ok {
				if info.WorktreeBranch != "" {
					worktreeNote = fmt.Sprintf(" (branch: %s)", info.WorktreeBranch)
				}
				recruitedBy = info.RecruitedBy
				forked = info.Forked
				delete(c.swarm.activePeers, peerID)
			}
			c.swarm.retiredPeers[peerID] = smatRetiredPeer{
				ID:          peerID,
				Role:        selfRole,
				RecruitedBy: recruitedBy,
				Forked:      forked,
				Summary:     summary,
				RetiredAt:   time.Now().UTC(),
			}
			c.syncSwarmRetiredPeersLocked()
			released := c.releaseBoardClaimsByAuthorLocked(peerID)
			c.persistSwarmLocked()
			c.mu.Unlock()

			c.notify()

			handoffTopic := fmt.Sprintf("Retired: %s", peerID)
			if selfRole != "" {
				handoffTopic = fmt.Sprintf("Retired: %s (%s)", peerID, selfRole)
			}
			_, _ = c.postBoardNote("handoff", handoffTopic, summary+worktreeNote, peerID)

			if peerID != jobs.RootAgentID && mgr != nil {
				_, _ = mgr.SendMessage(peerID, jobs.RootAgentID, fmt.Sprintf("[Swarm Retire %s%s] %s (released %d open claim(s)).", peerID, worktreeNote, summary, released))
			}

			return textResult(
				fmt.Sprintf("Retired %s from /swarm team: released %d open claim(s) and posted handoff to the shared board. End your turn now without further tool calls.", peerID, released),
				map[string]any{"retired": true, "peerId": peerID, "releasedClaims": released},
			), nil
		},
	}
}

func (c *Controller) makeTeamPeersTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_peers",
		Label:         "team_peers",
		Description:   "List active and retired self-managing peers in the current /swarm team.",
		PromptSnippet: "List active and retired /swarm teammates.",
		Parameters:    json.RawMessage(`{"type":"object","properties":{}}`),
		ExecutionMode: "parallel",
		Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			c.reapDeadActivePeers()
			c.mu.Lock()
			if c.swarm == nil {
				c.mu.Unlock()
				return textResult("No /swarm team state.", map[string]any{}), nil
			}
			active := make([]smatPeerInfo, 0, len(c.swarm.activePeers))
			for _, p := range c.swarm.activePeers {
				active = append(active, p)
			}
			retired := make([]smatRetiredPeer, 0, len(c.swarm.retiredPeers))
			for _, p := range c.swarm.retiredPeers {
				retired = append(retired, p)
			}
			maxPeers := c.swarm.maxPeers
			c.mu.Unlock()

			slices.SortFunc(active, func(a, b smatPeerInfo) int {
				if a.JoinedAt.Before(b.JoinedAt) {
					return -1
				}
				if a.JoinedAt.After(b.JoinedAt) {
					return 1
				}
				return strings.Compare(a.ID, b.ID)
			})
			slices.SortFunc(retired, func(a, b smatRetiredPeer) int {
				if a.RetiredAt.Before(b.RetiredAt) {
					return -1
				}
				if a.RetiredAt.After(b.RetiredAt) {
					return 1
				}
				return strings.Compare(a.ID, b.ID)
			})

			out := map[string]any{
				"activePeers":  active,
				"retiredPeers": retired,
				"maxPeers":     maxPeers,
			}
			return textResult(marshalJSON(out), out), nil
		},
	}
}

func teamRecruitRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeTeamRecruitTool(nil, jobs.RootAgentID)
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		mgr := subagents.ForSession(ctrl.sess)
		return ctrl.makeTeamRecruitTool(mgr, jobs.RootAgentID).Execute(ctx, id, args, upd)
	}
	return def
}

func teamWakeRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeTeamWakeTool(nil, jobs.RootAgentID)
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		mgr := subagents.ForSession(ctrl.sess)
		return ctrl.makeTeamWakeTool(mgr, jobs.RootAgentID).Execute(ctx, id, args, upd)
	}
	return def
}

func teamPeersRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeTeamPeersTool()
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeTeamPeersTool().Execute(ctx, id, args, upd)
	}
	return def
}
