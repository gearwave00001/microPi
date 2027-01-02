package codingagent

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

func upiAnsiRGB(r, g, b uint8, bg bool, mode tui.TerminalColorMode) string {
	c, err := tui.NewRgbColor(float64(r), float64(g), float64(b))
	if err != nil {
		return ""
	}
	if bg {
		return tui.BackgroundAnsi(c, mode)
	}
	return tui.ForegroundAnsi(c, mode)
}

func upiContrastInk(bg tui.RgbColor, mode tui.TerminalColorMode) string {
	darkInk := tui.RgbColor{R: 0x14, G: 0x17, B: 0x1E}
	lightInk := tui.RgbColor{R: 0xFF, G: 0xFF, B: 0xFF}
	ink := darkInk
	if tui.WcagContrast(lightInk, bg) > tui.WcagContrast(darkInk, bg) {
		ink = lightInk
	}
	return tui.ForegroundAnsi(tui.RgbColorValue(ink), mode)
}

// upiChromePalette holds resolved ANSI escape sequences for µPi chrome surfaces
// (Live Activity HUD, O2 Powerline bar, keybar, /settings, /model, Hydra grid),
// derived from the active tui.Theme so switching or previewing themes styles
// the entire TUI rather than remaining hardcoded to Obsidian & Gold.
type upiChromePalette struct {
	accent     string
	accentBold string
	accentSoft string
	accentBg   string
	pillFg     string
	pillActive string
	link       string
	success    string
	warning    string
	err        string
	text       string
	muted      string
	dim        string
	border     string
	barBg      string
	cardBg     string
	selBg      string
}

func upiChromePaletteFor(theme *tui.Theme) upiChromePalette {
	if theme == nil || theme.GetResolvedThemeColors() == nil {
		theme = tui.ActiveTheme()
	}
	mode := theme.GetColorMode()
	colors := theme.Colors()

	accent := theme.GetFgAnsi("accent")
	accentColor := colors["accent"]
	var accentBg, pillFg string
	if accentColor != nil {
		accentBg = tui.BackgroundAnsi(accentColor, mode)
		pillFg = upiContrastInk(tui.ColorToRgb(accentColor), mode)
	}

	barBg := theme.GetBgAnsi("toolPendingBg")
	if barBg == "" {
		barBg = theme.GetBgAnsi("userMessageBg")
	}
	cardBg := theme.GetBgAnsi("userMessageBg")
	if cardBg == "" {
		cardBg = barBg
	}
	selBg := theme.GetBgAnsi("selectedBg")
	if selBg == "" {
		selBg = barBg
	}

	accentSoft := theme.GetFgAnsi("customMessageLabel")
	if accentSoft == "" {
		accentSoft = accent
	}

	return upiChromePalette{
		accent:     accent,
		accentBold: "\x1b[1m" + accent,
		accentSoft: accentSoft,
		accentBg:   accentBg,
		pillFg:     pillFg,
		pillActive: "\x1b[1m" + pillFg + accentBg,
		link:       theme.GetFgAnsi("mdLink"),
		success:    theme.GetFgAnsi("success"),
		warning:    theme.GetFgAnsi("warning"),
		err:        theme.GetFgAnsi("error"),
		text:       theme.GetFgAnsi("text"),
		muted:      theme.GetFgAnsi("muted"),
		dim:        theme.GetFgAnsi("dim"),
		border:     theme.GetFgAnsi("borderMuted"),
		barBg:      barBg,
		cardBg:     cardBg,
		selBg:      selBg,
	}
}

// UpiLiveHUD implements the collapsible Live Activity drawer mounted directly
// above the composer:
//   - Expanded (default): bordered drawer showing running agents/jobs, live
//     inter-agent message ticker, and embedded context gauge + token summary.
//   - Collapsed: renders 0 lines above the composer.
//
// Toggled via mouse click on the drawer header (Y==0) or Alt+A.
type UpiLiveHUD struct {
	m        *InteractiveMode
	mu       sync.RWMutex
	expanded bool
}

func newUpiLiveHUD(m *InteractiveMode) *UpiLiveHUD {
	expanded := true
	if m != nil && m.opts.SettingsManager != nil {
		expanded = m.opts.SettingsManager.GetLiveActivityExpanded()
	}
	return &UpiLiveHUD{m: m, expanded: expanded}
}

func (h *UpiLiveHUD) Invalidate() {}

func (h *UpiLiveHUD) IsExpanded() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.expanded
}

