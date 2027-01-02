package codingagent

import (
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/piglogin"
	"github.com/MichaelKinsy/PiG/internal/coding/pigversion"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

func TestUpiDarkThemeLoadsAndRendersAccentBarCodeBlock(t *testing.T) {
	prev := tui.ActiveTheme()
	t.Cleanup(func() { tui.SetThemeInstance(prev) })

	th, err := tui.LoadBuiltinThemeWithMode("upi-dark", tui.TerminalColorModeTrueColor)
	if err != nil {
		t.Fatalf("LoadBuiltinThemeWithMode(upi-dark): %v", err)
	}
	if th.Name != "upi-dark" {
		t.Fatalf("theme name = %q, want upi-dark", th.Name)
	}
	tui.SetThemeInstance(th)

	md := tui.NewMarkdown("```go\nfunc main() {}\n```")
	lines := md.Render(80)
	joined := strings.Join(lines, "\n")
	plain := stripANSITest(joined)
	if !strings.Contains(plain, "▎ go") {
		t.Fatalf("expected frameless accent-bar header '▎ go', got:\n%s", plain)
	}
	if strings.Contains(plain, "```") {
		t.Fatalf("expected no raw backtick fences in upi-dark codeblock, got:\n%s", plain)
	}
	// Verify cool charcoal-slate #25282D (37;40;45) background escape sequence is present.
	if !strings.Contains(joined, "48;2;37;40;45") {
		t.Fatalf("expected #25282D background in upi-dark codeblock, got raw:\n%q", joined)
	}
}

func TestUpiStartupHeaderUsesMicroPiBrandingAndGoldLogo(t *testing.T) {
	head := piglogin.MicroPiHeadLines(tui.TerminalColorModeTrueColor)
	if len(head) != piglogin.HeadRows {
		t.Fatalf("MicroPiHeadLines rows = %d, want %d", len(head), piglogin.HeadRows)
	}
	m := &InteractiveMode{
		opts:      InteractiveModeOptions{LoginVisible: true, MicroPiUI: true},
		extHeader: newSpecialLinesComponent(nil),
		tuiInst:   tui.NewWithOutput(io.Discard, 100, 45),
	}
	m.restoreBuiltInHeader()
	lines := m.extHeader.Render(100)
	plain := stripANSITest(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "µPi v"+pigversion.MicroPiVersion) {
		t.Fatalf("expected µPi version in startup header, got:\n%s", plain)
	}
	if !strings.Contains(plain, "µPi can explain its own features") || !strings.Contains(plain, "extend µPi.") {
		t.Fatalf("expected µPi onboarding text, got:\n%s", plain)
	}
	if strings.Contains(plain, "PiG can explain") {
		t.Fatalf("unexpected PiG onboarding text in MicroPiUI header:\n%s", plain)
	}
}

func TestUpiDeckTopBarAndCollapsibleLiveHUD(t *testing.T) {
	mgr := jobs.NewManager()
	m := &InteractiveMode{
		opts:       InteractiveModeOptions{MicroPiUI: true, BackgroundJobs: mgr},
		statusLine: NewFooterComponent(nil, "default", nil),
		tuiInst:    tui.NewWithOutput(io.Discard, 120, 40),
	}
	m.statusLine.SetCwd("/root/microPi")

	if topBar := m.upiDeckTopBarComponent(); topBar != nil {
		t.Fatal("expected nil UpiDeckTopBar (topbar removed)")
	}

	hud := m.upiLiveHUDComponent().(*UpiLiveHUD)
	if !hud.IsExpanded() {
		t.Fatal("expected Live Activity drawer to be expanded by default")
	}
	expanded := hud.Render(120)
	if len(expanded) < 3 {
		t.Fatalf("expanded drawer lines = %d, want >= 3", len(expanded))
	}
	for i, line := range expanded {
		if w := widthx.VisibleWidth(line); w > 120 {
			t.Fatalf("expanded drawer line %d width = %d exceeds 120", i, w)
		}
	}

	bar := m.upiPowerlineBarComponent()
	if bar == nil {
		t.Fatal("expected non-nil UpiPowerlineBar")
	}
	barLines := bar.Render(120)
	if len(barLines) != 1 {
		t.Fatalf("O2 powerline bar lines = %d, want 1", len(barLines))
	}
	if w := widthx.VisibleWidth(barLines[0]); w > 120 {
		t.Fatalf("O2 powerline bar width = %d exceeds 120", w)
	}
	barPlain := stripANSITest(barLines[0])
	for _, want := range []string{"µPi", "microPi", "alt+a", "Ctx"} {
		if !strings.Contains(barPlain, want) {
			t.Fatalf("O2 powerline bar missing %q in %q", want, barPlain)
		}
	}

	// Toggle via Alt+A shortcut -> collapses to 0 lines above composer
	if !m.handleUpiDeckKey("\x1ba") {
		t.Fatal("expected Alt+A to be handled by handleUpiDeckKey")
	}
	if hud.IsExpanded() {
		t.Fatal("expected HUD to be collapsed after Alt+A")
	}
	if collapsed := hud.Render(120); len(collapsed) != 0 {
		t.Fatalf("collapsed O2 HUD should render 0 lines, got %d", len(collapsed))
	}

	// Re-open via Alt+A, then click header row (Y==0) -> collapses back
	if !m.handleUpiDeckKey("\x1ba") || !hud.IsExpanded() {
		t.Fatal("expected second Alt+A to re-expand HUD")
	}
	res := hud.HandleMouse(tui.TuiMouseEvent{Type: tui.MouseClick, X: 5, Y: 0})
	if res == nil || !res.Handled {
		t.Fatal("expected mouse click on HUD header to be handled")
	}
	if hud.IsExpanded() {
		t.Fatal("expected HUD to collapse after clicking header")
	}
}

func TestJobHubHydraGridAndMessageBoard(t *testing.T) {
	mgr := jobs.NewManager()
	_ = mgr.Add(jobs.JobSpec{
		IDPrefix: "sub", Kind: jobs.KindSubagent, Role: "Architect", Command: "Design API",
		Output:         func() string { return "[assistant] Drafted token bucket interface.\n" },
		Deliver: func(jobs.HubMessage) error { return nil },
	}, time.Time{})
	_ = mgr.Add(jobs.JobSpec{
		IDPrefix: "sub", Kind: jobs.KindSubagent, Role: "Coder", Command: "Implement API",
		Output:         func() string { return "[assistant] Waiting for Architect spec.\n" },
		Deliver: func(jobs.HubMessage) error { return nil },
	}, time.Time{})
	if _, err := mgr.SendMessage("sub1", "sub2", "Token bucket design is ready for review."); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	hub := NewJobHubComponent(mgr, JobHubOptions{Rows: func() int { return 26 }, AutoGrid: true})
	defer hub.Dispose()
	if !hub.showGrid {
		t.Fatal("expected Grid view to auto-enable with 2 active subagents")
	}

	lines := hub.Render(140)
	if len(lines) != 26 {
		t.Fatalf("grid lines = %d, want 26", len(lines))
	}
	for i, ln := range lines {
		if w := widthx.VisibleWidth(ln); w > 140 {
			t.Fatalf("grid line %d width = %d exceeds 140", i, w)
		}
	}
	plain := stripANSITest(strings.Join(lines, "\n"))
	for _, want := range []string{"Hub · Grid", "Architect", "Coder", "Message Board", "Token bucket design"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("grid render missing %q:\n%s", want, plain)
		}
	}

	// Press 'g' to toggle back to list view
	hub.HandleInput("g")
	if hub.showGrid {
		t.Fatal("expected 'g' to toggle Grid view off")
	}
}

