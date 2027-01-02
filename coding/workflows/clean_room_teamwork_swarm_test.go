package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/internal/speccov"
)

func sessionTestCtx(sess *coding.Session) context.Context {
	extCtx := extension.NewContext(sess.CWD(), extension.NoopUIContext, func() error { return nil }, extension.ContextActions{
		HostSession: func() any { return sess },
	})
	return extension.WithContext(context.Background(), extCtx)
}

// µPi: guards the clean-room auditor role permissions (AllowTestBash, no file writes or nested subagents).
func TestBuiltinAuditorRolePermissions(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "SW-AUDITOR-BEFORE-SYNTH:ba68c6724f38")
	roles := subagents.BuiltinRoles()
	aud, ok := roles["auditor"]
	if !ok {
		t.Fatal("missing built-in auditor role")
	}
	if !aud.AllowTestBash || aud.EnableWrite || aud.EnableSubagents {
		t.Fatalf("auditor role permissions = %+v, want AllowTestBash=true, EnableWrite=false, EnableSubagents=false", aud)
	}
}

// µPi: guards Sentinel sandbox against write_stdin and interactive bash(tty: true) bypasses (Blocker 4).
func TestCheckTeamworkSentinelToolCallBlocksWriteStdinAndTTY(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "TW-SENTINEL-READ-ONLY:44d933f5df16")
	speccov.SatisfiesLeanClaim(t, "TW-SENTINEL-BLOCKED-NO-STEP:b8a173622b8c")
	ctrl := &Controller{
		activeMode: "teamwork",
		teamwork: &teamworkState{
			snap:          coding.TeamworkSnapshot{Active: true, Objective: "ship"},
			skipInterview: true,
		},
	}
	for _, tc := range []struct {
		tool  string
		input map[string]any
		block bool
	}{
		{"write_stdin", map[string]any{"session_id": "pty1", "chars": "rm -rf /\n"}, true},
		{"bash", map[string]any{"command": "cat", "tty": true}, true},
		{"bash", map[string]any{"command": "rm -rf /tmp/x"}, true},
		{"bash", map[string]any{"command": "git status"}, false},
		{"edit", map[string]any{"path": "a.go"}, true},
	} {
		got, _ := ctrl.checkTeamworkSentinelToolCall(tc.tool, tc.input)
		if got != tc.block {
			t.Errorf("checkTeamworkSentinelToolCall(%q, %v) = %v, want %v", tc.tool, tc.input, got, tc.block)
		}
	}
	// Guards Blocker 5: [skip-interview] is surfaced in teamworkContextMessage().
	if msg := ctrl.teamworkContextMessage(); !strings.Contains(msg, "[skip-interview]") {
		t.Fatalf("teamworkContextMessage missing [skip-interview] notice:\n%s", msg)
	}
}

// µPi: guards the clean-room 3-role adversarial verification gate (reviewer + challenger + auditor, unanimous PASS)
// and case-insensitive milestone grouping + role-specific CLEAN validation.
func TestTeamworkGateLedgerUnanimousThreeRoleGate(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "TW-GATE-UNANIMITY:463e0775edf9")
	ledger := &TeamworkGateLedger{}

	if eval := ledger.EvaluateMilestoneGate("M1", 1); eval.Passed || len(eval.BlockingReasons) != 3 {
		t.Fatalf("empty gate = %+v, want 3 missing-role blockers", eval)
	}

	ledger.Verdicts = append(ledger.Verdicts,
		TeamworkGateVerdict{Milestone: "M1", Iteration: 1, Role: "reviewer", Verdict: "APPROVE", Summary: "looks good"},
		TeamworkGateVerdict{Milestone: "m1", Iteration: 1, Role: "challenger", Verdict: "REJECT", Summary: "race on cancel"},
		TeamworkGateVerdict{Milestone: "M1", Iteration: 1, Role: "auditor", Verdict: "CLEAN"},
	)
	eval1 := ledger.EvaluateMilestoneGate("M1", 1)
	if eval1.Passed {
		t.Fatalf("gate with challenger REJECT must fail: %+v", eval1)
	}

	// Iteration 2 with fresh unanimous verdicts must pass independently of iteration 1.
	ledger.Verdicts = append(ledger.Verdicts,
		TeamworkGateVerdict{Milestone: "M1", Iteration: 2, Role: "reviewer", Verdict: "APPROVE"},
		TeamworkGateVerdict{Milestone: "M1", Iteration: 2, Role: "challenger", Verdict: "APPROVE"},
		TeamworkGateVerdict{Milestone: "M1", Iteration: 2, Role: "auditor", Verdict: "CLEAN"},
	)
	eval2 := ledger.EvaluateMilestoneGate("M1", 2)
	if !eval2.Passed || !eval2.HasReviewer || !eval2.HasChallenger || !eval2.HasAuditor {
		t.Fatalf("unanimous iter 2 gate must pass: %+v", eval2)
	}

	md := renderGateStatusMarkdown(ledger)
	if strings.Count(md, "## M1 — Iteration 1 (FAIL)") != 1 {
		t.Fatalf("expected single case-normalized M1 iter 1 header:\n%s", md)
	}
	for _, want := range []string{"## M1 — Iteration 1 (FAIL)", "## M1 — Iteration 2 (PASS)", "race on cancel"} {
		if !strings.Contains(md, want) {
			t.Fatalf("GATE_STATUS.md missing %q:\n%s", want, md)
		}
	}

	// Verify team_gate_record rejects CLEAN for non-auditor roles.
	ctrl := &Controller{
		activeMode: "teamwork",
		teamwork: &teamworkState{
			snap:  coding.TeamworkSnapshot{Active: true},
			gates: &TeamworkGateLedger{},
		},
	}
	tool := ctrl.makeTeamGateRecordTool("orch1")
	if _, err := tool.Execute(context.Background(), "c1", json.RawMessage(`{"milestone":"M1","role":"reviewer","verdict":"CLEAN"}`), nil); err == nil {
		t.Fatal("expected team_gate_record to reject CLEAN for reviewer")
	}
	if _, err := tool.Execute(context.Background(), "c2", json.RawMessage(`{"milestone":"M1","role":"auditor","verdict":"CLEAN"}`), nil); err != nil {
		t.Fatalf("expected team_gate_record to accept CLEAN for auditor: %v", err)
	}
}

