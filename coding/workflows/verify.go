package workflows

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/nodespawn"
)

// µPi: Post-implementation roundtrip verification (/verify) and automatic
// post-execution gate for plans originating from /formal-design.

const (
	maxVerifySettleNudges = 3
	maxVerifyDiffChars    = 48000
	verifyCmdTimeout      = 2 * time.Minute
)

// VerifyLeafCheck stores one harness-executed test/fixture command result tied to a diff hash.
type VerifyLeafCheck struct {
	NodeID    string    `json:"nodeId"`
	Kind      string    `json:"kind"` // formal_fixtures | blackbox_tests
	Command   string    `json:"command"`
	Passed    bool      `json:"passed"`
	ExitCode  int       `json:"exitCode"`
	Output    string    `json:"output,omitempty"`
	DiffHash  string    `json:"diffHash"`
	CheckedAt time.Time `json:"checkedAt"`
}

// VerifyAuditResult records the independent auditor subagent's verdict comparing
// the blind diff-to-spec summary against the locked spec_graph or objective.
type VerifyAuditResult struct {
	Passed    bool      `json:"passed"`
	Summary   string    `json:"summary"`
	DiffHash  string    `json:"diffHash"`
	CheckedAt time.Time `json:"checkedAt"`
}

// VerifyReport is the persisted verification ledger at <agentDir>/artifacts/<sessionID>/verify-report.json.
type VerifyReport struct {
	Active         bool                       `json:"active"`
	Completed      bool                       `json:"completed"`
	FromFormalPlan bool                       `json:"fromFormalPlan,omitempty"`
	Objective      string                     `json:"objective,omitempty"`
	BaseRef        string                     `json:"baseRef,omitempty"`
	BlindDiffSpec  string                     `json:"blindDiffSpec,omitempty"`
	BlindDiffHash  string                     `json:"blindDiffHash,omitempty"`
	LeafChecks     map[string]VerifyLeafCheck `json:"leafChecks,omitempty"`
	BlackboxDrafts map[string]string          `json:"blackboxDrafts,omitempty"`
	Audit          *VerifyAuditResult         `json:"audit,omitempty"`
	SettleNudges   int                        `json:"settleNudges,omitempty"`
	ArtifactPath   string                     `json:"artifactPath,omitempty"`
	UpdatedAt      time.Time                  `json:"updatedAt"`
}

func (c *Controller) persistVerifyLocked() {
	if c.verify == nil {
		return
	}
	c.verify.UpdatedAt = time.Now().UTC()
	jsonPath := c.artifactPath("verify-report.json")
	mdPath := c.artifactPath("verify-report.md")
	c.verify.ArtifactPath = jsonPath
	if raw, err := json.MarshalIndent(c.verify, "", "  "); err == nil {
		_ = writeAtomicFile(jsonPath, raw)
	}
	_ = writeAtomicFile(mdPath, []byte(renderVerifyReportMarkdown(c.verify)))
}

func (c *Controller) loadVerifyFromDiskLocked(dir string) {
	if raw, err := os.ReadFile(dir + "/verify-report.json"); err == nil {
		var vr VerifyReport
		if json.Unmarshal(raw, &vr) == nil {
			vr.ArtifactPath = dir + "/verify-report.json"
			if vr.LeafChecks == nil {
				vr.LeafChecks = make(map[string]VerifyLeafCheck)
			}
			if vr.BlackboxDrafts == nil {
				vr.BlackboxDrafts = make(map[string]string)
			}
			c.verify = &vr
			if vr.Active && !vr.Completed && c.activeMode == "" {
				c.activeMode = "verify"
			}
		}
	}
}

