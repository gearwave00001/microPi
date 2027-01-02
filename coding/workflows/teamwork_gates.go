package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

// µPi: clean-room 4-phase gated Teamwork protocol — immutable ORIGINAL_REQUEST.md,
// per-milestone adversarial verification gates (reviewer + challenger + auditor),
// and independent Sentinel Victory Audit before completion.

// TeamworkGateVerdict records one independent verifier's verdict for a milestone iteration.
type TeamworkGateVerdict struct {
	Milestone   string    `json:"milestone"`
	Iteration   int       `json:"iteration"`
	Role        string    `json:"role"`    // "reviewer" | "challenger" | "auditor"
	Verdict     string    `json:"verdict"` // "APPROVE" | "CLEAN" | "REJECT" | "FAIL"
	Summary     string    `json:"summary,omitempty"`
	HandoffPath string    `json:"handoffPath,omitempty"`
	RecordedBy  string    `json:"recordedBy,omitempty"`
	RecordedAt  time.Time `json:"recordedAt"`
}

// TeamworkGateEvaluation summarizes whether a milestone iteration passed the unanimous 3-role gate.
type TeamworkGateEvaluation struct {
	Milestone       string   `json:"milestone"`
	Iteration       int      `json:"iteration"`
	Passed          bool     `json:"passed"`
	HasReviewer     bool     `json:"hasReviewer"`
	HasChallenger   bool     `json:"hasChallenger"`
	HasAuditor      bool     `json:"hasAuditor"`
	BlockingReasons []string `json:"blockingReasons,omitempty"`
	VerdictCount    int      `json:"verdictCount"`
}

// TeamworkGateLedger holds all recorded milestone verification verdicts for a /teamwork session.
type TeamworkGateLedger struct {
	Verdicts []TeamworkGateVerdict `json:"verdicts"`
}

// effectiveGateIteration normalizes a 0 iteration to 1 so gate evaluations are always 1-indexed.
func effectiveGateIteration(iter uint32) uint32 {
	if iter == 0 {
		return 1
	}
	return iter
}

// teamworkGatePassed reports whether the unanimous 3-role gate passed with zero blockers.
func teamworkGatePassed(hasReviewer, hasChallenger, hasAuditor bool, blockerCount uint32) bool {
	return hasReviewer && hasChallenger && hasAuditor && blockerCount == 0
}

func normalizeGateIteration(iter int) int {
	if iter <= 0 {
		return int(effectiveGateIteration(0))
	}
	if uint64(iter) > math.MaxUint32 {
		return iter
	}
	return int(effectiveGateIteration(uint32(iter)))
}

// EvaluateMilestoneGate checks whether (milestone, iteration) satisfies the unanimous 3-role gate:
// at least one reviewer APPROVE, one challenger APPROVE, and one auditor CLEAN, with zero REJECT/FAIL.
func (l *TeamworkGateLedger) EvaluateMilestoneGate(milestone string, iteration int) TeamworkGateEvaluation {
	milestone = strings.TrimSpace(milestone)
	iteration = normalizeGateIteration(iteration)
	eval := TeamworkGateEvaluation{
		Milestone: milestone,
		Iteration: iteration,
	}
	if l == nil {
		eval.BlockingReasons = []string{"no verdicts recorded"}
		return eval
	}
	var blockers []string
	for _, v := range l.Verdicts {
		vIter := normalizeGateIteration(v.Iteration)
		if !strings.EqualFold(strings.TrimSpace(v.Milestone), milestone) || vIter != iteration {
			continue
		}
		eval.VerdictCount++
		role := strings.ToLower(strings.TrimSpace(v.Role))
		verdict := strings.ToUpper(strings.TrimSpace(v.Verdict))
		switch verdict {
		case "REJECT", "FAIL":
			msg := fmt.Sprintf("%s returned %s", role, verdict)
			if v.Summary != "" {
				msg += ": " + v.Summary
			}
			blockers = append(blockers, msg)
		case "APPROVE", "PASS":
			switch role {
			case "reviewer":
				eval.HasReviewer = true
			case "challenger":
				eval.HasChallenger = true
			case "auditor":
				eval.HasAuditor = true
			}
		case "CLEAN":
			if role == "auditor" {
				eval.HasAuditor = true
			}
		}
	}
	if !eval.HasReviewer {
		blockers = append(blockers, "missing reviewer APPROVE")
	}
	if !eval.HasChallenger {
		blockers = append(blockers, "missing challenger APPROVE")
	}
	if !eval.HasAuditor {
		blockers = append(blockers, "missing auditor CLEAN")
	}
	eval.BlockingReasons = blockers
	eval.Passed = teamworkGatePassed(eval.HasReviewer, eval.HasChallenger, eval.HasAuditor, uint32(len(blockers)))
	return eval
}

