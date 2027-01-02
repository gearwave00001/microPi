package workflows

import (
	"context"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
)

// µPi: guards the unified --council / --focus-panel fan-out shapes in
// /formal-design and /hydra (varied is the default; council and
// focus-panel are mutually exclusive and require configured routes).

func TestResolveFanOut(t *testing.T) {
	if shape, ok := resolveFanOut(false, false); !ok || shape != fanOutVaried {
		t.Fatalf("default: got (%v, %v), want (varied, true)", shape, ok)
	}
	if shape, ok := resolveFanOut(true, false); !ok || shape != fanOutCouncil {
		t.Fatalf("council: got (%v, %v), want (council, true)", shape, ok)
	}
	if shape, ok := resolveFanOut(false, true); !ok || shape != fanOutFocusPanel {
		t.Fatalf("focus-panel: got (%v, %v), want (focus-panel, true)", shape, ok)
	}
	if _, ok := resolveFanOut(true, true); ok {
		t.Fatal("expected --council --focus-panel to be rejected")
	}
}

func TestFormalDesignFanOutPrompts(t *testing.T) {
	routes := []string{"ws227", "ws224", "ws222"}

	msg := buildFormalDesignPrompt(3, fanOutFocusPanel, routes)
	for _, want := range []string{"FOCUS-PANEL", "ws227, ws224, ws222", "IDENTICAL grounding brief", "never move a peer to a different route"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("focus-panel prompt missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "distinct angles") {
		t.Fatalf("focus-panel prompt must not split angles per peer:\n%s", msg)
	}

	msg = buildFormalDesignPrompt(3, fanOutCouncil, routes)
	for _, want := range []string{"COUNCIL", "ws227, ws224, ws222", "angle-by-angle", "Every route sees the full angle set"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("council prompt missing %q:\n%s", want, msg)
		}
	}

	msg = buildFormalDesignPrompt(3, fanOutVaried, nil)
	if strings.Contains(msg, "FOCUS-PANEL") || strings.Contains(msg, "COUNCIL") || !strings.Contains(msg, "distinct angles") {
		t.Fatalf("varied prompt changed unexpectedly:\n%s", msg)
	}
}

func TestParseFormalDesignArgsFanOut(t *testing.T) {
	task, peers, shape, ok := parseFormalDesignArgs("--council --peers 2 design auth", 3)
	if !ok || task != "design auth" || peers != 2 || shape != fanOutCouncil {
		t.Fatalf("got (%q, %d, %v, %v), want (design auth, 2, council, true)", task, peers, shape, ok)
	}
	_, _, shape, ok = parseFormalDesignArgs("--focus-panel design auth", 3)
	if !ok || shape != fanOutFocusPanel {
		t.Fatalf("focus-panel: got (%v, %v), want (focus-panel, true)", shape, ok)
	}
	if _, _, _, ok = parseFormalDesignArgs("--council --focus-panel design auth", 3); ok {
		t.Fatal("expected --council --focus-panel to be rejected")
	}
}

func TestHydraFanOutPrompts(t *testing.T) {
	routes := []string{"ws227", "ws224"}

	msg := hydraCoordinatorPrompt("Compare batteries", 3, fanOutFocusPanel, routes)
	for _, want := range []string{"FOCUS-PANEL", "ws227, ws224", "IDENTICAL question", "never move a peer to a different route"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("focus-panel prompt missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "distinct, non-overlapping") {
		t.Fatalf("focus-panel prompt must not split angles per peer:\n%s", msg)
	}

	msg = hydraCoordinatorPrompt("Compare batteries", 3, fanOutCouncil, routes)
	for _, want := range []string{"COUNCIL", "ws227, ws224", "angle-by-angle", "Every route sees the full angle set"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("council prompt missing %q:\n%s", want, msg)
		}
	}

	msg = hydraCoordinatorPrompt("Compare batteries", 3, fanOutVaried, nil)
	if strings.Contains(msg, "FOCUS-PANEL") || strings.Contains(msg, "COUNCIL") || !strings.Contains(msg, "distinct, non-overlapping") {
		t.Fatalf("varied prompt changed unexpectedly:\n%s", msg)
	}
}

func TestParseHydraArgsFanOut(t *testing.T) {
	peers, topic, shape, ok := parseHydraArgs("--council 3 Compare batteries")
	if !ok || peers != 3 || topic != "Compare batteries" || shape != fanOutCouncil {
		t.Fatalf("got (%d, %q, %v, %v), want (3, Compare batteries, council, true)", peers, topic, shape, ok)
	}
	peers, topic, shape, ok = parseHydraArgs("3 --focus-panel Compare batteries")
	if !ok || peers != 3 || topic != "Compare batteries" || shape != fanOutFocusPanel {
		t.Fatalf("got (%d, %q, %v, %v), want (3, Compare batteries, focus-panel, true)", peers, topic, shape, ok)
	}
	if _, _, _, ok = parseHydraArgs("--council --focus-panel Compare batteries"); ok {
		t.Fatal("expected --council --focus-panel to be rejected")
	}
}

// µPi: guards the handler-level refusal for --council / --focus-panel
// when workflows.hydra.peerRoutes is unconfigured: the mode must not
// start and the user must be told why.
func TestFanOutRequiresPeerRoutes(t *testing.T) {
	pi := extensiontest.NewFake()
	registerSketchpadCommand(pi)
	registerFormalDesignCommand(pi)
	registerHydraCommand(pi)
	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	handlerFor := func(name string) func(context.Context, string) error {
		for _, call := range pi.RegisterCommandCalls {
			if call.Name == name {
				return call.Options.Handler
			}
		}
		t.Fatalf("command %q not registered", name)
		return nil
	}
	lastNotice := func() string {
		ui.mu.Lock()
		defer ui.mu.Unlock()
		if len(ui.notices) == 0 {
			return ""
		}
		return ui.notices[len(ui.notices)-1]
	}

	for _, name := range []string{"sketchpad", "formal-design", "hydra"} {
		for _, args := range []string{"--council design topic", "--focus-panel design topic"} {
			if err := handlerFor(name)(sessionTestCtx(sess), args); err != nil {
				t.Fatalf("/%s %q returned error: %v", name, args, err)
			}
			if snap := ctrl.Snapshot(); snap.ActiveMode != "" {
				t.Fatalf("/%s %q started mode %q without peerRoutes configured", name, args, snap.ActiveMode)
			}
			if notice := lastNotice(); !strings.Contains(notice, "requires workflows.hydra.peerRoutes") {
				t.Fatalf("/%s %q notice = %q, want peerRoutes warning", name, args, notice)
			}
		}
	}
}

// With peerRoutes configured, --council starts the mode and stores the shape.
func TestFanOutCouncilStartsWithPeerRoutes(t *testing.T) {
	pi := extensiontest.NewFake()
	registerSketchpadCommand(pi)
	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, map[string]any{"workflows": map[string]any{"hydra": map[string]any{"peerRoutes": []any{"ws227"}}}})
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
	if err := handler(sessionTestCtx(sess), "--council design cache layer"); err != nil {
		t.Fatalf("/sketchpad --council returned error: %v", err)
	}
	if snap := ctrl.Snapshot(); snap.ActiveMode != "sketchpad" {
		t.Fatalf("ActiveMode = %q, want sketchpad", snap.ActiveMode)
	}
	ctrl.mu.Lock()
	shape := ctrl.sketchpadFanOut
	ctrl.mu.Unlock()
	if shape != fanOutCouncil {
		t.Fatalf("sketchpadFanOut = %v, want council", shape)
	}
}
