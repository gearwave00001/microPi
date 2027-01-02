package workflows

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// µPi: /formal-design workflow — KAOS / Assume-Guarantee composition graph +
// Z3 SMT verification + solver-gated clarification + context-isolated spec roundtrip.

const formalDesignPromptBase = `[WORKFLOW: /formal-design MODE — STRICT READ-ONLY (KAOS + ASSUME-GUARANTEE + Z3 + ROUNDTRIP)]
You are in strict read-only formal design mode. File modifications (edit, write, mutating bash, write-enabled subagents) and raw ask_question are BLOCKED.

Every design and verification step MUST be driven through the injected formal-design tools:
- spec_graph       (record verified codebase DomainFacts Dom, decompose into typed nodes and sibling edges)
- smt_check        (run Z3 SMT-LIB 2 checks on formal leaves, KAOS refinements, sibling compatibility, and ambiguity)
- formal_clarify   (ask a crisp multiple-choice decision ONLY on smt_check hits or Dom-checked boundaries; user can escalate to a branch discussion)
- formal_discuss   (open a /btw-style read-only branch conversation to openly explore a complex ambiguity and summarize agreed requirements)
- formal_roundtrip (run context-isolated Formal -> Blind NL -> Re-formalized SMT equivalence + user sign-off)
- plan_update      (persist the final Lean vertical-slice plan once all formal gates pass)

Follow this 4-phase workflow:`

func buildFormalDesignPrompt(peers int, shape fanOutShape, routes []string) string {
	var b strings.Builder
	b.WriteString(formalDesignPromptBase)

	b.WriteString("\n\nPhase 1 — Ground Dom (Hydra Parallel Research) & Build Composition Graph:")
	switch {
	case shape == fanOutFocusPanel && len(routes) > 0:
		// µPi: focus-panel — every configured route grounds the same
		// objective with the identical brief, so fact-set differences
		// reflect the model, not the question.
		fmt.Fprintf(&b, "\n- FOCUS-PANEL: launch exactly one read-only peer per route (%s) via invoke_subagent (type_name: research or architect), each with the IDENTICAL grounding brief and %s. Do not split the objective into different angles per peer — every route answers the same question so their Dom facts are directly comparable. Peers may cross-check findings via send_message (1-2 bounded rounds, citing exact file:line evidence) before you synthesize.", fanOutRouteList(routes), fanOutRoutePin(routes))
	case shape == fanOutCouncil && len(routes) > 0:
		// µPi: council — the full angle set goes to every route,
		// dispatched angle-by-angle so a full route queues per wave.
		fmt.Fprintf(&b, "\n- COUNCIL: decompose grounding into %d distinct angles (codebase ground truth, invariants/contracts, edge cases & tests, external docs/API specs if relevant). Dispatch angle-by-angle: for each angle, launch one read-only peer per route (%s) via invoke_subagent (type_name: research or architect) with %s, and collect the wave before dispatching the next angle. Every route sees the full angle set — do not move a peer to a different route.", peers, fanOutRouteList(routes), fanOutRoutePin(routes))
		b.WriteString("\n- Hydra peer-to-peer cross-checking: once peers report initial findings, instruct them to cross-check and challenge each other's assumptions via send_message (1-2 bounded rounds, citing exact file:line evidence) before you synthesize.")
	case peers >= 2:
		fmt.Fprintf(&b, "\n- Launch %d parallel read-only Hydra peers via invoke_subagent (research / architect) covering distinct angles (codebase ground truth, invariants/contracts, edge cases & tests, external docs/API specs if relevant).", peers)
		b.WriteString("\n- Hydra peer-to-peer cross-checking: once peers report initial findings, instruct them to cross-check and challenge each other's assumptions via send_message (1-2 bounded rounds, citing exact file:line evidence) before you synthesize.")
	default:
		b.WriteString("\n- Inspect the codebase read-only to gather existing types, invariants, auth/state rules, and tests.")
	}
	b.WriteString("\n- Record verified codebase facts via spec_graph(action: \"set_domain_facts\") with exact file:line anchors.")
	b.WriteString("\n- Decompose top-down from the deliverable via spec_graph(action: \"upsert_node\") and upsert_edge:")
	b.WriteString("\n  * composite: parent deliverables that refine into child contracts")
	b.WriteString("\n  * formal:    pure decision/auth/state-machine/concurrency/invariant leaves verified with Z3")
	b.WriteString("\n  * contract:  API/CLI/I/O boundary leaves verified with clean-room black-box tests")
	b.WriteString("\n  * ui:        layout/styling/plumbing leaves verified with structural or UI checks")

	b.WriteString("\n\nPhase 2 — Z3 Proof & Solver-Gated Clarification:")
	b.WriteString("\n- For every formal leaf, run smt_check (conflict, invariant, and VERIMED multi-interpretation ambiguity checks).")
	b.WriteString("\n- For every composite node with formal children, prove KAOS refinement (Dom ∧ ∧G_children ⇒ G_parent) via smt_check(check_kind: \"refinement\", expect: \"unsat\").")
	b.WriteString("\n- For every sibling edge between formal nodes, prove Assume-Guarantee compatibility (G_from ⇒ A_to) via smt_check(check_kind: \"compatibility\", expect: \"unsat\").")
	b.WriteString("\n- Do NOT ask trivia questions. Raw ask_question is blocked. Call formal_clarify ONLY for concrete distinguishing scenarios backed by a recorded smt_check hit or checked DomainFacts. Phrase questions in plain product-behavior terms (what the system should guarantee), not planning jargon like 'vertical slices' or work breakdown.")

	b.WriteString("\n\nPhase 3 — Context-Isolated Spec Roundtrip:")
	b.WriteString("\n- For EVERY formal leaf, run the full formal_roundtrip sequence:")
	b.WriteString("\n  1. formal_roundtrip(action: \"backtranslate\") — launches a zero-history blind subagent seeing ONLY the formal spec + SMT.")
	b.WriteString("\n  2. Independently re-formalize the back-translated English and prove equivalence via formal_roundtrip(action: \"check_equivalence\").")
	b.WriteString("\n  3. formal_roundtrip(action: \"sign_off\") — lets the user confirm the plain-English scenarios capture all intent.")

	b.WriteString("\n\nPhase 4 — Lean Plan & Automatic Post-Execution Verification:")
	b.WriteString("\n- Confirm spec_graph(action: \"inspect\") reports zero approval gaps.")
	b.WriteString("\n- Persist the vertical-slice implementation plan via plan_update (mapping each slice to its spec_graph node IDs, owned files, and verification commands).")
	b.WriteString("\n- Plan approval is mechanically blocked until all formal SMT and roundtrip gates pass. After implementation finishes, /verify runs automatically.")
	return b.String()
}

