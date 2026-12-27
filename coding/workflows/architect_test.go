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

func TestParseArchitectArgs(t *testing.T) {
	task, peers, fast := parseArchitectArgs("--peers 5 design plugin system", 3)
	if task != "design plugin system" || peers != 5 || fast {
		t.Fatalf("got (%q, %d, %v), want (%q, 5, false)", task, peers, fast, "design plugin system")
	}

	task, peers, fast = parseArchitectArgs("--fast --peers=99 build sync engine", 3)
	if task != "build sync engine" || peers != maxHydraPeers || !fast {
		t.Fatalf("got (%q, %d, %v), want (%q, %d, true)", task, peers, fast, "build sync engine", maxHydraPeers)
	}

	task, peers, fast = parseArchitectArgs("refactor auth layer", 3)
	if task != "refactor auth layer" || peers != 3 || fast {
		t.Fatalf("got (%q, %d, %v), want (%q, 3, false)", task, peers, fast, "refactor auth layer")
	}
}

func TestArchitectModeReadOnlyGuardPromptAndLifecycle(t *testing.T) {
	pi := extensiontest.NewFake()
	registerArchitectCommand(pi)
	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	var handler func(context.Context, string) error
	for _, call := range pi.RegisterCommandCalls {
		if call.Name == "architect" {
			handler = call.Options.Handler
			break
		}
	}
	if handler == nil {
		t.Fatal("architect command not registered")
	}

	if err := handler(sessionTestCtx(sess), "--peers 4 design cache layer"); err != nil {
		t.Fatalf("/architect returned error: %v", err)
	}

	if snap := ctrl.Snapshot(); snap.ActiveMode != "architect" {
		t.Fatalf("ActiveMode = %q, want architect", snap.ActiveMode)
	}

	// Verify 3-phase prompt includes Hydra peers, Grill-Me ask_question, and Lean Plan plan_update.
	msg := ctrl.architectContextMessage()
	for _, want := range []string{
		"Phase 1 — Parallel Read-Only Discovery (Hydra)",
		"launch 4 parallel read-only peers",
		"Phase 2 — Structured Design Interview (Grill-Me)",
		"ask_question",
		"Phase 3 — Lean Executable Plan",
		"plan_update",
		"design cache layer",
	} {
		if !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
			t.Fatalf("architectContextMessage missing %q:\n%s", want, msg)
		}
	}

	// Verify strict read-only guard blocks writes and allows read-only exploration.
	if blocked, _ := ctrl.checkPlanToolCall("edit", map[string]any{"path": "a.go"}); !blocked {
		t.Fatal("expected edit to be blocked in /architect mode")
	}
	if blocked, _ := ctrl.checkPlanToolCall("write", map[string]any{"path": "a.go"}); !blocked {
		t.Fatal("expected write to be blocked in /architect mode")
	}
	if blocked, reason := ctrl.checkPlanToolCall("read", map[string]any{"path": "a.go"}); blocked {
		t.Fatalf("expected read to be allowed in /architect mode, got: %s", reason)
	}
	if blocked, reason := ctrl.checkPlanToolCall("plan_update", map[string]any{"title": "Cache"}); blocked {
		t.Fatalf("expected plan_update to be allowed in /architect mode, got: %s", reason)
	}

	// Status pill shows architect (read-only).
	pill := formatStatusPill(coding.WorkflowSnapshot{
		ActiveMode: "architect",
		Plan:       &coding.PlanSnapshot{Active: true},
	})
	if pill != "architect (read-only)" {
		t.Fatalf("formatStatusPill = %q, want %q", pill, "architect (read-only)")
	}

	// Exit clears mode cleanly.
	if err := handler(sessionTestCtx(sess), "stop"); err != nil {
		t.Fatalf("/architect stop returned error: %v", err)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "" {
		t.Fatalf("ActiveMode after stop = %q, want empty", snap.ActiveMode)
	}
	ui.mu.Lock()
	notices := slices.Clone(ui.notices)
	ui.mu.Unlock()
	if len(notices) == 0 || !strings.Contains(notices[len(notices)-1], "Exited /architect mode.") {
		t.Fatalf("expected exit notice, got %v", notices)
	}
}

func TestArchitectPeerRoutesFanOutPrompt(t *testing.T) {
	msg := buildArchitectReadOnlyPrompt(3, false, []string{"ws227", "ws224", "ws222"})
	for _, want := range []string{"FAN-OUT", "ws227, ws224, ws222", "IDENTICAL brief", "never move a peer to a different route"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("fan-out prompt missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "distinct angles") {
		t.Fatalf("fan-out prompt must not split angles per peer:\n%s", msg)
	}
	msg = buildArchitectReadOnlyPrompt(3, false, nil)
	if strings.Contains(msg, "FAN-OUT") || !strings.Contains(msg, "distinct angles") {
		t.Fatalf("peer-count prompt changed unexpectedly:\n%s", msg)
	}
}