func renderVerifyReportMarkdown(v *VerifyReport) string {
	if v == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Roundtrip Verification Report\n\n")
	if v.Objective != "" {
		fmt.Fprintf(&b, "**Objective:** %s\n\n", v.Objective)
	}
	fmt.Fprintf(&b, "**Status:** active=%v, completed=%v\n\n", v.Active, v.Completed)
	if v.BlindDiffSpec != "" {
		fmt.Fprintf(&b, "## Blind Diff-to-Spec (diff fingerprint `%s`)\n\n%s\n\n", shortHash(v.BlindDiffHash), v.BlindDiffSpec)
	}
	if len(v.LeafChecks) > 0 {
		b.WriteString("## Executed Leaf Checks\n\n")
		for id, lc := range v.LeafChecks {
			state := "FAIL"
			if lc.Passed {
				state = "PASS"
			}
			fmt.Fprintf(&b, "- **%s** (`%s`): **%s** (exit=%d, diff_fingerprint=`%s`, cmd=`%s`)\n",
				id, lc.Kind, state, lc.ExitCode, shortHash(lc.DiffHash), lc.Command)
		}
		b.WriteString("\n")
	}
	if v.Audit != nil {
		state := "FAIL"
		if v.Audit.Passed {
			state = "PASS"
		}
		fmt.Fprintf(&b, "## Independent Diff Audit (%s, diff fingerprint `%s`)\n\n%s\n", state, shortHash(v.Audit.DiffHash), v.Audit.Summary)
	}
	return b.String()
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func (c *Controller) startVerify(objective string, fromFormalPlan bool) {
	c.deactivateOtherModes("verify")
	c.mu.Lock()
	c.activeMode = "verify"
	if objective == "" {
		switch {
		case c.formalGraph != nil && c.formalGraph.Objective != "":
			objective = c.formalGraph.Objective
		case c.plan != nil && c.plan.Title != "":
			objective = c.plan.Title
		}
	}
	c.verify = &VerifyReport{
		Active:         true,
		Completed:      false,
		FromFormalPlan: fromFormalPlan,
		Objective:      strings.TrimSpace(objective),
		LeafChecks:     make(map[string]VerifyLeafCheck),
		BlackboxDrafts: make(map[string]string),
	}
	if lp := c.artifactPath("verify-audit-ledger.json"); lp != "" {
		_ = os.Remove(lp)
	}
	c.persistVerifyLocked()
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
}

func (c *Controller) stopVerify(reason string) {
	c.mu.Lock()
	if c.verify != nil {
		c.verify.Active = false
		c.persistVerifyLocked()
	}
	if c.activeMode == "verify" {
		c.activeMode = ""
	}
	ui := c.lastUI
	c.mu.Unlock()
	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil && reason != "" {
		ui.Notify(reason, "info")
	}
}

// triggerPostFormalVerifyLocked transitions into automatic /verify mode when a plan
// originating from /formal-design finishes executing. Returns true if verification started.
func (c *Controller) triggerPostFormalVerifyLocked() (started bool, objective string) {
	if !c.formalDesignOrigin {
		return false, ""
	}
	c.formalDesignOrigin = false
	objective = ""
	if c.formalGraph != nil && c.formalGraph.Objective != "" {
		objective = c.formalGraph.Objective
	} else if c.plan != nil && c.plan.Title != "" {
		objective = c.plan.Title
	}
	c.activeMode = "verify"
	c.verify = &VerifyReport{
		Active:         true,
		Completed:      false,
		FromFormalPlan: true,
		Objective:      objective,
		LeafChecks:     make(map[string]VerifyLeafCheck),
		BlackboxDrafts: make(map[string]string),
	}
	if lp := c.artifactPath("verify-audit-ledger.json"); lp != "" {
		_ = os.Remove(lp)
	}
	c.persistVerifyLocked()
	return true, objective
}

func (c *Controller) sendPostFormalVerifyFollowUp(objective string) {
	if c.pi == nil {
		return
	}
	if ui := c.lastUI; isRealUI(ui) {
		ui.Notify("Formal-design plan finished — running automatic /verify roundtrip gate.", "info")
	}
	prompt := "Implementation steps from /formal-design are complete. Automatic /verify roundtrip verification is now active.\nRun verify_roundtrip: (1) run_blind_diff_spec, (2) run_formal_fixtures for each formal leaf and run_blackbox_tests for each contract leaf, (3) audit_diff, and (4) complete."
	if strings.TrimSpace(objective) != "" {
		prompt = fmt.Sprintf("Implementation steps from /formal-design (%s) are complete. Automatic /verify roundtrip verification is now active.\nRun verify_roundtrip: (1) run_blind_diff_spec, (2) run_formal_fixtures for each formal leaf and run_blackbox_tests for each contract leaf, (3) audit_diff, and (4) complete.", objective)
	}
	c.pi.SendUserMessage(prompt, &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
}

func (c *Controller) verifyContextMessage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "verify" || c.verify == nil || !c.verify.Active {
		return ""
	}
	var b strings.Builder
	b.WriteString("[WORKFLOW: /verify ROUNDTRIP VERIFICATION GATE]\n")
	if c.verify.Objective != "" {
		fmt.Fprintf(&b, "Objective: %s\n", c.verify.Objective)
	}
	b.WriteString("You MUST complete leaf-typed roundtrip verification using the verify_roundtrip tool before finishing:\n")
	b.WriteString("1. verify_roundtrip(action: \"run_blind_diff_spec\") — harness runs git diff and spawns a zero-history blind subagent seeing ONLY the diff.\n")
	if c.formalGraph != nil && len(c.formalGraph.Nodes) > 0 {
		b.WriteString("2. For each formal leaf in spec_graph: verify_roundtrip(action: \"run_formal_fixtures\", node_id: ..., command: ...) to run solver-derived fixture tests.\n")
		b.WriteString("3. For each contract leaf in spec_graph: optionally draft_blackbox_tests (isolated from implementation body), then run_blackbox_tests(node_id: ..., command: ...).\n")
	} else {
		b.WriteString("2. Run relevant black-box/integration tests via verify_roundtrip(action: \"run_blackbox_tests\", node_id: \"general\", command: ...).\n")
	}
	b.WriteString("4. verify_roundtrip(action: \"audit_diff\") — spawns an independent auditor judge comparing the blind diff spec against the locked spec_graph / objective.\n")
	b.WriteString("5. If any check or audit fails, fix the code and re-run from step 1 (editing code changes the diff hash and invalidates stale checks).\n")
	b.WriteString("6. Call verify_roundtrip(action: \"complete\") to clear the verification gate.")
	return b.String()
}

func (c *Controller) onVerifyBeforeSettle(ctx context.Context, evt *extension.AgentBeforeSettleEvent) (extension.AgentBeforeSettleEventResult, bool) {
	c.mu.Lock()
	if c.activeMode != "verify" || c.verify == nil || !c.verify.Active || c.verify.Completed {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	if evt.Outcome == extension.AgentActivityAborted {
		c.verify.Active = false
		c.activeMode = ""
		c.persistVerifyLocked()
		c.mu.Unlock()
		c.syncActiveWorkflowTools()
		c.notify()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	if evt.Outcome != extension.AgentActivityCompleted {
		c.mu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, false
	}
	if c.verify.SettleNudges >= maxVerifySettleNudges {
		c.verify.Active = false
		c.activeMode = ""
		c.persistVerifyLocked()
		ui := c.lastUI
		c.mu.Unlock()
		c.syncActiveWorkflowTools()
		c.notify()
		if ui != nil {
			ui.Notify("Verification paused after max nudges; run /verify to resume.", "warning")
		}
		return extension.AgentBeforeSettleEventResult{}, false
	}
	c.verify.SettleNudges++
	baseRef := c.verify.BaseRef
	c.persistVerifyLocked()
	c.mu.Unlock()

	_, diffHash, _ := c.captureWorkspaceDiff(ctx, baseRef)
	gaps := c.verifyCompletionGaps(diffHash, false)
	msg := "All verification checks appear fresh. Call verify_roundtrip(action: \"complete\") now to close the /verify gate."
	if len(gaps) > 0 {
		msg = "Roundtrip verification gate is NOT satisfied yet. Complete the remaining items and call verify_roundtrip(action: \"complete\"):\n- " + strings.Join(gaps, "\n- ")
	}
	cont := true
	drafts := append([]extension.SessionBoundaryDraft(nil), evt.Entries...)
	drafts = append(drafts, extension.SessionBoundaryDraft{
		Type:       extension.SessionBoundaryDraftCustomMessage,
		CustomType: "micropi-verify-continue",
		Content:    msg,
		Display:    false,
	})
	return extension.AgentBeforeSettleEventResult{
		Entries:  &drafts,
		Continue: &cont,
	}, true
}

func (c *Controller) sessionCWD() string {
	if c != nil && c.sess != nil && c.sess.Services() != nil {
		return c.sess.Services().CWD()
	}
	return ""
}

// captureWorkspaceDiff runs git diff (+ git status --short) in the session workspace and returns
// the combined diff text and its canonical SHA-256 digest.
func (c *Controller) captureWorkspaceDiff(ctx context.Context, baseRef string) (diffText, diffHash string, err error) {
	cwd := c.sessionCWD()
	if cwd == "" {
		return "", "", errors.New("workspace CWD is unavailable")
	}
	diffCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	args := []string{"diff"}
	if ref := strings.TrimSpace(baseRef); ref != "" {
		args = append(args, ref)
	}
	cmd := exec.CommandContext(diffCtx, "git", args...)
	cmd.Dir = cwd
	nodespawn.DetachFromTerminal(cmd)
	var diffOut, diffErr bytes.Buffer
	cmd.Stdout = &diffOut
	cmd.Stderr = &diffErr
	if runErr := cmd.Run(); runErr != nil {
		return "", "", fmt.Errorf("git diff failed: %w (%s)", runErr, strings.TrimSpace(diffErr.String()))
	}

	statusCmd := exec.CommandContext(diffCtx, "git", "status", "--short")
	statusCmd.Dir = cwd
	nodespawn.DetachFromTerminal(statusCmd)
	var statusOut bytes.Buffer
	statusCmd.Stdout = &statusOut
	_ = statusCmd.Run()

	var combined strings.Builder
	if st := strings.TrimSpace(statusOut.String()); st != "" {
		combined.WriteString("=== git status --short ===\n")
		combined.WriteString(st)
		combined.WriteString("\n\n")
	}
	combined.WriteString("=== git diff ===\n")
	combined.WriteString(diffOut.String())

	full := combined.String()
	sum := sha256.Sum256([]byte(full))
	hash := hex.EncodeToString(sum[:])

	if len(full) > maxVerifyDiffChars {
		full = full[:maxVerifyDiffChars] + "\n\n...[diff truncated to 48000 chars]..."
	}
	return full, hash, nil
}

func (c *Controller) verifyCompletionGaps(currentDiffHash string, skipGeneralTests bool) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.verify == nil {
		return []string{"no active verification report"}
	}
	var gaps []string
	if strings.TrimSpace(c.verify.BlindDiffSpec) == "" || c.verify.BlindDiffHash != currentDiffHash {
		gaps = append(gaps, "run verify_roundtrip(action: \"run_blind_diff_spec\") for the current git diff")
	}
	if c.formalGraph != nil && len(c.formalGraph.Nodes) > 0 {
		for _, n := range c.formalGraph.Nodes {
			switch n.Kind {
			case NodeKindFormal:
				lc, ok := c.verify.LeafChecks[n.ID]
				if !ok || lc.Kind != "formal_fixtures" || !lc.Passed || lc.DiffHash != currentDiffHash {
					gaps = append(gaps, fmt.Sprintf("formal leaf %q (%s) needs a fresh passing run_formal_fixtures check for the current diff", n.ID, n.Title))
				}
			case NodeKindContract:
				lc, ok := c.verify.LeafChecks[n.ID]
				if !ok || lc.Kind != "blackbox_tests" || !lc.Passed || lc.DiffHash != currentDiffHash {
					gaps = append(gaps, fmt.Sprintf("contract leaf %q (%s) needs a fresh passing run_blackbox_tests check for the current diff", n.ID, n.Title))
				}
			}
		}
	} else if !skipGeneralTests {
		anyPass := false
		for _, lc := range c.verify.LeafChecks {
			if lc.Passed && lc.DiffHash == currentDiffHash {
				anyPass = true
				break
			}
		}
		if !anyPass {
			gaps = append(gaps, "run at least one fresh passing test command via verify_roundtrip(action: \"run_blackbox_tests\") (or pass skip_tests: true on complete for non-executable/docs-only diffs)")
		}
	}
	if c.verify.Audit == nil || !c.verify.Audit.Passed || c.verify.Audit.DiffHash != currentDiffHash {
		gaps = append(gaps, "run verify_roundtrip(action: \"audit_diff\") and obtain a passing verdict from the independent auditor for the current diff")
	}
	return gaps
}

func verifyRoundtripTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "verify_roundtrip",
		Label:         "verify_roundtrip",
		Description:   "Harness-enforced post-implementation roundtrip verification tool: runs blind git-diff-to-spec extraction in a zero-history subagent, executes real formal fixture and clean-room black-box test commands, runs an independent diff auditor judge, and clears the /verify gate only when all checks match the current diff hash.",
		PromptSnippet: "Drive roundtrip verification (status, run_blind_diff_spec, run_formal_fixtures, draft_blackbox_tests, run_blackbox_tests, audit_diff, complete).",
		Parameters: json.RawMessage(`{
			"type": "object",
			"required": ["action"],
			"properties": {
				"action": {
					"type": "string",
					"enum": ["status", "run_blind_diff_spec", "run_formal_fixtures", "draft_blackbox_tests", "run_blackbox_tests", "audit_diff", "complete"]
				},
				"base_ref": { "type": "string", "description": "Optional git base ref for git diff (e.g. HEAD~1 or main)." },
				"node_id": { "type": "string", "description": "spec_graph leaf node ID (or 'general' when running standalone /verify without a graph)." },
				"command": { "type": "string", "description": "Shell command to execute for run_formal_fixtures or run_blackbox_tests." },
				"public_signatures": { "type": "string", "description": "Public interface/API signatures (no implementation body) for draft_blackbox_tests." },
				"skip_tests": { "type": "boolean", "description": "Only valid for standalone /verify complete without a spec_graph on non-executable diffs." }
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
				Action           string `json:"action"`
				BaseRef          string `json:"base_ref"`
				NodeID           string `json:"node_id"`
				Command          string `json:"command"`
				PublicSignatures string `json:"public_signatures"`
				SkipTests        bool   `json:"skip_tests"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid verify_roundtrip arguments: %w", err)
			}

			ctrl.mu.Lock()
			if ctrl.verify == nil {
				ctrl.verify = &VerifyReport{
					Active:         true,
					LeafChecks:     make(map[string]VerifyLeafCheck),
					BlackboxDrafts: make(map[string]string),
				}
			}
			if strings.TrimSpace(input.BaseRef) != "" {
				ctrl.verify.BaseRef = strings.TrimSpace(input.BaseRef)
			}
			baseRef := ctrl.verify.BaseRef
			ctrl.mu.Unlock()

			action := strings.ToLower(strings.TrimSpace(input.Action))
			switch action {
			case "status":
				_, diffHash, diffErr := ctrl.captureWorkspaceDiff(ctx, baseRef)
				if diffErr != nil {
					return extension.AgentToolResult{}, diffErr
				}
				gaps := ctrl.verifyCompletionGaps(diffHash, false)
				ctrl.mu.Lock()
				report := *ctrl.verify
				ctrl.mu.Unlock()
				if len(gaps) == 0 {
					return textResult(fmt.Sprintf("Verification ready for diff %s. Call verify_roundtrip(action: \"complete\") to clear the gate.", shortHash(diffHash)), map[string]any{"diffHash": diffHash, "gaps": gaps, "report": report}), nil
				}
				return textResult(fmt.Sprintf("Verification status for diff %s (%d remaining gap(s)):\n- %s", shortHash(diffHash), len(gaps), strings.Join(gaps, "\n- ")), map[string]any{"diffHash": diffHash, "gaps": gaps, "report": report}), nil

			case "run_blind_diff_spec":
				diffText, diffHash, diffErr := ctrl.captureWorkspaceDiff(ctx, baseRef)
				if diffErr != nil {
					return extension.AgentToolResult{}, diffErr
				}
				mgr := subagents.ForSession(ctrl.sess)
				if mgr == nil {
					return extension.AgentToolResult{}, errors.New("subagents manager unavailable; cannot run blind diff-to-spec subagent")
				}

				// µPi: Strict context isolation via shared RETRACE (arXiv:2608.08950) blind diff engine —
				// the blind subagent sees ONLY the raw git diff, never the original user request,
				// spec-graph, plan, or chat history.
				blindSpec, invErr := runBlindDiffReconstruction(ctx, mgr, "", "", diffText, "Blind Diff-to-Spec Extractor", "")
				if invErr != nil {
					return extension.AgentToolResult{}, fmt.Errorf("blind diff-to-spec subagent failed: %w", invErr)
				}
				if blindSpec == "" {
					return extension.AgentToolResult{}, errors.New("blind diff-to-spec subagent returned empty output")
				}

				ctrl.mu.Lock()
				ctrl.verify.BlindDiffSpec = blindSpec
				ctrl.verify.BlindDiffHash = diffHash
				ctrl.persistVerifyLocked()
				ctrl.mu.Unlock()

				return textResult(fmt.Sprintf("Recorded blind diff-to-spec for diff %s:\n\n%s", shortHash(diffHash), blindSpec), map[string]any{
					"diffHash":      diffHash,
					"blindDiffSpec": blindSpec,
				}), nil

			case "draft_blackbox_tests":
				nodeID := strings.TrimSpace(input.NodeID)
				if nodeID == "" {
					return extension.AgentToolResult{}, errors.New("node_id is required for draft_blackbox_tests")
				}
				ctrl.mu.Lock()
				var node *SpecNode
				if ctrl.formalGraph != nil {
					if idx := ctrl.formalGraph.findNodeIndex(nodeID); idx >= 0 {
						cp := ctrl.formalGraph.Nodes[idx]
						node = &cp
					}
				}
				obj := ctrl.verify.Objective
				ctrl.mu.Unlock()
				if node == nil && strings.TrimSpace(input.PublicSignatures) == "" {
					return extension.AgentToolResult{}, fmt.Errorf("node %q not found in spec_graph and public_signatures is empty", nodeID)
				}
				mgr := subagents.ForSession(ctrl.sess)
				if mgr == nil {
					return extension.AgentToolResult{}, errors.New("subagents manager unavailable; cannot draft clean-room black-box tests")
				}

				// µPi: Clean-room black-box isolation — sees only contract (A, G) and public signatures, never the implementation body.
				var prompt strings.Builder
				prompt.WriteString("You are a CLEAN-ROOM BLACK-BOX TEST AUTHOR. Do NOT read implementation files.\n")
				prompt.WriteString("Design concise, high-signal black-box test cases derived strictly from the specification and public interface below.\n\n")
				if node != nil {
					fmt.Fprintf(&prompt, "Contract Node: %s — %s (%s)\n", node.ID, node.Title, node.Kind)
					if len(node.Assumptions) > 0 {
						prompt.WriteString("Assumptions:\n")
						for _, a := range node.Assumptions {
							fmt.Fprintf(&prompt, "- %s\n", a)
						}
					}
					if len(node.Guarantees) > 0 {
						prompt.WriteString("Guarantees:\n")
						for _, gr := range node.Guarantees {
							fmt.Fprintf(&prompt, "- %s\n", gr)
						}
					}
				} else if obj != "" {
					fmt.Fprintf(&prompt, "Objective: %s\n", obj)
				}
				if sigs := strings.TrimSpace(input.PublicSignatures); sigs != "" {
					fmt.Fprintf(&prompt, "\nPublic Signatures / Interface:\n%s\n", sigs)
				}
				prompt.WriteString("\nOutput concrete boundary, negative, and happy-path test cases with exact expected inputs and outputs.")

				res, invErr := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
					TypeName: "research",
					Role:     "Clean-Room Black-Box Test Author",
					Prompt:   prompt.String(),
					Fork:     false,
					SilentParent:  true,
					OneShot:       true,
				})
				if invErr != nil {
					return extension.AgentToolResult{}, fmt.Errorf("clean-room black-box test author failed: %w", invErr)
				}
				draft := strings.TrimSpace(res.Output)
				ctrl.mu.Lock()
				if ctrl.verify.BlackboxDrafts == nil {
					ctrl.verify.BlackboxDrafts = make(map[string]string)
				}
				ctrl.verify.BlackboxDrafts[nodeID] = draft
				ctrl.persistVerifyLocked()
				ctrl.mu.Unlock()

				return textResult("Clean-room black-box test specification for "+nodeID+":\n\n"+draft, map[string]any{"nodeId": nodeID, "draft": draft}), nil

			case "run_formal_fixtures", "run_blackbox_tests":
				nodeID := strings.TrimSpace(input.NodeID)
				cmdStr := strings.TrimSpace(input.Command)
				if nodeID == "" || cmdStr == "" {
					return extension.AgentToolResult{}, errors.New("node_id and command are required")
				}
				checkKind := "blackbox_tests"
				if action == "run_formal_fixtures" {
					checkKind = "formal_fixtures"
				}
				ctrl.mu.Lock()
				if ctrl.formalGraph != nil && len(ctrl.formalGraph.Nodes) > 0 && nodeID != "general" {
					idx := ctrl.formalGraph.findNodeIndex(nodeID)
					if idx < 0 {
						ctrl.mu.Unlock()
						return extension.AgentToolResult{}, fmt.Errorf("node %q not found in spec_graph", nodeID)
					}
					wantKind := NodeKindContract
					if checkKind == "formal_fixtures" {
						wantKind = NodeKindFormal
					}
					if ctrl.formalGraph.Nodes[idx].Kind != wantKind {
						gotKind := ctrl.formalGraph.Nodes[idx].Kind
						ctrl.mu.Unlock()
						return extension.AgentToolResult{}, fmt.Errorf("node %q has kind %q, want %q for %s", nodeID, gotKind, wantKind, action)
					}
				}
				ctrl.mu.Unlock()

				_, diffHash, diffErr := ctrl.captureWorkspaceDiff(ctx, baseRef)
				if diffErr != nil {
					return extension.AgentToolResult{}, diffErr
				}

				runCtx, cancel := context.WithTimeout(ctx, verifyCmdTimeout)
				cmd := verifyShellCommand(runCtx, cmdStr)
				if cwd := ctrl.sessionCWD(); cwd != "" {
					cmd.Dir = cwd
				}
				outBytes, runErr := cmd.CombinedOutput()
				cancel()

				exitCode := 0
				if runErr != nil {
					exitCode = 1
					if ee, ok := errors.AsType[*exec.ExitError](runErr); ok {
						exitCode = ee.ExitCode()
					}
				}
				outStr := strings.TrimSpace(string(outBytes))
				if runes := []rune(outStr); len(runes) > 2000 {
					outStr = string(runes[len(runes)-2000:])
				}

				lc := VerifyLeafCheck{
					NodeID:    nodeID,
					Kind:      checkKind,
					Command:   cmdStr,
					Passed:    runErr == nil,
					ExitCode:  exitCode,
					Output:    outStr,
					DiffHash:  diffHash,
					CheckedAt: time.Now().UTC(),
				}
				ctrl.mu.Lock()
				if ctrl.verify.LeafChecks == nil {
					ctrl.verify.LeafChecks = make(map[string]VerifyLeafCheck)
				}
				ctrl.verify.LeafChecks[nodeID] = lc
				ctrl.persistVerifyLocked()
				ctrl.mu.Unlock()

				status := "FAIL"
				if lc.Passed {
					status = "PASS"
				}
				return textResult(fmt.Sprintf("%s [%s] %s (exit=%d, diff=%s):\n%s", action, nodeID, status, exitCode, shortHash(diffHash), outStr), lc), nil

			case "audit_diff":
				_, diffHash, diffErr := ctrl.captureWorkspaceDiff(ctx, baseRef)
				if diffErr != nil {
					return extension.AgentToolResult{}, diffErr
				}
				ctrl.mu.Lock()
				blindSpec := ctrl.verify.BlindDiffSpec
				blindHash := ctrl.verify.BlindDiffHash
				obj := ctrl.verify.Objective
				var graphMD string
				if ctrl.formalGraph != nil {
					graphMD = renderSpecGraphMarkdown(ctrl.formalGraph)
				}
				ctrl.mu.Unlock()

				if strings.TrimSpace(blindSpec) == "" || blindHash != diffHash {
					return extension.AgentToolResult{}, errors.New("blind diff-to-spec is missing or stale for the current diff; run verify_roundtrip(action: \"run_blind_diff_spec\") first")
				}
				mgr := subagents.ForSession(ctrl.sess)
				if mgr == nil {
					return extension.AgentToolResult{}, errors.New("subagents manager unavailable; cannot run independent diff auditor")
				}

				ledgerPath := ctrl.artifactPath("verify-audit-ledger.json")
				ledger := loadAuditLedger(ledgerPath, "verify")
				rubric := graphMD
				if rubric == "" {
					rubric = ctrl.loadSessionPlanRubric()
				}

				var prompt strings.Builder
				prompt.WriteString("You are an INDEPENDENT ROUNDTRIP DIFF AUDITOR. Compare the BLIND DIFF-TO-SPEC (extracted from git diff by an isolated reader) against the locked specification/objective below.\n")
				prompt.WriteString("Check for:\n")
				prompt.WriteString("1. Silent drops: any requirement, assumption, guarantee, or error case in the frozen spec missing from the blind diff summary.\n")
				prompt.WriteString("2. Unrequested drift: any altered defaults, extra side effects, weakened checks, or scope creep reported by the blind diff summary that was NOT in the spec.\n\n")
				if obj != "" {
					fmt.Fprintf(&prompt, "Objective:\n%s\n\n", obj)
				}
				prompt.WriteString(formatAuditContinuitySection(ledger, rubric))
				prompt.WriteString("\n")
				fmt.Fprintf(&prompt, "Blind Diff-to-Spec (working-tree diff fingerprint %s — SHA-256 of git status+diff, not a git commit hash):\n%s\n\n", shortHash(diffHash), blindSpec)
				prompt.WriteString("Finish by calling the verdict tool: decision \"pass\" (with optional hardening notes in advisory_findings) when every frozen spec clause is covered with no unrequested behavior drift, otherwise decision \"fail\" with clause-traced blocking_findings.")

				res, invErr := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
					TypeName: "auditor",
					Role:     "Roundtrip Diff Auditor",
					Prompt:   prompt.String(),
					Fork:     false,
					SilentParent:  true,
					OneShot:       true,
					Verdict:       true,
				})
				if invErr != nil {
					return extension.AgentToolResult{}, fmt.Errorf("independent diff auditor failed: %w", invErr)
				}
				recordAuditRound(ledger, res.ID, diffHash, res.Verdict)
				saveAuditLedger(ledgerPath, ledger)
				passed := res.Verdict.Passed()
				summary := res.VerdictExplanation()
				if passed && res.Verdict != nil && strings.TrimSpace(res.Verdict.Summary) != "" {
					summary = strings.TrimSpace(res.Verdict.Summary)
				}
				audit := &VerifyAuditResult{
					Passed:    passed,
					Summary:   summary,
					DiffHash:  diffHash,
					CheckedAt: time.Now().UTC(),
				}
				ctrl.mu.Lock()
				ctrl.verify.Audit = audit
				ctrl.persistVerifyLocked()
				ctrl.mu.Unlock()

				if passed {
					return textResult("Independent roundtrip diff audit PASSED:\n"+summary, audit), nil
				}
				return textResult("Independent roundtrip diff audit FAILED:\n"+summary+"\nFix every finding above, then re-run run_blind_diff_spec, affected leaf tests, and audit_diff.", audit), nil

			case "complete":
				_, diffHash, diffErr := ctrl.captureWorkspaceDiff(ctx, baseRef)
				if diffErr != nil {
					return extension.AgentToolResult{}, diffErr
				}
				gaps := ctrl.verifyCompletionGaps(diffHash, input.SkipTests)
				if len(gaps) > 0 {
					return textResult("verify_roundtrip(complete) REJECTED — remaining gaps:\n- "+strings.Join(gaps, "\n- "), map[string]any{"passed": false, "gaps": gaps}), nil
				}

				ctrl.mu.Lock()
				ctrl.verify.Active = false
				ctrl.verify.Completed = true
				ctrl.persistVerifyLocked()
				if ctrl.activeMode == "verify" {
					ctrl.activeMode = ""
				}
				ui := ctrl.lastUI
				snap := *ctrl.verify
				ctrl.mu.Unlock()
				ctrl.syncActiveWorkflowTools()
				ctrl.notify()
				if ui != nil {
					ui.Notify("Roundtrip verification passed.", "info")
				}
				return textResult("verify_roundtrip ACCEPTED. All leaf-typed roundtrip checks and independent diff audit passed for diff "+shortHash(diffHash)+".", snap), nil

			default:
				return extension.AgentToolResult{}, fmt.Errorf("unknown verify_roundtrip action %q", action)
			}
		},
	}
}