// µPi: guards team_victory_audit against a text verdict (Blocker 3, M3): an auditor that writes
// "VERDICT: VICTORY CONFIRMED" in prose without calling the verdict tool is asked again for the
// call and, still not making it, records no verdict, so /teamwork stays active.
func TestTeamVictoryAuditRejectsTextVerdict(t *testing.T) {
	var judgeCalls int
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		judgeCalls++
		return []ai.AssistantContentBlock{ai.TextContent{Text: "All checks pass.\nVERDICT: VICTORY CONFIRMED"}}
	}, newFakeAskUI(), nil)
	ctx := sessionTestCtx(sess)
	ctrl := forSession(sess, nil)
	ctrl.mu.Lock()
	ctrl.activeMode = "teamwork"
	ctrl.teamwork = &teamworkState{
		snap:  coding.TeamworkSnapshot{Active: true, Objective: "Ship clean-room workflows"},
		gates: &TeamworkGateLedger{},
	}
	ctrl.writeOriginalRequestLocked("Ship clean-room workflows")
	ctrl.mu.Unlock()

	res, err := ctrl.makeTeamVictoryAuditTool().Execute(ctx, "va-text", json.RawMessage(`{"summary":"All milestones green"}`), nil)
	if err != nil {
		t.Fatalf("team_victory_audit failed: %v", err)
	}
	details, _ := res.Details.(map[string]any)
	if confirmed, _ := details["confirmed"].(bool); confirmed {
		t.Fatalf("expected confirmed=false for a text-only verdict, got details=%+v", details)
	}
	// One turn plus the requests for its verdict: the judge was asked again before the audit failed.
	if text := toolResultText(res); judgeCalls < 2 || !strings.Contains(text, fmt.Sprintf("(asked again %d time(s))", judgeCalls-1)) {
		t.Fatalf("judge calls = %d, result %q; want the judge asked again for its verdict before the audit failed", judgeCalls, text)
	}
	if v, _ := details["verdict"].(*subagents.Verdict); v != nil {
		t.Fatalf("expected no recorded verdict, got %+v", v)
	}
	if !ctrl.isTeamworkActive() {
		t.Fatal("expected /teamwork to stay active when the auditor records no verdict")
	}
	reportPath, _ := details["reportPath"].(string)
	if raw, err := os.ReadFile(reportPath); err != nil || !strings.Contains(string(raw), "Verdict: none recorded") {
		t.Fatalf("unexpected VICTORY_AUDIT.md (%v): %s", err, string(raw))
	}
}

// µPi: guards SwarmConfig explicit maxRetries: 0 vs default 1.
func TestSwarmConfigMaxRetries(t *testing.T) {
	def := DefaultConfig()
	if got := def.Swarm.EffectiveMaxRetries(); got != DefaultSwarmMaxRetries {
		t.Fatalf("default EffectiveMaxRetries = %d, want %d", got, DefaultSwarmMaxRetries)
	}
	zero := 0
	if got := (SwarmConfig{MaxRetries: &zero}).EffectiveMaxRetries(); got != 0 {
		t.Fatalf("explicit 0 EffectiveMaxRetries = %d, want 0", got)
	}
}

// µPi: guards clean-room /swarm lifecycle, board persistence, swarm_dispatch validation (L2),
// swarm_collect premature/empty guards (Blocker 7, L1), and clean Dispose.
func TestSwarmLifecycleBoardAndSynthesis(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "SW-SWARM-INV:11aac844d9a5")
	speccov.SatisfiesLeanClaim(t, "SW-BOUNDED-CONCURRENCY:c86e3d4f2f96")
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "unit ok"}}
	}, newFakeAskUI(), nil)
	ctx := sessionTestCtx(sess)
	ctrl := forSession(sess, nil)
	ctrl.startSwarm("Audit 3 packages in parallel")

	dispatchTool := swarmDispatchTool(nil)
	collectTool := swarmCollectTool(nil)

	// L1: swarm_collect rejects synthesis with 0 dispatched units.
	if _, err := collectTool.Execute(ctx, "c0", json.RawMessage(`{"synthesis":"done"}`), nil); err == nil {
		t.Fatal("expected swarm_collect to reject synthesis when 0 units dispatched")
	}

	// L2: swarm_dispatch rejects empty title/prompt and case-insensitive / sanitized filename collisions.
	for _, badArgs := range []string{
		`{"units":[{"id":"U1","title":"   ","prompt":"do work"}]}`,
		`{"units":[{"id":"U1","title":"work","prompt":"  "}]}`,
		`{"units":[{"id":"U1","title":"a","prompt":"p1"},{"id":"u1","title":"b","prompt":"p2"}]}`,
		`{"units":[{"id":"a/b","title":"a","prompt":"p1"},{"id":"a_b","title":"b","prompt":"p2"}]}`,
	} {
		if _, err := dispatchTool.Execute(ctx, "bad", json.RawMessage(badArgs), nil); err == nil {
			t.Fatalf("expected swarm_dispatch to reject %s", badArgs)
		}
	}

	// Verify sanitized path traversal safety.
	if safe := sanitizeSwarmID("../../etc/passwd"); strings.Contains(safe, "/") || strings.Contains(safe, "..") {
		t.Fatalf("unsafe sanitized swarm ID: %q", safe)
	}

	// Blocker 7: swarm_collect rejects synthesis while units are still pending/running.
	ctrl.mu.Lock()
	ctrl.swarm.board.Units = []SwarmUnit{
		{ID: "U1", Title: "pkg a", Status: "done", Summary: "a ok"},
		{ID: "U2", Title: "pkg b", Status: "running", WorkerID: "sub2"},
		{ID: "U3", Title: "pkg c", Status: "pending"},
	}
	ctrl.mu.Unlock()
	if _, err := collectTool.Execute(ctx, "c1", json.RawMessage(`{"synthesis":"too early"}`), nil); err == nil {
		t.Fatal("expected swarm_collect to reject premature synthesis while units are pending/running")
	}

	p, r, d, f := countSwarmUnits(ctrl.swarm.board.Units)
	if p != 1 || r != 1 || d != 1 || f != 0 {
		t.Fatalf("counts = (%d,%d,%d,%d), want (1,1,1,0)", p, r, d, f)
	}
	if ctxMsg := ctrl.swarmContextMessage(); !strings.Contains(ctxMsg, "SELF-MANAGING AGENT TEAM") || !strings.Contains(ctxMsg, "total=3 pending=1 running=1 done=1 failed=0") {
		t.Fatalf("unexpected swarmContextMessage:\n%s", ctxMsg)
	}

	md := renderSwarmBoardMarkdown(ctrl.swarm.board)
	if !strings.Contains(md, "# Swarm Board") || !strings.Contains(md, "**U1**") || !strings.Contains(md, "worker=sub2") {
		t.Fatalf("unexpected SWARM_BOARD.md:\n%s", md)
	}

	snap, err := ctrl.Action(context.Background(), "swarm_stop", nil)
	if err != nil {
		t.Fatalf("Action(swarm_stop): %v", err)
	}
	if snap.ActiveMode != "" || ctrl.isSwarmActive() {
		t.Fatalf("swarm still active after swarm_stop: activeMode=%q", snap.ActiveMode)
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "board.json")
	raw, _ := json.Marshal(ctrl.swarm.board)
	if err := writeAtomicFile(target, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("stale .tmp file left after writeAtomicFile")
	}
}