func (h *UpiLiveHUD) Toggle() bool {
	h.mu.Lock()
	h.expanded = !h.expanded
	exp := h.expanded
	h.mu.Unlock()
	return exp
}

func (h *UpiLiveHUD) SetExpanded(v bool) {
	h.mu.Lock()
	h.expanded = v
	h.mu.Unlock()
}

func (h *UpiLiveHUD) HandleMouse(event tui.TuiMouseEvent) *tui.TuiMouseDispatchResult {
	if event.Type != tui.MouseClick {
		return nil
	}
	// Clicking the 1-line C2 strip (Y==0) or the C3 drawer header (Y==0) toggles expansion.
	if event.Y == 0 {
		h.m.scheduleUpiDeckAction(func() { h.m.toggleUpiActivityDrawer() })
		return &tui.TuiMouseDispatchResult{Handled: true}
	}
	return nil
}

// clampGaugeWidthU64 enforces the minimum 4-cell width for context gauges.
func clampGaugeWidthU64(barWidth uint64) uint64 {
	if barWidth < 4 {
		return 4
	}
	return barWidth
}

// contextGaugeFilled8U64 computes filled cells in [0, 8] for the standard 8-cell
// context gauge from pctTenths (0..1000 = 0.0%..100.0%). Any non-zero percentage
// illuminates at least 1 cell.
func contextGaugeFilled8U64(pctTenths uint64) uint64 {
	if pctTenths == 0 {
		return 0
	}
	if pctTenths >= 1000 {
		return 8
	}
	if (pctTenths*8)/1000 == 0 {
		return 1
	}
	return (pctTenths * 8) / 1000
}

// contextGaugeFilledU64 computes the number of filled cells in [0, max(4, barWidth)]
// for a percentage expressed in tenths (0..1000 = 0.0%..100.0%). Any non-zero
// percentage illuminates at least 1 cell.
func contextGaugeFilledU64(pctTenths, barWidth uint64) uint64 {
	w := clampGaugeWidthU64(barWidth)
	if w == 8 {
		return contextGaugeFilled8U64(pctTenths)
	}
	if pctTenths == 0 {
		return 0
	}
	if pctTenths >= 1000 {
		return w
	}
	if (pctTenths*w)/1000 == 0 {
		return 1
	}
	return (pctTenths * w) / 1000
}

func renderContextGauge(pct float64, barWidth int, mode tui.TerminalColorMode) string {
	if barWidth < 4 {
		barWidth = 4
	}
	clamped := pct
	if math.IsNaN(clamped) || math.IsInf(clamped, -1) || clamped < 0 {
		clamped = 0
	} else if math.IsInf(clamped, 1) || clamped > 100 {
		clamped = 100
	}
	pctTenths := uint64(math.Round(clamped * 10.0))
	if clamped > 0 && pctTenths == 0 {
		pctTenths = 1
	}
	filled := int(contextGaugeFilledU64(pctTenths, uint64(barWidth)))
	pal := upiChromePaletteFor(tui.ActiveTheme().WithColorMode(mode))
	fillColor := pal.accent
	if clamped >= 85 {
		fillColor = pal.err
	} else if clamped >= 65 {
		fillColor = pal.warning
	}
	emptyColor := pal.border
	return fillColor + strings.Repeat("━", filled) + emptyColor + strings.Repeat("─", barWidth-filled)
}

