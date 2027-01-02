package workflows

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/smt"
)

func installFakeZ3(t *testing.T, binDir string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell fake z3 helper")
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "Z3 version 4.13.4 - 64 bit"
  exit 0
fi
input=$(cat)
case "$input" in
  *FORCE_SAT*)
    echo "sat"
    echo "(define-fun role () Int 1)"
    ;;
  *)
    echo "unsat"
    echo "(r1 r2)"
    ;;
esac
`
	p := filepath.Join(binDir, "z3")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile fake z3: %v", err)
	}
	return p
}

func initFormalDesignTempGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write initial file: %v", err)
	}
	run("add", "app.txt")
	run("commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("modify file: %v", err)
	}
}

// TestFormalDesignAndVerifyToolsAreModeGated guards that formal-design and verify tools
// default inactive and are injected ONLY when their respective workflow mode is active.
func TestFormalDesignAndVerifyToolsAreModeGated(t *testing.T) {
	pi := extensiontest.NewFake()
	if err := Factory()(pi); err != nil {
		t.Fatalf("Factory: %v", err)
	}

	modeOnly := []string{"spec_graph", "smt_check", "formal_clarify", "formal_discuss", "formal_roundtrip", "verify_roundtrip"}
	for _, name := range modeOnly {
		found := false
		for _, def := range pi.RegisterToolCalls {
			if def.Name == name {
				found = true
				if def.DefaultActive == nil || *def.DefaultActive {
					t.Fatalf("tool %q must have DefaultActive=false (not globally injected)", name)
				}
			}
		}
		if !found {
			t.Fatalf("tool %q was not registered", name)
		}
	}

	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	ctrl.syncActiveWorkflowTools()
	active := ctrl.pi.GetActiveTools()
	for _, name := range modeOnly {
		if slices.Contains(active, name) {
			t.Fatalf("tool %q must not be active when no workflow mode is active; active=%v", name, active)
		}
	}

	ctrl.startFormalDesign("Design auth state machine", 2, fanOutVaried)
	active = ctrl.pi.GetActiveTools()
	for _, want := range []string{"plan_update", "spec_graph", "smt_check", "formal_clarify", "formal_discuss", "formal_roundtrip"} {
		if !slices.Contains(active, want) {
			t.Fatalf("tool %q should be active in /formal-design; active=%v", want, active)
		}
	}
	if slices.Contains(active, "verify_roundtrip") {
		t.Fatalf("verify_roundtrip should not be active during /formal-design planning")
	}

	ctrl.exitFormalDesign()
	active = ctrl.pi.GetActiveTools()
	for _, name := range modeOnly {
		if slices.Contains(active, name) {
			t.Fatalf("tool %q should be deactivated after exiting /formal-design; active=%v", name, active)
		}
	}

	ctrl.startVerify("Verify diff", false)
	active = ctrl.pi.GetActiveTools()
	for _, want := range []string{"verify_roundtrip", "spec_graph", "smt_check"} {
		if !slices.Contains(active, want) {
			t.Fatalf("tool %q should be active in /verify; active=%v", want, active)
		}
	}
	for _, unwanted := range []string{"formal_clarify", "formal_discuss", "formal_roundtrip"} {
		if slices.Contains(active, unwanted) {
			t.Fatalf("tool %q should not be active in /verify", unwanted)
		}
	}
}

// TestFormalDesignReadOnlyAndClarifyGuard guards that /formal-design blocks edits and raw ask_question,
// and that formal_clarify requires real solver counterexamples or checked domain facts.
func TestFormalDesignReadOnlyAndClarifyGuard(t *testing.T) {
	pi := extensiontest.NewFake()
	ui := newFakeAskUI()
	ui.askFn = func(req extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{
				ID:       req.Questions[0].ID,
				Selected: []string{req.Questions[0].Options[0].Label},
			}},
		}
	}
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	installFakeZ3(t, filepath.Join(svcs.AgentDir(), "bin"))

	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)
	ctrl.startFormalDesign("Checklist workflow", 2, fanOutVaried)

	if blocked, _ := ctrl.checkPlanToolCall("edit", map[string]any{"path": "a.go"}); !blocked {
		t.Fatal("expected edit to be blocked in /formal-design")
	}
	if blocked, reason := ctrl.checkFormalDesignToolCall("ask_question"); !blocked || !strings.Contains(reason, "formal_clarify") {
		t.Fatalf("expected raw ask_question to be blocked in /formal-design, got (%v, %q)", blocked, reason)
	}

	ctx := sessionTestCtx(sess)
	sgTool := specGraphTool(pi)
	smtTool := smtCheckTool(pi)
	clarifyTool := formalClarifyTool(pi)

	// Setup Dom + formal node.
	if _, err := sgTool.Execute(ctx, "1", json.RawMessage(`{"action":"set_domain_facts","domain_facts":[{"id":"D1","summary":"Admins own drafts","anchor":"auth.go:10"}]}`), nil); err != nil {
		t.Fatalf("set_domain_facts: %v", err)
	}
	if _, err := sgTool.Execute(ctx, "2", json.RawMessage(`{"action":"upsert_node","node":{"id":"F1","title":"Auth","kind":"formal","guarantees":["Only admins edit drafts"]}}`), nil); err != nil {
		t.Fatalf("upsert_node: %v", err)
	}

	// Passing UNSAT check cannot be used to bother the user with formal_clarify.
	if _, err := smtTool.Execute(ctx, "3", json.RawMessage(`{"id":"chk-ok","node_id":"F1","check_kind":"conflict","expect":"unsat","smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("smt_check unsat: %v", err)
	}
	if _, err := clarifyTool.Execute(ctx, "4", json.RawMessage(`{"trigger_kind":"smt_ambiguity","check_id":"chk-ok","scenario":"s","question":"q","options":[{"label":"A"},{"label":"B"}]}`), nil); err == nil {
		t.Fatal("expected formal_clarify to reject already-passing UNSAT check")
	}

	// SAT counterexample check unlocks formal_clarify and records the locked decision.
	if _, err := smtTool.Execute(ctx, "5", json.RawMessage(`{"id":"chk-amb","node_id":"F1","check_kind":"ambiguity","expect":"unsat","smt2":"; FORCE_SAT\n(check-sat)\n(get-model)"}`), nil); err != nil {
		t.Fatalf("smt_check sat: %v", err)
	}
	if _, err := clarifyTool.Execute(ctx, "6", json.RawMessage(`{"trigger_kind":"smt_ambiguity","check_id":"chk-amb","scenario":"Admin targets built-in draft","question":"Allow or 403?","options":[{"label":"Return 403"},{"label":"Allow"}]}`), nil); err != nil {
		t.Fatalf("formal_clarify with SAT counterexample failed: %v", err)
	}
	ctrl.mu.Lock()
	clCount := len(ctrl.formalGraph.Clarifications)
	ctrl.mu.Unlock()
	if clCount != 1 {
		t.Fatalf("Clarifications count = %d, want 1", clCount)
	}
}

