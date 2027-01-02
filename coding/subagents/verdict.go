package subagents

// µPi: structured verdicts for judge subagents. A gate that needs to know whether a judge passed no longer
// scans the judge's prose for a "VERDICT: PASS" line: it launches the judge with InvokeSpec.Verdict, the judge
// records its decision by calling the verdict tool, and InvokeResult.Verdict carries it back. Prose is never
// read as a verdict. A judge that ends its turn without the call is asked for it (nudgeForVerdict); one that
// still records nothing has no verdict, which no gate treats as a pass.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// The decisions the verdict tool accepts.
const (
	VerdictPass = "pass"
	VerdictFail = "fail"
)

// VerdictFinding is one clause-traced blocking finding recorded by a judge on fail.
type VerdictFinding struct {
	ClauseRef string `json:"clause_ref"` // violated contract/plan clause, or "build/test failure" / "regression"
	Evidence  string `json:"evidence"`   // concrete observed failure, file:line, or command output
}

// Verdict is the decision a judge recorded with the verdict tool.
type Verdict struct {
	Decision         string           `json:"decision"`                    // VerdictPass or VerdictFail
	Summary          string           `json:"summary,omitempty"`           // evidence per requirement, or concise fail overview
	BlockingFindings []VerdictFinding `json:"blocking_findings,omitempty"` // clause-traced blockers (only valid when decision == fail)
	AdvisoryFindings []string         `json:"advisory_findings,omitempty"` // non-blocking hardening/defense-in-depth notes
}

// Passed reports whether the verdict is a pass. A judge that recorded no verdict (nil) never passes.
func (v *Verdict) Passed() bool { return v != nil && v.Decision == VerdictPass }

// Failed reports whether the judge recorded a fail verdict.
func (v *Verdict) Failed() bool { return v != nil && v.Decision == VerdictFail }

// report is a judge's turn output: the recorded decision and the summary carrying its evidence.
func (v *Verdict) report() string { return fmt.Sprintf("[verdict: %s] %s", v.Decision, v.Summary) }

// VerdictExplanation is what a gate reports when a judge did not pass: the judge's recorded findings, or the
// reason no verdict exists. The judge's prose is deliberately left out: it is not a verdict, and a gate's caller
// must not read a decision into it.
func (r InvokeResult) VerdictExplanation() string {
	if r.Verdict != nil {
		var b strings.Builder
		b.WriteString(r.Verdict.Summary)
		if len(r.Verdict.BlockingFindings) > 0 {
			b.WriteString("\n\nBlocking findings:")
			for i, f := range r.Verdict.BlockingFindings {
				fmt.Fprintf(&b, "\n%d. [%s] %s", i+1, f.ClauseRef, f.Evidence)
			}
		}
		if len(r.Verdict.AdvisoryFindings) > 0 {
			b.WriteString("\n\nAdvisory notes (non-blocking — do not fail or expand scope for these):")
			for _, a := range r.Verdict.AdvisoryFindings {
				fmt.Fprintf(&b, "\n- %s", a)
			}
		}
		return strings.TrimSpace(b.String())
	}
	msg := "no verdict recorded: the judge ended its turn without calling the verdict tool"
	if r.VerdictNudges > 0 {
		msg += fmt.Sprintf(" (asked again %d time(s))", r.VerdictNudges)
	}
	if r.Error != "" {
		msg += "\nError: " + r.Error
	}
	return msg
}

// judgeInstructions is the judge-mode part of a judge's prompt: the role prompt says what the role examines,
// this says how its decision is delivered. It is appended to the system prompt of a judge started in its own
// session, and to the fork-context user message of a forked judge, whose system prompt must stay the parent's
// for KV-cache reuse.
const judgeInstructions = `Judge mode:
- Your decision reaches the caller only through the verdict tool. Call it as your final action with decision "pass" or "fail" and a summary holding the concrete evidence per requirement, or a concise overview of blocking findings on "fail". The call ends your turn.
- On "fail", put each blocking finding in blocking_findings with clause_ref (the exact frozen contract/plan clause violated, or "build/test failure" / "regression") and concrete evidence.
- Put optional defense-in-depth hardening, extra strictness, or out-of-scope edge cases in advisory_findings — NEVER in blocking_findings. If only advisory_findings exist, record decision "pass".
- Your reply carries findings, not a decision: do not close it with a verdict line or an overall pass/fail statement; the verdict tool's summary is where that goes.
- A turn that ends without the verdict call records no verdict, and the caller treats that as not passed.`

// maxVerdictNudges bounds how often a judge is asked again for its verdict before the turn counts as verdict-less.
const maxVerdictNudges = 2

// verdictNudge is sent to a judge that ended its turn without recording a verdict.
const verdictNudge = `You ended your turn without calling the verdict tool, so no verdict was recorded. Call it now with decision "pass" or "fail" and a summary holding the evidence per requirement, or every blocking finding on "fail". Finish any verification you still need first, then make verdict your final action.`

func (inst *subagentInstance) hasVerdict() bool {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return inst.verdict != nil
}

