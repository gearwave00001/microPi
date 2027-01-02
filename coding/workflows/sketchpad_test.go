package workflows

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
)

// µPi: guards the reintroduced /sketchpad mode (renamed from /architect):
// 3-phase prompt, strict read-only guard, lifecycle, and the unified
// --council / --focus-panel fan-out shapes.

func TestParseSketchpadArgs(t *testing.T) {
	task, peers, fast, shape, ok := parseSketchpadArgs("--peers 5 design plugin system", 3)
	if !ok || task != "design plugin system" || peers != 5 || fast || shape != fanOutVaried {
		t.Fatalf("got (%q, %d, %v, %v, %v), want (%q, 5, false, varied, true)", task, peers, fast, shape, ok, "design plugin system")
	}

	task, peers, fast, shape, ok = parseSketchpadArgs("--fast --peers=99 build sync engine", 3)
	if !ok || task != "build sync engine" || peers != maxHydraPeers || !fast || shape != fanOutVaried {
		t.Fatalf("got (%q, %d, %v, %v, %v), want (%q, %d, true, varied, true)", task, peers, fast, shape, ok, "build sync engine", maxHydraPeers)
	}

	_, _, _, shape, ok = parseSketchpadArgs("--council --peers 2 topic", 3)
	if !ok || shape != fanOutCouncil {
		t.Fatalf("council: got (%v, %v), want (council, true)", shape, ok)
	}
	_, _, _, shape, ok = parseSketchpadArgs("--focus-panel topic", 3)
	if !ok || shape != fanOutFocusPanel {
		t.Fatalf("focus-panel: got (%v, %v), want (focus-panel, true)", shape, ok)
	}
	if _, _, _, _, ok = parseSketchpadArgs("--council --focus-panel topic", 3); ok {
		t.Fatal("expected --council --focus-panel to be rejected")
	}
}

func TestSketchpadModeReadOnlyGuardPromptAndLifecycle(t *testing.T) {
	pi := extensiontest.NewFake()
	registerSketchpadCommand(pi)
	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	var handler func(context.Context, string) error
	for _, call := range pi.RegisterCommandCalls {
		if call.Name == "sketchpad" {
			handler = call.Options.Handler
			break
		}
	}
	if handler == nil {
		t.Fatal("sketchpad command not registered")
	}

	if err := handler(sessionTestCtx(sess), "--peers 4 design cache layer"); err != nil {
		t.Fatalf("/sketchpad returned error: %v", err)
	}

	if snap := ctrl.Snapshot(); snap.ActiveMode != "sketchpad" {
		t.Fatalf("ActiveMode = %q, want sketchpad", snap.ActiveMode)
	}

	// Verify 3-phase prompt includes discovery peers, Grill-Me ask_question, and Lean Plan plan_update.
	msg := ctrl.sketchpadContextMessage()
	for _, want := range []string{
		"Phase 1 — Parallel Read-Only Discovery",
		"launch 4 parallel read-only peers",
		"Phase 2 — Structured Design Interview (Grill-Me)",
		"ask_question",
		"Phase 3 — Lean Executable Plan",
		"plan_update",
		"design cache layer",
	} {
		if !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
			t.Fatalf("sketchpadContextMessage missing %q:\n%s", want, msg)
		}
	}

	// Verify strict read-only guard blocks writes and allows read-only exploration.
	if blocked, _ := ctrl.checkPlanToolCall("edit", map[string]any{"path": "a.go"}); !blocked {
		t.Fatal("expected edit to be blocked in /sketchpad mode")
	}
	if blocked, _ := ctrl.checkPlanToolCall("write", map[string]any{"path": "a.go"}); !blocked {
		t.Fatal("expected write to be blocked in /sketchpad mode")
	}
	if blocked, reason := ctrl.checkPlanToolCall("read", map[string]any{"path": "a.go"}); blocked {
		t.Fatalf("expected read to be allowed in /sketchpad mode, got: %s", reason)
	}
	if blocked, reason := ctrl.checkPlanToolCall("plan_update", map[string]any{"title": "Cache"}); blocked {
		t.Fatalf("expected plan_update to be allowed in /sketchpad mode, got: %s", reason)
	}

	// Status pill shows sketchpad (read-only).
	pill := formatStatusPill(coding.WorkflowSnapshot{
		ActiveMode: "sketchpad",
		Plan:       &coding.PlanSnapshot{Active: true},
	})
	if pill != "sketchpad (read-only)" {
		t.Fatalf("formatStatusPill = %q, want %q", pill, "sketchpad (read-only)")
	}

	// Exit clears mode cleanly.
	if err := handler(sessionTestCtx(sess), "stop"); err != nil {
		t.Fatalf("/sketchpad stop returned error: %v", err)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "" {
		t.Fatalf("ActiveMode after stop = %q, want empty", snap.ActiveMode)
	}
	ui.mu.Lock()
	notices := slices.Clone(ui.notices)
	ui.mu.Unlock()
	if len(notices) == 0 || !strings.Contains(notices[len(notices)-1], "Exited /sketchpad mode.") {
		t.Fatalf("expected exit notice, got %v", notices)
	}
}

func TestSketchpadFanOutPrompts(t *testing.T) {
	// Focus-panel: identical brief, one peer per route, never rebalance.
	msg := buildSketchpadPrompt(3, false, fanOutFocusPanel, []string{"ws227", "ws224", "ws222"})
	for _, want := range []string{"FOCUS-PANEL", "ws227, ws224, ws222", "IDENTICAL brief", "never move a peer to a different route"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("focus-panel prompt missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "distinct angles") {
		t.Fatalf("focus-panel prompt must not split angles per peer:\n%s", msg)
	}

	// Council: full angle set to every route, dispatched angle-by-angle.
	msg = buildSketchpadPrompt(3, false, fanOutCouncil, []string{"ws227", "ws224"})
	for _, want := range []string{"COUNCIL", "ws227, ws224", "angle-by-angle", "Every route sees the full angle set"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("council prompt missing %q:\n%s", want, msg)
		}
	}

	// Varied (default): distinct angles on the main provider, no route list.
	msg = buildSketchpadPrompt(3, false, fanOutVaried, nil)
	if strings.Contains(msg, "FOCUS-PANEL") || strings.Contains(msg, "COUNCIL") || !strings.Contains(msg, "distinct angles") {
		t.Fatalf("varied prompt changed unexpectedly:\n%s", msg)
	}
}
