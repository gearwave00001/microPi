package codingagent

import (
	"regexp"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/tui"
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

var ansiStripRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func TestUpiModelsMenuTabsAndPicker(t *testing.T) {
	sm := NewSettingsManager(t.TempDir(), t.TempDir())
	if err := sm.SetDefaultModelAndProvider("anthropic", "claude-opus-4-6"); err != nil {
		t.Fatalf("SetDefaultModelAndProvider: %v", err)
	}
	if err := sm.SetModelRole("vision", "google/gemini-3.5-pro"); err != nil {
		t.Fatalf("SetModelRole vision: %v", err)
	}
	if err := sm.SetModelRole("compaction", "local/qwen3.8-flash-next"); err != nil {
		t.Fatalf("SetModelRole compaction: %v", err)
	}
	if err := sm.SetModelRole("btw", "anthropic/claude-haiku-4-5"); err != nil {
		t.Fatalf("SetModelRole btw: %v", err)
	}
	if err := sm.SetDefaultThinkingLevel("high"); err != nil {
		t.Fatalf("SetDefaultThinkingLevel: %v", err)
	}
	if err := sm.SetModelRoleThinkingLevel("compaction", "off"); err != nil {
		t.Fatalf("SetModelRoleThinkingLevel compaction: %v", err)
	}
	if err := sm.SetModelFallbacks([]string{"anthropic/claude-sonnet-4-6", "openai/gpt-5.4"}); err != nil {
		t.Fatalf("SetModelFallbacks: %v", err)
	}
	if err := sm.SetExtraPath("google/gemini-3.5-pro", "subagents", "roles", "architect", "model"); err != nil {
		t.Fatalf("SetExtraPath architect: %v", err)
	}
	if err := sm.SetExtraPath("anthropic/claude-sonnet-4-6", "subagents", "roles", "implementer", "model"); err != nil {
		t.Fatalf("SetExtraPath implementer: %v", err)
	}
	if err := sm.SetExtraPath("local/qwen3.8-flash-next", "subagents", "roles", "research", "model"); err != nil {
		t.Fatalf("SetExtraPath research: %v", err)
	}

	closed := false
	menu := NewUpiModelsMenu(nil, sm, func() int { return 24 }, func() { closed = true })

	renderPlain := func() string {
		var lines []string
		for _, line := range menu.Render(104) {
			lines = append(lines, ansiStripRe.ReplaceAllString(line, ""))
		}
		return strings.Join(lines, "\n")
	}

	// Tab 1: Core Roles
	tab1 := renderPlain()
	if !strings.Contains(tab1, "vision") || !strings.Contains(tab1, "google/gemini-3.5-pro") ||
		!strings.Contains(tab1, "compaction") || !strings.Contains(tab1, "local/qwen3.8-flash-next") ||
		!strings.Contains(tab1, "btw") || !strings.Contains(tab1, "[think:high]") || !strings.Contains(tab1, "[think:off]") {
		t.Fatalf("expected vision, compaction, btw & thinking badges in Tab 1:\n%s", tab1)
	}
	t.Logf("=== /model TAB 1: CORE ROLES ===\n%s", tab1)

	// Press 't' on default to cycle defaultThinkingLevel high -> xhigh (independent of modelThinkingLevels)
	menu.HandleInput("t")
	if got := sm.GetDefaultThinkingLevel(); got != "xhigh" {
		t.Fatalf("after pressing 't', default thinking level = %q, want xhigh", got)
	}

	// Tab 2: Fallbacks
	menu.HandleInput("2")
	tab2 := renderPlain()
	if !strings.Contains(tab2, "Chain: anthropic/claude-opus-4-6 -> anthropic/claude-sonnet-4-6 -> openai/gpt-5.4") {
		t.Fatalf("expected fallback chain summary in Tab 2:\n%s", tab2)
	}
	t.Logf("=== /models TAB 2: FALLBACKS ===\n%s", tab2)

	// Tab 3: Workflow Roles
	menu.HandleInput("3")
	tab3 := renderPlain()
	if !strings.Contains(tab3, "architect") || !strings.Contains(tab3, "implementer") {
		t.Fatalf("expected workflow roles in Tab 3:\n%s", tab3)
	}
	t.Logf("=== /models TAB 3: WORKFLOW ROLES ===\n%s", tab3)

	// Enter opens Stage 0 (provider picker); Enter on preselected provider opens Stage 1 (model picker);
	// Esc returns to Stage 0; second Esc exits picker; third Esc closes menu.
	menu.HandleInput("\r")
	if !menu.picking || menu.pickStage != 0 {
		t.Fatalf("expected picking=true pickStage=0 after Enter, got picking=%v stage=%d", menu.picking, menu.pickStage)
	}
	menu.HandleInput("\r")
	if !menu.picking || menu.pickStage != 1 {
		t.Fatalf("expected pickStage=1 (model list) after selecting provider, got picking=%v stage=%d", menu.picking, menu.pickStage)
	}
	menu.HandleInput("\x1b")
	if !menu.picking || menu.pickStage != 0 {
		t.Fatalf("expected Esc in stage 1 to return to provider list, got picking=%v stage=%d", menu.picking, menu.pickStage)
	}
	menu.HandleInput("\x1b")
	if menu.picking || closed {
		t.Fatalf("expected Esc in stage 0 to exit picker without closing menu")
	}
	// Narrow width render must not panic or overflow border
	narrowLines := menu.Render(36)
	if len(narrowLines) == 0 {
		t.Fatalf("expected non-empty narrow /model render")
	}

	// Stage 1 Enter with 0 filter matches must stay in picker
	menu.HandleInput("\r") // Stage 0
	menu.HandleInput("\r") // Stage 1
	menu.HandleInput("zzzznonexistent")
	menu.HandleInput("\r")
	if !menu.picking || menu.pickStage != 1 {
		t.Fatalf("Enter on empty Stage 1 filter should keep picker open, got picking=%v stage=%d", menu.picking, menu.pickStage)
	}
	menu.HandleInput("\x1b") // Back to Stage 0
	menu.HandleInput("\x1b") // Exit picker
	menu.HandleInput("\x1b") // Close menu
	if !closed {
		t.Fatalf("expected Esc to close /model menu")
	}
}

func TestUpiSettingsAndModelsMenusFollowActiveTheme(t *testing.T) {
	prev := tui.ActiveTheme()
	t.Cleanup(func() { tui.SetThemeInstance(prev) })

	sm := NewSettingsManager(t.TempDir(), t.TempDir())
	settingsMenu := NewUpiSettingsMenu(nil, sm, func() int { return 24 }, func() {})
	modelsMenu := NewUpiModelsMenu(nil, sm, func() int { return 24 }, func() {})

	renderMenus := func(name string) (settingsOut, modelsOut string) {
		th, err := tui.LoadBuiltinThemeWithMode(name, tui.TerminalColorModeTrueColor)
		if err != nil {
			t.Fatalf("LoadBuiltinThemeWithMode(%q): %v", name, err)
		}
		tui.SetThemeInstance(th)
		return strings.Join(settingsMenu.Render(100), "\n"), strings.Join(modelsMenu.Render(100), "\n")
	}

	upiSet, upiMod := renderMenus("upi-dark")
	darkSet, darkMod := renderMenus("dark")
	lightSet, lightMod := renderMenus("light")

	if !strings.Contains(upiSet, "212;169;83") {
		t.Fatalf("expected upi-dark /settings to render gold accent 212;169;83")
	}
	if strings.Contains(darkSet, "212;169;83") || strings.Contains(lightSet, "212;169;83") {
		t.Fatalf("expected dark/light /settings not to render hardcoded upi-dark gold")
	}
	if upiSet == darkSet || darkSet == lightSet {
		t.Fatal("expected UpiSettingsMenu ANSI output to change live across upi-dark, dark, and light themes")
	}
	if upiMod == darkMod || darkMod == lightMod {
		t.Fatal("expected UpiModelsMenu ANSI output to change across upi-dark, dark, and light themes")
	}
}

func TestUpiModelsMenuThinkingIsIndependentPerRole(t *testing.T) {
	sm := NewSettingsManager(t.TempDir(), t.TempDir())
	// Assign the exact same model to default, vision, compaction, fast tier, fallback #1, and research role.
	const sharedSpec = "radiance/deepseek-v4"
	if err := sm.SetDefaultModelAndProvider("radiance", "deepseek-v4"); err != nil {
		t.Fatal(err)
	}
	if err := sm.SetModelRole("vision", sharedSpec); err != nil {
		t.Fatal(err)
	}
	if err := sm.SetModelRole("compaction", sharedSpec); err != nil {
		t.Fatal(err)
	}
	if err := sm.SetExtraPath(sharedSpec, "subagents", "tiers", "fast"); err != nil {
		t.Fatal(err)
	}
	if err := sm.SetModelFallbacks([]string{sharedSpec}); err != nil {
		t.Fatal(err)
	}
	if err := sm.SetExtraPath(sharedSpec, "subagents", "roles", "research", "model"); err != nil {
		t.Fatal(err)
	}

	menu := NewUpiModelsMenu(nil, sm, func() int { return 24 }, func() {})
	find := func(id string) *upiModelRoleItem {
		t.Helper()
		it := menu.findByID(id)
		if it == nil {
			t.Fatalf("missing item %q", id)
		}
		return it
	}

	// Cycle compaction to "off" (1 press), vision to "low" (3 presses),
	// research to "high" (5 presses), fallback-1 to "medium" (4 presses), default to "max" (7 presses).
	menu.cycleThinkingForItem(find("role-compaction"))
	for range 3 {
		menu.cycleThinkingForItem(find("role-vision"))
	}
	for range 5 {
		menu.cycleThinkingForItem(find("wf-role-research"))
	}
	for range 4 {
		menu.cycleThinkingForItem(find("fallback-1"))
	}
	for range 7 {
		menu.cycleThinkingForItem(find("role-default"))
	}

	if got := find("role-compaction").GetThinking(); got != "off" {
		t.Fatalf("compaction thinking = %q, want off", got)
	}
	if got := find("role-vision").GetThinking(); got != "low" {
		t.Fatalf("vision thinking = %q, want low", got)
	}
	if got := find("wf-role-research").GetThinking(); got != "high" {
		t.Fatalf("research thinking = %q, want high", got)
	}
	if got := find("fallback-1").GetThinking(); got != "medium" {
		t.Fatalf("fallback-1 thinking = %q, want medium", got)
	}
	if got := find("role-default").GetThinking(); got != "max" {
		t.Fatalf("default thinking = %q, want max", got)
	}
	if got := find("tier-fast").GetThinking(); got != "" {
		t.Fatalf("tier-fast thinking = %q, want empty (unchanged)", got)
	}
	// None of these should have mutated modelThinkingLevels[sharedSpec].
	if got := sm.GetModelThinkingLevel("radiance", "deepseek-v4"); got != "" {
		t.Fatalf("modelThinkingLevels[%q] = %q, want empty (role thinking must not couple to model)", sharedSpec, got)
	}

	// Fallback compaction must shift per-slot thinking overrides alongside the models.
	if err := sm.SetModelFallbacks([]string{"radiance/m1", "radiance/m2"}); err != nil {
		t.Fatal(err)
	}
	if err := sm.SetModelRoleThinkingLevel("fallback:0", "low"); err != nil {
		t.Fatal(err)
	}
	if err := sm.SetModelRoleThinkingLevel("fallback:1", "high"); err != nil {
		t.Fatal(err)
	}
	if err := find("fallback-1").Reset(); err != nil {
		t.Fatalf("reset fallback-1: %v", err)
	}
	if got := find("fallback-1").Get(); got != "radiance/m2" {
		t.Fatalf("fallback-1 after reset = %q, want radiance/m2", got)
	}
	if got := find("fallback-1").GetThinking(); got != "high" {
		t.Fatalf("fallback-1 thinking after compaction = %q, want high", got)
	}
	if got := sm.GetModelRoleThinkingLevel("fallback:1"); got != "" {
		t.Fatalf("stale fallback:1 thinking = %q, want empty", got)
	}
}
