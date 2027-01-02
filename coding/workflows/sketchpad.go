package workflows

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// µPi: /sketchpad — light, strict read-only planning mode: parallel
// discovery, a structured decision interview, then a Lean plan for
// human approval. No Z3, no spec graph, no solver gates; that is
// /formal-design's job. Reintroduced from the removed /architect mode
// as a µPi divergence, renamed so the mode is not confused with the
// "architect" peer role it launches.

const sketchpadReadOnlyPromptBase = `[WORKFLOW: /sketchpad MODE — STRICT READ-ONLY (DISCOVERY + GRILL + LEAN PLAN)]
You are in strict read-only architecture & planning mode. File modifications (edit, write, mutating bash, write-enabled subagents) are BLOCKED.

Follow this 3-phase workflow:`

func buildSketchpadPrompt(peers int, fast bool, shape fanOutShape, routes []string) string {
	var b strings.Builder
	b.WriteString(sketchpadReadOnlyPromptBase)
	b.WriteString("\n\nPhase 1 — Parallel Read-Only Discovery:")
	switch {
	case shape == fanOutFocusPanel && len(routes) > 0:
		// µPi: focus-panel — every route answers the identical brief,
		// so differences reflect the model, not the question.
		fmt.Fprintf(&b, "\n- FOCUS-PANEL: launch exactly one read-only peer per route (%s) via invoke_subagent (type_name: research or architect), each with the IDENTICAL brief and %s. Do not split the work into different angles per peer — give every route the same question so their opinions are comparable.", fanOutRouteList(routes), fanOutRoutePin(routes))
	case shape == fanOutCouncil && len(routes) > 0:
		// µPi: council — the full angle set goes to every route,
		// dispatched angle-by-angle so a full route queues per wave.
		fmt.Fprintf(&b, "\n- COUNCIL: decompose discovery into %d distinct angles (codebase architecture & affected files, existing tests/invariants/edge cases, web_search/web_fetch docs when external APIs or libraries are involved). Dispatch angle-by-angle: for each angle, launch one read-only peer per route (%s) via invoke_subagent (type_name: research or architect) with %s, and collect the wave before dispatching the next angle. Every route sees the full angle set — do not move a peer to a different route.", peers, fanOutRouteList(routes), fanOutRoutePin(routes))
	case peers >= 2:
		fmt.Fprintf(&b, "\n- Launch %d parallel read-only peers via invoke_subagent (e.g. research / architect) covering distinct angles: codebase architecture & affected files, existing tests/invariants/edge cases, and web_search/web_fetch docs when external APIs or libraries are involved. When peers >= 3, assign one peer the challenger stance (type_name: challenger) to hunt failure modes, race conditions, and simpler alternatives.", peers)
	default:
		b.WriteString("\n- Explore the codebase thoroughly using read, grep, find, project_search, read-only bash, and web_search/web_fetch when external docs are relevant.")
	}
	b.WriteString("\n- Peer cross-checking: once peers report initial findings, have them challenge each other's assumptions via send_message (1-2 bounded rounds, citing exact file:line evidence), then synthesize a consensus/dissent table before Phase 2. Interview only about points peers disagreed on or could not answer from the codebase — never ask the user a question a peer already answered.")
	b.WriteString("\n- Never ask the user any question that can be answered directly from the codebase.")

	b.WriteString("\n\nPhase 2 — Structured Design Interview (Grill-Me):")
	if fast {
		b.WriteString("\n- Fast mode active (--fast): skip the multi-turn interview unless a critical requirement cannot be resolved from the codebase.")
	} else {
		b.WriteString("\n- Based on Phase 1's verified findings and the consensus/dissent table, ask ONE focused decision question at a time using ask_question to walk down every unresolved design branch, dependency, and trade-off.")
		b.WriteString("\n- Put your recommended choice first (recommended: true) with concise trade-offs, and keep prose minimal between questions.")
		b.WriteString("\n- Stop interviewing as soon as all key architectural decisions are locked.")
	}

	b.WriteString("\n\nPhase 3 — Lean Executable Plan:")
	b.WriteString("\n- Apply Lean Software Development principles:")
	b.WriteString("\n  * Locked Decisions: summarize every decision settled in Phase 2 with brief rationale.")
	b.WriteString("\n  * Assumptions: list every assumption the plan rests on that the codebase did not verify.")
	b.WriteString("\n  * Sources: name which discovery peers/routes answered and where they disagreed, so the reader knows which opinions the plan rests on.")
	b.WriteString("\n  * Eliminate waste: include an explicit \"Out of Scope / Waste\" section listing what NOT to build or refactor.")
	b.WriteString("\n  * Small vertical slices: break work into small, independently verifiable slices with explicit file ownership per slice so parallel workers do not collide.")
	b.WriteString("\n  * Build quality in: specify concrete verification commands/tests per slice.")
	b.WriteString("\n  * Defer irreversible commitments until facts are verified from the codebase.")
	b.WriteString("\n- Call plan_update with a clear title, full Markdown plan, and concrete ordered implementation steps.")
	b.WriteString("\n  The plan is stored in session artifacts (not inside the git repository).")
	b.WriteString("\n- Keep your final summary concise — the user will review and approve the plan before execution begins.")
	return b.String()
}