func (h *UpiLiveHUD) Render(width int) []string {
	if width < 4 || !h.IsExpanded() {
		return nil
	}
	theme := tui.ActiveTheme()
	mode := theme.GetColorMode()
	pal := upiChromePaletteFor(theme)
	reset := "\x1b[0m"
	goldFg := pal.accent
	goldLightFg := pal.accentSoft
	skyFg := pal.link
	emeraldFg := pal.success
	roseFg := pal.err
	mutedFg := pal.muted
	dimFg := pal.dim
	borderFg := pal.border

	// Gather live (non-terminal) jobs & agents only — history lives in the Alt+J Fullscreen Hub.
	var activeJobs []jobs.Job
	finishedCount := 0
	runningAgents, runningJobs := 0, 0
	roleByID := map[string]string{jobs.RootAgentID: "root"}
	if h.m.opts.BackgroundJobs != nil {
		for _, j := range h.m.opts.BackgroundJobs.List() {
			if j.Role != "" {
				roleByID[j.ID] = j.Role
			} else {
				roleByID[j.ID] = j.ID
			}
			if j.Status.IsTerminal() {
				finishedCount++
				continue
			}
			activeJobs = append(activeJobs, j)
			if j.Kind == jobs.KindSubagent {
				runningAgents++
			} else {
				runningJobs++
			}
		}
	}

	// Gather live telemetry from statusLine
	var ctxPct float64
	hasCtx := false
	ctxTokens, ctxWin := 0, 0
	inTok, outTok := 0, 0
	thinking := ""
	if h.m.statusLine != nil {
		snap := h.m.statusLine.upiFooterData()
		inTok = snap.usage.input
		outTok = snap.usage.output
		thinking = snap.thinkingLevel
		ctxTokens = snap.contextTokens
		ctxWin = snap.projectedContextWindow
		if ctxWin <= 0 && snap.model != nil {
			ctxWin = snap.model.Capabilities.ContextWindow
		}
		if ctxWin > 0 && !snap.contextUnknown {
			ctxPct = (float64(ctxTokens) / float64(ctxWin)) * 100.0
			hasCtx = true
		}
	}

	// Build telemetry segment (context gauge + tokens)
	// Close faint (SGR 22) after dimFg so system themes with dimTokens["dim"]
	// do not bleed faintness into subsequent accent/metric segments.
	noFaint := tui.SGRBoldDimReset
	var tele strings.Builder
	if hasCtx {
		tele.WriteString(dimFg + "Ctx " + noFaint + goldLightFg + fmt.Sprintf("%.1f%%", ctxPct) + " ")
		tele.WriteString(renderContextGauge(ctxPct, 8, mode))
	} else {
		tele.WriteString(dimFg + "Ctx " + noFaint + mutedFg + "— " + noFaint + renderContextGauge(0, 8, mode))
	}
	if inTok > 0 || outTok > 0 {
		tele.WriteString(dimFg + "  " + noFaint + mutedFg + "↑" + formatTokens(inTok) + " ↓" + formatTokens(outTok))
	}
	if thinking != "" && thinking != "off" {
		tele.WriteString(dimFg + "  " + noFaint + goldFg + thinking)
	}

	// Expanded Live Activity Drawer above composer (transparent terminal bg, crisp slate/gold border)
	lines := make([]string, 0, 8)
	innerBudget := max(0, width-4)
	boxRow := func(inner string) string {
		trimmed := widthx.TruncateToWidth(inner, innerBudget, "…", false)
		pad := max(0, innerBudget-widthx.VisibleWidth(trimmed))
		return borderFg + "│ " + trimmed + reset + strings.Repeat(" ", pad) + borderFg + " │" + reset
	}
	splitRow := func(leftPart, midText, rightPart string) string {
		leftW := widthx.VisibleWidth(leftPart)
		rightW := widthx.VisibleWidth(rightPart)
		if leftW+2+rightW+2 <= innerBudget {
			avail := innerBudget - leftW - rightW - 4
			midTrim := widthx.TruncateToWidth(midText, avail, "…", false)
			pad := max(0, avail-widthx.VisibleWidth(midTrim))
			return borderFg + "│ " + leftPart + "  " + mutedFg + midTrim + strings.Repeat(" ", pad) + "  " + rightPart + borderFg + " │" + reset
		}
		if leftW+1+rightW <= innerBudget {
			pad := max(1, innerBudget-leftW-rightW)
			return borderFg + "│ " + leftPart + strings.Repeat(" ", pad) + rightPart + borderFg + " │" + reset
		}
		return boxRow(leftPart)
	}

	// Top border with embedded title & collapse hint (╭─ ... ─╮, overhead = 4)
	hubKey := h.m.actionKeyLabel("app.jobs.hub", "alt+j")
	actKey := h.m.actionKeyLabel("app.activity.toggle", "alt+a")
	title := " " + goldLightFg + "\x1b[1mLive Activity" + reset + borderFg + " "
	badge := dimFg + fmt.Sprintf(" %d agents · %d jobs · %s hub [▾ %s] ", runningAgents, runningJobs, hubKey, actKey)
	titleW := widthx.VisibleWidth(title)
	badgeW := widthx.VisibleWidth(badge)
	var topInner string
	if titleW+badgeW <= innerBudget {
		fillW := innerBudget - titleW - badgeW
		topInner = title + borderFg + strings.Repeat("─", fillW) + badge
	} else if titleW < innerBudget {
		rem := innerBudget - titleW
		if rem >= 6 {
			truncBadge := widthx.TruncateToWidth(badge, rem, "…", false)
			pad := max(0, rem-widthx.VisibleWidth(truncBadge))
			topInner = title + borderFg + strings.Repeat("─", pad) + truncBadge
		} else {
			topInner = title + borderFg + strings.Repeat("─", rem)
		}
	} else {
		topInner = widthx.TruncateToWidth(title, innerBudget, "", false)
		pad := max(0, innerBudget-widthx.VisibleWidth(topInner))
		topInner += borderFg + strings.Repeat("─", pad)
	}
	lines = append(lines, borderFg+"╭─"+topInner+borderFg+"─╮"+reset)

	// Persistent config parse error banner (settings.json / models.json) so malformed JSON never goes unnoticed.
	if cfgWarn := h.m.configLoadWarningLine(); cfgWarn != "" {
		lines = append(lines, boxRow(roseFg+"⚠ "+cfgWarn))
	}

	// Rows: up to 6 active (non-terminal) jobs/agents
	maxRows := 6
	if len(activeJobs) == 0 {
		msg := "No active agents or background jobs. Try /swarm, /teamwork, or !cmd."
		if finishedCount > 0 {
			msg = fmt.Sprintf("No active agents or jobs (%d in %s hub history).", finishedCount, hubKey)
		}
		lines = append(lines, boxRow(dimFg+msg))
	} else {
		shown := activeJobs
		if len(shown) > maxRows {
			shown = shown[:maxRows]
		}
		for _, j := range shown {
			st := jobStatusStyles[j.Status]
			markCol := mutedFg
			switch st.color {
			case "accent":
				markCol = goldFg
			case "success":
				markCol = emeraldFg
			case "error":
				markCol = roseFg
			case "warning":
				markCol = goldLightFg
			}
			kindTag := "job"
			if j.Kind == jobs.KindSubagent {
				kindTag = "agt"
			}
			label := j.Role
			if label == "" {
				label = j.ID
			}
			cmd := oneLineCommand(j.StateDetail)
			if cmd == "" {
				cmd = oneLineCommand(j.Command)
			}
			dur := formatJobDuration(time.Since(j.StartedAt))
			if j.EndedAt != nil {
				dur = formatJobDuration(j.EndedAt.Sub(j.StartedAt))
			}
			agentCol := agentAccentFg(j.ID, mode)
			leftPart := markCol + st.mark + " " + skyFg + kindTag + " " + agentCol + "\x1b[1m" + label + reset
			rightPart := dimFg + dur
			lines = append(lines, splitRow(leftPart, cmd, rightPart))
		}
	}

	// Live inter-agent message ticker when agents are actively talking (teamwork / swarm).
	if len(activeJobs) > 0 && h.m.opts.BackgroundJobs != nil {
		if msgs := h.m.opts.BackgroundJobs.Messages(""); len(msgs) > 0 {
			divTitle := dimFg + "Messages (" + fmt.Sprintf("%d", len(msgs)) + ", f in " + hubKey + " for full feed)" + borderFg + " "
			divTrim := widthx.TruncateToWidth(divTitle, innerBudget, "…", false)
			divFill := max(0, innerBudget-widthx.VisibleWidth(divTrim))
			lines = append(lines, borderFg+"├─ "+divTrim+borderFg+strings.Repeat("─", divFill)+"┤"+reset)
			start := max(0, len(msgs)-3)
			for _, msg := range msgs[start:] {
				from := roleByID[msg.From]
				if from == "" {
					from = msg.From
				}
				to := roleByID[msg.To]
				if to == "" {
					to = msg.To
				}
				age := formatJobDuration(time.Since(msg.CreatedAt))
				body := oneLineCommand(msg.Body)
				fromCol := agentAccentFg(msg.From, mode)
				toCol := agentAccentFg(msg.To, mode)
				leftPart := fromCol + "\x1b[1m● " + from + reset + dimFg + " → " + toCol + to + reset
				rightPart := dimFg + age
				lines = append(lines, splitRow(leftPart, body, rightPart))
			}
		}
	}

	// Bottom border with embedded context gauge + token summary (╰─ ... ─╯, overhead = 4)
	botContent := " " + tele.String() + borderFg + " "
	botTrim := widthx.TruncateToWidth(botContent, innerBudget, "", false)
	botFill := max(0, innerBudget-widthx.VisibleWidth(botTrim))
	lines = append(lines, borderFg+"╰─"+botTrim+borderFg+strings.Repeat("─", botFill)+"─╯"+reset)
	return lines
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func (m *InteractiveMode) upiJobCounts() (running, total int) {
	if m.opts.BackgroundJobs == nil {
		return 0, 0
	}
	list := m.opts.BackgroundJobs.List()
	total = len(list)
	for _, j := range list {
		if !j.Status.IsTerminal() {
			running++
		}
	}
	return running, total
}

func (m *InteractiveMode) upiDeckTopBarComponent() tui.Component {
	// Topbar removed per user preference: keep the top edge clean while retaining
	// the collapsible Live HUD, Fullscreen Hub (Alt+J), and Bottom Keybar.
	return nil
}

func (m *InteractiveMode) upiLiveHUDComponent() tui.Component {
	if !m.opts.MicroPiUI {
		return nil
	}
	if m.upiLiveHUD == nil {
		m.upiLiveHUD = newUpiLiveHUD(m)
	}
	return m.upiLiveHUD
}

func (m *InteractiveMode) toggleUpiActivityDrawer() {
	if !m.opts.MicroPiUI {
		return
	}
	if m.upiLiveHUD == nil {
		m.upiLiveHUD = newUpiLiveHUD(m)
	}
	m.upiLiveHUD.Toggle()
	m.requestRender()
}

var closedUpiModalAbortCh = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// currentUpiModalAbortCh returns the abort channel for the innermost active
// modal scope, or a pre-closed channel while unwinding, or nil outside modals.
func (m *InteractiveMode) currentUpiModalAbortCh() <-chan struct{} {
	if m.upiModalUnwinding {
		return closedUpiModalAbortCh
	}
	if n := len(m.upiModalAbortStack); n > 0 {
		return m.upiModalAbortStack[n-1]
	}
	return nil
}

// beginUpiModalScope pushes an abort channel for the currently running modal
// selector (Models, Settings, etc.). When the user requests another Deck tab,
// all stacked abort channels are closed so every nested modal unwinds cleanly
// (releasing its input channel and restoring the editor) before the requested
// tab opens on the owner loop.
func (m *InteractiveMode) beginUpiModalScope() func() {
	ch := make(chan struct{})
	if m.upiModalUnwinding {
		close(ch)
		ch = nil
	}
	m.upiModalAbortStack = append(m.upiModalAbortStack, ch)
	ended := false
	return func() {
		if ended {
			return
		}
		ended = true
		if n := len(m.upiModalAbortStack); n > 0 {
			m.upiModalAbortStack[n-1] = nil
			m.upiModalAbortStack = m.upiModalAbortStack[:n-1]
		}
		if len(m.upiModalAbortStack) == 0 {
			m.upiModalUnwinding = false
			if m.upiPendingTab != "" {
				tabID := m.upiPendingTab
				m.upiPendingTab = ""
				m.scheduleUpiDeckAction(func() { m.activateUpiDeckTab(tabID) })
			}
		}
	}
}

// requestUpiDeckTab switches to tabID. If one or more modal selectors are
// currently open (or unwinding), it aborts the entire modal stack cleanly and
// schedules tabID once the outermost modal unwinds.
func (m *InteractiveMode) requestUpiDeckTab(tabID string) {
	if len(m.upiModalAbortStack) > 0 || m.upiModalUnwinding {
		m.upiPendingTab = tabID
		m.upiModalUnwinding = true
		for i, ch := range m.upiModalAbortStack {
			if ch != nil {
				close(ch)
				m.upiModalAbortStack[i] = nil
			}
		}
		return
	}
	m.scheduleUpiDeckAction(func() { m.activateUpiDeckTab(tabID) })
}

// scheduleUpiDeckAction defers a Deck tab/HUD action onto the owner loop so that
// HandleMouse / HandleInput returns and releases all TUI renderer locks before
// opening modal selectors (e.g. Models, Settings) that call Render() synchronously.
func (m *InteractiveMode) scheduleUpiDeckAction(fn func()) {
	if fn == nil {
		return
	}
	if m.uiTaskCh != nil {
		m.postUITask(fn)
		return
	}
	fn()
}

func (m *InteractiveMode) activateUpiDeckTab(tabID string) {
	switch tabID {
	case "chat":
		if m.jobHub != nil && m.jobHub.options.OnClose != nil {
			m.jobHub.options.OnClose()
		}
		if m.upiLiveHUD != nil && m.upiLiveHUD.IsExpanded() {
			m.upiLiveHUD.SetExpanded(false)
		}
		m.requestRender()
	case "jobs":
		if m.jobHub != nil && m.jobHub.options.OnClose != nil {
			m.jobHub.options.OnClose()
			return
		}
		m.showJobHub()
	case "activity":
		m.toggleUpiActivityDrawer()
	case "models":
		if m.jobHub != nil && m.jobHub.options.OnClose != nil {
			m.jobHub.options.OnClose()
		}
		m.handleModelPicker()
		m.requestRender()
	case "settings":
		if m.jobHub != nil && m.jobHub.options.OnClose != nil {
			m.jobHub.options.OnClose()
		}
		ctx := m.runCtx
		if ctx == nil {
			ctx = m.inputCtx
		}
		if ctx == nil {
			ctx = context.Background()
		}
		m.dispatchSlash(ctx, "/settings")
	}
}

func (m *InteractiveMode) actionKeyLabel(action, fallback string) string {
	if m != nil && m.keybindings != nil {
		if keys := m.keybindings.GetKeys(action); len(keys) > 0 {
			return string(keys[0])
		}
		return "off"
	}
	return fallback
}

func (m *InteractiveMode) matchesDeckAction(data, action, fallbackKey string) bool {
	if m != nil && m.keybindings != nil {
		return m.keybindings.Matches(data, action)
	}
	return tui.MatchesKeyID(data, fallbackKey)
}

// handleUpiDeckKey intercepts µPi Deck shortcuts (configurable via keybindings.json and
// /settings Tab 6: app.activity.toggle, app.deck.chat/jobs/models/settings) before normal editor input.
func (m *InteractiveMode) handleUpiDeckKey(data string) bool {
	if !m.opts.MicroPiUI {
		return false
	}
	switch {
	case m.matchesDeckAction(data, "app.activity.toggle", "alt+a"):
		m.scheduleUpiDeckAction(func() { m.toggleUpiActivityDrawer() })
		return true
	case m.matchesDeckAction(data, "app.deck.chat", "alt+1"):
		m.requestUpiDeckTab("chat")
		return true
	case m.matchesDeckAction(data, "app.deck.jobs", "alt+2"):
		m.requestUpiDeckTab("jobs")
		return true
	case m.matchesDeckAction(data, "app.deck.models", "alt+3"):
		m.requestUpiDeckTab("models")
		return true
	case m.matchesDeckAction(data, "app.deck.settings", "alt+4"):
		m.requestUpiDeckTab("settings")
		return true
	}
	return false
}

// UpiPowerlineBar renders the O2 Powerline Thin / Universal status bar below the
// composer, replacing the stock 2-line Pi footer in MicroPiUI mode:
//
//	µPi │ ~/microPi (PiG) │ ● 2 agents [alt+a] │ Ctx 18.4% ████░░░░     ↑7.8k ↓172 CH89% │ gpt-6.3-astra · high
//
// Clicking the activity segment toggles the Live Activity Drawer (Alt+A); clicking
// the model segment opens the Model picker.
type UpiPowerlineBar struct {
	m *InteractiveMode

	mu            sync.Mutex
	actStart, actEnd int
	modStart, modEnd int
}

func newUpiPowerlineBar(m *InteractiveMode) *UpiPowerlineBar {
	return &UpiPowerlineBar{m: m}
}

func (p *UpiPowerlineBar) Invalidate() {}

func (p *UpiPowerlineBar) HandleMouse(event tui.TuiMouseEvent) *tui.TuiMouseDispatchResult {
	if event.Type != tui.MouseClick || event.Y != 0 {
		return nil
	}
	p.mu.Lock()
	as, ae, ms, me := p.actStart, p.actEnd, p.modStart, p.modEnd
	p.mu.Unlock()
	if ae > as && event.X >= as && event.X < ae {
		p.m.scheduleUpiDeckAction(func() { p.m.toggleUpiActivityDrawer() })
		return &tui.TuiMouseDispatchResult{Handled: true}
	}
	if me > ms && event.X >= ms && event.X < me {
		p.m.requestUpiDeckTab("models")
		return &tui.TuiMouseDispatchResult{Handled: true}
	}
	return nil
}

func (p *UpiPowerlineBar) Render(width int) []string {
	if width <= 0 {
		return nil
	}
	theme := tui.ActiveTheme()
	mode := theme.GetColorMode()
	pal := upiChromePaletteFor(theme)
	reset := "\x1b[0m"
	barBg := pal.barBg
	goldBg := pal.accentBg
	darkFg := pal.pillFg
	goldFg := pal.accent
	goldLightFg := pal.accentSoft
	skyFg := pal.link
	emeraldFg := pal.success
	textFg := pal.text
	mutedFg := pal.muted
	dimFg := pal.dim
	sepFg := pal.border
	sep := sepFg + " │ "

	// Gather live jobs/agents
	runningAgents, runningJobs := 0, 0
	if p.m.opts.BackgroundJobs != nil {
		for _, j := range p.m.opts.BackgroundJobs.List() {
			if !j.Status.IsTerminal() {
				if j.Kind == jobs.KindSubagent {
					runningAgents++
				} else {
					runningJobs++
				}
			}
		}
	}

	// Gather live telemetry from statusLine
	var (
		dir, branch, modelID, thinking string
		ctxPct                         float64
		hasCtx                         bool
		inTok, outTok                  int
		cacheHit                       *float64
	)
	if p.m.statusLine != nil {
		snap := p.m.statusLine.upiFooterData()
		dir = filepath.Base(snap.cwd)
		if dir == "" || dir == "." {
			dir = "~"
		}
		branch = snap.gitBranch
		if snap.model != nil {
			modelID = snap.model.ID
		}
		thinking = snap.thinkingLevel
		inTok = snap.usage.input
		outTok = snap.usage.output
		cacheHit = snap.usage.latestCacheHitRate
		ctxWin := snap.projectedContextWindow
		if ctxWin <= 0 && snap.model != nil {
			ctxWin = snap.model.Capabilities.ContextWindow
		}
		if ctxWin > 0 && !snap.contextUnknown {
			ctxPct = (float64(snap.contextTokens) / float64(ctxWin)) * 100.0
			hasCtx = true
		}
	}

	var left strings.Builder
	left.WriteString(barBg)
	col := 0

	// 1. Gold µPi pill
	pill := " µPi "
	left.WriteString(goldBg + darkFg + "\x1b[1m" + pill + reset + barBg + " ")
	col += widthx.VisibleWidth(pill) + 1

	// 2. Workspace + git branch
	if dir != "" {
		ws := textFg + dir
		if branch != "" {
			ws += " " + goldLightFg + "(" + branch + ")"
		}
		left.WriteString(ws)
		col += widthx.VisibleWidth(ws)
	}

	// 3. Clickable Live Activity segment
	left.WriteString(sep)
	col += 3
	actStart := col
	var actParts []string
	if runningAgents > 0 {
		actParts = append(actParts, emeraldFg+"● "+emeraldFg+"\x1b[1m"+fmt.Sprintf("%d agent", runningAgents)+pluralS(runningAgents)+reset+barBg)
	}
	if runningJobs > 0 {
		actParts = append(actParts, goldFg+"◐ "+textFg+fmt.Sprintf("%d job", runningJobs)+pluralS(runningJobs))
	}
	if len(actParts) == 0 {
		actParts = append(actParts, emeraldFg+"● "+mutedFg+"ready")
	}
	actSeg := strings.Join(actParts, dimFg+" · ") + " " + dimFg + "[" + p.m.actionKeyLabel("app.activity.toggle", "alt+a") + "]"
	left.WriteString(actSeg)
	col += widthx.VisibleWidth(actSeg)
	actEnd := col

	// 4. Context gauge (when room allows)
	noFaint := tui.SGRBoldDimReset
	var ctxSeg string
	if hasCtx {
		ctxSeg = dimFg + "Ctx " + noFaint + goldLightFg + fmt.Sprintf("%.1f%%", ctxPct) + " " + renderContextGauge(ctxPct, 8, mode)
	} else {
		ctxSeg = dimFg + "Ctx " + noFaint + mutedFg + "— " + noFaint + renderContextGauge(0, 8, mode)
	}
	if col+3+widthx.VisibleWidth(ctxSeg)+24 <= width {
		left.WriteString(noFaint + sep + ctxSeg)
		col += 3 + widthx.VisibleWidth(ctxSeg)
	}

	// Right side: tokens + cache hit │ model · thinking
	var tokPart string
	if inTok > 0 || outTok > 0 {
		tokPart = mutedFg + "↑" + formatTokens(inTok) + " ↓" + formatTokens(outTok)
		if cacheHit != nil {
			tokPart += " " + noFaint + skyFg + fmt.Sprintf("CH%.0f%%", *cacheHit)
		}
	}
	var modPart string
	if modelID != "" {
		modPart = noFaint + textFg + "\x1b[1m" + modelID + reset + barBg
		if thinking != "" && thinking != "off" {
			modPart += dimFg + " · " + noFaint + goldFg + "\x1b[1m" + thinking + reset + barBg
		}
	}

	var rightStr string
	modStart, modEnd := 0, 0
	switch {
	case tokPart != "" && modPart != "":
		fullRight := tokPart + sep + modPart + " "
		if col+2+widthx.VisibleWidth(fullRight) <= width {
			rightStr = fullRight
			modStart = width - widthx.VisibleWidth(modPart+" ")
			modEnd = width
		} else if col+2+widthx.VisibleWidth(modPart+" ") <= width {
			rightStr = modPart + " "
			modStart = width - widthx.VisibleWidth(rightStr)
			modEnd = width
		}
	case modPart != "":
		if col+2+widthx.VisibleWidth(modPart+" ") <= width {
			rightStr = modPart + " "
			modStart = width - widthx.VisibleWidth(rightStr)
			modEnd = width
		}
	case tokPart != "":
		if col+2+widthx.VisibleWidth(tokPart+" ") <= width {
			rightStr = tokPart + " "
		}
	}

	p.mu.Lock()
	p.actStart, p.actEnd = actStart, actEnd
	p.modStart, p.modEnd = modStart, modEnd
	p.mu.Unlock()

	var line strings.Builder
	line.WriteString(left.String())
	rw := widthx.VisibleWidth(rightStr)
	if rw > 0 && col+rw <= width {
		line.WriteString(barBg)
		line.WriteString(strings.Repeat(" ", width-col-rw))
		line.WriteString(rightStr)
	} else if col < width {
		line.WriteString(barBg)
		line.WriteString(strings.Repeat(" ", width-col))
	}
	line.WriteString(reset)
	return []string{widthx.TruncateToWidth(line.String(), width, "", false)}
}

func (m *InteractiveMode) upiPowerlineBarComponent() tui.Component {
	if !m.opts.MicroPiUI {
		return nil
	}
	if m.upiPowerlineBar == nil {
		m.upiPowerlineBar = newUpiPowerlineBar(m)
	}
	return m.upiPowerlineBar
}

// UpiKeyBar renders the compact 1-line keyhint bar at the bottom of the screen.
type UpiKeyBar struct{}

func (UpiKeyBar) Invalidate() {}

func (UpiKeyBar) Render(width int) []string {
	if width <= 0 {
		return nil
	}
	pal := upiChromePaletteFor(tui.ActiveTheme())
	reset := "\x1b[0m"
	keyFg := pal.accentSoft
	mutedFg := pal.muted
	dimFg := pal.dim

	hint := func(k, desc string) string {
		return tui.SGRBoldDimReset + keyFg + k + reset + " " + mutedFg + desc
	}
	sep := dimFg + "  ·  "
	content := " " + strings.Join([]string{
		hint("Alt+A", "Activity"),
		hint("Alt+J", "Hub"),
		hint("Shift+Tab", "Think"),
		hint("Ctrl+L", "Model"),
		hint("/", "Cmds"),
		hint("//", "All"),
		hint("!", "Bash"),
	}, sep) + reset
	return []string{widthx.TruncateToWidth(content, width, "", false)}
}

func (m *InteractiveMode) upiKeyBarComponent() tui.Component {
	if !m.opts.MicroPiUI {
		return nil
	}
	return UpiKeyBar{}
}

// configLoadWarningLine returns a compact single-line warning whenever settings.json
// or models.json failed to parse, so broken JSON configs remain visible in Live Activity
// until fixed and reloaded.
func (m *InteractiveMode) configLoadWarningLine() string {
	if m == nil {
		return ""
	}
	var parts []string
	if m.opts.SettingsManager != nil {
		if summary := m.opts.SettingsManager.LoadErrorSummary(); summary != "" {
			parts = append(parts, summary)
		}
	}
	if m.opts.ModelRegistry != nil {
		if loadErr := strings.TrimSpace(m.opts.ModelRegistry.LoadError()); loadErr != "" {
			firstLine := strings.SplitN(loadErr, "\n", 2)[0]
			parts = append(parts, "models.json: "+firstLine)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Config parse error — " + strings.Join(parts, " | ") + " (fix JSON & run /reload)"
}