func TestUpiContextGaugeNaNSafetyAndHelper(t *testing.T) {
	// Pure helper bounds
	if got := contextGaugeFilledU64(0, 8); got != 0 {
		t.Fatalf("contextGaugeFilledU64(0, 8) = %d, want 0", got)
	}
	if got := contextGaugeFilledU64(1, 8); got != 1 {
		t.Fatalf("contextGaugeFilledU64(1, 8) = %d, want 1", got)
	}
	if got := contextGaugeFilledU64(1000, 8); got != 8 {
		t.Fatalf("contextGaugeFilledU64(1000, 8) = %d, want 8", got)
	}
	if got := contextGaugeFilledU64(5000, 2); got != 4 {
		t.Fatalf("contextGaugeFilledU64(5000, 2) = %d, want 4 (clamped min barWidth=4)", got)
	}

	// NaN, -Inf, +Inf, negative, >100 must never panic and must produce exact 8-cell gauges
	for _, tc := range []struct {
		name      string
		pct       float64
		wantFill  int
		wantEmpty int
	}{
		{"NaN", math.NaN(), 0, 8},
		{"NegInf", math.Inf(-1), 0, 8},
		{"Neg", -25.0, 0, 8},
		{"Zero", 0.0, 0, 8},
		{"TinyPositive", 0.01, 1, 7},
		{"PosInf", math.Inf(1), 8, 0},
		{"Over100", 250.0, 8, 0},
	} {
		out := stripANSITest(renderContextGauge(tc.pct, 8, tui.TerminalColorModeTrueColor))
		if gotFill := strings.Count(out, "━"); gotFill != tc.wantFill {
			t.Fatalf("%s: filled cells = %d, want %d (out=%q)", tc.name, gotFill, tc.wantFill, out)
		}
		if gotEmpty := strings.Count(out, "─"); gotEmpty != tc.wantEmpty {
			t.Fatalf("%s: empty cells = %d, want %d (out=%q)", tc.name, gotEmpty, tc.wantEmpty, out)
		}
	}
}