func parseSketchpadArgs(raw string, defaultPeers int) (task string, peers int, fast bool, shape fanOutShape, ok bool) {
	if defaultPeers < 1 {
		defaultPeers = defaultHydraPeers
	}
	peers = defaultPeers
	var council, focusPanel bool
	tokens := strings.Fields(strings.TrimSpace(raw))
	var rest []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		lower := strings.ToLower(tok)
		switch {
		case lower == "--council":
			council = true
		case lower == "--focus-panel":
			focusPanel = true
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
	shape, ok = resolveFanOut(council, focusPanel)
	return strings.TrimSpace(strings.Join(rest, " ")), peers, fast, shape, ok
}

func (c *Controller) startSketchpad(task string, peers int, fast bool, shape fanOutShape) {
	c.deactivateOtherModes("sketchpad")
	c.mu.Lock()
	c.activeMode = "sketchpad"
	c.sketchpadPeers = peers
	c.sketchpadFast = fast
	c.sketchpadFanOut = shape
	if c.plan == nil {
		c.plan = &coding.PlanSnapshot{}
	}
	c.syncPlanFromDiskLocked()
	c.plan.Active = true
	c.plan.Executing = false
	c.plan.AwaitApprove = false
	if task != "" {
		// Clear any previous session plan so stale steps or markdown
		// never leak into the new approval prompt.
		c.plan.Title = task
		c.plan.Steps = nil
		c.plan.Markdown = ""
	}
	c.persistPlanLocked()
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) exitSketchpad() {
	c.mu.Lock()
	if c.plan != nil {
		c.syncPlanFromDiskLocked()
		c.plan.Active = false
		c.plan.Executing = false
		c.plan.AwaitApprove = false
		c.persistPlanLocked()
	}
	if c.activeMode == "sketchpad" {
		c.activeMode = ""
	}
	c.sketchpadPeers = 0
	c.sketchpadFast = false
	c.sketchpadFanOut = fanOutVaried
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) sketchpadContextMessage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "sketchpad" || c.plan == nil {
		return ""
	}
	if c.plan.Active && !c.plan.Executing {
		peers := c.sketchpadPeers
		if peers <= 0 {
			peers = c.config().Hydra.DefaultPeers
			if peers <= 0 {
				peers = defaultHydraPeers
			}
		}
		msg := buildSketchpadPrompt(peers, c.sketchpadFast, c.sketchpadFanOut, c.config().Hydra.PeerRoutes)
		if c.plan.Title != "" {
			msg += "\n\nCurrent sketchpad topic: " + c.plan.Title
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

func registerSketchpadCommand(pi extension.API) {
	pi.RegisterCommand("sketchpad", extension.CommandOptions{
		Description: "3-phase strict read-only planning (discovery -> Grill-Me interview -> Lean plan + approval) (/sketchpad [--fast] [--peers N] [--council|--focus-panel] [task|status|approve|exit])",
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
				ctrl.exitSketchpad()
				if ui != nil {
					ui.Notify("Exited /sketchpad mode.", "info")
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
						ui.Notify("No sketchpad plan in this session.", "info")
					}
					return nil
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Sketchpad plan %q: %d steps (active=%v, executing=%v, artifact=%s)",
						snap.Plan.Title, len(snap.Plan.Steps), snap.Plan.Active, snap.Plan.Executing, snap.Plan.ArtifactPath), "info")
				}
				return nil
			}
			defaultPeers := ctrl.config().Hydra.DefaultPeers
			if defaultPeers <= 0 {
				defaultPeers = defaultHydraPeers
			}
			task, peers, fast, shape, ok := parseSketchpadArgs(trimmed, defaultPeers)
			if !ok {
				if ui != nil {
					ui.Notify("--council and --focus-panel are mutually exclusive.", "warning")
				}
				return nil
			}
			if shape.requiresRoutes() && len(ctrl.config().Hydra.PeerRoutes) == 0 {
				if ui != nil {
					ui.Notify(fmt.Sprintf("--%s requires workflows.hydra.peerRoutes to be configured.", shape.name()), "warning")
				}
				return nil
			}
			ctrl.startSketchpad(task, peers, fast, shape)
			if ui != nil {
				if fast {
					ui.Notify(fmt.Sprintf("Entered /sketchpad mode (strict read-only, fast, %d discovery peer(s), %s fan-out).", peers, shape.name()), "info")
				} else {
					ui.Notify(fmt.Sprintf("Entered /sketchpad mode (strict read-only: discovery %d peers -> Grill-Me -> Lean Plan, %s fan-out).", peers, shape.name()), "info")
				}
			}
			if task != "" {
				var prompt string
				if fast {
					prompt = fmt.Sprintf("Run /sketchpad (--fast) for: %s\n\nExplore the codebase read-only first using parallel discovery peers where helpful, skip lengthy interviewing unless critically blocked, then persist the Lean plan via plan_update.", task)
				} else {
					prompt = fmt.Sprintf("Run the 3-phase /sketchpad workflow for: %s\n\n1. Start with parallel read-only discovery so you only ask what cannot be answered from code.\n2. Walk through unresolved design decisions one focused question at a time via ask_question (Grill-Me).\n3. Persist the complete Lean plan via plan_update for approval.", task)
				}
				pi.SendUserMessage(prompt, &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
			}
			return nil
		},
	})
}