// HasPassedGate reports whether the ledger's latest recorded iteration satisfies
// the unanimous 3-role gate for the given milestone (or for any milestone when
// milestone is empty). Earlier passed iterations do not satisfy the gate if a
// newer iteration was recorded and has not passed.
// µPi: backs Option A skip_verify enforcement in team_merge_worktree.
func (l *TeamworkGateLedger) HasPassedGate(milestone string) bool {
	if l == nil || len(l.Verdicts) == 0 {
		return false
	}
	target := strings.TrimSpace(milestone)
	latestIter := make(map[string]int)
	latestName := make(map[string]string)
	for _, v := range l.Verdicts {
		ms := strings.TrimSpace(v.Milestone)
		if target != "" && !strings.EqualFold(ms, target) {
			continue
		}
		iter := normalizeGateIteration(v.Iteration)
		key := strings.ToUpper(ms)
		if iter >= latestIter[key] {
			latestIter[key] = iter
			latestName[key] = ms
		}
	}
	for key, iter := range latestIter {
		if l.EvaluateMilestoneGate(latestName[key], iter).Passed {
			return true
		}
	}
	return false
}

func (c *Controller) teamworkRunDir() string {
	dir := c.artifactDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "teamwork")
}

func (c *Controller) writeOriginalRequestLocked(objective string) string {
	dir := c.teamworkRunDir()
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, "ORIGINAL_REQUEST.md")
	content := fmt.Sprintf("# Original Request\n\nRecorded at: %s\n\n%s\n", time.Now().UTC().Format(time.RFC3339), strings.TrimSpace(objective))
	_ = writeAtomicFile(path, []byte(content))
	return path
}

func (c *Controller) persistTeamworkGatesLocked() {
	if c.teamwork == nil {
		return
	}
	dir := c.teamworkRunDir()
	if dir == "" {
		return
	}
	if c.teamwork.gates == nil {
		c.teamwork.gates = &TeamworkGateLedger{}
	}
	if raw, err := json.MarshalIndent(c.teamwork.gates, "", "  "); err == nil {
		_ = writeAtomicFile(filepath.Join(dir, "gates.json"), raw)
	}
	_ = writeAtomicFile(filepath.Join(dir, "GATE_STATUS.md"), []byte(renderGateStatusMarkdown(c.teamwork.gates)))
}