func parseFormalDesignArgs(raw string, defaultPeers int) (task string, peers int, shape fanOutShape, ok bool) {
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
	return strings.TrimSpace(strings.Join(rest, " ")), peers, shape, ok
}

func (c *Controller) startFormalDesign(task string, peers int, shape fanOutShape) {
	c.deactivateOtherModes("formal-design")
	c.mu.Lock()
	c.activeMode = "formal-design"
	c.formalDesignPeers = peers
	c.formalDesignFanOut = shape
	c.formalDesignOrigin = true
	c.z3DownloadDeclined = false
	if c.plan == nil {
		c.plan = &coding.PlanSnapshot{}
	}
	c.syncPlanFromDiskLocked()
	c.plan.Active = true
	c.plan.Executing = false
	c.plan.AwaitApprove = false
	if task != "" {
		// Starting /formal-design with a new task clears any previous session plan so
		// stale steps or markdown never leak into the new approval prompt.
		c.plan.Title = task
		c.plan.Steps = nil
		c.plan.Markdown = ""
	}
	g := c.ensureFormalGraphLocked()
	if task != "" && g.Objective == "" {
		g.Objective = task
	}
	c.persistPlanLocked()
	c.persistFormalGraphLocked()
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) exitFormalDesign() {
	c.mu.Lock()
	if c.plan != nil {
		c.syncPlanFromDiskLocked()
		c.plan.Active = false
		c.plan.Executing = false
		c.plan.AwaitApprove = false
		c.persistPlanLocked()
	}
	if c.activeMode == "formal-design" {
		c.activeMode = ""
	}
	c.formalDesignPeers = 0
	c.formalDesignFanOut = fanOutVaried
	c.formalDesignOrigin = false
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) formalDesignContextMessage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "formal-design" || c.plan == nil {
		return ""
	}
	if c.plan.Active && !c.plan.Executing {
		peers := c.formalDesignPeers
		if peers <= 0 {
			peers = c.config().Hydra.DefaultPeers
			if peers <= 0 {
				peers = defaultHydraPeers
			}
		}
		msg := buildFormalDesignPrompt(peers, c.formalDesignFanOut, c.config().Hydra.PeerRoutes)
		if c.plan.Title != "" {
			msg += "\n\nCurrent formal design objective: " + c.plan.Title
		}
		if c.formalGraph != nil {
			gaps := c.formalGraph.ApprovalGaps(c.hasUILocked())
			msg += fmt.Sprintf("\nCurrent spec_graph: %d domain fact(s), %d node(s), %d edge(s), %d remaining approval gap(s).",
				len(c.formalGraph.DomainFacts), len(c.formalGraph.Nodes), len(c.formalGraph.Edges), len(gaps))
		}
		if len(c.plan.Steps) > 0 {
			msg += "\nCurrent drafted steps:\n" + formatPlanSteps(c.plan.Steps)
		}
		return msg
	}
	if c.plan.Executing {
		return fmt.Sprintf("[WORKFLOW: EXECUTING FORMAL-DESIGN APPROVED PLAN]\nTitle: %s\nArtifact: %s\nSteps:\n%s\n\nUpdate completed steps via plan_update(completed_steps: [...]). When all steps complete, automatic roundtrip verification (/verify) will run.",
			c.plan.Title, c.plan.ArtifactPath, formatPlanSteps(c.plan.Steps))
	}
	return ""
}