func TestUpiLiveHUDNarrowWidthBorders(t *testing.T) {
	mgr := jobs.NewManager()
	_ = mgr.Add(jobs.JobSpec{
		IDPrefix: "sub", Kind: jobs.KindSubagent, Role: "Architect-Long-Role-Name", Command: "Design a comprehensive distributed consensus protocol",
		Deliver: func(jobs.HubMessage) error { return nil },
	}, time.Time{})
	_ = mgr.Add(jobs.JobSpec{
		IDPrefix: "sub", Kind: jobs.KindSubagent, Role: "Coder", Command: "Implement Raft state machine",
		Deliver: func(jobs.HubMessage) error { return nil },
	}, time.Time{})
	_, _ = mgr.SendMessage("sub1", "sub2", "Here is a very long inter-agent message body that must truncate cleanly before the right border")

	m := &InteractiveMode{
		opts:       InteractiveModeOptions{MicroPiUI: true, BackgroundJobs: mgr},
		statusLine: NewFooterComponent(nil, "default", nil),
		tuiInst:    tui.NewWithOutput(io.Discard, 50, 30),
	}
	hud := m.upiLiveHUDComponent().(*UpiLiveHUD)

	// width < 4 returns nil gracefully
	for _, w := range []int{-1, 0, 1, 3} {
		if lines := hud.Render(w); lines != nil {
			t.Fatalf("width %d: expected nil lines, got %d", w, len(lines))
		}
	}

	// Narrow widths 30 and 50 must preserve all left & right borders and never exceed width
	for _, w := range []int{30, 50} {
		lines := hud.Render(w)
		if len(lines) < 5 {
			t.Fatalf("width %d: expected >= 5 lines (top, jobs, msg divider, msg, bottom), got %d", w, len(lines))
		}
		for i, ln := range lines {
			if vis := widthx.VisibleWidth(ln); vis > w {
				t.Fatalf("width %d line %d: visible width %d exceeds %d: %q", w, i, vis, w, stripANSITest(ln))
			}
			plain := stripANSITest(ln)
			switch i {
			case 0:
				if !strings.HasPrefix(plain, "╭─") || !strings.HasSuffix(plain, "─╮") {
					t.Fatalf("width %d top border mangled: %q", w, plain)
				}
			case len(lines) - 1:
				if !strings.HasPrefix(plain, "╰─") || !strings.HasSuffix(plain, "─╯") {
					t.Fatalf("width %d bottom border mangled: %q", w, plain)
				}
			default:
				isDiv := strings.HasPrefix(plain, "├─ ") && strings.HasSuffix(plain, "┤")
				isRow := strings.HasPrefix(plain, "│ ") && strings.HasSuffix(plain, " │")
				if !isDiv && !isRow {
					t.Fatalf("width %d middle line %d border mangled: %q", w, i, plain)
				}
			}
		}
	}
}

func TestUpiNestedModalAbortStack(t *testing.T) {
	m := &InteractiveMode{
		opts:     InteractiveModeOptions{MicroPiUI: true},
		uiTaskCh: make(chan func(), 4),
		tuiInst:  tui.NewWithOutput(io.Discard, 80, 24),
	}

	// Push outer and inner modal scopes
	endOuter := m.beginUpiModalScope()
	outerCh := m.currentUpiModalAbortCh()
	if outerCh == nil {
		t.Fatal("expected non-nil outer abort channel")
	}

	endInner := m.beginUpiModalScope()
	innerCh := m.currentUpiModalAbortCh()
	if innerCh == nil || innerCh == outerCh {
		t.Fatal("expected distinct inner abort channel")
	}

	// Request a tab switch while nested modals are open: both channels must close,
	// and a second re-entrant request must NOT double-close or panic.
	m.requestUpiDeckTab("jobs")
	m.requestUpiDeckTab("chat")

	select {
	case <-innerCh:
	default:
		t.Fatal("expected inner abort channel to be closed")
	}
	select {
	case <-outerCh:
	default:
		t.Fatal("expected outer abort channel to be closed")
	}
	if !m.upiModalUnwinding {
		t.Fatal("expected upiModalUnwinding to be true while stack is non-empty")
	}

	// Ending inner modal must NOT trigger pending tab yet
	endInner()
	if !m.upiModalUnwinding {
		t.Fatal("expected upiModalUnwinding to remain true until outer modal ends")
	}
	if len(m.uiTaskCh) != 0 {
		t.Fatalf("expected no scheduled task while outer modal still open, got %d", len(m.uiTaskCh))
	}

	// Ending outer modal clears unwinding and schedules the latest pending tab ("chat")
	endOuter()
	if m.upiModalUnwinding {
		t.Fatal("expected upiModalUnwinding to be false after stack empties")
	}
	if m.upiPendingTab != "" {
		t.Fatalf("expected upiPendingTab to be cleared, got %q", m.upiPendingTab)
	}
	if len(m.uiTaskCh) != 1 {
		t.Fatalf("expected 1 scheduled deck action after outer modal unwound, got %d", len(m.uiTaskCh))
	}

	// Verify scheduleUpiDeckAction does NOT run synchronously when uiTaskCh is full
	fullCh := make(chan func(), 1)
	fullCh <- func() {}
	mFull := &InteractiveMode{uiTaskCh: fullCh}
	ranSync := false
	mFull.scheduleUpiDeckAction(func() { ranSync = true })
	if ranSync {
		t.Fatal("scheduleUpiDeckAction must not fall back to synchronous execution when uiTaskCh != nil")
	}
}