// µPi: guards B1 (StatusIdle with StateDetail="error: ..." routed to retry, not done),
// M2 (retry backoff respected in the same tick without double-increment),
// B2 (second-wave dispatch after Wave 1 drain does not wedge scheduler), and B3 (active swarm replacement).
func TestSwarmErrorRetryBackoffAndSecondWave(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "SW-RETRY-NO-DUPLICATE:19d6c5e2450a")
	sess, _ := newWorkflowTestSession(t, func(req ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if promptContains(req, "Perform an independent scoped audit of this /swarm run") {
			return verdictTurn("v-pass", "pass", "Both waves cover the Original Objective.")
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "worker completed cleanly"}}
	}, newFakeAskUI(), nil)
	ctx := sessionTestCtx(sess)
	ctrl := forSession(sess, nil)
	ctrl.startSwarm("Test error retry and wave 2")

	// B1 + M2: simulate a running worker that errored into StatusIdle + StateDetail="error: rate limit".
	handle := sess.BackgroundJobs().Add(jobs.JobSpec{
		Kind: jobs.KindSubagent,
	}, time.Now())
	var fakeWorkerID string
	handle.Update(func(j *jobs.Job) {
		fakeWorkerID = j.ID
		j.Status = jobs.StatusIdle
		j.StateDetail = "error: rate limit"
		j.Tail = "Error: rate limit"
	})
	ctrl.mu.Lock()
	ctrl.swarm.board.Units = []SwarmUnit{{
		ID:       "U1",
		Title:    "flaky unit",
		Prompt:   "check pkg",
		TypeName: "research",
		Status:   "running",
		WorkerID: fakeWorkerID,
	}}
	ctrl.mu.Unlock()

	// Single swarmTick must detect error, increment Retries to 1, set Status="pending",
	// and NOT immediately re-dispatch in Step 2 of the same tick (M2).
	if drained := ctrl.swarmTick(ctx); drained {
		t.Fatal("expected swarmTick not to report drained while U1 is pending retry")
	}
	ctrl.mu.Lock()
	u1 := ctrl.swarm.board.Units[0]
	retryAt := ctrl.swarm.nextRetryAt["U1"]
	ctrl.mu.Unlock()
	if u1.Status != "pending" || u1.Retries != 1 || u1.Error != "rate limit" {
		t.Fatalf("after error tick: got %+v, want Status=pending Retries=1 Error='rate limit'", u1)
	}
	if !retryAt.After(time.Now().UTC().Add(-time.Second)) {
		t.Fatalf("expected future retry backoff timestamp, got %v", retryAt)
	}

	// Expire backoff, start scheduler, and wait for U1 to complete via real scriptedProvider worker.
	ctrl.mu.Lock()
	delete(ctrl.swarm.nextRetryAt, "U1")
	ctrl.mu.Unlock()
	if schedCtx := ctrl.ensureSwarmSchedulerRunning(); schedCtx != nil {
		ctrl.swarmTick(schedCtx)
	}
	waitForSwarmDone := func(wantCount int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			ctrl.mu.Lock()
			_, _, done, failed := countSwarmUnits(ctrl.swarm.board.Units)
			ctrl.mu.Unlock()
			if done == wantCount && failed == 0 {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		ctrl.mu.Lock()
		units := ctrl.swarm.board.Units
		ctrl.mu.Unlock()
		t.Fatalf("timed out waiting for %d done swarm units; board=%+v", wantCount, units)
	}
	waitForSwarmDone(1)

	// B2: immediately dispatch Wave 2 after Wave 1 drained — scheduler must reconcile U2 to done.
	dispatchTool := swarmDispatchTool(nil)
	if _, err := dispatchTool.Execute(ctx, "w2", json.RawMessage(`{"units":[{"id":"U2","title":"wave 2","prompt":"check wave 2"}]}`), nil); err != nil {
		t.Fatalf("wave 2 swarm_dispatch failed: %v", err)
	}
	waitForSwarmDone(2)

	// Finalize with synthesis and verify SWARM_SYNTHESIS.md + deactivation.
	collectTool := swarmCollectTool(nil)
	if _, err := collectTool.Execute(ctx, "fin", json.RawMessage(`{"synthesis":"# Final\nBoth waves succeeded."}`), nil); err != nil {
		t.Fatalf("swarm_collect finalize failed: %v", err)
	}
	if ctrl.isSwarmActive() {
		t.Fatal("swarm should be inactive after swarm_collect synthesis")
	}

	// B3: starting a new swarm over an active swarm cleanly replaces it.
	ctrl.startSwarm("Swarm A")
	ctrl.startSwarm("Swarm B")
	ctrl.mu.Lock()
	obj := ctrl.swarm.board.Objective
	ctrl.mu.Unlock()
	if obj != "Swarm B" || !ctrl.isSwarmActive() {
		t.Fatalf("expected active Swarm B, got objective=%q active=%v", obj, ctrl.isSwarmActive())
	}
}

// µPi: guards team_victory_audit OneShot auditor execution: a pass verdict recorded through the verdict tool
// confirms victory and is written to VICTORY_AUDIT.md (Blocker 6).
func TestTeamVictoryAuditOneShotAndReport(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return verdictTurn("v-pass", "pass", "Phase A-C verified.")
	}, newFakeAskUI(), nil)
	ctx := sessionTestCtx(sess)
	ctrl := forSession(sess, nil)
	ctrl.mu.Lock()
	ctrl.activeMode = "teamwork"
	ctrl.teamwork = &teamworkState{
		snap:  coding.TeamworkSnapshot{Active: true, Objective: "Ship clean-room workflows"},
		gates: &TeamworkGateLedger{},
	}
	ctrl.writeOriginalRequestLocked("Ship clean-room workflows")
	ctrl.mu.Unlock()

	res, err := ctrl.makeTeamVictoryAuditTool().Execute(ctx, "va1", json.RawMessage(`{"summary":"All milestones green"}`), nil)
	if err != nil {
		t.Fatalf("team_victory_audit failed: %v", err)
	}
	details, _ := res.Details.(map[string]any)
	if confirmed, _ := details["confirmed"].(bool); !confirmed {
		t.Fatalf("expected confirmed=true, got details=%+v", details)
	}
	reportPath, _ := details["reportPath"].(string)
	if reportPath == "" {
		t.Fatal("expected non-empty VICTORY_AUDIT.md reportPath")
	}
	if raw, err := os.ReadFile(reportPath); err != nil || !strings.Contains(string(raw), "Verdict: pass") {
		t.Fatalf("unexpected VICTORY_AUDIT.md (%v): %s", err, string(raw))
	}
}