// TestFormalDesignZ3MissingPromptsAndHardStops guards the consent-gated Z3 prompt:
// declining download hard-stops formal checks without re-prompting; approving downloads Z3.
func TestFormalDesignZ3MissingPromptsAndHardStops(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix archive fixture")
	}
	pi := extensiontest.NewFake()
	prompts := 0
	ui := newFakeAskUI()
	ui.askFn = func(req extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		prompts++
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{
				ID:       req.Questions[0].ID,
				Selected: []string{"Do not download"},
			}},
		}
	}
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	mgr := smt.NewManager(svcs.AgentDir())
	mgr.LookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	ctrl.smtMgr = mgr
	ctrl.startFormalDesign("Auth proof", 1, fanOutVaried)

	ctx := sessionTestCtx(sess)
	sgTool := specGraphTool(pi)
	smtTool := smtCheckTool(pi)
	if _, err := sgTool.Execute(ctx, "1", json.RawMessage(`{"action":"upsert_node","node":{"id":"F1","title":"Auth","kind":"formal","guarantees":["G1"]}}`), nil); err != nil {
		t.Fatalf("upsert_node: %v", err)
	}

	_, err := smtTool.Execute(ctx, "2", json.RawMessage(`{"id":"c1","node_id":"F1","check_kind":"conflict","smt2":"(check-sat)"}`), nil)
	var unavail *smt.ErrZ3Unavailable
	if !errors.As(err, &unavail) {
		t.Fatalf("expected ErrZ3Unavailable on declined download, got %v", err)
	}
	if prompts != 1 {
		t.Fatalf("prompts = %d, want 1", prompts)
	}

	// Second attempt hard-stops immediately without nagging again.
	_, err = smtTool.Execute(ctx, "3", json.RawMessage(`{"id":"c1","node_id":"F1","check_kind":"conflict","smt2":"(check-sat)"}`), nil)
	if !errors.As(err, &unavail) {
		t.Fatalf("expected ErrZ3Unavailable on repeat attempt, got %v", err)
	}
	if prompts != 1 {
		t.Fatalf("prompts = %d, want still 1 (no nagging)", prompts)
	}

	// Reset session decline and approve download against fake release server.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	hdr := &zip.FileHeader{Name: "z3-4.13.4/bin/z3", Method: zip.Deflate}
	hdr.SetMode(0o755)
	w, _ := zw.CreateHeader(hdr)
	_, _ = w.Write([]byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'Z3 version 4.13.4'; exit 0; fi\necho unsat\n"))
	_ = zw.Close()
	zipBytes := zipBuf.Bytes()
	sum := sha256.Sum256(zipBytes)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/Z3Prover/z3/releases/latest" {
			name := "z3-4.13.4-x64-glibc-2.35.zip"
			if runtime.GOOS == "darwin" {
				name = "z3-4.13.4-arm64-osx-13.3.zip"
				if runtime.GOARCH == "amd64" {
					name = "z3-4.13.4-x64-osx-13.3.zip"
				}
			} else if runtime.GOARCH == "arm64" {
				name = "z3-4.13.4-arm64-glibc-2.35.zip"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "z3-4.13.4",
				"assets": []map[string]any{{
					"name":                 name,
					"browser_download_url": srv.URL + "/dl/" + name,
					"digest":               "sha256:" + hex.EncodeToString(sum[:]),
				}},
			})
			return
		}
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()

	mgr.GitHubAPIBase = srv.URL
	mgr.HTTPClient = srv.Client()
	ctrl.z3DownloadDeclined = false
	ui.askFn = func(req extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{
				ID:       req.Questions[0].ID,
				Selected: []string{"Download Z3 now"},
			}},
		}
	}

	if _, err := smtTool.Execute(ctx, "4", json.RawMessage(`{"id":"c1","node_id":"F1","check_kind":"conflict","smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("expected smt_check to succeed after approved download, got %v", err)
	}
}

// TestFormalDesignApprovalGateAndAutoVerify guards the full end-to-end invariant chain:
// (1) approval is hard-blocked until SMT, refinement, and spec roundtrip pass;
// (2) editing a formal node invalidates prior verdicts and re-blocks approval;
// (3) completing the approved plan automatically triggers /verify;
// (4) /verify blocks settle until blind diff-to-spec, leaf checks, and auditor judge pass for the live diff hash;
// (5) modifying a workspace file invalidates stale verification checks.
func TestFormalDesignApprovalGateAndAutoVerify(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell fake z3 helper")
	}
	pi := extensiontest.NewFake()
	ui := newFakeAskUI()
	ui.askFn = func(req extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{
				ID:       req.Questions[0].ID,
				Selected: []string{req.Questions[0].Options[0].Label},
			}},
		}
	}

	// Scripted model handles:
	// 1. Blind Back-Translator subagent (text response)
	// 2. Blind Diff-to-Spec subagent (text response)
	// 3. Roundtrip Diff Auditor subagent (verdict tool call -> pass)
	sawDiffFingerprintLabel := false
	sess, svcs := newWorkflowTestSession(t, func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		switch {
		case promptContains(transcript, "INDEPENDENT ROUNDTRIP DIFF AUDITOR"):
			if promptContains(transcript, "working-tree diff fingerprint") && promptContains(transcript, "not a git commit hash") {
				sawDiffFingerprintLabel = true
			}
			return verdictTurn("v1", "pass", "Blind diff matches formal spec with zero drift.")
		case promptContains(transcript, "BLIND BACK-TRANSLATION"):
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Rule 1: Only admins may mutate drafts.\nScenario: member attempts PUT -> 403."}}
		case promptContains(transcript, "BLIND DIFF-TO-SPEC"):
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Observed change: app.txt updated from v1 to v2 with no extra side effects."}}
		default:
			return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
		}
	}, ui, nil)
	installFakeZ3(t, filepath.Join(svcs.AgentDir(), "bin"))
	initFormalDesignTempGitRepo(t, svcs.CWD())

	// Ensure subagents manager is initialized for this session.
	_ = subagents.ForSession(sess)
	defer subagents.ReleaseSession(sess)

	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)
	ctrl.startFormalDesign("Auth workflow", 1, fanOutVaried)

	ctx := sessionTestCtx(sess)
	sgTool := specGraphTool(pi)
	smtTool := smtCheckTool(pi)
	rtTool := formalRoundtripTool(pi)
	planTool := planUpdateTool(pi)
	verifyTool := verifyRoundtripTool(pi)

	// Draft plan early — approval MUST still be blocked.
	if _, err := planTool.Execute(ctx, "p1", json.RawMessage(`{"title":"Auth workflow","markdown":"# Plan","steps":["Implement F1 and C1"]}`), nil); err != nil {
		t.Fatalf("plan_update: %v", err)
	}
	if err := ctrl.approvePlan(ctx, "execute"); err == nil {
		t.Fatal("expected approvePlan to fail before spec_graph and SMT gates pass")
	}

	// Build graph: Dom + Root(composite) -> F1(formal), C1(contract).
	if _, err := sgTool.Execute(ctx, "g1", json.RawMessage(`{"action":"set_domain_facts","domain_facts":[{"id":"D1","summary":"org membership checked in access.go","anchor":"access.go:1"}]}`), nil); err != nil {
		t.Fatalf("set_domain_facts: %v", err)
	}
	if _, err := sgTool.Execute(ctx, "g2", json.RawMessage(`{"action":"upsert_node","node":{"id":"ROOT","title":"Auth deliverable","kind":"composite","guarantees":["Auth enforced"]}}`), nil); err != nil {
		t.Fatalf("upsert ROOT: %v", err)
	}
	if _, err := sgTool.Execute(ctx, "g3", json.RawMessage(`{"action":"upsert_node","node":{"id":"F1","parent_id":"ROOT","title":"Role gate","kind":"formal","assumptions":["D1"],"guarantees":["Members read only; admins write"]}}`), nil); err != nil {
		t.Fatalf("upsert F1: %v", err)
	}
	if _, err := sgTool.Execute(ctx, "g4", json.RawMessage(`{"action":"upsert_node","node":{"id":"C1","parent_id":"ROOT","title":"HTTP API","kind":"contract","guarantees":["Returns 403 on unauthorized write"]}}`), nil); err != nil {
		t.Fatalf("upsert C1: %v", err)
	}

	// Run leaf SMT check + composite refinement check.
	if _, err := smtTool.Execute(ctx, "s1", json.RawMessage(`{"id":"chk-f1","node_id":"F1","check_kind":"invariant","smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("smt_check F1: %v", err)
	}
	if _, err := smtTool.Execute(ctx, "s2", json.RawMessage(`{"id":"chk-ref","node_id":"ROOT","check_kind":"refinement","smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("smt_check ROOT refinement: %v", err)
	}

	// Still blocked until formal_roundtrip finishes!
	if err := ctrl.approvePlan(ctx, "execute"); err == nil || !strings.Contains(err.Error(), "spec roundtrip") {
		t.Fatalf("expected approval blocked by missing spec roundtrip, got: %v", err)
	}

	// Complete formal_roundtrip: backtranslate -> check_equivalence -> sign_off.
	if _, err := rtTool.Execute(ctx, "rt1", json.RawMessage(`{"action":"backtranslate","node_id":"F1"}`), nil); err != nil {
		t.Fatalf("formal_roundtrip backtranslate: %v", err)
	}
	if _, err := rtTool.Execute(ctx, "rt2", json.RawMessage(`{"action":"check_equivalence","node_id":"F1","reformalized_equiv_smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("formal_roundtrip check_equivalence: %v", err)
	}
	if _, err := rtTool.Execute(ctx, "rt3", json.RawMessage(`{"action":"sign_off","node_id":"F1"}`), nil); err != nil {
		t.Fatalf("formal_roundtrip sign_off: %v", err)
	}

	// Editing F1's guarantees invalidates prior SMT & roundtrip verdicts!
	if _, err := sgTool.Execute(ctx, "g5", json.RawMessage(`{"action":"upsert_node","node":{"id":"F1","parent_id":"ROOT","title":"Role gate","kind":"formal","assumptions":["D1"],"guarantees":["Members read only; admins write; built-in immutable"]}}`), nil); err != nil {
		t.Fatalf("edit F1: %v", err)
	}
	if err := ctrl.approvePlan(ctx, "execute"); err == nil || !strings.Contains(err.Error(), "no fresh passing smt_check") {
		t.Fatalf("expected stale node edit to re-block approval, got: %v", err)
	}

	// Re-verify F1 after edit.
	if _, err := smtTool.Execute(ctx, "s3", json.RawMessage(`{"id":"chk-f1","node_id":"F1","check_kind":"invariant","smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("re-check F1: %v", err)
	}
	if _, err := rtTool.Execute(ctx, "rt4", json.RawMessage(`{"action":"backtranslate","node_id":"F1"}`), nil); err != nil {
		t.Fatalf("re-backtranslate F1: %v", err)
	}
	if _, err := rtTool.Execute(ctx, "rt5", json.RawMessage(`{"action":"check_equivalence","node_id":"F1","reformalized_equiv_smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("re-equiv F1: %v", err)
	}
	if _, err := rtTool.Execute(ctx, "rt6", json.RawMessage(`{"action":"sign_off","node_id":"F1"}`), nil); err != nil {
		t.Fatalf("re-sign_off F1: %v", err)
	}

	// Now approval succeeds and transitions into executing plan with formalDesignOrigin preserved!
	if err := ctrl.approvePlan(ctx, "execute"); err != nil {
		t.Fatalf("approvePlan failed after all gates passed: %v", err)
	}

	// Completing all plan steps automatically triggers /verify mode!
	if _, err := planTool.Execute(ctx, "p2", json.RawMessage(`{"completed_steps":[1]}`), nil); err != nil {
		t.Fatalf("plan_update completed_steps: %v", err)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "verify" {
		t.Fatalf("ActiveMode after formal plan completion = %q, want verify", snap.ActiveMode)
	}

	// Before running verification checks, settle is blocked by onVerifyBeforeSettle!
	settleRes, handled := ctrl.onVerifyBeforeSettle(ctx, &extension.AgentBeforeSettleEvent{Outcome: extension.AgentActivityCompleted})
	if !handled || settleRes.Continue == nil || !*settleRes.Continue {
		t.Fatalf("expected onVerifyBeforeSettle to block premature settle, got (%+v, %v)", settleRes, handled)
	}

	// Execute all required verification actions: blind diff-to-spec, formal fixtures, blackbox tests, audit_diff.
	if _, err := verifyTool.Execute(ctx, "v1", json.RawMessage(`{"action":"run_blind_diff_spec"}`), nil); err != nil {
		t.Fatalf("run_blind_diff_spec: %v", err)
	}
	if _, err := verifyTool.Execute(ctx, "v2", json.RawMessage(`{"action":"run_formal_fixtures","node_id":"F1","command":"echo fixtures ok"}`), nil); err != nil {
		t.Fatalf("run_formal_fixtures: %v", err)
	}
	if _, err := verifyTool.Execute(ctx, "v3", json.RawMessage(`{"action":"run_blackbox_tests","node_id":"C1","command":"echo blackbox ok"}`), nil); err != nil {
		t.Fatalf("run_blackbox_tests: %v", err)
	}
	if _, err := verifyTool.Execute(ctx, "v4", json.RawMessage(`{"action":"audit_diff"}`), nil); err != nil {
		t.Fatalf("audit_diff: %v", err)
	}
	if !sawDiffFingerprintLabel {
		t.Fatal("expected audit_diff prompt to label the working-tree diff fingerprint as not a git commit hash")
	}

	// Mutating workspace invalidates diff hash -> complete MUST reject!
	if err := os.WriteFile(filepath.Join(svcs.CWD(), "app.txt"), []byte("v3-mutated\n"), 0o644); err != nil {
		t.Fatalf("mutate app.txt: %v", err)
	}
	resStale, err := verifyTool.Execute(ctx, "v5", json.RawMessage(`{"action":"complete"}`), nil)
	if err != nil {
		t.Fatalf("verify complete stale returned error: %v", err)
	}
	if details, ok := resStale.Details.(map[string]any); !ok || details["passed"] != false {
		t.Fatalf("expected complete to reject stale diff hash, got %+v", resStale)
	}

	// Revert to v2 (restoring matching diff hash) -> complete now succeeds and exits verify mode!
	if err := os.WriteFile(filepath.Join(svcs.CWD(), "app.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatalf("restore app.txt: %v", err)
	}
	if _, err := verifyTool.Execute(ctx, "v6", json.RawMessage(`{"action":"complete"}`), nil); err != nil {
		t.Fatalf("verify complete failed: %v", err)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "" {
		t.Fatalf("ActiveMode after verify complete = %q, want empty", snap.ActiveMode)
	}
}

type fakeBranchAskUI struct {
	*fakeAskUI
	branchFn func(req extension.BranchDiscussRequest) extension.BranchDiscussResponse
}

func (f *fakeBranchAskUI) BranchDiscuss(_ context.Context, req extension.BranchDiscussRequest) (extension.BranchDiscussResponse, error) {
	if f.branchFn != nil {
		return f.branchFn(req), nil
	}
	return extension.BranchDiscussResponse{Cancelled: true}, nil
}

// TestFormalDiscussAndClarifyBranchEscalation guards both ways of exploring an ambiguity in a
// /btw-style branch conversation: direct formal_discuss invocation and escalating out of formal_clarify.
func TestFormalDiscussAndClarifyBranchEscalation(t *testing.T) {
	pi := extensiontest.NewFake()
	var gotBranchReqs []extension.BranchDiscussRequest
	var sawDiscussOption bool

	baseUI := newFakeAskUI()
	baseUI.askFn = func(req extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		for _, opt := range req.Questions[0].Options {
			if opt.Label == discussInBranchOptionLabel {
				sawDiscussOption = true
			}
		}
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{
				ID:       req.Questions[0].ID,
				Selected: []string{discussInBranchOptionLabel},
			}},
		}
	}
	ui := &fakeBranchAskUI{
		fakeAskUI: baseUI,
		branchFn: func(req extension.BranchDiscussRequest) extension.BranchDiscussResponse {
			gotBranchReqs = append(gotBranchReqs, req)
			return extension.BranchDiscussResponse{
				Turns:   2,
				Summary: "- Built-in drafts return 403 built_in_read_only and create no run.\n- Published built-in versions remain evaluable.",
			}
		},
	}

	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	installFakeZ3(t, filepath.Join(svcs.AgentDir(), "bin"))

	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)
	ctrl.startFormalDesign("Checklist policy", 1, fanOutVaried)

	ctx := sessionTestCtx(sess)
	sgTool := specGraphTool(pi)
	smtTool := smtCheckTool(pi)
	discussTool := formalDiscussTool(pi)
	clarifyTool := formalClarifyTool(pi)

	if _, err := sgTool.Execute(ctx, "1", json.RawMessage(`{"action":"set_domain_facts","domain_facts":[{"id":"D1","summary":"Built-in checklists have no org draft","anchor":"workflow.ts:10"}]}`), nil); err != nil {
		t.Fatalf("set_domain_facts: %v", err)
	}
	if _, err := sgTool.Execute(ctx, "2", json.RawMessage(`{"action":"upsert_node","node":{"id":"F1","title":"Built-in policy","kind":"formal","guarantees":["Built-in drafts rejected"]}}`), nil); err != nil {
		t.Fatalf("upsert_node: %v", err)
	}
	if _, err := smtTool.Execute(ctx, "3", json.RawMessage(`{"id":"chk-sat","node_id":"F1","check_kind":"ambiguity","expect":"unsat","smt2":"; FORCE_SAT\n(check-sat)\n(get-model)"}`), nil); err != nil {
		t.Fatalf("smt_check sat: %v", err)
	}

	// 1. Direct formal_discuss rejects missing check_id, accepts SAT check, and records summary.
	if _, err := discussTool.Execute(ctx, "4", json.RawMessage(`{"trigger_kind":"smt_ambiguity","scenario":"s","topic":"t"}`), nil); err == nil {
		t.Fatal("expected formal_discuss to reject missing check_id for smt_ambiguity")
	}
	res1, err := discussTool.Execute(ctx, "5", json.RawMessage(`{"trigger_kind":"smt_ambiguity","check_id":"chk-sat","scenario":"Admin targets built-in draft","topic":"Define built-in draft evaluation policy","initial_message":"Option A: 403, Option B: clone draft"}`), nil)
	if err != nil {
		t.Fatalf("formal_discuss failed: %v", err)
	}
	rec1, ok := res1.Details.(ClarificationRecord)
	if !ok || !rec1.ViaBranchDiscuss || rec1.BranchTurns != 2 || !strings.Contains(rec1.Decision, "403") {
		t.Fatalf("unexpected formal_discuss record: %+v", res1.Details)
	}

	// 2. formal_clarify offers "Discuss in branch conversation" and escalates into BranchDiscuss.
	res2, err := clarifyTool.Execute(ctx, "6", json.RawMessage(`{"trigger_kind":"smt_ambiguity","check_id":"chk-sat","scenario":"Admin targets built-in draft","question":"How should built-in drafts behave?","options":[{"label":"Return 403"},{"label":"Allow"}]}`), nil)
	if err != nil {
		t.Fatalf("formal_clarify branch escalation failed: %v", err)
	}
	if !sawDiscussOption {
		t.Fatal("expected formal_clarify to include 'Discuss in branch conversation' option when BranchDiscussUIContext is available")
	}
	rec2, ok := res2.Details.(ClarificationRecord)
	if !ok || !rec2.ViaBranchDiscuss || !strings.Contains(rec2.Decision, "built_in_read_only") {
		t.Fatalf("unexpected formal_clarify escalated record: %+v", res2.Details)
	}
	if len(gotBranchReqs) != 2 {
		t.Fatalf("BranchDiscuss invocations = %d, want 2", len(gotBranchReqs))
	}
}

// TestFormalRoundtripSignOffBranchDiscussion guards that formal_roundtrip(sign_off)
// offers "Discuss in branch conversation" and supports both revising with the discussion
// summary and approving after discussion.
func TestFormalRoundtripSignOffBranchDiscussion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell fake z3 helper")
	}
	pi := extensiontest.NewFake()
	askCalls := 0
	var sawSignOffDiscuss bool
	followChoice := "Apply revisions from discussion"

	baseUI := newFakeAskUI()
	baseUI.askFn = func(req extension.AskQuestionsRequest) extension.AskQuestionsResponse {
		askCalls++
		q := req.Questions[0]
		if q.ID == "roundtrip_signoff" {
			for _, opt := range q.Options {
				if opt.Label == discussInBranchOptionLabel {
					sawSignOffDiscuss = true
				}
			}
			return extension.AskQuestionsResponse{
				Answers: []extension.AskQuestionAnswer{{
					ID:       q.ID,
					Selected: []string{discussInBranchOptionLabel},
				}},
			}
		}
		return extension.AskQuestionsResponse{
			Answers: []extension.AskQuestionAnswer{{
				ID:       q.ID,
				Selected: []string{followChoice},
			}},
		}
	}
	ui := &fakeBranchAskUI{
		fakeAskUI: baseUI,
		branchFn: func(_ extension.BranchDiscussRequest) extension.BranchDiscussResponse {
			return extension.BranchDiscussResponse{
				Turns:   2,
				Summary: "Equate incompleteFinalEvidence with (not finalEvidenceComplete) and include PR head SHA.",
			}
		},
	}

	sess, svcs := newWorkflowTestSession(t, func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if promptContains(transcript, "BLIND BACK-TRANSLATION") {
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Rules:\n- PR check cannot succeed if evidence is incomplete."}}
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	installFakeZ3(t, filepath.Join(svcs.AgentDir(), "bin"))
	_ = subagents.ForSession(sess)
	defer subagents.ReleaseSession(sess)

	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)
	ctrl.startFormalDesign("PR evidence completeness", 1, fanOutVaried)

	ctx := sessionTestCtx(sess)
	sgTool := specGraphTool(pi)
	smtTool := smtCheckTool(pi)
	rtTool := formalRoundtripTool(pi)

	if _, err := sgTool.Execute(ctx, "1", json.RawMessage(`{"action":"upsert_node","node":{"id":"F-EVIDENCE","title":"PR evidence","kind":"formal","guarantees":["Complete evidence required"]}}`), nil); err != nil {
		t.Fatalf("upsert_node: %v", err)
	}
	if _, err := smtTool.Execute(ctx, "2", json.RawMessage(`{"id":"chk-ev","node_id":"F-EVIDENCE","check_kind":"invariant","smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("smt_check: %v", err)
	}
	if _, err := rtTool.Execute(ctx, "3", json.RawMessage(`{"action":"backtranslate","node_id":"F-EVIDENCE"}`), nil); err != nil {
		t.Fatalf("backtranslate: %v", err)
	}
	if _, err := rtTool.Execute(ctx, "4", json.RawMessage(`{"action":"check_equivalence","node_id":"F-EVIDENCE","reformalized_equiv_smt2":"(assert false)\n(check-sat)"}`), nil); err != nil {
		t.Fatalf("check_equivalence: %v", err)
	}

	// Path 1: Discuss -> Apply revisions from discussion (marks UserSignedOff=false with summary as feedback).
	resRev, err := rtTool.Execute(ctx, "5", json.RawMessage(`{"action":"sign_off","node_id":"F-EVIDENCE"}`), nil)
	if err != nil {
		t.Fatalf("sign_off revise path: %v", err)
	}
	if !sawSignOffDiscuss {
		t.Fatal("expected sign_off dialog to offer 'Discuss in branch conversation'")
	}
	revDetails, ok := resRev.Details.(map[string]any)
	if !ok || revDetails["signedOff"] != false || revDetails["viaBranchDiscuss"] != true || !strings.Contains(revDetails["feedback"].(string), "PR head SHA") {
		t.Fatalf("unexpected sign_off revision details: %+v", resRev.Details)
	}

	// Path 2: Discuss -> Approve spec scenarios (marks UserSignedOff=true).
	followChoice = "Approve spec scenarios"
	resApprove, err := rtTool.Execute(ctx, "6", json.RawMessage(`{"action":"sign_off","node_id":"F-EVIDENCE"}`), nil)
	if err != nil {
		t.Fatalf("sign_off approve path: %v", err)
	}
	appDetails, ok := resApprove.Details.(map[string]any)
	if !ok || appDetails["signedOff"] != true || appDetails["viaBranchDiscuss"] != true {
		t.Fatalf("unexpected sign_off approve details: %+v", resApprove.Details)
	}
	if askCalls != 4 {
		t.Fatalf("askCalls = %d, want 4 (2 sign-offs + 2 post-discussion confirmations)", askCalls)
	}
}
