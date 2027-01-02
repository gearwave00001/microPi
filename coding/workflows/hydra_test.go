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

func TestParseHydraArgs(t *testing.T) {
	peers, topic, _, _ := parseHydraArgs("4 Compare solid state batteries")
	if peers != 4 || topic != "Compare solid state batteries" {
		t.Fatalf("parseHydraArgs(4 ...) = (%d, %q), want (4, Compare solid state batteries)", peers, topic)
	}
	peers, topic, _, _ = parseHydraArgs("4\tCompare solid state batteries")
	if peers != 4 || topic != "Compare solid state batteries" {
		t.Fatalf("parseHydraArgs(4\\t...) = (%d, %q), want (4, Compare solid state batteries)", peers, topic)
	}
	peers, topic, _, _ = parseHydraArgs("4\nCompare solid state batteries")
	if peers != 4 || topic != "Compare solid state batteries" {
		t.Fatalf("parseHydraArgs(4\\n...) = (%d, %q), want (4, Compare solid state batteries)", peers, topic)
	}
	peers, topic, _, _ = parseHydraArgs("  5\r\n  Multi-line\nresearch  ")
	if peers != 5 || topic != "Multi-line\nresearch" {
		t.Fatalf("parseHydraArgs(5\\r\\n...) = (%d, %q), want (5, Multi-line\\nresearch)", peers, topic)
	}
	peers, topic, _, _ = parseHydraArgs("4")
	if peers != 4 || topic != "" {
		t.Fatalf("parseHydraArgs(4) = (%d, %q), want (4, \"\")", peers, topic)
	}
	peers, topic, _, _ = parseHydraArgs("Compare Voyager 1 and Voyager 2")
	if peers != defaultHydraPeers || topic != "Compare Voyager 1 and Voyager 2" {
		t.Fatalf("parseHydraArgs(default) = (%d, %q), want (%d, Compare Voyager 1 and Voyager 2)", peers, topic, defaultHydraPeers)
	}
	peers, topic, _, _ = parseHydraArgs("99 out of range")
	if peers != defaultHydraPeers || topic != "99 out of range" {
		t.Fatalf("parseHydraArgs(99) = (%d, %q), want default peers", peers, topic)
	}
	peers, topic, _, _ = parseHydraArgs("1 too few")
	if peers != defaultHydraPeers || topic != "1 too few" {
		t.Fatalf("parseHydraArgs(1) = (%d, %q), want default peers", peers, topic)
	}
	peers, topic, _, _ = parseHydraArgs("-3 negative")
	if peers != defaultHydraPeers || topic != "-3 negative" {
		t.Fatalf("parseHydraArgs(-3) = (%d, %q), want default peers", peers, topic)
	}
	peers, topic, _, _ = parseHydraArgs("4294967300 vs 4294967301")
	if peers != defaultHydraPeers || topic != "4294967300 vs 4294967301" {
		t.Fatalf("parseHydraArgs(4294967300 vs 4294967301) = (%d, %q), want (%d, %q)", peers, topic, defaultHydraPeers, "4294967300 vs 4294967301")
	}

	if got := clampHydraPeersU32(0, minHydraPeers, maxHydraPeers, defaultHydraPeers); got != defaultHydraPeers {
		t.Fatalf("clampHydraPeersU32(0) = %d, want %d", got, defaultHydraPeers)
	}
	if got := clampHydraPeersU32(1, minHydraPeers, maxHydraPeers, defaultHydraPeers); got != defaultHydraPeers {
		t.Fatalf("clampHydraPeersU32(1) = %d, want %d", got, defaultHydraPeers)
	}
	if got := clampHydraPeersU32(5, minHydraPeers, maxHydraPeers, defaultHydraPeers); got != 5 {
		t.Fatalf("clampHydraPeersU32(5) = %d, want 5", got)
	}
	if got := clampHydraPeersU32(20, minHydraPeers, maxHydraPeers, defaultHydraPeers); got != maxHydraPeers {
		t.Fatalf("clampHydraPeersU32(20) = %d, want %d", got, maxHydraPeers)
	}
	if isValidHydraPeerCountU32(1, minHydraPeers, maxHydraPeers) || isValidHydraPeerCountU32(9, minHydraPeers, maxHydraPeers) {
		t.Fatalf("expected out-of-range peer counts to be invalid")
	}
	if !isValidHydraPeerCountU32(2, minHydraPeers, maxHydraPeers) || !isValidHydraPeerCountU32(8, minHydraPeers, maxHydraPeers) {
		t.Fatalf("expected boundary peer counts to be valid")
	}
}