// µPi: guards against re-entering /plan (e.g. after a /grill-me session edited plan.md on disk)
// rolling back plan.md to the stale in-memory c.plan.Markdown snapshot.
func TestReenterPlanPreservesExternalDiskEdits(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, nil)

	ctrl.startPlan("Initial plan")
	ctrl.mu.Lock()
	ctrl.plan.Markdown = "# Initial Plan\n\nOriginal content."
	ctrl.persistPlanLocked()
	planPath := ctrl.plan.ArtifactPath
	ctrl.mu.Unlock()

	// Leave /plan for /grill-me and simulate the agent editing plan.md directly on disk.
	ctrl.deactivateOtherModes("grill-me")
	const updatedMD = "# Initial Plan\n\nUpdated during /grill-me session."
	if err := os.WriteFile(planPath, []byte(updatedMD), 0o644); err != nil {
		t.Fatalf("write updated plan.md: %v", err)
	}

	// Re-enter /plan and approve: disk edits must be preserved, not rolled back.
	ctrl.startPlan("")
	if raw, err := os.ReadFile(planPath); err != nil || strings.TrimSpace(string(raw)) != updatedMD {
		t.Fatalf("plan.md was rolled back on re-entering /plan: got %q (err=%v)", string(raw), err)
	}
	ctrl.mu.Lock()
	gotMem := strings.TrimSpace(ctrl.plan.Markdown)
	ctrl.mu.Unlock()
	if gotMem != updatedMD {
		t.Fatalf("in-memory c.plan.Markdown = %q, want %q", gotMem, updatedMD)
	}
}

// µPi: guards that /plan read-only mode (including stacked /deep) allows defining strictly read-only
// ad-hoc subagent roles while blocking write, nested-subagent, and MCP permissions.
func TestPlanAllowsReadOnlyDefineSubagent(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, nil)

	ctrl.startPlan("Design auth refactor")

	if blocked, reason := ctrl.checkPlanToolCall("define_subagent", map[string]any{
		"name":          "security-reader",
		"description":   "Read-only security reviewer",
		"system_prompt": "Inspect files only.",
	}); blocked {
		t.Fatalf("read-only define_subagent should be allowed in /plan + /deep, got blocked: %s", reason)
	}
	if blocked, reason := ctrl.checkPlanToolCall("define_subagent", map[string]any{
		"name":               "security-reader-2",
		"enable_write_tools": false,
	}); blocked {
		t.Fatalf("explicit enable_write_tools=false should be allowed, got blocked: %s", reason)
	}
	if blocked, _ := ctrl.checkPlanToolCall("define_subagent", map[string]any{
		"name":               "writer",
		"enable_write_tools": true,
	}); !blocked {
		t.Fatal("expected enable_write_tools=true to be blocked in /plan")
	}
	if blocked, _ := ctrl.checkPlanToolCall("define_subagent", map[string]any{
		"name":                  "spawner",
		"enable_subagent_tools": true,
	}); !blocked {
		t.Fatal("expected enable_subagent_tools=true to be blocked in /plan")
	}
	if blocked, _ := ctrl.checkPlanToolCall("define_subagent", map[string]any{
		"name":             "mcp-user",
		"enable_mcp_tools": true,
	}); !blocked {
		t.Fatal("expected enable_mcp_tools=true to be blocked in /plan")
	}
	if blocked, _ := ctrl.checkPlanToolCall("define_subagent", map[string]any{
		"name":             "mcp-sneak",
		"Enable_MCP_Tools": true,
	}); !blocked {
		t.Fatal("expected mixed-case Enable_MCP_Tools=true to be blocked in /plan")
	}
	if blocked, _ := ctrl.checkPlanToolCall("define_subagent", map[string]any{
		"name":               "write-sneak",
		"Enable_Write_Tools": true,
	}); !blocked {
		t.Fatal("expected mixed-case Enable_Write_Tools=true to be blocked in /plan")
	}
}

// µPi: guards WorkflowSnapshot.Swarm exposure, status pill formatting, UI actions
// (plan_execute_swarm, swarm_start, swarm_retry_failed, swarm_stop), mode deactivation on retry, and synthesis reload.
func TestSwarmSnapshotAndUIActions(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, nil)

	// Plan -> approve as /swarm.
	ctrl.startPlan("Parallel audit")
	ctrl.mu.Lock()
	ctrl.plan.Markdown = "# Parallel Audit"
	ctrl.plan.Steps = []coding.PlanStepSnapshot{{Step: 1, Text: "Audit package A"}, {Step: 2, Text: "Audit package B"}}
	ctrl.mu.Unlock()

	snap, err := ctrl.Action(context.Background(), "plan_execute_swarm", nil)
	if err != nil {
		t.Fatalf("plan_execute_swarm failed: %v", err)
	}
	if snap.ActiveMode != "swarm" || snap.Swarm == nil || !snap.Swarm.Active {
		t.Fatalf("expected active swarm snapshot after plan_execute_swarm, got %+v", snap)
	}
	if snap.Swarm.Objective != "Parallel audit" {
		t.Fatalf("Swarm.Objective = %q, want %q", snap.Swarm.Objective, "Parallel audit")
	}

	// Inject units and verify snapshot + status pill + targeted retry + stop.
	now := time.Now().UTC()
	ctrl.mu.Lock()
	ctrl.swarm.board.Units = []SwarmUnit{
		{ID: "U1", Title: "Pkg A", TypeName: "research", Status: "done", Summary: "All clean", StartedAt: &now, CompletedAt: &now},
		{ID: "U2", Title: "Pkg B", TypeName: "research", Status: "failed", Error: "429 rate limit", Retries: 1},
		{ID: "U3", Title: "Pkg C", TypeName: "research", Status: "failed", Error: "timeout", Retries: 1},
	}
	ctrl.swarm.synthesisMarkdown = "# Synthesis\nDraft"
	ctrl.mu.Unlock()

	snap = ctrl.Snapshot()
	if snap.Swarm == nil || len(snap.Swarm.Units) != 3 || snap.Swarm.SynthesisMarkdown != "# Synthesis\nDraft" {
		t.Fatalf("unexpected Swarm snapshot: %+v", snap.Swarm)
	}
	if pill := formatStatusPill(snap); pill != "swarm 1/3" {
		t.Fatalf("formatStatusPill = %q, want %q", pill, "swarm 1/3")
	}

	// Retry only U2 via swarm_retry_failed with unitId payload.
	snap, err = ctrl.Action(context.Background(), "swarm_retry_failed", map[string]any{"unitId": "U2"})
	if err != nil {
		t.Fatalf("swarm_retry_failed(U2) failed: %v", err)
	}
	if snap.Swarm.Units[1].Status == "failed" {
		t.Fatalf("expected U2 to leave failed state after retry, got %+v", snap.Swarm.Units[1])
	}
	if snap.Swarm.Units[2].Status != "failed" {
		t.Fatalf("expected U3 to stay failed when retrying only U2, got %+v", snap.Swarm.Units[2])
	}

	// Stop swarm, activate /plan, then retry U3: /plan must be deactivated cleanly.
	snap, err = ctrl.Action(context.Background(), "swarm_stop", nil)
	if err != nil {
		t.Fatalf("swarm_stop failed: %v", err)
	}
	if snap.ActiveMode != "" || snap.Swarm == nil || snap.Swarm.Active {
		t.Fatalf("expected inactive swarm after swarm_stop, got %+v", snap)
	}
	ctrl.startPlan("Other plan")
	snap, err = ctrl.Action(context.Background(), "swarm_retry_failed", map[string]any{"unitId": "U3"})
	if err != nil {
		t.Fatalf("swarm_retry_failed(U3) while in /plan failed: %v", err)
	}
	if snap.ActiveMode != "swarm" || (snap.Plan != nil && snap.Plan.Active) {
		t.Fatalf("expected /plan deactivated when retrying swarm unit, got activeMode=%q plan=%+v", snap.ActiveMode, snap.Plan)
	}

	// Persist synthesis to disk and verify loadArtifacts restores synthesisMarkdown on cold reload.
	ctrl.mu.Lock()
	synthPath := filepath.Join(ctrl.swarmRunDir(), "SWARM_SYNTHESIS.md")
	_ = writeAtomicFile(synthPath, []byte("# Cold Reload Synthesis\n"))
	ctrl.swarm.board.SynthesisPath = synthPath
	ctrl.persistSwarmLocked()
	ctrl.swarm = nil
	ctrl.loadArtifacts()
	reloadedSynth := ""
	if ctrl.swarm != nil {
		reloadedSynth = ctrl.swarm.synthesisMarkdown
	}
	ctrl.mu.Unlock()
	if reloadedSynth != "# Cold Reload Synthesis" {
		t.Fatalf("loadArtifacts synthesisMarkdown = %q, want %q", reloadedSynth, "# Cold Reload Synthesis")
	}

	// Disposed controller must ignore retrySwarmUnits.
	ctrl.Dispose()
	if n := ctrl.retrySwarmUnits(""); n != 0 {
		t.Fatalf("expected 0 requeued units on disposed controller, got %d", n)
	}
}

