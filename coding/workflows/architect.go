package workflows

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

const architectReadOnlyPromptBase = `[WORKFLOW: /architect MODE — STRICT READ-ONLY (HYDRA + GRILL + LEAN PLAN)]
You are in strict read-only architecture & planning mode. File modifications (edit, write, mutating bash, write-enabled subagents) are BLOCKED.

Follow this 3-phase workflow:`

func buildArchitectReadOnlyPrompt(peers int, fast bool, peerRoutes []string) string {
	var b strings.Builder
	b.WriteString(architectReadOnlyPromptBase)
	b.WriteString("\n\nPhase 1 — Parallel Read-Only Discovery (Hydra):")
	switch {
	case len(peerRoutes) > 0:
		// Capacity-blind fan-out: one peer per configured route, each
		// with the identical brief and an explicit host pin. A full
		// route queues — never rebalance onto another route, because
		// the point is a different opinion from every configured model.
		fmt.Fprintf(&b, "\n- FAN-OUT: launch exactly one read-only peer per route in %s via invoke_subagent (type_name: research or architect), each with host set to its route and the IDENTICAL brief. Do not split the work into different angles per peer — give every route the same question so their opinions are comparable. If a route is full, let the launch queue; never move a peer to a different route. Peers may cross-check findings via send_message.", strings.Join(peerRoutes, ", "))
	case peers >= 2:
		fmt.Fprintf(&b, "\n- Launch %d parallel read-only peers via invoke_subagent (e.g. research / architect) covering distinct angles: codebase architecture & affected files, existing tests/invariants/edge cases, and web_search/web_fetch docs when external APIs or libraries are involved. Peers may cross-check findings via send_message.", peers)
	default:
		b.WriteString("\n- Explore the codebase thoroughly using read, grep, find, project_search, read-only bash, and web_search/web_fetch when external docs are relevant.")
	}
	b.WriteString("\n- Never ask the user any question that can be answered directly from the codebase.")

	b.WriteString("\n\nPhase 2 — Structured Design Interview (Grill-Me):")
	if fast {
		b.WriteString("\n- Fast mode active (--fast): skip the multi-turn interview unless a critical requirement cannot be resolved from the codebase.")
	} else {
		b.WriteString("\n- Based on Phase 1's verified findings, ask ONE focused decision question at a time using ask_question to walk down every unresolved design branch, dependency, and trade-off.")
		b.WriteString("\n- Put your recommended choice first (recommended: true) with concise trade-offs, and keep prose minimal between questions.")
		b.WriteString("\n- Stop interviewing as soon as all key architectural decisions are locked.")
	}

	b.WriteString("\n\nPhase 3 — Lean Executable Plan:")
	b.WriteString("\n- Apply Lean Software Development principles:")
	b.WriteString("\n  * Locked Decisions: summarize every decision settled in Phase 2 with brief rationale.")
	b.WriteString("\n  * Eliminate waste: include an explicit \"Out of Scope / Waste\" section listing what NOT to build or refactor.")
	b.WriteString("\n  * Small vertical slices: break work into small, independently verifiable slices with explicit file ownership per slice so parallel workers do not collide.")
	b.WriteString("\n  * Build quality in: specify concrete verification commands/tests per slice.")
	b.WriteString("\n  * Defer irreversible commitments until facts are verified from the codebase.")
	b.WriteString("\n- Call plan_update with a clear title, full Markdown plan, and concrete ordered implementation steps.")
	b.WriteString("\n  The plan is stored in session artifacts (not inside the git repository).")
	b.WriteString("\n- Keep your final summary concise — the user will review and approve the plan before execution begins.")
	return b.String()
}

