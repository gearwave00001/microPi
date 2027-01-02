package workflows

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

// µPi: guards AuditLedger round progression (Round 1 full rubric -> Round 2+ delta continuity),
// blocking vs. advisory separation, and persistence across swarm_collect retries.
func TestAuditLedgerContinuityAndSwarmDeltaPrompt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AUDIT_LEDGER.json")
	ledger := loadAuditLedger(path, "swarm")

	r1Prompt := formatAuditContinuitySection(ledger, "## Out of Scope\n- No webhook automation")
	if !strings.Contains(r1Prompt, "Audit Round 1 (Full Frozen-Rubric Audit)") {
		t.Fatalf("expected Round 1 full rubric framing:\n%s", r1Prompt)
	}
	if !strings.Contains(r1Prompt, "No webhook automation") {
		t.Fatalf("expected frozen rubric in Round 1 prompt:\n%s", r1Prompt)
	}

	// Round 1 fails with 1 clause-traced blocker and 1 non-blocking advisory.
	recordAuditRound(ledger, "aud-1", "hash1", &subagents.Verdict{
		Decision: subagents.VerdictFail,
		Summary:  "Missing pagination on commits.",
		BlockingFindings: []subagents.VerdictFinding{{
			ClauseRef: "Slice 1: follow GitHub pagination for commits and files",
			Evidence:  "adapters/github.ts stops after page 1",
		}},
		AdvisoryFindings: []string{"Consider rejecting backslash-encoded paths"},
	})
	saveAuditLedger(path, ledger)

	reloaded := loadAuditLedger(path, "swarm")
	if len(reloaded.OpenBlockers) != 1 || len(reloaded.Advisories) != 1 {
		t.Fatalf("unexpected reloaded ledger: %+v", reloaded)
	}

	r2Prompt := formatAuditContinuitySection(reloaded, "## Out of Scope\n- No webhook automation")
	for _, want := range []string{
		"Round 2 (DELTA / REGRESSION RE-AUDIT)",
		"F1 (Round 1)",
		"Slice 1: follow GitHub pagination",
		"Prior Non-Blocking Advisories (do NOT promote to blockers)",
		"backslash-encoded paths",
	} {
		if !strings.Contains(r2Prompt, want) {
			t.Fatalf("Round 2 delta prompt missing %q:\n%s", want, r2Prompt)
		}
	}

	// Round 2 passes -> open blocker moves to resolved, advisories stay logged.
	recordAuditRound(reloaded, "aud-2", "hash2", &subagents.Verdict{
		Decision: subagents.VerdictPass,
		Summary:  "F1 verified fixed; tests pass.",
	})
	if len(reloaded.OpenBlockers) != 0 || len(reloaded.ResolvedBlockers) != 1 {
		t.Fatalf("expected blocker resolved on pass: open=%d resolved=%d", len(reloaded.OpenBlockers), len(reloaded.ResolvedBlockers))
	}

	// End-to-end swarm_collect Round 1 fail -> Round 2 delta pass check.
	pi := extensiontest.NewFake()
	ui := newFakeAskUI()
	auditCall := 0
	var sawDeltaRound2 bool
	var sawPlanRubric bool

	sess, svcs := newWorkflowTestSession(t, func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if promptContains(transcript, "Perform an independent scoped audit of this /swarm run") {
			auditCall++
			if promptContains(transcript, "Out of Scope: no webhooks") {
				sawPlanRubric = true
			}
			if auditCall == 1 {
				return []ai.AssistantContentBlock{ai.ToolCall{
					ID:   "v1",
					Name: "verdict",
					Arguments: map[string]any{
						"decision": "fail",
						"summary":  "One required slice check missing.",
						"blocking_findings": []map[string]any{{
							"clause_ref": "Slice 1 pagination",
							"evidence":   "missing page 2 handling",
						}},
						"advisory_findings": []string{"Optional extra DTO strictness"},
					},
				}}
			}
			if promptContains(transcript, "Round 2 (DELTA / REGRESSION RE-AUDIT)") && promptContains(transcript, "Optional extra DTO strictness") {
				sawDeltaRound2 = true
			}
			return verdictTurn("v2", "pass", "Blocker F1 resolved cleanly.")
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	initTempGitRepo(t, svcs.CWD())
	_ = subagents.ForSession(sess)
	defer subagents.ReleaseSession(sess)

	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	// Seed approved plan.md in session artifacts so swarm_collect passes it as frozen rubric.
	if err := writeAtomicFile(ctrl.artifactPath("plan.md"), []byte("# Approved Plan\n\nOut of Scope: no webhooks.\n")); err != nil {
		t.Fatalf("write plan.md: %v", err)
	}
	ctrl.startSwarm("Implement PR check")
	ctrl.mu.Lock()
	ctrl.swarm.board.Units = []SwarmUnit{{ID: "U1", Title: "Slice 1", TypeName: "implementer", Status: "done", Summary: "Implemented slice 1"}}
	ctrl.persistSwarmLocked()
	ctrl.mu.Unlock()

	collectTool := swarmCollectTool(pi)
	ctx := sessionTestCtx(sess)

	// Round 1 -> rejected with blocking finding.
	res1, err := collectTool.Execute(ctx, "c1", json.RawMessage(`{"synthesis":"Completed slice 1."}`), nil)
	if err != nil {
		t.Fatalf("swarm_collect round 1 err: %v", err)
	}
	if !strings.Contains(res1.Content[0].(ai.TextContent).Text, "round 1") {
		t.Fatalf("expected round 1 rejection text, got %+v", res1.Content)
	}
	if _, statErr := os.Stat(filepath.Join(ctrl.swarmRunDir(), "AUDIT_LEDGER.json")); statErr != nil {
		t.Fatalf("expected AUDIT_LEDGER.json persisted: %v", statErr)
	}

	// Round 2 -> receives delta continuity prompt and passes.
	if _, err := collectTool.Execute(ctx, "c2", json.RawMessage(`{"synthesis":"Fixed pagination blocker."}`), nil); err != nil {
		t.Fatalf("swarm_collect round 2 err: %v", err)
	}
	if !sawPlanRubric {
		t.Fatal("expected swarm auditor to receive approved plan.md as frozen rubric")
	}
	if !sawDeltaRound2 {
		t.Fatal("expected round 2 swarm auditor to receive Round 2 DELTA continuity prompt with prior advisories")
	}
}