// µPi: guards shared agent communication board (board_post, board_read, UI Action board_post)
// across both /teamwork and /swarm, plus Snapshot exposure.
func TestSharedAgentBoardTeamworkAndSwarm(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, nil)

	// Start /swarm and post via tool + UI action.
	ctrl.startSwarm("Parallel API refactor")
	postTool := ctrl.makeBoardPostTool("worker-1")
	readTool := ctrl.makeBoardReadTool()

	if _, err := postTool.Execute(context.Background(), "bp1", json.RawMessage(`{"kind":"interface","topic":"Auth API","body":"Token header is X-MicroPi-Token"}`), nil); err != nil {
		t.Fatalf("board_post failed: %v", err)
	}
	snap, err := ctrl.Action(context.Background(), "board_post", map[string]any{
		"kind":  "user",
		"topic": "Constraint",
		"body":  "Keep backwards compatibility for v1 endpoints",
	})
	if err != nil {
		t.Fatalf("Action(board_post) failed: %v", err)
	}
	if snap.Swarm == nil || len(snap.Swarm.BoardNotes) != 2 {
		t.Fatalf("expected 2 swarm board notes, got %+v", snap.Swarm)
	}
	if snap.Swarm.OriginalObjective != "Parallel API refactor" {
		t.Fatalf("Swarm.OriginalObjective = %q, want %q", snap.Swarm.OriginalObjective, "Parallel API refactor")
	}

	readRes, err := readTool.Execute(context.Background(), "br1", json.RawMessage(`{"kind":"interface"}`), nil)
	if err != nil {
		t.Fatalf("board_read failed: %v", err)
	}
	if len(readRes.Content) == 0 || !strings.Contains(readRes.Content[0].(ai.TextContent).Text, "X-MicroPi-Token") {
		t.Fatalf("board_read did not return expected interface note: %+v", readRes.Content)
	}
}

// µPi: guards /swarm hardening — swarm_collect rejects failed units and rejects synthesis when the auditor
// records a fail verdict.
func TestSwarmCollectHardeningFailedUnitsAndAuditorGate(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "SW-FAILED-UNITS-BLOCK-COLLECT:efd521f61b5d")
	speccov.SatisfiesLeanClaim(t, "SW-AUDITOR-BEFORE-SYNTH:ba68c6724f38")
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return verdictTurn("v-fail", "fail", "Missing test coverage for edge case.")
	}, newFakeAskUI(), nil)
	ctx := sessionTestCtx(sess)
	ctrl := forSession(sess, nil)
	ctrl.startSwarm("Complete full audit")

	collectTool := swarmCollectTool(nil)

	// Reject when a unit has status=failed.
	ctrl.mu.Lock()
	ctrl.swarm.board.Units = []SwarmUnit{
		{ID: "U1", Title: "unit 1", Status: "done", Summary: "ok"},
		{ID: "U2", Title: "unit 2", Status: "failed", Error: "timeout"},
	}
	ctrl.mu.Unlock()
	if _, err := collectTool.Execute(ctx, "c-fail", json.RawMessage(`{"synthesis":"all done"}`), nil); err == nil {
		t.Fatal("expected swarm_collect to reject synthesis while failed units exist")
	}

	// Mark U2 done, then verify adversarial auditor FAIL keeps swarm active.
	ctrl.mu.Lock()
	ctrl.swarm.board.Units[1].Status = "done"
	ctrl.swarm.board.Units[1].Error = ""
	ctrl.swarm.board.Units[1].Summary = "ok"
	ctrl.mu.Unlock()

	res, err := collectTool.Execute(ctx, "c-audit-fail", json.RawMessage(`{"synthesis":"all done"}`), nil)
	if err != nil {
		t.Fatalf("unexpected error from swarm_collect auditor rejection: %v", err)
	}
	details, _ := res.Details.(map[string]any)
	if passed, _ := details["passed"].(bool); passed {
		t.Fatalf("expected passed=false on auditor FAIL, got %+v", details)
	}
	if v, _ := details["verdict"].(*subagents.Verdict); !v.Failed() {
		t.Fatalf("expected the auditor's fail verdict in the result, got %+v", details)
	}
	if !ctrl.isSwarmActive() {
		t.Fatal("swarm must remain active when independent auditor rejects synthesis")
	}
}