// nudgeForVerdict asks a judge that ended its turn without a verdict to record one, up to maxVerdictNudges times,
// and returns the turn's final reply, error and number of nudges. A judge that already recorded a verdict, or
// whose turn failed, is left alone.
func (inst *subagentInstance) nudgeForVerdict(ctx context.Context, reply, turnErr string) (string, string, int) {
	if inst.hasVerdict() || turnErr != "" {
		return reply, turnErr, 0
	}
	nudges := 0
	for nudges < maxVerdictNudges && ctx.Err() == nil && !inst.hasVerdict() {
		nudges++
		inst.handle.Update(func(j *jobs.Job) {
			j.StateDetail = fmt.Sprintf("awaiting verdict (asked again %d/%d)", nudges, maxVerdictNudges)
		})
		prevCount, sendErr := inst.runTurnWithSteer(ctx, verdictNudge, true)
		text, err := extractTurnOutcome(inst.sess, prevCount, sendErr)
		if text != "" {
			reply = text
		}
		if err != "" {
			turnErr = err
			break
		}
	}
	return reply, turnErr, nudges
}

// makeVerdictTool binds the verdict tool to one judge instance, so only that judge's own session can record
// its verdict. An invalid decision or an empty summary fails the call and the judge stays in its turn to retry.
// A valid call records the verdict (the last call of a turn decides) and ends the turn.
func (m *Manager) makeVerdictTool(inst *subagentInstance) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "verdict",
		Label:         "verdict",
		Description:   "Record your final verdict and end your turn. This call is the only way your decision reaches the caller: a verdict written in prose is not read. Use decision \"pass\" only when every requirement is verified against real evidence; otherwise \"fail\". The summary holds the evidence per requirement, or every blocking finding on \"fail\".",
		PromptSnippet: "Record a pass or fail verdict as the final action of a review or verification.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"decision": { "type": "string", "enum": ["pass", "fail"], "description": "Your decision." },
				"summary": { "type": "string", "description": "Concrete evidence per requirement, or concise fail overview." },
				"blocking_findings": {
					"type": "array",
					"description": "Clause-traced blocking findings (only when decision is fail). Each item must cite the specific violated requirement clause or build/test failure.",
					"items": {
						"type": "object",
						"required": ["clause_ref", "evidence"],
						"properties": {
							"clause_ref": { "type": "string", "description": "Exact requirement/plan/spec clause violated, or 'build/test failure' / 'regression'." },
							"evidence": { "type": "string", "description": "Concrete observed failure, file:line, or command output." }
						},
						"additionalProperties": false
					}
				},
				"advisory_findings": {
					"type": "array",
					"description": "Optional non-blocking defense-in-depth or hardening notes (allowed on pass; never block completion).",
					"items": { "type": "string" }
				}
			},
			"required": ["decision", "summary"],
			"additionalProperties": false
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Decision         string           `json:"decision"`
				Summary          string           `json:"summary"`
				BlockingFindings []VerdictFinding `json:"blocking_findings"`
				AdvisoryFindings []string         `json:"advisory_findings"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid verdict arguments: %w", err)
			}
			v := &Verdict{
				Decision: strings.ToLower(strings.TrimSpace(input.Decision)),
				Summary:  strings.TrimSpace(input.Summary),
			}
			if v.Decision != VerdictPass && v.Decision != VerdictFail {
				return extension.AgentToolResult{}, fmt.Errorf("verdict decision must be %q or %q, got %q", VerdictPass, VerdictFail, input.Decision)
			}
			if v.Summary == "" {
				return extension.AgentToolResult{}, errors.New("verdict summary is required: the evidence per requirement, or the blocking findings")
			}
			for i, f := range input.BlockingFindings {
				ref := strings.TrimSpace(f.ClauseRef)
				ev := strings.TrimSpace(f.Evidence)
				if ref == "" || ev == "" {
					return extension.AgentToolResult{}, fmt.Errorf("blocking_findings[%d] requires non-empty clause_ref and evidence", i)
				}
				v.BlockingFindings = append(v.BlockingFindings, VerdictFinding{ClauseRef: ref, Evidence: ev})
			}
			for _, a := range input.AdvisoryFindings {
				if trimmed := strings.TrimSpace(a); trimmed != "" {
					v.AdvisoryFindings = append(v.AdvisoryFindings, trimmed)
				}
			}
			if v.Decision == VerdictPass && len(v.BlockingFindings) > 0 {
				return extension.AgentToolResult{}, errors.New("cannot record decision \"pass\" with non-empty blocking_findings; move non-blocking notes to advisory_findings or record decision \"fail\"")
			}
			inst.mu.Lock()
			inst.verdict = v
			inst.mu.Unlock()
			return extension.AgentToolResult{
				Content:   []ai.ToolResultMessageContent{ai.TextContent{Text: fmt.Sprintf("Verdict recorded (%s). Your turn ends here.", v.Decision)}},
				Details:   v,
				Terminate: true,
			}, nil
		},
	}
}