func TestUpiChromeFollowsActiveTheme(t *testing.T) {
	prev := tui.ActiveTheme()
	t.Cleanup(func() { tui.SetThemeInstance(prev) })

	mgr := jobs.NewManager()
	m := &InteractiveMode{
		opts:       InteractiveModeOptions{MicroPiUI: true, BackgroundJobs: mgr},
		statusLine: NewFooterComponent(nil, "default", nil),
		tuiInst:    tui.NewWithOutput(io.Discard, 120, 40),
	}
	m.statusLine.SetCwd("/root/microPi")
	hud := m.upiLiveHUDComponent().(*UpiLiveHUD)
	bar := m.upiPowerlineBarComponent()
	keyBar := m.upiKeyBarComponent()

	renderFor := func(name string) (hudOut, barOut, keyOut string) {
		th, err := tui.LoadBuiltinThemeWithMode(name, tui.TerminalColorModeTrueColor)
		if err != nil {
			t.Fatalf("LoadBuiltinThemeWithMode(%q): %v", name, err)
		}
		tui.SetThemeInstance(th)
		return strings.Join(hud.Render(120), "\n"),
			strings.Join(bar.Render(120), "\n"),
			strings.Join(keyBar.Render(120), "\n")
	}

	upiHud, upiBar, upiKey := renderFor("upi-dark")
	darkHud, darkBar, darkKey := renderFor("dark")
	lightHud, lightBar, lightKey := renderFor("light")

	// upi-dark retains its brushed gold accent (#D4A953 = 212;169;83).
	if !strings.Contains(upiBar, "212;169;83") {
		t.Fatalf("expected upi-dark powerline bar to use gold accent 212;169;83, got %q", upiBar)
	}
	// Switching to dark or light must NOT keep hardcoded gold chrome.
	for name, out := range map[string]string{
		"dark HUD":   darkHud,
		"dark bar":   darkBar,
		"dark keys":  darkKey,
		"light HUD":  lightHud,
		"light bar":  lightBar,
		"light keys": lightKey,
	} {
		if strings.Contains(out, "212;169;83") || strings.Contains(out, "223;197;139") {
			t.Fatalf("%s still contains hardcoded upi-dark gold RGB: %q", name, out)
		}
	}
	if upiHud == darkHud || darkHud == lightHud {
		t.Fatal("expected UpiLiveHUD ANSI output to differ across upi-dark, dark, and light themes")
	}
	if upiBar == darkBar || darkBar == lightBar {
		t.Fatal("expected UpiPowerlineBar ANSI output to differ across upi-dark, dark, and light themes")
	}
	if upiKey == darkKey || darkKey == lightKey {
		t.Fatal("expected UpiKeyBar ANSI output to differ across upi-dark, dark, and light themes")
	}

	// System theme, 256-color mode, and bare zero-value Theme must render without panic or hardcoded gold.
	tui.SetThemeByName("system")
	sysBar := strings.Join(bar.Render(120), "\n")
	if strings.Contains(sysBar, "212;169;83") {
		t.Fatalf("system powerline bar contains hardcoded gold: %q", sysBar)
	}
	th256, err := tui.LoadBuiltinThemeWithMode("dark", tui.TerminalColorMode256)
	if err != nil {
		t.Fatalf("LoadBuiltinThemeWithMode(dark, 256): %v", err)
	}
	tui.SetThemeInstance(th256)
	if out256 := strings.Join(bar.Render(120), "\n"); out256 == "" || strings.Contains(out256, "38;2;") {
		t.Fatalf("expected 256-color powerline bar without truecolor escapes, got %q", out256)
	}
	if pal := upiChromePaletteFor(&tui.Theme{}); pal.accent == "" && pal.text == "" && pal.barBg == "" {
		t.Fatal("expected bare Theme fallback to ActiveTheme palette")
	}
}