func TestHydraControllerLifecycleAndPrompt(t *testing.T) {
	c := &Controller{subscribers: make(map[int]func(coding.WorkflowSnapshot))}
	if msg := c.hydraContextMessage(); msg != "" {
		t.Fatalf("expected empty hydraContextMessage when inactive, got %q", msg)
	}

	notified := 0
	c.Subscribe(func(coding.WorkflowSnapshot) { notified++ })

	if c.stopHydra() {
		t.Fatalf("expected stopHydra() == false when inactive")
	}
	if notified != 0 {
		t.Fatalf("expected no subscriber notification when stopping inactive hydra, got %d", notified)
	}

	c.startHydra("Nuclear fusion milestones 2026", 4, fanOutVaried)
	if c.activeMode != "hydra" || c.hydraPeers != 4 {
		t.Fatalf("unexpected hydra state: mode=%q peers=%d", c.activeMode, c.hydraPeers)
	}
	msg := c.hydraContextMessage()
	for _, want := range []string{"/hydra MULTI-AGENT RESEARCH ACTIVE — 4 PEERS", "Nuclear fusion milestones 2026", "web_search", "web_fetch", "send_message"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("hydra prompt missing %q:\n%s", want, msg)
		}
	}
	if !c.stopHydra() {
		t.Fatalf("expected stopHydra() == true when active")
	}
	if c.activeMode != "" || c.hydraTopic != "" || c.hydraPeers != 0 {
		t.Fatalf("expected hydra cleared after stop, got mode=%q topic=%q peers=%d", c.activeMode, c.hydraTopic, c.hydraPeers)
	}
	if msg := c.hydraContextMessage(); msg != "" {
		t.Fatalf("expected empty hydraContextMessage after stop, got %q", msg)
	}

	// Regression: peers > math.MaxUint32 must saturate to maxHydraPeers instead of wrapping to 0 -> defaultHydraPeers.
	c.startHydra("topic", 1<<32, fanOutVaried)
	if c.hydraPeers != maxHydraPeers {
		t.Fatalf("startHydra(topic, 1<<32) set peers=%d, want %d", c.hydraPeers, maxHydraPeers)
	}
	c.mu.Lock()
	c.hydraPeers = 1 << 32
	c.mu.Unlock()
	if msg := c.hydraContextMessage(); !strings.Contains(msg, "/hydra MULTI-AGENT RESEARCH ACTIVE — 8 PEERS") {
		t.Fatalf("hydraContextMessage with peers=1<<32 did not saturate to %d peers:\n%s", maxHydraPeers, msg)
	}
}