func parseArchitectArgs(raw string, defaultPeers int) (task string, peers int, fast bool) {
	if defaultPeers < 1 {
		defaultPeers = defaultHydraPeers
	}
	peers = defaultPeers
	tokens := strings.Fields(strings.TrimSpace(raw))
	var rest []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		lower := strings.ToLower(tok)
		switch {
		case lower == "--fast" || lower == "-f":
			fast = true
		case lower == "--peers" || lower == "-p":
			if i+1 < len(tokens) {
				if n, err := strconv.Atoi(tokens[i+1]); err == nil && n >= 1 {
					if n > maxHydraPeers {
						n = maxHydraPeers
					}
					peers = n
					i++
					continue
				}
			}
			rest = append(rest, tok)
		case strings.HasPrefix(lower, "--peers="):
			val := strings.TrimPrefix(lower, "--peers=")
			if n, err := strconv.Atoi(val); err == nil && n >= 1 {
				if n > maxHydraPeers {
					n = maxHydraPeers
				}
				peers = n
				continue
			}
			rest = append(rest, tok)
		default:
			rest = append(rest, tok)
		}
	}
	return strings.TrimSpace(strings.Join(rest, " ")), peers, fast
}

func (c *Controller) startArchitect(task string, peers int, fast bool) {
	c.deactivateOtherModes("architect")
	c.mu.Lock()
	c.activeMode = "architect"
	c.architectPeers = peers
	c.architectFast = fast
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

func (c *Controller) exitArchitect() {
	c.mu.Lock()
	if c.plan != nil {
		c.syncPlanFromDiskLocked()
		c.plan.Active = false
		c.plan.Executing = false
		c.plan.AwaitApprove = false
		c.persistPlanLocked()
	}
	if c.activeMode == "architect" {
		c.activeMode = ""
	}
	c.architectPeers = 0
	c.architectFast = false
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) architectContextMessage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "architect" || c.plan == nil {
		return ""
	}
	if c.plan.Active && !c.plan.Executing {
		peers := c.architectPeers
		if peers <= 0 {
			peers = c.config().Hydra.DefaultPeers
			if peers <= 0 {
				peers = defaultHydraPeers
			}
		}
		msg := buildArchitectReadOnlyPrompt(peers, c.architectFast, c.config().Hydra.PeerRoutes)
		if c.plan.Title != "" {
			msg += "\n\nCurrent architecture topic: " + c.plan.Title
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

func registerArchitectCommand(pi extension.API) {
	pi.RegisterCommand("architect", extension.CommandOptions{
		Description: "3-phase strict read-only planning (Hydra discovery -> Grill-Me interview -> Lean plan + approval) (/architect [--fast] [--peers N] [task|status|approve|exit])",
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
				ctrl.exitArchitect()
				if ui != nil {
					ui.Notify("Exited /architect mode.", "info")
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
						ui.Notify("No architecture plan in this session.", "info")
					}
					return nil
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Architect plan %q: %d steps (active=%v, executing=%v, artifact=%s)",
						snap.Plan.Title, len(snap.Plan.Steps), snap.Plan.Active, snap.Plan.Executing, snap.Plan.ArtifactPath), "info")
				}
				return nil
			}
			defaultPeers := ctrl.config().Hydra.DefaultPeers
			if defaultPeers <= 0 {
				defaultPeers = defaultHydraPeers
			}
			task, peers, fast := parseArchitectArgs(trimmed, defaultPeers)
			ctrl.startArchitect(task, peers, fast)
			if ui != nil {
				if fast {
					ui.Notify(fmt.Sprintf("Entered /architect mode (strict read-only, fast, %d discovery peer(s)).", peers), "info")
				} else {
					ui.Notify(fmt.Sprintf("Entered /architect mode (strict read-only: Hydra %d peers -> Grill-Me -> Lean Plan).", peers), "info")
				}
			}
			if task != "" {
				var prompt string
				if fast {
					prompt = fmt.Sprintf("Run /architect (--fast) for: %s\n\nExplore the codebase read-only first using parallel discovery peers where helpful, skip lengthy interviewing unless critically blocked, then persist the Lean plan via plan_update.", task)
				} else {
					prompt = fmt.Sprintf("Run the 3-phase /architect workflow for: %s\n\n1. Start with parallel read-only discovery (Hydra) so you only ask what cannot be answered from code.\n2. Walk through unresolved design decisions one focused question at a time via ask_question (Grill-Me).\n3. Persist the complete Lean plan via plan_update for approval.", task)
				}
				pi.SendUserMessage(prompt, &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
			}
			return nil
		},
	})
}