// checkFormalDesignToolCall blocks raw ask_question while /formal-design read-only mode is active
// so the agent must use formal_clarify grounded in smt_check counterexamples or verified DomainFacts.
func (c *Controller) checkFormalDesignToolCall(toolName string) (block bool, reason string) {
	c.mu.Lock()
	inFormalPlanning := c.activeMode == "formal-design" && c.plan != nil && c.plan.Active && !c.plan.Executing
	c.mu.Unlock()
	if !inFormalPlanning {
		return false, ""
	}
	if strings.EqualFold(strings.TrimSpace(toolName), "ask_question") {
		return true, "Raw ask_question is blocked during /formal-design. Use formal_clarify with a recorded smt_check counterexample/gap ID or checked domain_facts so the user is only asked genuine distinguishing questions."
	}
	return false, ""
}

// validateFormalDesignApprovalLocked enforces that all formal SMT, KAOS refinement,
// Assume-Guarantee compatibility, and spec-roundtrip gates pass before plan approval.
func (c *Controller) validateFormalDesignApprovalLocked(requireSignOff bool) error {
	if c.activeMode != "formal-design" {
		return nil
	}
	if c.formalGraph == nil {
		return fmt.Errorf("cannot approve /formal-design plan: spec_graph has not been created yet")
	}
	gaps := c.formalGraph.ApprovalGaps(requireSignOff)
	if len(gaps) == 0 {
		return nil
	}
	return fmt.Errorf("cannot approve /formal-design plan until %d formal gate(s) pass:\n- %s",
		len(gaps), strings.Join(gaps, "\n- "))
}

func registerFormalDesignCommand(pi extension.API) {
	pi.RegisterCommand("formal-design", extension.CommandOptions{
		Description: "Formal KAOS / Assume-Guarantee decomposition with Z3 SMT proofs, solver-gated clarification, and roundtrip verification (/formal-design [--peers N] [--council|--focus-panel] [task|status|approve|exit])",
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
				ctrl.exitFormalDesign()
				if ui != nil {
					ui.Notify("Exited /formal-design mode.", "info")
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
				ctrl.mu.Lock()
				plan := ctrl.plan
				g := ctrl.formalGraph
				hasUI := ctrl.hasUILocked()
				ctrl.mu.Unlock()
				if g == nil && plan == nil {
					if ui != nil {
						ui.Notify("No /formal-design graph or plan in this session.", "info")
					}
					return nil
				}
				gapCount := 0
				nodes := 0
				facts := 0
				if g != nil {
					gapCount = len(g.ApprovalGaps(hasUI))
					nodes = len(g.Nodes)
					facts = len(g.DomainFacts)
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Formal design: %d domain fact(s), %d node(s), %d approval gap(s).", facts, nodes, gapCount), "info")
				}
				return nil
			}

			defaultPeers := ctrl.config().Hydra.DefaultPeers
			if defaultPeers <= 0 {
				defaultPeers = defaultHydraPeers
			}
			task, peers, shape, ok := parseFormalDesignArgs(trimmed, defaultPeers)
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
			ctrl.startFormalDesign(task, peers, shape)
			if ui != nil {
				ui.Notify(fmt.Sprintf("Entered /formal-design mode (strict read-only: KAOS/A-G + Z3 + Roundtrip, %d discovery peer(s), %s fan-out).", peers, shape.name()), "info")
			}
			if task != "" {
				prompt := fmt.Sprintf("Run /formal-design for: %s\n\n1. Inspect the codebase read-only and record verified DomainFacts (Dom) via spec_graph(set_domain_facts).\n2. Decompose top-down into typed KAOS / Assume-Guarantee nodes (composite/formal/contract/ui) and sibling edges via spec_graph.\n3. Verify formal leaves, refinements, compatibility edges, and ambiguity with smt_check; use formal_clarify ONLY on solver hits or Dom-checked boundaries.\n4. Run formal_roundtrip (backtranslate -> check_equivalence -> sign_off) on every formal leaf, then persist the Lean plan via plan_update.", task)
				pi.SendUserMessage(prompt, &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
			}
			return nil
		},
	})
}
