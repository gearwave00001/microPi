package codingagent

import (
	"strings"
	"testing"
)

func TestKeybindingsManager_SetActionKeysRoundTripAndValidation(t *testing.T) {
	agentDir := t.TempDir()
	km := NewKeybindingsManager(agentDir)

	if got := km.GetActionKeysString("app.activity.toggle"); got != "alt+a" {
		t.Fatalf("default app.activity.toggle = %q, want alt+a", got)
	}
	if got := km.GetActionKeysString("app.jobs.hub"); got != "alt+j" {
		t.Fatalf("default app.jobs.hub = %q, want alt+j", got)
	}

	// Rebind alt+a -> ctrl+k and alt+j -> f2, f3
	if err := km.SetActionKeys("app.activity.toggle", "ctrl+k"); err != nil {
		t.Fatalf("SetActionKeys(app.activity.toggle, ctrl+k): %v", err)
	}
	if err := km.SetActionKeys("app.jobs.hub", "f2, f3"); err != nil {
		t.Fatalf("SetActionKeys(app.jobs.hub, f2, f3): %v", err)
	}
	if got := km.GetActionKeysString("app.activity.toggle"); got != "ctrl+k" {
		t.Fatalf("after rebind app.activity.toggle = %q, want ctrl+k", got)
	}
	if got := km.GetActionKeysString("app.jobs.hub"); got != "f2, f3" {
		t.Fatalf("after rebind app.jobs.hub = %q, want 'f2, f3'", got)
	}

	// Invalid key must fail without corrupting existing bindings
	if err := km.SetActionKeys("app.activity.toggle", "not-a-real-key"); err == nil {
		t.Fatalf("expected error for invalid key")
	}
	if got := km.GetActionKeysString("app.activity.toggle"); got != "ctrl+k" {
		t.Fatalf("binding changed after invalid key: %q", got)
	}

	// Reload from disk into a fresh KeybindingsManager
	km2 := NewKeybindingsManager(agentDir)
	if got := km2.GetActionKeysString("app.activity.toggle"); got != "ctrl+k" {
		t.Fatalf("reloaded app.activity.toggle = %q, want ctrl+k", got)
	}
	if got := km2.GetActionKeysString("app.jobs.hub"); got != "f2, f3" {
		t.Fatalf("reloaded app.jobs.hub = %q, want 'f2, f3'", got)
	}

	// Disable with "none" and reset with "default"
	if err := km2.SetActionKeys("app.activity.toggle", "none"); err != nil {
		t.Fatalf("SetActionKeys(none): %v", err)
	}
	if got := km2.GetActionKeysString("app.activity.toggle"); got != "none" {
		t.Fatalf("disabled binding = %q, want none", got)
	}
	if err := km2.SetActionKeys("app.activity.toggle", "default"); err != nil {
		t.Fatalf("SetActionKeys(default): %v", err)
	}
	if got := km2.GetActionKeysString("app.activity.toggle"); got != "alt+a" {
		t.Fatalf("reset binding = %q, want alt+a", got)
	}
}

func TestUpiSettingsInputTabShowsKeybindings(t *testing.T) {
	sm := NewSettingsManager(t.TempDir(), t.TempDir())
	menu := NewUpiSettingsMenu(nil, sm, func() int { return 30 }, func() {})
	menu.HandleInput("6")
	var lines []string
	for _, line := range menu.Render(104) {
		lines = append(lines, ansiStripRe.ReplaceAllString(line, ""))
	}
	rendered := strings.Join(lines, "\n")
	if !strings.Contains(rendered, "Keybind: Activity drawer") || !strings.Contains(rendered, "Keybind: Fullscreen Hub") {
		t.Fatalf("expected keybind items in Tab 6 (Input):\n%s", rendered)
	}
}