// µPi: guards /teamwork hardening — team_victory_audit rejects open board tasks and watchdog nudges idle orchestrator.
func TestTeamworkOpenTasksVictoryGuardAndIdleNudge(t *testing.T) {
	speccov.SatisfiesLeanClaim(t, "TW-DEPENDENCY-SAFE-DONE:0f5f882588bb")
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return verdictTurn("v-pass", "pass", "All requirements verified.")
	}, newFakeAskUI(), nil)
	ctx := sessionTestCtx(sess)
	ctrl := forSession(sess, nil)

	// Fake idle orchestrator job on the hub.
	handle := sess.BackgroundJobs().Add(jobs.JobSpec{Kind: jobs.KindSubagent, Role: "Team Orchestrator"}, time.Now())
	var orchID string
	handle.Update(func(j *jobs.Job) {
		orchID = j.ID
		j.Status = jobs.StatusIdle
	})

	ctrl.mu.Lock()
	ctrl.activeMode = "teamwork"
	ctrl.teamwork = &teamworkState{
		snap: coding.TeamworkSnapshot{
			Active:            true,
			OriginalObjective: "Build feature X end-to-end",
			Objective:         "Build feature X end-to-end",
			OrchestratorID:    orchID,
			HeartbeatSec:      15,
			StallSec:          300,
			Tasks: []coding.TeamTaskSnapshot{
				{ID: "T1", Title: "Core logic", Status: "done"},
				{ID: "T2", Title: "Wire UI", Status: "in_progress"},
			},
		},
		gates:        &TeamworkGateLedger{},
		lastProgress: time.Now().Add(-20 * time.Second),
	}
	ctrl.mu.Unlock()

	// 1. team_victory_audit must reject while T2 is still in_progress.
	res, err := ctrl.makeTeamVictoryAuditTool().Execute(ctx, "va-open", json.RawMessage(`{"summary":"Done!"}`), nil)
	if err != nil {
		t.Fatalf("team_victory_audit returned error: %v", err)
	}
	details, _ := res.Details.(map[string]any)
	if confirmed, _ := details["confirmed"].(bool); confirmed {
		t.Fatalf("expected confirmed=false when open tasks exist, got %+v", details)
	}
	if reason, _ := details["reason"].(string); reason != "open_tasks" {
		t.Fatalf("expected reason=open_tasks, got %+v", details)
	}

	// 2. watchdogTick must nudge the idle orchestrator (not kill/restart) after 15s < 300s.
	if stop := ctrl.watchdogTick(ctx); stop {
		t.Fatal("watchdogTick should not stop while open tasks remain")
	}
	ctrl.mu.Lock()
	nudged := !ctrl.teamwork.idleNudgedAt.IsZero()
	restarts := ctrl.teamwork.snap.Restarts
	ctrl.mu.Unlock()
	if !nudged {
		t.Fatal("expected watchdogTick to record idleNudgedAt after nudging idle orchestrator")
	}
	if restarts != 0 {
		t.Fatalf("expected 0 restarts after gentle nudge, got %d", restarts)
	}

	// 3. Plan prompt includes Lean principles and buildOrchestratorPrompt includes planPath.
	if !strings.Contains(planReadOnlyPrompt, "Out of Scope / Waste") {
		t.Fatal("planReadOnlyPrompt missing Lean Out of Scope / Waste guidance")
	}
	orchPrompt := buildOrchestratorPrompt("Obj", "/tmp/board.json", "/tmp/run", "/tmp/plan.md", nil, DefaultConfig().Teamwork, false)
	if !strings.Contains(orchPrompt, "/tmp/plan.md") || !strings.Contains(orchPrompt, "board_post") {
		t.Fatalf("buildOrchestratorPrompt missing planPath or board_post guidance:\n%s", orchPrompt)
	}

	// 4. team_task_update rejects marking a task done while its DependsOn task is not done.
	ctrl.mu.Lock()
	ctrl.teamwork.snap.Tasks = append(ctrl.teamwork.snap.Tasks, coding.TeamTaskSnapshot{
		ID:        "T3",
		Title:     "Integration test",
		Status:    "in_progress",
		DependsOn: []string{"T2"},
	})
	ctrl.mu.Unlock()
	updTool := ctrl.makeTeamTaskUpdateTool("orch1")
	if _, err := updTool.Execute(ctx, "u-dep", json.RawMessage(`{"id":"T3","status":"done"}`), nil); err == nil {
		t.Fatal("expected team_task_update to reject marking T3 done while dependency T2 is in_progress")
	}
	if _, err := updTool.Execute(ctx, "u-t2", json.RawMessage(`{"id":"T2","status":"done"}`), nil); err != nil {
		t.Fatalf("marking T2 done failed: %v", err)
	}
	if _, err := updTool.Execute(ctx, "u-t3", json.RawMessage(`{"id":"T3","status":"done"}`), nil); err != nil {
		t.Fatalf("marking T3 done after T2 done failed: %v", err)
	}

	// 5. Even when all tasks are done, watchdogTick stays alive until victoryConfirmed.
	ctrl.mu.Lock()
	ctrl.teamwork.lastProgress = time.Now().Add(-20 * time.Second)
	ctrl.teamwork.idleNudgedAt = time.Time{}
	ctrl.mu.Unlock()
	if stop := ctrl.watchdogTick(ctx); stop {
		t.Fatal("watchdogTick must not exit before victoryConfirmed even when all tasks are done")
	}

	// Once team_victory_audit confirms victory, /teamwork concludes cleanly.
	vaRes, err := ctrl.makeTeamVictoryAuditTool().Execute(ctx, "va-pass", json.RawMessage(`{"summary":"All tasks verified"}`), nil)
	if err != nil {
		t.Fatalf("team_victory_audit failed: %v", err)
	}
	vaDetails, _ := vaRes.Details.(map[string]any)
	if ok, _ := vaDetails["confirmed"].(bool); !ok {
		t.Fatalf("expected confirmed=true, got %+v", vaDetails)
	}
	if ctrl.isTeamworkActive() {
		t.Fatal("expected /teamwork to conclude cleanly after VICTORY CONFIRMED")
	}
}

// µPi: guards onSwarmBeforeSettle continuation nudge so /swarm coordinator cannot skip swarm_collect + auditor.
func TestSwarmBeforeSettleContinuationGuard(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, nil)
	ctrl.startSwarm("Ship full feature")

	// Zero units dispatched yet -> MUST nudge Continue: true so coordinator calls swarm_dispatch instead of stopping with prose.
	completedEvt := &extension.AgentBeforeSettleEvent{Outcome: extension.AgentActivityCompleted}
	if res, handled := ctrl.onSwarmBeforeSettle(context.Background(), completedEvt); !handled || res.Continue == nil || !*res.Continue {
		t.Fatalf("expected onSwarmBeforeSettle to nudge when 0 units dispatched, got handled=%v res=%+v", handled, res)
	}
	ctrl.mu.Lock()
	ctrl.swarm.settleNudges = 0
	// Units still running -> do NOT nudge yet.
	ctrl.swarm.board.Units = []SwarmUnit{{ID: "U1", Title: "work", Status: "running"}}
	ctrl.mu.Unlock()
	if _, handled := ctrl.onSwarmBeforeSettle(context.Background(), completedEvt); handled {
		t.Fatal("expected onSwarmBeforeSettle not to nudge while units are still running")
	}

	// All units done, synthesis not yet collected -> MUST nudge Continue: true (bounded by maxSwarmSettleNudges).
	ctrl.mu.Lock()
	ctrl.swarm.board.Units[0].Status = "done"
	ctrl.mu.Unlock()
	for i := 0; i < maxSwarmSettleNudges; i++ {
		res, handled := ctrl.onSwarmBeforeSettle(context.Background(), completedEvt)
		if !handled || res.Continue == nil || !*res.Continue {
			t.Fatalf("nudge %d: expected Continue=true, got handled=%v res=%+v", i+1, handled, res)
		}
	}
	// Cap reached -> stop nudging.
	if _, handled := ctrl.onSwarmBeforeSettle(context.Background(), completedEvt); handled {
		t.Fatal("expected onSwarmBeforeSettle to stop after maxSwarmSettleNudges")
	}
}