func registerVerifyCommand(pi extension.API) {
	pi.RegisterCommand("verify", extension.CommandOptions{
		Description: "Run isolated roundtrip verification (blind diff-to-spec, formal fixtures, clean-room black-box tests, independent diff audit) (/verify [scope|status|stop])",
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
			case "stop", "exit", "off", "cancel":
				ctrl.stopVerify("Exited /verify mode.")
				return nil
			case "status":
				ctrl.mu.Lock()
				vr := ctrl.verify
				ctrl.mu.Unlock()
				if vr == nil {
					if ui != nil {
						ui.Notify("No /verify report in this session.", "info")
					}
					return nil
				}
				if ui != nil {
					ui.Notify(fmt.Sprintf("Verify: active=%v, completed=%v, leafChecks=%d, audited=%v",
						vr.Active, vr.Completed, len(vr.LeafChecks), vr.Audit != nil && vr.Audit.Passed), "info")
				}
				return nil
			}

			ctrl.startVerify(trimmed, false)
			if ui != nil {
				ui.Notify("Entered /verify roundtrip verification mode.", "info")
			}
			prompt := "Run roundtrip verification via verify_roundtrip: start with run_blind_diff_spec, run formal fixture / black-box test checks, run audit_diff, and finish with verify_roundtrip(action: \"complete\")."
			if trimmed != "" {
				prompt = fmt.Sprintf("Run roundtrip verification for: %s\n\nUse verify_roundtrip: start with run_blind_diff_spec, execute leaf/black-box tests, run audit_diff, and finish with verify_roundtrip(action: \"complete\").", trimmed)
			}
			pi.SendUserMessage(prompt, &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
			return nil
		},
	})
}
