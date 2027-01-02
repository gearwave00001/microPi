package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/smt"
	"github.com/MichaelKinsy/PiG/internal/codingagent/tools"
)

// µPi: Harness-enforced Z3 SMT checking, solver-gated clarification (VERIMED/ARTEMIS),
// and context-isolated spec roundtrip verification for /formal-design.

func (c *Controller) smtManager() *smt.Manager {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.smtMgr != nil {
		return c.smtMgr
	}
	agentDir := coding.DefaultAgentDir()
	if c.sess != nil && c.sess.Services() != nil && c.sess.Services().AgentDir() != "" {
		agentDir = c.sess.Services().AgentDir()
	}
	c.smtMgr = smt.NewManager(agentDir)
	return c.smtMgr
}

// ensureZ3Available locates z3 on <agentDir>/bin or PATH. If missing, it prompts the user
// once for explicit consent to download official Z3 release binaries into <agentDir>/bin.
// If declined, offline, headless, or unsupported, it hard-stops with ErrZ3Unavailable.
func (c *Controller) ensureZ3Available(ctx context.Context) (string, string, error) {
	mgr := c.smtManager()
	if path, ver, err := mgr.FindZ3(ctx); err == nil {
		return path, ver, nil
	} else {
		var unavail *smt.ErrZ3Unavailable
		if !errors.As(err, &unavail) {
			return "", "", err
		}

		c.mu.Lock()
		declined := c.z3DownloadDeclined
		c.mu.Unlock()
		if declined {
			return "", "", &smt.ErrZ3Unavailable{
				Reason:            "z3 download was declined in this session; formal leaves are blocked until z3 is installed",
				InstallHint:       unavail.InstallHint,
				DownloadSupported: unavail.DownloadSupported,
				Platform:          unavail.Platform,
			}
		}

		if tools.IsOfflineModeEnabled() {
			return "", "", &smt.ErrZ3Unavailable{
				Reason:            "offline mode is enabled and z3 is not installed locally",
				InstallHint:       unavail.InstallHint,
				DownloadSupported: false,
				Platform:          unavail.Platform,
			}
		}

		ui := c.uiContext(ctx)
		if !isRealUI(ui) || !unavail.DownloadSupported {
			return "", "", unavail
		}

		resp, askErr := askStructured(ctx, ui, extension.AskQuestionsRequest{
			Title:   "Z3 SMT Solver Required",
			Context: fmt.Sprintf("Formal verification requires the Z3 SMT solver, which was not found on PATH or in %s.\nPlatform: %s", mgr.BinDir(), unavail.Platform),
			Questions: []extension.AskQuestionItem{{
				ID:       "z3_download",
				Question: "Download the official Z3 binary (~25-45 MB) into ~/.micropi/bin now?",
				Options: []extension.AskQuestionOption{
					{
						Label:       "Download Z3 now",
						Description: "Fetch the latest official Z3Prover/z3 release into " + mgr.BinDir() + " and continue",
						Recommended: true,
					},
					{
						Label:       "Do not download",
						Description: "Hard-stop formal verification until you install z3 manually on PATH",
					},
				},
			}},
		})
		if askErr != nil || resp.Cancelled || len(resp.Answers) == 0 || resp.Answers[0].Skipped || len(resp.Answers[0].Selected) == 0 {
			c.mu.Lock()
			c.z3DownloadDeclined = true
			c.mu.Unlock()
			return "", "", &smt.ErrZ3Unavailable{
				Reason:            "z3 download prompt was cancelled; formal leaves are blocked until z3 is installed",
				InstallHint:       unavail.InstallHint,
				DownloadSupported: unavail.DownloadSupported,
				Platform:          unavail.Platform,
			}
		}
		if resp.Answers[0].Selected[0] != "Download Z3 now" {
			c.mu.Lock()
			c.z3DownloadDeclined = true
			c.mu.Unlock()
			return "", "", &smt.ErrZ3Unavailable{
				Reason:            "user declined downloading z3; formal leaves are blocked until z3 is installed",
				InstallHint:       unavail.InstallHint,
				DownloadSupported: unavail.DownloadSupported,
				Platform:          unavail.Platform,
			}
		}

		ui.Notify("Downloading Z3 SMT solver into "+mgr.BinDir()+"...", "info")
		binPath, ver, dlErr := mgr.DownloadZ3(ctx)
		if dlErr != nil {
			ui.Notify("Z3 download failed: "+dlErr.Error(), "warning")
			return "", "", dlErr
		}
		ui.Notify(fmt.Sprintf("Installed %s to %s", ver, binPath), "info")
		return binPath, ver, nil
	}
}

func isValidSMTCheckKind(kind string) bool {
	switch kind {
	case "refinement", "compatibility", "conflict", "ambiguity", "invariant", "roundtrip_equiv":
		return true
	default:
		return false
	}
}

func smtCheckTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "smt_check",
		Label:         "smt_check",
		Description:   "Run an SMT-LIB 2 verification query through Z3 tied to a spec_graph node (and optional sibling edge), recording the authoritative verdict, script hash, and model/unsat-core onto spec-graph.json. Prompts once to download Z3 if missing and hard-stops formal leaves if unavailable.",
		PromptSnippet: "Execute a Z3 SMT-LIB 2 check (refinement, compatibility, conflict, ambiguity, invariant) and record its verdict on spec_graph.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"required": ["id", "node_id", "check_kind", "smt2"],
			"properties": {
				"id": { "type": "string", "description": "Unique check identifier (e.g. chk-refinement-N1)." },
				"node_id": { "type": "string", "description": "Existing spec_graph node ID this check verifies." },
				"edge_id": { "type": "string", "description": "Existing spec_graph edge ID (required when check_kind is compatibility)." },
				"check_kind": {
					"type": "string",
					"enum": ["refinement", "compatibility", "conflict", "ambiguity", "invariant", "roundtrip_equiv"]
				},
				"expect": {
					"type": "string",
					"enum": ["unsat", "sat"],
					"description": "Expected Z3 verdict for pass (default unsat, i.e. negation of the property is unsatisfiable)."
				},
				"description": { "type": "string", "description": "Short description of the property being checked." },
				"smt2": { "type": "string", "description": "Complete SMT-LIB 2 script including (check-sat) and optional (get-model) / (get-unsat-core)." },
				"timeout_sec": { "type": "integer", "description": "Optional Z3 timeout in seconds (1-60, default 15)." }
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
				ID          string `json:"id"`
				NodeID      string `json:"node_id"`
				EdgeID      string `json:"edge_id"`
				CheckKind   string `json:"check_kind"`
				Expect      string `json:"expect"`
				Description string `json:"description"`
				SMT2        string `json:"smt2"`
				TimeoutSec  int    `json:"timeout_sec"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid smt_check arguments: %w", err)
			}
			checkID := strings.TrimSpace(input.ID)
			nodeID := strings.TrimSpace(input.NodeID)
			edgeID := strings.TrimSpace(input.EdgeID)
			checkKind := strings.ToLower(strings.TrimSpace(input.CheckKind))
			if checkID == "" || nodeID == "" {
				return extension.AgentToolResult{}, errors.New("id and node_id are required")
			}
			if !isValidSMTCheckKind(checkKind) {
				return extension.AgentToolResult{}, fmt.Errorf("invalid check_kind %q", checkKind)
			}
			if checkKind == "compatibility" && edgeID == "" {
				return extension.AgentToolResult{}, errors.New("edge_id is required when check_kind is compatibility")
			}
			expect := smt.VerdictUnsat
			if strings.TrimSpace(input.Expect) != "" {
				switch strings.ToLower(strings.TrimSpace(input.Expect)) {
				case "unsat":
					expect = smt.VerdictUnsat
				case "sat":
					expect = smt.VerdictSat
				default:
					return extension.AgentToolResult{}, fmt.Errorf("invalid expect %q (want unsat or sat)", input.Expect)
				}
			}

			// Validate node/edge existence before touching Z3.
			ctrl.mu.Lock()
			g := ctrl.ensureFormalGraphLocked()
			nodeIdx := g.findNodeIndex(nodeID)
			if nodeIdx < 0 {
				ctrl.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("node %q not found in spec_graph", nodeID)
			}
			if edgeID != "" && g.findEdgeIndex(edgeID) < 0 {
				ctrl.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("edge %q not found in spec_graph", edgeID)
			}
			nodeHash := g.Nodes[nodeIdx].ContentHash
			ctrl.mu.Unlock()

			z3Path, _, z3Err := ctrl.ensureZ3Available(ctx)
			if z3Err != nil {
				return extension.AgentToolResult{}, z3Err
			}

			timeout := smt.DefaultTimeout
			if input.TimeoutSec > 0 {
				if input.TimeoutSec > 60 {
					input.TimeoutSec = 60
				}
				timeout = time.Duration(input.TimeoutSec) * time.Second
			}

			res, runErr := ctrl.smtManager().Check(ctx, z3Path, input.SMT2, timeout)
			if runErr != nil && res.Verdict == "" {
				return extension.AgentToolResult{}, runErr
			}

			rec := RecordedSMTCheck{
				ID:              checkID,
				NodeID:          nodeID,
				EdgeID:          edgeID,
				CheckKind:       checkKind,
				Expect:          expect,
				Verdict:         res.Verdict,
				Passed:          runErr == nil && res.Verdict == expect,
				Description:     strings.TrimSpace(input.Description),
				ScriptHash:      res.ScriptHash,
				SMT2:            strings.TrimSpace(input.SMT2),
				NodeContentHash: nodeHash,
				Model:           res.Model,
				UnsatCore:       res.UnsatCore,
				Diagnostics:     res.Diagnostics,
				DurationMs:      res.DurationMs,
				Z3Version:       res.Z3Version,
				RecordedAt:      time.Now().UTC(),
			}

			ctrl.mu.Lock()
			g = ctrl.ensureFormalGraphLocked()
			if idx := g.findNodeIndex(nodeID); idx >= 0 {
				// Replace check with same ID or append.
				replaced := false
				for i := range g.Nodes[idx].SMTChecks {
					if g.Nodes[idx].SMTChecks[i].ID == checkID {
						g.Nodes[idx].SMTChecks[i] = rec
						replaced = true
						break
					}
				}
				if !replaced {
					g.Nodes[idx].SMTChecks = append(g.Nodes[idx].SMTChecks, rec)
				}
			}
			if edgeID != "" && checkKind == "compatibility" && rec.Passed {
				if eIdx := g.findEdgeIndex(edgeID); eIdx >= 0 {
					g.Edges[eIdx].CheckID = checkID
				}
			}
			ctrl.persistFormalGraphLocked()
			ctrl.mu.Unlock()

			var b strings.Builder
			status := "FAIL"
			if rec.Passed {
				status = "PASS"
			}
			fmt.Fprintf(&b, "smt_check %s [%s]: %s (verdict=%s, expect=%s, %dms, hash=%s)\n",
				rec.ID, rec.CheckKind, status, rec.Verdict, rec.Expect, rec.DurationMs, rec.ScriptHash[:12])
			if rec.Model != "" {
				fmt.Fprintf(&b, "Counterexample / Model:\n%s\n", rec.Model)
			}
			if rec.UnsatCore != "" {
				fmt.Fprintf(&b, "Unsat Core:\n%s\n", rec.UnsatCore)
			}
			if len(rec.Diagnostics) > 0 {
				fmt.Fprintf(&b, "Diagnostics:\n%s\n", strings.Join(rec.Diagnostics, "\n"))
			}
			if !rec.Passed {
				fmt.Fprintf(&b, "Note: fix the script or spec and re-run smt_check with the SAME id (%q) to replace this failed check.\n", rec.ID)
			}
			return textResult(strings.TrimSpace(b.String()), rec), nil
		},
	}
}

const discussInBranchOptionLabel = "Discuss in branch conversation"

// validateFormalTriggerLocked enforces that formal_clarify and formal_discuss cite either
// a real non-UNSAT smt_check or verified DomainFacts before interrupting the user.
func (c *Controller) validateFormalTriggerLocked(trigger, checkID string, domainFactsChecked []string, scenario string) (string, error) {
	var contextSummary strings.Builder
	g := c.ensureFormalGraphLocked()
	switch trigger {
	case "smt_gap", "smt_ambiguity", "smt_conflict":
		if checkID == "" {
			return "", fmt.Errorf("check_id is required for trigger_kind %q; run smt_check first", trigger)
		}
		chk, node := g.findCheckByID(checkID)
		if chk == nil {
			return "", fmt.Errorf("check_id %q was not found in spec_graph; run smt_check first", checkID)
		}
		if chk.Passed && chk.Verdict == smt.VerdictUnsat {
			return "", fmt.Errorf("check_id %q already passed UNSAT with no counterexample; do not ask the user about a resolved check", checkID)
		}
		fmt.Fprintf(&contextSummary, "Trigger: %s (check %s on node %s)\nScenario: %s", trigger, chk.ID, node.ID, scenario)
		if chk.Model != "" {
			fmt.Fprintf(&contextSummary, "\nSMT Counterexample:\n%s", chk.Model)
		}
	case "scope_boundary":
		if len(g.DomainFacts) == 0 {
			return "", errors.New("record verified codebase domain_facts via spec_graph(set_domain_facts) before asking scope_boundary questions")
		}
		checked := normalizeStringSlice(domainFactsChecked)
		if len(checked) == 0 {
			return "", errors.New("domain_facts_checked must cite at least one verified DomainFact ID for scope_boundary questions")
		}
		factSet := make(map[string]bool, len(g.DomainFacts))
		for _, f := range g.DomainFacts {
			factSet[f.ID] = true
		}
		for _, fid := range checked {
			if !factSet[fid] {
				return "", fmt.Errorf("domain fact %q is not recorded in spec_graph", fid)
			}
		}
		fmt.Fprintf(&contextSummary, "Trigger: scope_boundary (checked Dom: %s)\nScenario: %s", strings.Join(checked, ", "), scenario)
	default:
		return "", fmt.Errorf("invalid trigger_kind %q", trigger)
	}
	return contextSummary.String(), nil
}

func formalClarifyTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "formal_clarify",
		Label:         "formal_clarify",
		Description:   "Ask the user ONE concrete, solver-grounded or scope-boundary decision question during /formal-design and record the locked decision onto spec-graph.json. When interactive branch discussion is supported, the user can also choose to explore the question in a /btw-style branch conversation whose summarized conclusion becomes the locked answer.",
		PromptSnippet: "Ask a solver-grounded distinguishing scenario question (with optional /btw-style branch discussion escalation) and record the locked decision.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"required": ["trigger_kind", "scenario", "question", "options"],
			"properties": {
				"trigger_kind": {
					"type": "string",
					"enum": ["smt_gap", "smt_ambiguity", "smt_conflict", "scope_boundary"]
				},
				"check_id": {
					"type": "string",
					"description": "Recorded smt_check ID that exposed the counterexample, conflict, or ambiguity (required for smt_* triggers)."
				},
				"domain_facts_checked": {
					"type": "array",
					"items": { "type": "string" },
					"description": "DomainFact IDs already verified from the codebase (required for scope_boundary)."
				},
				"scenario": {
					"type": "string",
					"description": "Concrete distinguishing trace showing how the candidate interpretations differ on an explicit input/state."
				},
				"question": { "type": "string", "description": "One crisp product-behavior decision question in user/domain terms — ask what the feature should do or guarantee, never how to organize, slice, or phase the implementation work." },
				"options": {
					"type": "array",
					"minItems": 2,
					"items": {
						"type": "object",
						"required": ["label"],
						"properties": {
							"label": { "type": "string" },
							"description": { "type": "string" },
							"recommended": { "type": "boolean" }
						}
					}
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
				TriggerKind        string   `json:"trigger_kind"`
				CheckID            string   `json:"check_id"`
				DomainFactsChecked []string `json:"domain_facts_checked"`
				Scenario           string   `json:"scenario"`
				Question           string   `json:"question"`
				Options            []any    `json:"options"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid formal_clarify arguments: %w", err)
			}
			trigger := strings.ToLower(strings.TrimSpace(input.TriggerKind))
			checkID := strings.TrimSpace(input.CheckID)
			scenario := strings.TrimSpace(input.Scenario)
			question := strings.TrimSpace(input.Question)
			if scenario == "" || question == "" {
				return extension.AgentToolResult{}, errors.New("scenario and question are required")
			}
			opts := parseAskOptions(input.Options)
			if len(opts) < 2 {
				return extension.AgentToolResult{}, errors.New("formal_clarify requires at least 2 options")
			}

			ctrl.mu.Lock()
			contextSummary, trigErr := ctrl.validateFormalTriggerLocked(trigger, checkID, input.DomainFactsChecked, scenario)
			ctrl.mu.Unlock()
			if trigErr != nil {
				return extension.AgentToolResult{}, trigErr
			}

			ui := ctrl.uiContext(ctx)
			if !isRealUI(ui) {
				return extension.AgentToolResult{}, errors.New("no interactive UI is available for formal_clarify")
			}

			branchUI, canBranch := ui.(extension.BranchDiscussUIContext)
			dialogOpts := append([]extension.AskQuestionOption(nil), opts...)
			if canBranch {
				dialogOpts = append(dialogOpts, extension.AskQuestionOption{
					Label:       discussInBranchOptionLabel,
					Description: "Open a /btw-style branch conversation to explore trade-offs, then summarize agreed requirements",
				})
			}

			resp, askErr := askStructured(ctx, ui, extension.AskQuestionsRequest{
				Title:   "Formal Design Decision",
				Context: contextSummary,
				Questions: []extension.AskQuestionItem{{
					ID:           "formal_decision",
					Question:     question,
					Options:      dialogOpts,
					AllowWriteIn: true,
				}},
			})
			if askErr != nil && !errors.Is(askErr, context.Canceled) {
				return extension.AgentToolResult{}, askErr
			}
			if resp.Cancelled || errors.Is(askErr, context.Canceled) || len(resp.Answers) == 0 {
				return textResult("User cancelled formal_clarify dialog.", map[string]any{"cancelled": true}), nil
			}
			ans := resp.Answers[0]
			decision := strings.TrimSpace(ans.WriteIn)
			if decision == "" && len(ans.Selected) > 0 {
				decision = strings.Join(ans.Selected, ", ")
			}
			if ans.Skipped || decision == "" {
				return textResult("User skipped formal_clarify question.", map[string]any{"skipped": true}), nil
			}

			viaBranch := false
			branchTurns := 0
			if canBranch && decision == discussInBranchOptionLabel {
				var optBuf strings.Builder
				optBuf.WriteString("Candidate options initially presented:\n")
				for i, o := range opts {
					fmt.Fprintf(&optBuf, "%d. %s", i+1, o.Label)
					if o.Description != "" {
						fmt.Fprintf(&optBuf, " — %s", o.Description)
					}
					optBuf.WriteString("\n")
				}
				bResp, bErr := branchUI.BranchDiscuss(ctx, extension.BranchDiscussRequest{
					Title:          "Branch Discussion: Formal Design",
					Topic:          question,
					Context:        contextSummary,
					InitialMessage: strings.TrimSpace(optBuf.String()),
				})
				if bErr != nil && !errors.Is(bErr, context.Canceled) {
					return extension.AgentToolResult{}, bErr
				}
				if bResp.Cancelled || errors.Is(bErr, context.Canceled) || strings.TrimSpace(bResp.Summary) == "" {
					return textResult("User cancelled branch discussion without locking a decision.", map[string]any{"cancelled": true, "viaBranchDiscuss": true}), nil
				}
				decision = strings.TrimSpace(bResp.Summary)
				viaBranch = true
				branchTurns = bResp.Turns
			}

			ctrl.mu.Lock()
			g := ctrl.ensureFormalGraphLocked()
			rec := ClarificationRecord{
				ID:                 fmt.Sprintf("CL-%d", len(g.Clarifications)+1),
				TriggerKind:        trigger,
				CheckID:            checkID,
				DomainFactsChecked: normalizeStringSlice(input.DomainFactsChecked),
				Scenario:           scenario,
				Question:           question,
				Decision:           decision,
				ViaBranchDiscuss:   viaBranch,
				BranchTurns:        branchTurns,
				RecordedAt:         time.Now().UTC(),
			}
			g.Clarifications = append(g.Clarifications, rec)
			ctrl.persistFormalGraphLocked()
			ctrl.mu.Unlock()

			if viaBranch {
				return textResult(fmt.Sprintf("Locked decision %s (from %d-turn branch discussion):\n%s\n\nUpdate the affected spec_graph node(s) and re-run smt_check.", rec.ID, rec.BranchTurns, rec.Decision), rec), nil
			}
			return textResult(fmt.Sprintf("Locked decision %s: %s\nUpdate the affected spec_graph node(s) and re-run smt_check.", rec.ID, rec.Decision), rec), nil
		},
	}
}

func formalDiscussTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "formal_discuss",
		Label:         "formal_discuss",
		Description:   "Open a /btw-style read-only branch conversation with the user to openly explore an ambiguous design point during /formal-design (grounded in a recorded smt_check hit or checked domain_facts). When the user finishes, the branch conversation is summarized into concrete requirements, recorded as a locked decision on spec-graph.json, and returned as this tool's response.",
		PromptSnippet: "Start a /btw-style branch conversation to openly explore an ambiguity with the user and return the summarized requirements.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"required": ["trigger_kind", "scenario", "topic"],
			"properties": {
				"trigger_kind": {
					"type": "string",
					"enum": ["smt_gap", "smt_ambiguity", "smt_conflict", "scope_boundary"]
				},
				"check_id": {
					"type": "string",
					"description": "Recorded smt_check ID that exposed the counterexample, conflict, or ambiguity (required for smt_* triggers)."
				},
				"domain_facts_checked": {
					"type": "array",
					"items": { "type": "string" },
					"description": "DomainFact IDs already verified from the codebase (required for scope_boundary)."
				},
				"scenario": {
					"type": "string",
					"description": "Concrete distinguishing scenario or counterexample motivating this open discussion."
				},
				"topic": {
					"type": "string",
					"description": "The open design question or requirement boundary to discuss with the user."
				},
				"initial_message": {
					"type": "string",
					"description": "Optional concise framing (trade-offs, open dimensions) shown at the top of the branch discussion."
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
				TriggerKind        string   `json:"trigger_kind"`
				CheckID            string   `json:"check_id"`
				DomainFactsChecked []string `json:"domain_facts_checked"`
				Scenario           string   `json:"scenario"`
				Topic              string   `json:"topic"`
				InitialMessage     string   `json:"initial_message"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid formal_discuss arguments: %w", err)
			}
			trigger := strings.ToLower(strings.TrimSpace(input.TriggerKind))
			checkID := strings.TrimSpace(input.CheckID)
			scenario := strings.TrimSpace(input.Scenario)
			topic := strings.TrimSpace(input.Topic)
			if scenario == "" || topic == "" {
				return extension.AgentToolResult{}, errors.New("scenario and topic are required")
			}

			ctrl.mu.Lock()
			contextSummary, trigErr := ctrl.validateFormalTriggerLocked(trigger, checkID, input.DomainFactsChecked, scenario)
			ctrl.mu.Unlock()
			if trigErr != nil {
				return extension.AgentToolResult{}, trigErr
			}

			ui := ctrl.uiContext(ctx)
			if !isRealUI(ui) {
				return extension.AgentToolResult{}, errors.New("no interactive UI is available for formal_discuss")
			}
			branchUI, ok := ui.(extension.BranchDiscussUIContext)
			if !ok {
				return extension.AgentToolResult{}, errors.New("active UI does not support /btw-style branch discussions; use formal_clarify instead")
			}

			bResp, bErr := branchUI.BranchDiscuss(ctx, extension.BranchDiscussRequest{
				Title:          "Branch Discussion: " + truncateText(topic, 48),
				Topic:          topic,
				Context:        contextSummary,
				InitialMessage: strings.TrimSpace(input.InitialMessage),
			})
			if bErr != nil && !errors.Is(bErr, context.Canceled) {
				return extension.AgentToolResult{}, bErr
			}
			if bResp.Cancelled || errors.Is(bErr, context.Canceled) || strings.TrimSpace(bResp.Summary) == "" {
				return textResult("User cancelled formal_discuss without locking requirements.", map[string]any{"cancelled": true}), nil
			}

			ctrl.mu.Lock()
			g := ctrl.ensureFormalGraphLocked()
			rec := ClarificationRecord{
				ID:                 fmt.Sprintf("CL-%d", len(g.Clarifications)+1),
				TriggerKind:        trigger,
				CheckID:            checkID,
				DomainFactsChecked: normalizeStringSlice(input.DomainFactsChecked),
				Scenario:           scenario,
				Question:           topic,
				Decision:           strings.TrimSpace(bResp.Summary),
				ViaBranchDiscuss:   true,
				BranchTurns:        bResp.Turns,
				RecordedAt:         time.Now().UTC(),
			}
			g.Clarifications = append(g.Clarifications, rec)
			ctrl.persistFormalGraphLocked()
			ctrl.mu.Unlock()

			return textResult(fmt.Sprintf("Locked requirements %s (summarized from %d-turn branch discussion):\n%s\n\nUpdate the affected spec_graph node(s) and re-run smt_check.", rec.ID, rec.BranchTurns, rec.Decision), rec), nil
		},
	}
}

func formalRoundtripTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "formal_roundtrip",
		Label:         "formal_roundtrip",
		Description:   "Run harness-enforced spec roundtrip verification on a formal leaf node: (1) backtranslate launches an isolated zero-history read-only subagent seeing ONLY the node's formal contract and SMT-LIB 2 scripts to generate plain-English rules and boundary scenarios; (2) check_equivalence runs Z3 to prove the re-formalized spec matches the original (UNSAT on disagreement); (3) sign_off asks the user to confirm the plain-English scenarios catch no omitted intent.",
		PromptSnippet: "Run isolated Formal -> Blind NL -> Re-formalized SMT equivalence + user sign-off on a formal leaf.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"required": ["action", "node_id"],
			"properties": {
				"action": {
					"type": "string",
					"enum": ["backtranslate", "check_equivalence", "sign_off"]
				},
				"node_id": { "type": "string", "description": "Formal leaf node ID in spec_graph." },
				"reformalized_equiv_smt2": {
					"type": "string",
					"description": "Complete SMT-LIB 2 script asserting (not (= orig reformalized)) + (check-sat) (required for check_equivalence)."
				},
				"timeout_sec": { "type": "integer", "description": "Optional Z3 timeout in seconds (1-60, default 15)." }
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
				Action                string `json:"action"`
				NodeID                string `json:"node_id"`
				ReformalizedEquivSMT2 string `json:"reformalized_equiv_smt2"`
				TimeoutSec            int    `json:"timeout_sec"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid formal_roundtrip arguments: %w", err)
			}
			action := strings.ToLower(strings.TrimSpace(input.Action))
			nodeID := strings.TrimSpace(input.NodeID)
			if nodeID == "" {
				return extension.AgentToolResult{}, errors.New("node_id is required")
			}

			ctrl.mu.Lock()
			g := ctrl.ensureFormalGraphLocked()
			idx := g.findNodeIndex(nodeID)
			if idx < 0 {
				ctrl.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("node %q not found in spec_graph", nodeID)
			}
			node := g.Nodes[idx]
			if node.Kind != NodeKindFormal {
				ctrl.mu.Unlock()
				return extension.AgentToolResult{}, fmt.Errorf("node %q has kind %q; formal_roundtrip applies only to formal leaves", nodeID, node.Kind)
			}
			ctrl.mu.Unlock()

			switch action {
			case "backtranslate":
				var freshScripts []string
				for _, chk := range node.SMTChecks {
					if chk.NodeContentHash == node.ContentHash && chk.Passed && chk.SMT2 != "" {
						freshScripts = append(freshScripts, fmt.Sprintf(";; Check %s (%s)\n%s", chk.ID, chk.CheckKind, chk.SMT2))
					}
				}
				if len(freshScripts) == 0 {
					return extension.AgentToolResult{}, fmt.Errorf("formal leaf %q has no fresh passing smt_check; run smt_check before backtranslate", nodeID)
				}

				mgr := subagents.ForSession(ctrl.sess)
				if mgr == nil {
					return extension.AgentToolResult{}, errors.New("subagents manager unavailable; cannot run context-isolated back-translation")
				}

				// µPi: Strict context isolation — the blind subagent sees ONLY the formal spec and SMT-LIB 2 scripts,
				// never the user's original prompt, conversation history, or rationale.
				var prompt strings.Builder
				prompt.WriteString("You are performing BLIND BACK-TRANSLATION for roundtrip verification.\n")
				prompt.WriteString("Do NOT read repository files or speculate about unstated requirements. Translate ONLY what is explicitly encoded below.\n\n")
				fmt.Fprintf(&prompt, "Component: %s (%s)\n", node.ID, node.Title)
				if len(node.Assumptions) > 0 {
					prompt.WriteString("Formal Assumptions:\n")
					for _, a := range node.Assumptions {
						fmt.Fprintf(&prompt, "- %s\n", a)
					}
				}
				if len(node.Guarantees) > 0 {
					prompt.WriteString("Formal Guarantees:\n")
					for _, gr := range node.Guarantees {
						fmt.Fprintf(&prompt, "- %s\n", gr)
					}
				}
				prompt.WriteString("\nSMT-LIB 2 Specification:\n```smt2\n")
				prompt.WriteString(strings.Join(freshScripts, "\n\n"))
				prompt.WriteString("\n```\n\nOutput a SHORT, scannable plain-English review for a human product/engineering reviewer (not a logic textbook):\n" +
					"- Write in everyday product/domain language (e.g., \"a PR check cannot succeed if final evidence is incomplete\"). Avoid raw SMT/solver jargon (`sat`, `unsat`, `->`, `contradiction`) and avoid repeating camelCase SMT variable names unless briefly mapping them to real system behavior.\n" +
					"- Section 1 (Rules): 3-6 short bullet points stating what the spec enforces.\n" +
					"- Section 2 (Concrete Examples): 3-5 brief \"When X -> Outcome Y\" examples covering allowed and denied cases.\n" +
					"- Section 3 (Not Enforced Here): 2-4 concise bullets noting what is left unconstrained or outside this formal check.")

				res, invErr := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
					TypeName: "research",
					Role:     "Blind Back-Translator",
					Prompt:   prompt.String(),
					Fork:     false,
					SilentParent:  true,
					OneShot:       true,
				})
				if invErr != nil {
					return extension.AgentToolResult{}, fmt.Errorf("isolated back-translation subagent failed: %w", invErr)
				}
				backText := strings.TrimSpace(res.Output)
				if backText == "" {
					return extension.AgentToolResult{}, errors.New("isolated back-translation subagent returned empty output")
				}

				ctrl.mu.Lock()
				g = ctrl.ensureFormalGraphLocked()
				if nIdx := g.findNodeIndex(nodeID); nIdx >= 0 {
					curHash := g.Nodes[nIdx].ContentHash
					g.Nodes[nIdx].Roundtrip = &SpecRoundtripRecord{
						NodeContentHash:     curHash,
						BacktranslationText: backText,
						UpdatedAt:           time.Now().UTC(),
					}
					ctrl.persistFormalGraphLocked()
				}
				ctrl.mu.Unlock()

				return textResult("Isolated blind back-translation recorded for "+nodeID+":\n\n"+backText+"\n\nNext: independently re-formalize these plain-English rules into SMT-LIB 2 and call formal_roundtrip(action: \"check_equivalence\").", map[string]any{
					"nodeId":              nodeID,
					"backtranslationText": backText,
				}), nil

			case "check_equivalence":
				if strings.TrimSpace(input.ReformalizedEquivSMT2) == "" {
					return extension.AgentToolResult{}, errors.New("reformalized_equiv_smt2 is required for check_equivalence")
				}
				if node.Roundtrip == nil || node.Roundtrip.NodeContentHash != node.ContentHash || strings.TrimSpace(node.Roundtrip.BacktranslationText) == "" {
					return extension.AgentToolResult{}, fmt.Errorf("run formal_roundtrip(action: \"backtranslate\") on %q for current content hash before check_equivalence", nodeID)
				}

				z3Path, _, z3Err := ctrl.ensureZ3Available(ctx)
				if z3Err != nil {
					return extension.AgentToolResult{}, z3Err
				}
				timeout := smt.DefaultTimeout
				if input.TimeoutSec > 0 {
					if input.TimeoutSec > 60 {
						input.TimeoutSec = 60
					}
					timeout = time.Duration(input.TimeoutSec) * time.Second
				}
				res, runErr := ctrl.smtManager().Check(ctx, z3Path, input.ReformalizedEquivSMT2, timeout)
				if runErr != nil && res.Verdict == "" {
					return extension.AgentToolResult{}, runErr
				}

				passed := runErr == nil && res.Verdict == smt.VerdictUnsat
				ctrl.mu.Lock()
				g = ctrl.ensureFormalGraphLocked()
				if nIdx := g.findNodeIndex(nodeID); nIdx >= 0 && g.Nodes[nIdx].Roundtrip != nil {
					rt := g.Nodes[nIdx].Roundtrip
					rt.EquivScriptHash = res.ScriptHash
					rt.EquivVerdict = res.Verdict
					rt.EquivPassed = passed
					rt.EquivModel = res.Model
					if !passed {
						rt.UserSignedOff = false
					}
					rt.UpdatedAt = time.Now().UTC()
					ctrl.persistFormalGraphLocked()
				}
				ctrl.mu.Unlock()

				if passed {
					return textResult(fmt.Sprintf("Roundtrip equivalence PASSED (UNSAT) for %s (hash=%s). Next: call formal_roundtrip(action: \"sign_off\", node_id: %q) so the user can confirm no intent was silently dropped.", nodeID, res.ScriptHash[:12], nodeID), res), nil
				}
				msg := fmt.Sprintf("Roundtrip equivalence FAILED for %s (verdict=%s).", nodeID, res.Verdict)
				if res.Model != "" {
					msg += "\nDisagreement counterexample:\n" + res.Model
				}
				if len(res.Diagnostics) > 0 {
					msg += "\nDiagnostics:\n" + strings.Join(res.Diagnostics, "\n")
				}
				return textResult(msg, res), nil

			case "sign_off":
				if node.Roundtrip == nil || node.Roundtrip.NodeContentHash != node.ContentHash || !node.Roundtrip.EquivPassed {
					return extension.AgentToolResult{}, fmt.Errorf("formal leaf %q must pass backtranslate and check_equivalence for current content hash before sign_off", nodeID)
				}
				ui := ctrl.uiContext(ctx)
				if !isRealUI(ui) {
					return extension.AgentToolResult{}, errors.New("no interactive UI is available for formal_roundtrip sign_off")
				}
				branchUI, canBranch := ui.(extension.BranchDiscussUIContext)
				signOffOpts := []extension.AskQuestionOption{
					{Label: "Approve spec scenarios", Description: "Mark this formal leaf signed off", Recommended: true},
					{Label: "Needs revision", Description: "Reject and specify missing or altered constraints"},
				}
				if canBranch {
					signOffOpts = append(signOffOpts, extension.AskQuestionOption{
						Label:       discussInBranchOptionLabel,
						Description: "Open a /btw-style branch conversation to unpack terms or explore changes before signing off",
					})
				}

				resp, askErr := askStructured(ctx, ui, extension.AskQuestionsRequest{
					Title:   fmt.Sprintf("Spec Roundtrip Sign-Off: %s (%s)", node.ID, node.Title),
					Context: node.Roundtrip.BacktranslationText,
					Questions: []extension.AskQuestionItem{{
						ID:           "roundtrip_signoff",
						Question:     "Do these back-translated rules and scenarios faithfully capture your intent (no missing edge cases or dropped constraints)?",
						AllowWriteIn: true,
						Options:      signOffOpts,
					}},
				})
				if askErr != nil && !errors.Is(askErr, context.Canceled) {
					return extension.AgentToolResult{}, askErr
				}
				if resp.Cancelled || errors.Is(askErr, context.Canceled) || len(resp.Answers) == 0 {
					return textResult("User cancelled spec roundtrip sign-off.", map[string]any{"signedOff": false, "cancelled": true}), nil
				}
				ans := resp.Answers[0]
				selected := ""
				if len(ans.Selected) > 0 {
					selected = ans.Selected[0]
				}
				feedback := strings.TrimSpace(ans.WriteIn)
				approved := !ans.Skipped && feedback == "" && selected == "Approve spec scenarios"
				viaBranch := false

				if canBranch && feedback == "" && selected == discussInBranchOptionLabel {
					var ctxBuf strings.Builder
					fmt.Fprintf(&ctxBuf, "Formal Leaf: %s — %s\n", node.ID, node.Title)
					if len(node.Assumptions) > 0 {
						ctxBuf.WriteString("\nAssumptions:\n")
						for _, a := range node.Assumptions {
							fmt.Fprintf(&ctxBuf, "- %s\n", a)
						}
					}
					if len(node.Guarantees) > 0 {
						ctxBuf.WriteString("\nGuarantees:\n")
						for _, gr := range node.Guarantees {
							fmt.Fprintf(&ctxBuf, "- %s\n", gr)
						}
					}
					fmt.Fprintf(&ctxBuf, "\nBack-Translated Spec Review:\n%s\n", node.Roundtrip.BacktranslationText)

					bResp, bErr := branchUI.BranchDiscuss(ctx, extension.BranchDiscussRequest{
						Title:          fmt.Sprintf("Discuss Spec: %s", node.ID),
						Topic:          fmt.Sprintf("Review formal leaf %s (%s) before sign-off", node.ID, node.Title),
						Context:        strings.TrimSpace(ctxBuf.String()),
						InitialMessage: "Ask about any term, edge case, or missing requirement. Type /done when ready to summarize and decide whether to approve or revise.",
					})
					if bErr != nil && !errors.Is(bErr, context.Canceled) {
						return extension.AgentToolResult{}, bErr
					}
					if bResp.Cancelled || errors.Is(bErr, context.Canceled) || strings.TrimSpace(bResp.Summary) == "" {
						return textResult("User cancelled spec sign-off branch discussion.", map[string]any{"signedOff": false, "cancelled": true, "viaBranchDiscuss": true}), nil
					}

					viaBranch = true
					summary := strings.TrimSpace(bResp.Summary)
					followResp, followErr := askStructured(ctx, ui, extension.AskQuestionsRequest{
						Title:   fmt.Sprintf("Finalize Sign-Off: %s (%s)", node.ID, node.Title),
						Context: "Branch discussion summary:\n" + summary,
						Questions: []extension.AskQuestionItem{{
							ID:           "roundtrip_signoff_after_discuss",
							Question:     "After this discussion, should this formal leaf be approved as-is or revised with the summary above?",
							AllowWriteIn: true,
							Options: []extension.AskQuestionOption{
								{Label: "Apply revisions from discussion", Description: "Reject current spec and update it with the summarized changes", Recommended: true},
								{Label: "Approve spec scenarios", Description: "Current spec is faithful; mark this formal leaf signed off"},
							},
						}},
					})
					if followErr != nil && !errors.Is(followErr, context.Canceled) {
						return extension.AgentToolResult{}, followErr
					}
					if followResp.Cancelled || errors.Is(followErr, context.Canceled) || len(followResp.Answers) == 0 {
						return textResult("User cancelled spec roundtrip sign-off after branch discussion.", map[string]any{"signedOff": false, "cancelled": true, "viaBranchDiscuss": true}), nil
					}
					fAns := followResp.Answers[0]
					fWriteIn := strings.TrimSpace(fAns.WriteIn)
					fSel := ""
					if len(fAns.Selected) > 0 {
						fSel = fAns.Selected[0]
					}
					approved = !fAns.Skipped && fWriteIn == "" && fSel == "Approve spec scenarios"
					feedback = summary
					if fWriteIn != "" {
						feedback = summary + "\nAdditional note: " + fWriteIn
					}
				}

				ctrl.mu.Lock()
				g = ctrl.ensureFormalGraphLocked()
				if nIdx := g.findNodeIndex(nodeID); nIdx >= 0 && g.Nodes[nIdx].Roundtrip != nil {
					g.Nodes[nIdx].Roundtrip.UserSignedOff = approved
					g.Nodes[nIdx].Roundtrip.UserFeedback = feedback
					g.Nodes[nIdx].Roundtrip.UpdatedAt = time.Now().UTC()
					ctrl.persistFormalGraphLocked()
				}
				ctrl.mu.Unlock()

				if approved {
					return textResult(fmt.Sprintf("User signed off on formal leaf %q (%s).", node.ID, node.Title), map[string]any{"signedOff": true, "nodeId": node.ID, "viaBranchDiscuss": viaBranch}), nil
				}
				if feedback == "" {
					feedback = "User requested revisions to the formal specification."
				}
				return textResult(fmt.Sprintf("Spec sign-off REJECTED for %q: %s\nUpdate the node via spec_graph, re-verify via smt_check, and re-run formal_roundtrip.", node.ID, feedback), map[string]any{"signedOff": false, "feedback": feedback, "viaBranchDiscuss": viaBranch}), nil

			default:
				return extension.AgentToolResult{}, fmt.Errorf("unknown formal_roundtrip action %q", action)
			}
		},
	}
}