// µPi: guards onTeamworkBeforeSettle so Sentinel cannot settle early with prose when no orchestrator/workers are running.
func TestTeamworkBeforeSettleContinuationGuard(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, nil)

	ctrl.mu.Lock()
	ctrl.activeMode = "teamwork"
	ctrl.teamwork = &teamworkState{
		snap: coding.TeamworkSnapshot{
			Active:            true,
			OriginalObjective: "Ship teamwork task",
			Objective:         "Ship teamwork task",
			Tasks:             []coding.TeamTaskSnapshot{{ID: "T1", Title: "work", Status: "pending"}},
		},
	}
	ctrl.mu.Unlock()

	completedEvt := &extension.AgentBeforeSettleEvent{Outcome: extension.AgentActivityCompleted}
	for i := 0; i < maxTeamworkSettleNudges; i++ {
		res, handled := ctrl.onTeamworkBeforeSettle(context.Background(), completedEvt)
		if !handled || res.Continue == nil || !*res.Continue {
			t.Fatalf("nudge %d: expected Continue=true, got handled=%v res=%+v", i+1, handled, res)
		}
	}
	// Cap reached -> stop nudging.
	if _, handled := ctrl.onTeamworkBeforeSettle(context.Background(), completedEvt); handled {
		t.Fatal("expected onTeamworkBeforeSettle to stop after maxTeamworkSettleNudges")
	}

	// Blocked task or victoryConfirmed -> stay quiet even with budget remaining.
	ctrl.mu.Lock()
	ctrl.teamwork.settleNudges = 0
	ctrl.teamwork.snap.Tasks[0].Status = "blocked"
	ctrl.mu.Unlock()
	if _, handled := ctrl.onTeamworkBeforeSettle(context.Background(), completedEvt); handled {
		t.Fatal("expected onTeamworkBeforeSettle to stay quiet while a task is blocked")
	}

	ctrl.mu.Lock()
	ctrl.teamwork.snap.Tasks[0].Status = "done"
	ctrl.teamwork.victoryConfirmed = true
	ctrl.mu.Unlock()
	if _, handled := ctrl.onTeamworkBeforeSettle(context.Background(), completedEvt); handled {
		t.Fatal("expected onTeamworkBeforeSettle to stay quiet after victoryConfirmed")
	}
}

// µPi: guards formal BugLedger fixes (e)/(g-2b) (watchdog counts failed restart attempts toward maxTeamworkRestarts)
// and Option A (HasPassedGate + team_merge_worktree skip_verify enforcement).
func TestBugLedgerWatchdogRestartCapAndMergeSkipVerifyGate(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, nil)

	// Force replacement Invoke to fail deterministically by disposing the subagent manager.
	subagents.ForSession(sess).Dispose()

	ctrl.mu.Lock()
	ctrl.activeMode = "teamwork"
	ctrl.teamwork = &teamworkState{
		snap: coding.TeamworkSnapshot{
			Active:         true,
			Objective:      "Ship safely",
			OrchestratorID: "orch-dead",
			HeartbeatSec:   15,
			StallSec:       300,
			Tasks:          []coding.TeamTaskSnapshot{{ID: "T1", Title: "work", Status: "pending"}},
		},
		gates:        &TeamworkGateLedger{},
		lastProgress: time.Now().Add(-10 * time.Minute),
	}
	ctrl.mu.Unlock()

	// Each failed restart attempt must increment Restarts; after maxTeamworkRestarts attempts,
	// the next tick must stop /teamwork instead of looping forever.
	for attempt := 1; attempt <= maxTeamworkRestarts; attempt++ {
		if stop := ctrl.watchdogTick(context.Background()); stop {
			t.Fatalf("tick %d stopped prematurely before reaching cap", attempt)
		}
		snap := ctrl.Snapshot()
		if snap.Teamwork.Restarts != attempt {
			t.Fatalf("after failed Invoke attempt %d: Restarts = %d, want %d", attempt, snap.Teamwork.Restarts, attempt)
		}
		if snap.Teamwork.OrchestratorID != "" {
			t.Fatalf("expected dead OrchestratorID cleared after kill/failed restart, got %q", snap.Teamwork.OrchestratorID)
		}
	}
	if stop := ctrl.watchdogTick(context.Background()); !stop {
		t.Fatal("expected watchdogTick to stop /teamwork once maxTeamworkRestarts failed attempts were reached")
	}
	if ctrl.isTeamworkActive() {
		t.Fatal("expected /teamwork to be inactive after hitting restart cap")
	}

	// Option A: HasPassedGate must be false until all 3 roles pass unanimously.
	ledger := &TeamworkGateLedger{}
	if ledger.HasPassedGate("") || ledger.HasPassedGate("M1") {
		t.Fatal("empty ledger must not report passed gate")
	}
	ledger.Verdicts = []TeamworkGateVerdict{
		{Milestone: "M1", Iteration: 1, Role: "reviewer", Verdict: "APPROVE"},
		{Milestone: "M1", Iteration: 1, Role: "challenger", Verdict: "APPROVE"},
	}
	if ledger.HasPassedGate("M1") {
		t.Fatal("2/3 roles must not satisfy HasPassedGate")
	}
	ledger.Verdicts = append(ledger.Verdicts, TeamworkGateVerdict{Milestone: "M1", Iteration: 1, Role: "auditor", Verdict: "CLEAN"})
	if !ledger.HasPassedGate("M1") || !ledger.HasPassedGate("") {
		t.Fatal("unanimous 3-role gate must satisfy HasPassedGate")
	}
	if ledger.HasPassedGate("M2") {
		t.Fatal("passed M1 gate must not satisfy M2")
	}
}

