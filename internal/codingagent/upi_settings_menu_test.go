package codingagent

import (
	"strings"
	"testing"
)

func TestUpiSettingsExtraPathRoundTripAndDelete(t *testing.T) {
	sm := NewSettingsManager(t.TempDir(), t.TempDir())

	// Defaults when unset
	if !sm.GetLiveActivityExpanded() {
		t.Fatalf("expected GetLiveActivityExpanded default true")
	}
	if got := sm.GetHubDefaultView(); got != "grid" {
		t.Fatalf("expected GetHubDefaultView default grid, got %q", got)
	}
	if got := sm.GetDefaultMaxTokens(); got != 0 {
		t.Fatalf("expected GetDefaultMaxTokens default 0, got %d", got)
	}

	// Set nested values and verify round-trip
	if err := sm.SetExtraPath(12, "subagents", "maxConcurrent"); err != nil {
		t.Fatalf("SetExtraPath subagents.maxConcurrent error: %v", err)
	}
	if err := sm.SetExtraPath(5, "workflows", "hydra", "defaultPeers"); err != nil {
		t.Fatalf("SetExtraPath workflows.hydra.defaultPeers error: %v", err)
	}
	if err := sm.SetExtraPath("list", "upi", "hubDefaultView"); err != nil {
		t.Fatalf("SetExtraPath upi.hubDefaultView error: %v", err)
	}
	if err := sm.SetExtraPath(false, "upi", "liveActivityExpanded"); err != nil {
		t.Fatalf("SetExtraPath upi.liveActivityExpanded error: %v", err)
	}

	if got := sm.GetExtraInt(8, "subagents", "maxConcurrent"); got != 12 {
		t.Fatalf("subagents.maxConcurrent = %d, want 12", got)
	}
	if got := sm.GetExtraInt(3, "workflows", "hydra", "defaultPeers"); got != 5 {
		t.Fatalf("workflows.hydra.defaultPeers = %d, want 5", got)
	}
	if got := sm.GetHubDefaultView(); got != "list" {
		t.Fatalf("GetHubDefaultView = %q, want list", got)
	}
	if sm.GetLiveActivityExpanded() {
		t.Fatalf("GetLiveActivityExpanded = true, want false")
	}

	// Reset (delete) leaf key reverts to default while preserving sibling keys
	if err := sm.SetExtraPath(nil, "upi", "hubDefaultView"); err != nil {
		t.Fatalf("SetExtraPath delete error: %v", err)
	}
	if got := sm.GetHubDefaultView(); got != "grid" {
		t.Fatalf("expected GetHubDefaultView reverted to grid, got %q", got)
	}
	if sm.GetLiveActivityExpanded() {
		t.Fatalf("sibling key upi.liveActivityExpanded should remain false")
	}
}

func TestUpiSettingsMenuNavigationSearchEditAndReset(t *testing.T) {
	sm := NewSettingsManager(t.TempDir(), t.TempDir())
	closed := false
	menu := NewUpiSettingsMenu(nil, sm, func() int { return 24 }, func() { closed = true })

	// Render at normal and narrow widths without panic
	lines := menu.Render(100)
	if len(lines) == 0 || !strings.Contains(lines[0], "µPi Settings") {
		t.Fatalf("unexpected header render: %v", lines)
	}
	narrow := menu.Render(32)
	if len(narrow) == 0 {
		t.Fatalf("expected non-empty narrow render")
	}

	// Switch tabs with right/left arrows
	menu.HandleInput("l")
	if menu.activeCat != 1 {
		t.Fatalf("expected activeCat=1 (Models) after right arrow, got %d", menu.activeCat)
	}
	menu.HandleInput("l")
	if menu.activeCat != 2 {
		t.Fatalf("expected activeCat=2 (Subagents) after second right arrow, got %d", menu.activeCat)
	}

	// Press Enter to enter value-adjust mode, press right arrow to step 8 -> 10, press Enter to save
	menu.HandleInput("\r")
	if !menu.adjustMode {
		t.Fatalf("expected adjustMode=true after pressing Enter on choice setting")
	}
	menu.HandleInput("l")
	menu.HandleInput("\r")
	if menu.adjustMode {
		t.Fatalf("expected adjustMode=false after confirming with Enter")
	}
	if got := sm.GetExtraInt(8, "subagents", "maxConcurrent"); got != 10 {
		t.Fatalf("expected subagents.maxConcurrent=10 after adjust+Enter, got %d", got)
	}

	// Press Enter -> right arrow -> Esc cancels without saving
	menu.HandleInput("\r")
	menu.HandleInput("l")
	menu.HandleInput("\x1b")
	if got := sm.GetExtraInt(8, "subagents", "maxConcurrent"); got != 10 {
		t.Fatalf("expected Esc in adjust mode to cancel without changing value, got %d", got)
	}

	// Reset via 'r' -> reverts to default 8
	menu.HandleInput("r")
	if got := sm.GetExtraInt(8, "subagents", "maxConcurrent"); got != 8 {
		t.Fatalf("expected subagents.maxConcurrent reset to 8, got %d", got)
	}

	// Cross-category search via '/'
	menu.HandleInput("/")
	menu.HandleInput("hydra")
	menu.HandleInput("\r")
	filtered := menu.filteredItems()
	if len(filtered) == 0 {
		t.Fatalf("expected search for 'hydra' to match /hydra default peers")
	}

	// First Esc clears search, second Esc closes menu
	menu.HandleInput("\x1b")
	if closed || menu.searchQuery != "" {
		t.Fatalf("first Esc should clear search without closing (closed=%v query=%q)", closed, menu.searchQuery)
	}
	menu.HandleInput("\x1b")
	if !closed {
		t.Fatalf("second Esc should close menu")
	}
}