func renderGateStatusMarkdown(ledger *TeamworkGateLedger) string {
	var b strings.Builder
	b.WriteString("# Teamwork Verification Gate Status\n\n")
	if ledger == nil || len(ledger.Verdicts) == 0 {
		b.WriteString("_No verification verdicts recorded yet._\n")
		return b.String()
	}
	type key struct {
		milestone string
		iteration int
	}
	seen := map[key]struct{}{}
	var keys []key
	for _, v := range ledger.Verdicts {
		vIter := normalizeGateIteration(v.Iteration)
		k := key{milestone: strings.ToUpper(strings.TrimSpace(v.Milestone)), iteration: vIter}
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].milestone != keys[j].milestone {
			return keys[i].milestone < keys[j].milestone
		}
		return keys[i].iteration < keys[j].iteration
	})
	for _, k := range keys {
		eval := ledger.EvaluateMilestoneGate(k.milestone, k.iteration)
		status := "FAIL"
		if eval.Passed {
			status = "PASS"
		}
		fmt.Fprintf(&b, "## %s — Iteration %d (%s)\n\n", k.milestone, k.iteration, status)
		for _, v := range ledger.Verdicts {
			vIter := normalizeGateIteration(v.Iteration)
			if !strings.EqualFold(strings.TrimSpace(v.Milestone), k.milestone) || vIter != k.iteration {
				continue
			}
			line := fmt.Sprintf("- **%s**: `%s`", v.Role, v.Verdict)
			if v.Summary != "" {
				line += " — " + v.Summary
			}
			if v.HandoffPath != "" {
				line += fmt.Sprintf(" (`%s`)", v.HandoffPath)
			}
			b.WriteString(line + "\n")
		}
		if len(eval.BlockingReasons) > 0 {
			b.WriteString("\nBlocking: " + strings.Join(eval.BlockingReasons, "; ") + "\n")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (c *Controller) makeTeamGateRecordTool(agentID string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_gate_record",
		Label:         "team_gate_record",
		Description:   "Record an independent verification verdict (reviewer, challenger, or auditor) for a /teamwork milestone iteration and evaluate whether the unanimous 3-role gate passed.",
		PromptSnippet: "Record a reviewer/challenger/auditor verdict on GATE_STATUS.md and check gate pass.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"milestone": { "type": "string", "description": "Milestone ID (e.g. M1)." },
				"iteration": { "type": "integer", "minimum": 1, "description": "Iteration number (default 1)." },
				"role": { "type": "string", "enum": ["reviewer", "challenger", "auditor"], "description": "Independent verifier role." },
				"verdict": { "type": "string", "enum": ["APPROVE", "CLEAN", "REJECT", "FAIL"], "description": "Verifier verdict (use APPROVE/REJECT for reviewer & challenger, CLEAN/FAIL for auditor)." },
				"summary": { "type": "string", "description": "Concise evidence or blocking findings." },
				"handoff_path": { "type": "string", "description": "Optional path to detailed handoff markdown." }
			},
			"required": ["milestone", "role", "verdict"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Milestone   string `json:"milestone"`
				Iteration   int    `json:"iteration"`
				Role        string `json:"role"`
				Verdict     string `json:"verdict"`
				Summary     string `json:"summary"`
				HandoffPath string `json:"handoff_path"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid team_gate_record arguments: %w", err)
			}
			ms := strings.TrimSpace(input.Milestone)
			if ms == "" {
				return extension.AgentToolResult{}, errors.New("milestone is required")
			}
			role := strings.ToLower(strings.TrimSpace(input.Role))
			switch role {
			case "reviewer", "challenger", "auditor":
			default:
				return extension.AgentToolResult{}, fmt.Errorf("invalid role %q (expected reviewer, challenger, or auditor)", input.Role)
			}
			verdict := strings.ToUpper(strings.TrimSpace(input.Verdict))
			switch verdict {
			case "APPROVE", "REJECT", "FAIL":
			case "CLEAN":
				if role != "auditor" {
					return extension.AgentToolResult{}, fmt.Errorf("verdict CLEAN is only valid for auditor (use APPROVE for %s)", role)
				}
			default:
				return extension.AgentToolResult{}, fmt.Errorf("invalid verdict %q (expected APPROVE, CLEAN, REJECT, or FAIL)", input.Verdict)
			}
			iter := input.Iteration
			if iter <= 0 {
				iter = 1
			}

			c.mu.Lock()
			if c.teamwork == nil || !c.teamwork.snap.Active {
				c.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("no active /teamwork session")
			}
			if c.teamwork.gates == nil {
				c.teamwork.gates = &TeamworkGateLedger{}
			}
			c.teamwork.gates.Verdicts = append(c.teamwork.gates.Verdicts, TeamworkGateVerdict{
				Milestone:   ms,
				Iteration:   iter,
				Role:        role,
				Verdict:     verdict,
				Summary:     strings.TrimSpace(input.Summary),
				HandoffPath: strings.TrimSpace(input.HandoffPath),
				RecordedBy:  agentID,
				RecordedAt:  time.Now().UTC(),
			})
			c.teamwork.lastProgress = time.Now()
			eval := c.teamwork.gates.EvaluateMilestoneGate(ms, iter)
			c.persistTeamworkGatesLocked()
			gatePath := filepath.Join(c.teamworkRunDir(), "GATE_STATUS.md")
			c.mu.Unlock()
			c.notify()

			status := "PENDING/FAIL"
			if eval.Passed {
				status = "PASS"
			}
			return textResult(
				fmt.Sprintf("Recorded %s=%s for %s iter %d -> gate %s (%s)\n%s", role, verdict, ms, iter, status, gatePath, marshalJSON(eval)),
				eval,
			), nil
		},
	}
}

const maxVictoryAuditContextBytes = 16 * 1024

func capAuditPromptSnippet(b []byte) string {
	if len(b) <= maxVictoryAuditContextBytes {
		return string(b)
	}
	return string(b[:maxVictoryAuditContextBytes]) + "\n[... truncated at 16 KiB; read file on disk for full contents ...]"
}

func (c *Controller) makeTeamVictoryAuditTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "team_victory_audit",
		Label:         "team_victory_audit",
		Description:   "Run an independent Victory Auditor subagent against ORIGINAL_REQUEST.md, GATE_STATUS.md, git status/diff, and build/test checks before declaring /teamwork complete.",
		PromptSnippet: "Run independent Victory Audit before completing /teamwork.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"summary": { "type": "string", "description": "Orchestrator's completion summary and verification claims to audit." },
				"verify_commands": {
					"type": "array",
					"items": { "type": "string" },
					"description": "Optional verification commands the Victory Auditor should re-run independently."
				}
			},
			"required": ["summary"]
		}`),
		ExecutionMode: "sequential",
		DefaultActive: new(false),
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Summary        string   `json:"summary"`
				VerifyCommands []string `json:"verify_commands"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid team_victory_audit arguments: %w", err)
			}
			if c.sess == nil {
				return extension.AgentToolResult{}, errors.New("team_victory_audit requires an active session")
			}
			mgr := subagents.ForSession(c.sess)
			if mgr == nil {
				return extension.AgentToolResult{}, errors.New("subagent hub is unavailable")
			}

			c.mu.Lock()
			if c.teamwork == nil || !c.teamwork.snap.Active {
				c.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("no active /teamwork session")
			}
			twPtr := c.teamwork
			runDir := c.teamworkRunDir()
			origObjective := c.teamwork.snap.OriginalObjective
			if origObjective == "" {
				origObjective = c.teamwork.snap.Objective
			}
			var openTasks []string
			for _, t := range c.teamwork.snap.Tasks {
				if t.Status != "done" {
					openTasks = append(openTasks, fmt.Sprintf("%s (%s: %s)", t.ID, t.Status, t.Title))
				}
			}
			boardNotes := append([]coding.BoardNote(nil), c.teamwork.snap.BoardNotes...)
			c.mu.Unlock()

			// µPi: reject victory audit early when board tasks are still open (anti-early-stop hardening).
			if len(openTasks) > 0 {
				details := map[string]any{
					"confirmed": false,
					"reason":    "open_tasks",
					"openTasks": openTasks,
				}
				return textResult(
					fmt.Sprintf("team_victory_audit REJECTED: %d task(s) on the board are not done:\n- %s\nFinish and verify all open tasks before requesting Victory Audit.", len(openTasks), strings.Join(openTasks, "\n- ")),
					details,
				), nil
			}

			origPath := filepath.Join(runDir, "ORIGINAL_REQUEST.md")
			gatePath := filepath.Join(runDir, "GATE_STATUS.md")
			ledgerPath := filepath.Join(runDir, "AUDIT_LEDGER.json")
			origText, _ := os.ReadFile(origPath)
			gateText, _ := os.ReadFile(gatePath)
			ledger := loadAuditLedger(ledgerPath, "teamwork")
			planRubric := c.loadSessionPlanRubric()
			_, diffHash, _ := c.captureWorkspaceDiff(ctx, "")

			var prompt strings.Builder
			prompt.WriteString("Perform an independent scoped Victory Audit before this /teamwork run is reported complete.\n")
			prompt.WriteString("Verify the delivered work against the frozen scope and real build/test results.\n\n")
			fmt.Fprintf(&prompt, "Original Objective (immutable): %s\n", origObjective)
			if len(origText) > 0 {
				fmt.Fprintf(&prompt, "\nORIGINAL_REQUEST.md (%s):\n%s\n", origPath, capAuditPromptSnippet(origText))
			}
			prompt.WriteString("\n")
			prompt.WriteString(formatAuditContinuitySection(ledger, planRubric))
			if len(gateText) > 0 {
				fmt.Fprintf(&prompt, "\nGATE_STATUS.md (%s):\n%s\n", gatePath, capAuditPromptSnippet(gateText))
			}
			if boardCtx := formatBoardNotesContext(boardNotes, 20); boardCtx != "" {
				fmt.Fprintf(&prompt, "\nShared Agent Board Notes:\n%s\n", boardCtx)
			}
			fmt.Fprintf(&prompt, "\nOrchestrator completion claim (informational summary — audit against the Frozen Contract / ORIGINAL_REQUEST.md):\n%s\n", strings.TrimSpace(input.Summary))
			if len(input.VerifyCommands) > 0 {
				prompt.WriteString("\nIndependently re-run these verification commands:\n")
				for _, cmd := range input.VerifyCommands {
					fmt.Fprintf(&prompt, "- %s\n", cmd)
				}
			}
			if c.config().RetraceAuditEnabled() && c.sess != nil {
				if retraceSummary := runRetraceBlindDiffSummary(ctx, mgr, c.sess.CWD()); retraceSummary != "" {
					fmt.Fprintf(&prompt, "\nRETRACE Blind Backward Diff Reconstruction (produced without seeing the original objective — reconcile against the true objective to catch confirmation bias or hidden drift):\n%s\n", retraceSummary)
				}
			}
			prompt.WriteString(`
Audit phases:
- Phase A (Scope & Completeness): Compare delivered work against ORIGINAL_REQUEST.md and the frozen rubric (respecting explicit Out of Scope exclusions).
- Phase B (Integrity & Hygiene): Run git status / git diff; verify no weakened/fake tests or untracked clutter.
- Phase C (Independent Re-Verification): Independently run the build/test checks and confirm they pass.
Finish by calling the verdict tool: decision "pass" (with optional hardening notes in advisory_findings) when victory is confirmed, otherwise "fail" with clause-traced blocking_findings.`)

			res, err := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
				TypeName:      "auditor",
				Role:         "Victory Auditor",
				Prompt:       prompt.String(),
				OneShot:      true,
				SilentParent: true,
				Verdict:       true,
			})
			if err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("victory auditor failed: %w", err)
			}
			recordAuditRound(ledger, res.ID, diffHash, res.Verdict)
			saveAuditLedger(ledgerPath, ledger)

			confirmed := res.Verdict.Passed()
			verdictText := "none recorded"
			if res.Verdict != nil {
				verdictText = res.Verdict.Decision
			}
			auditPath := filepath.Join(runDir, "VICTORY_AUDIT.md")
			report := fmt.Sprintf("# Victory Audit\n\nAuditor ID: %s\nConfirmed: %v\nVerdict: %s\n\n%s\n",
				res.ID, confirmed, verdictText, res.VerdictExplanation())
			_ = writeAtomicFile(auditPath, []byte(report))

			details := map[string]any{
				"auditorId":  res.ID,
				"confirmed":  confirmed,
				"verdict":    res.Verdict,
				"reportPath": auditPath,
			}
			status := "FAIL — do NOT claim completion; send blocking findings back to the Orchestrator."
			if confirmed {
				c.mu.Lock()
				if c.disposed || c.teamwork != twPtr || c.teamwork == nil || !c.teamwork.snap.Active {
					c.mu.Unlock()
					return extension.AgentToolResult{}, errors.New("/teamwork session changed while victory auditor was running")
				}
				c.mu.Unlock()
				// µPi: conclude /teamwork cleanly on verified victory, matching goal_complete.
				c.stopTeamworkWatchdog()
				var orchID string
				c.mu.Lock()
				if !c.disposed && c.teamwork == twPtr && c.teamwork != nil && c.teamwork.snap.Active {
					orchID = c.teamwork.snap.OrchestratorID
					c.teamwork.victoryConfirmed = true
					c.teamwork.snap.VictoryConfirmed = true
					c.teamwork.snap.Active = false
					c.teamwork.snap.Paused = false
					c.teamwork.snap.OrchestratorID = ""
					c.persistTeamworkLocked()
				}
				verifyStarted := false
				verifyObj := ""
				if c.activeMode == "teamwork" && c.teamwork == twPtr {
					if started, obj := c.triggerPostFormalVerifyLocked(); started {
						verifyStarted = true
						verifyObj = obj
					} else {
						c.activeMode = ""
					}
				}
				c.mu.Unlock()
				if orchID != "" {
					mgr.Kill(orchID)
				}
				c.syncActiveWorkflowTools()
				c.notify()
				if verifyStarted {
					c.sendPostFormalVerifyFollowUp(verifyObj)
				}
				status = "VICTORY CONFIRMED — /teamwork concluded cleanly; you may now deliver the final summary to the user."
			}
			return textResult(fmt.Sprintf("Victory Audit (%s): %s\nReport: %s\n\n%s", res.ID, status, auditPath, res.VerdictExplanation()), details), nil
		},
	}
}