// µPi: guards normalizeGateIteration against uint32 narrowing (1<<32 wrapping to 0 -> 1)
// and ensures renderGateStatusMarkdown normalizes iterations consistently.
func TestTeamworkGateNormalizeIterationNoNarrowing(t *testing.T) {
	if got := normalizeGateIteration(0); got != 1 {
		t.Fatalf("normalizeGateIteration(0) = %d, want 1", got)
	}
	if got := normalizeGateIteration(-3); got != 1 {
		t.Fatalf("normalizeGateIteration(-3) = %d, want 1", got)
	}
	const huge = 1 << 32
	if got := normalizeGateIteration(huge); got != huge {
		t.Fatalf("normalizeGateIteration(1<<32) = %d, want %d", got, huge)
	}

	ledger := &TeamworkGateLedger{
		Verdicts: []TeamworkGateVerdict{
			{Milestone: "M1", Iteration: 1, Role: "reviewer", Verdict: "APPROVE"},
			{Milestone: "M1", Iteration: huge, Role: "challenger", Verdict: "REJECT", Summary: "huge iter"},
			{Milestone: "M1", Iteration: huge, Role: "auditor", Verdict: "CLEAN"},
		},
	}
	if eval := ledger.EvaluateMilestoneGate("M1", 1); eval.VerdictCount != 1 {
		t.Fatalf("iter 1 verdict count = %d, want 1 (huge iter must not collide with iter 1)", eval.VerdictCount)
	}
	md := renderGateStatusMarkdown(ledger)
	if !strings.Contains(md, fmt.Sprintf("## M1 — Iteration %d (FAIL)", huge)) {
		t.Fatalf("renderGateStatusMarkdown missing huge iteration section:\n%s", md)
	}
	if !strings.Contains(md, "## M1 — Iteration 1 (FAIL)") {
		t.Fatalf("renderGateStatusMarkdown missing iteration 1 section:\n%s", md)
	}
}

// µPi: guards team_merge_worktree against bypassing depsSatisfied when marking task_id done.
func TestTeamworkMergeWorktreeEnforcesDepsSatisfied(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	gitInit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = sess.CWD()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %s (%v)", args, out, err)
		}
	}
	gitInit("init")
	gitInit("config", "user.name", "test")
	gitInit("config", "user.email", "test@local")
	if err := os.WriteFile(filepath.Join(sess.CWD(), "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitInit("add", "README.md")
	gitInit("commit", "-m", "init")

	ctrl := forSession(sess, nil)
	ctrl.mu.Lock()
	ctrl.activeMode = "teamwork"
	ctrl.teamwork = &teamworkState{
		snap: coding.TeamworkSnapshot{
			Active: true,
			Tasks: []coding.TeamTaskSnapshot{
				{ID: "T1", Title: "prereq", Status: "in_progress"},
				{ID: "T2", Title: "dependent", Status: "review", DependsOn: []string{"T1"}},
			},
		},
		gates: &TeamworkGateLedger{Verdicts: []TeamworkGateVerdict{
			{Milestone: "M1", Iteration: 1, Role: "reviewer", Verdict: "APPROVE"},
			{Milestone: "M1", Iteration: 1, Role: "challenger", Verdict: "APPROVE"},
			{Milestone: "M1", Iteration: 1, Role: "auditor", Verdict: "CLEAN"},
		}},
	}
	ctrl.mu.Unlock()

	mgr := subagents.ForSession(sess)
	resSub, err := mgr.Invoke(context.Background(), subagents.InvokeSpec{
		TypeName:     "implementer",
		Role:         "WT Worker",
		Prompt:       "noop",
		Workspace:    "worktree",
		KeepWorktree: true,
		SilentParent: true,
	})
	if err != nil {
		t.Fatalf("failed to invoke worktree worker: %v", err)
	}
	defer mgr.Kill(resSub.ID)
	defer subagents.RemoveWorktree(context.Background(), sess.CWD(), resSub.WorktreePath, resSub.WorktreeBranch)

	mergeTool := ctrl.makeTeamMergeWorktreeTool("orch-1")
	_, mErr := mergeTool.Execute(context.Background(), "m-dep", json.RawMessage(`{"subagent_id":"`+resSub.ID+`","task_id":"T2","milestone":"M1","skip_verify":true}`), nil)
	if mErr == nil || !strings.Contains(mErr.Error(), "dependencies are unfinished") {
		t.Fatalf("expected unfinished dependency error from team_merge_worktree, got %v", mErr)
	}
	if status := ctrl.Snapshot().Teamwork.Tasks[1].Status; status != "review" {
		t.Fatalf("T2 status = %q after blocked merge, want review", status)
	}

	// Atomic markTaskDoneIfDepsSatisfied also refuses if deps are unfinished and leaves task in review.
	if err := ctrl.markTaskDoneIfDepsSatisfied("T2", "merged"); err == nil {
		t.Fatal("expected markTaskDoneIfDepsSatisfied to fail while T1 is in_progress")
	}
	if status := ctrl.Snapshot().Teamwork.Tasks[1].Status; status != "review" {
		t.Fatalf("T2 status = %q, want review", status)
	}
	ctrl.updateTaskStatus("T1", "done", "finished")
	if err := ctrl.markTaskDoneIfDepsSatisfied("T2", "merged"); err != nil {
		t.Fatalf("expected markTaskDoneIfDepsSatisfied to succeed once T1 is done: %v", err)
	}
	if status := ctrl.Snapshot().Teamwork.Tasks[1].Status; status != "done" {
		t.Fatalf("T2 status = %q, want done", status)
	}
}

// µPi: guards that when all SilentParent /swarm workers finish, swarmTick wakes the root
// coordinator automatically via a TriggerTurn steer message (since BackgroundJobs().SendMessage("swarm", root, ...)
// has no registered "swarm" job and does not trigger JobReporter).
func TestSwarmWaveDrainWakesCoordinator(t *testing.T) {
	rootWoke := make(chan struct{}, 1)
	sess, _ := newWorkflowTestSession(t, func(req ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if promptContains(req, "[Automatic µPi message: swarm wave complete]") {
			select {
			case rootWoke <- struct{}{}:
			default:
			}
			return []ai.AssistantContentBlock{ai.TextContent{Text: "wave complete acknowledged"}}
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "worker unit finished"}}
	}, newFakeAskUI(), nil)
	ctx := sessionTestCtx(sess)
	ctrl := forSession(sess, nil)
	ctrl.startSwarm("Verify wave drain wakes root coordinator")

	dispatchTool := swarmDispatchTool(nil)
	if _, err := dispatchTool.Execute(ctx, "d1", json.RawMessage(`{"units":[{"id":"U1","title":"single unit","prompt":"do unit work"}]}`), nil); err != nil {
		t.Fatalf("swarm_dispatch failed: %v", err)
	}

	select {
	case <-rootWoke:
		// Stop swarm promptly so onSwarmBeforeSettle does not loop nudges on the mock provider.
		ctrl.stopSwarm("")
	case <-time.After(5 * time.Second):
		ctrl.mu.Lock()
		units := ctrl.swarm.board.Units
		ctrl.mu.Unlock()
		t.Fatalf("timed out waiting for root coordinator wakeup after swarm wave drained; units=%+v", units)
	}
}