func TestHydraModeSwitchingAndUpdateSteps(t *testing.T) {
	pi := extensiontest.NewFake()
	pi.SetActiveTools([]string{"read", "update_steps"})
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := newController(sess, pi)
	defer ctrl.Dispose()

	// Starting /hydra clears stale autoresearchPlanning even when activeMode == "".
	ctrl.mu.Lock()
	ctrl.autoresearchPlanning = true
	ctrl.autoresearchPlanGoal = "stale benchmark"
	ctrl.mu.Unlock()

	ctrl.startHydra("Compare European battery pilots", 4, fanOutVaried)
	ctrl.mu.Lock()
	arPlanning := ctrl.autoresearchPlanning
	arGoal := ctrl.autoresearchPlanGoal
	ctrl.mu.Unlock()
	if arPlanning || arGoal != "" {
		t.Fatalf("expected autoresearchPlanning cleared on startHydra, got planning=%v goal=%q", arPlanning, arGoal)
	}
	// update_steps remains active during /hydra.
	if !slices.Contains(pi.GetActiveTools(), "update_steps") {
		t.Fatalf("update_steps should remain active during /hydra, got %v", pi.GetActiveTools())
	}

	// Switching hydra -> goal stops hydra and disables update_steps.
	ctrl.startGoal("Ship fix")
	snap := ctrl.Snapshot()
	if snap.ActiveMode != "goal" || snap.HydraTopic != "" || snap.HydraPeers != 0 {
		t.Fatalf("expected hydra cleared when switching to goal, got mode=%q topic=%q peers=%d", snap.ActiveMode, snap.HydraTopic, snap.HydraPeers)
	}
	if slices.Contains(pi.GetActiveTools(), "update_steps") {
		t.Fatalf("update_steps should be disabled during /goal, got %v", pi.GetActiveTools())
	}

	// Switching goal -> hydra restores update_steps.
	ctrl.startHydra("Follow-up research", 3, fanOutVaried)
	if !slices.Contains(pi.GetActiveTools(), "update_steps") {
		t.Fatalf("update_steps should be restored when switching from /goal to /hydra, got %v", pi.GetActiveTools())
	}
}

func TestHydraSnapshotStatusPillAndAction(t *testing.T) {
	c := &Controller{subscribers: make(map[int]func(coding.WorkflowSnapshot))}
	c.startHydra("Solid-state batteries", 5, fanOutVaried)

	snap := c.Snapshot()
	if snap.ActiveMode != "hydra" || snap.HydraTopic != "Solid-state batteries" || snap.HydraPeers != 5 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if pill := formatStatusPill(snap); pill != "hydra (5 peers)" {
		t.Fatalf("formatStatusPill(hydra 5 peers) = %q, want %q", pill, "hydra (5 peers)")
	}
	if pill := formatStatusPill(coding.WorkflowSnapshot{ActiveMode: "hydra"}); pill != "hydra" {
		t.Fatalf("formatStatusPill(hydra 0 peers) = %q, want %q", pill, "hydra")
	}

	stoppedSnap, err := c.Action(context.Background(), "hydra_stop", nil)
	if err != nil {
		t.Fatalf("Action(hydra_stop) returned error: %v", err)
	}
	if stoppedSnap.ActiveMode != "" || stoppedSnap.HydraTopic != "" || stoppedSnap.HydraPeers != 0 {
		t.Fatalf("expected cleared snapshot after hydra_stop, got %+v", stoppedSnap)
	}
}

func TestHydraStopCommandWhenInactive(t *testing.T) {
	pi := extensiontest.NewFake()
	registerHydraCommand(pi)
	ui := newFakeAskUI()
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, ui, nil)
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	ctrl.rememberUI(ui)

	ctx := sessionTestCtx(sess)
	var handler func(context.Context, string) error
	for _, call := range pi.RegisterCommandCalls {
		if call.Name == "hydra" {
			handler = call.Options.Handler
			break
		}
	}
	if handler == nil {
		t.Fatalf("hydra command not registered")
	}

	if err := handler(ctx, "stop"); err != nil {
		t.Fatalf("/hydra stop (inactive) returned error: %v", err)
	}
	ui.mu.Lock()
	notices := slices.Clone(ui.notices)
	ui.mu.Unlock()
	if len(notices) != 1 || notices[0] != "/hydra is not active." {
		t.Fatalf("expected inactive notice %q, got %v", "/hydra is not active.", notices)
	}

	ctrl.startHydra("Quantum error correction", 3, fanOutVaried)
	if err := handler(ctx, "stop"); err != nil {
		t.Fatalf("/hydra stop (active) returned error: %v", err)
	}
	ui.mu.Lock()
	notices = slices.Clone(ui.notices)
	ui.mu.Unlock()
	if len(notices) != 2 || notices[1] != "Exited /hydra research mode." {
		t.Fatalf("expected active stop notice %q, got %v", "Exited /hydra research mode.", notices)
	}
}
