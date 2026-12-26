package codingagent

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/memory"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

// upiSettingKind classifies how a row in the OMP-style µPi Settings Menu edits its value.
type upiSettingKind int

const (
	upiSettingBool upiSettingKind = iota
	upiSettingChoice
	upiSettingText
)

// upiSettingItem describes one setting row in UpiSettingsMenu.
type upiSettingItem struct {
	ID           string
	Category     int // 0..6
	Label        string
	JSONKey      string
	Description  string
	DefaultValue string
	Kind         upiSettingKind
	Choices      []string // for upiSettingChoice (ordered cycle values)
	Get          func() string
	Set          func(val string) error
	Reset        func() error
	OnPreview    func(val string) // optional live preview (e.g. theme)
}

var upiSettingsCategories = []string{
	"Display",
	"Models",
	"Subagents",
	"Workflows",
	"Tools & Web",
	"Input",
	"Privacy",
}

// UpiSettingsMenu is µPi's OMP-inspired fullscreen categorized settings menu.
// Stock PiG's SettingsSelectorComponent remains untouched for upstream parity tests.
type UpiSettingsMenu struct {
	items         []upiSettingItem
	activeCat     int
	selected      int
	scrollOffset  int
	searchMode    bool
	searchQuery   string
	editMode      bool
	editItemID    string
	editBuf       string
	adjustMode    bool
	adjustItemID  string
	adjustOrigVal string
	adjustCurVal  string
	statusMsg     string
	statusIsError bool
	rowsFn        func() int
	onClose       func()
	requestRender func()
	dirty         bool
}

// NewUpiSettingsMenu constructs the OMP-style fullscreen settings menu bound to sm and mode.
func NewUpiSettingsMenu(m *InteractiveMode, sm *SettingsManager, rowsFn func() int, onClose func()) *UpiSettingsMenu {
	var reqRender func()
	if m != nil {
		reqRender = m.requestRender
	}
	menu := &UpiSettingsMenu{
		rowsFn:        rowsFn,
		onClose:       onClose,
		requestRender: reqRender,
		dirty:         true,
	}
	menu.items = buildUpiSettingsItems(m, sm)
	return menu
}

func (u *UpiSettingsMenu) Invalidate() { u.dirty = true }

func (u *UpiSettingsMenu) filteredItems() []int {
	q := strings.ToLower(strings.TrimSpace(u.searchQuery))
	var out []int
	for i, it := range u.items {
		if q != "" {
			hay := strings.ToLower(it.Label + " " + it.JSONKey + " " + it.Description + " " + upiSettingsCategories[it.Category])
			if strings.Contains(hay, q) {
				out = append(out, i)
			}
		} else if it.Category == u.activeCat {
			out = append(out, i)
		}
	}
	return out
}

func (u *UpiSettingsMenu) clampSelection(visible int) {
	if visible <= 0 {
		u.selected = 0
		u.scrollOffset = 0
		return
	}
	if u.selected < 0 {
		u.selected = 0
	}
	if u.selected >= visible {
		u.selected = visible - 1
	}
}

func (u *UpiSettingsMenu) currentItem(indices []int) *upiSettingItem {
	if len(indices) == 0 || u.selected < 0 || u.selected >= len(indices) {
		return nil
	}
	return &u.items[indices[u.selected]]
}

// HandleInput processes keyboard navigation, category switching, search, inline editing, and value cycling.
func (u *UpiSettingsMenu) HandleInput(data string) {
	if data == "" {
		return
	}
	u.dirty = true
	indices := u.filteredItems()
	u.clampSelection(len(indices))

	// 1. Inline text-edit mode (e.g. SearXNG URL).
	if u.editMode {
		switch {
		case tui.MatchesKeyID(data, "escape"), tui.MatchesKeyID(data, "ctrl+c"):
			u.editMode = false
			u.editBuf = ""
			u.statusMsg = "Edit cancelled"
			u.statusIsError = false
		case tui.MatchesKeyID(data, "enter"), data == "\r", data == "\n":
			val := strings.TrimSpace(u.editBuf)
			u.editMode = false
			if it := u.findByID(u.editItemID); it != nil && it.Set != nil {
				if err := it.Set(val); err != nil {
					u.statusMsg = "Save failed: " + err.Error()
					u.statusIsError = true
				} else {
					u.statusMsg = fmt.Sprintf("Saved %s = %q", it.JSONKey, val)
					u.statusIsError = false
				}
			}
			u.editBuf = ""
		case tui.MatchesKeyID(data, "backspace"), data == "\x7f", data == "\b":
			runes := []rune(u.editBuf)
			if len(runes) > 0 {
				u.editBuf = string(runes[:len(runes)-1])
			}
		default:
			if isPrintableInput(data) {
				u.editBuf += data
			}
		}
		if u.requestRender != nil {
			u.requestRender()
		}
		return
	}

	// 1b. Choice value-adjust mode (after pressing Enter on a choice setting).
	if u.adjustMode {
		it := u.findByID(u.adjustItemID)
		switch {
		case tui.MatchesKeyID(data, "escape"), tui.MatchesKeyID(data, "ctrl+c"):
			u.adjustMode = false
			if it != nil && it.OnPreview != nil {
				it.OnPreview(u.adjustOrigVal)
			}
			u.adjustItemID = ""
			u.adjustOrigVal = ""
			u.adjustCurVal = ""
			u.statusMsg = "Change cancelled"
			u.statusIsError = false
		case tui.MatchesKeyID(data, "left"), data == "h":
			if it != nil && len(it.Choices) > 0 {
				u.adjustCurVal = cycleChoice(it.Choices, u.adjustCurVal, -1)
				if it.OnPreview != nil {
					it.OnPreview(u.adjustCurVal)
				}
			}
		case tui.MatchesKeyID(data, "right"), data == "l":
			if it != nil && len(it.Choices) > 0 {
				u.adjustCurVal = cycleChoice(it.Choices, u.adjustCurVal, +1)
				if it.OnPreview != nil {
					it.OnPreview(u.adjustCurVal)
				}
			}
		case tui.MatchesKeyID(data, "enter"), data == "\r", data == "\n", data == " ":
			val := u.adjustCurVal
			u.adjustMode = false
			u.adjustItemID = ""
			u.adjustOrigVal = ""
			u.adjustCurVal = ""
			if it != nil && it.Set != nil {
				if err := it.Set(val); err != nil {
					u.statusMsg = "Save failed: " + err.Error()
					u.statusIsError = true
				} else {
					u.statusMsg = fmt.Sprintf("Saved %s = %s", it.JSONKey, val)
					u.statusIsError = false
				}
			}
		}
		if u.requestRender != nil {
			u.requestRender()
		}
		return
	}

	// 2. Search input mode.
	if u.searchMode {
		switch {
		case tui.MatchesKeyID(data, "escape"):
			u.searchMode = false
			u.searchQuery = ""
			u.selected = 0
			u.scrollOffset = 0
		case tui.MatchesKeyID(data, "ctrl+c"):
			if u.onClose != nil {
				u.onClose()
			}
			return
		case tui.MatchesKeyID(data, "enter"), data == "\r", data == "\n":
			u.searchMode = false
		case tui.MatchesKeyID(data, "up"):
			if u.selected > 0 {
				u.selected--
			}
		case tui.MatchesKeyID(data, "down"):
			if u.selected+1 < len(indices) {
				u.selected++
			}
		case tui.MatchesKeyID(data, "backspace"), data == "\x7f", data == "\b":
			runes := []rune(u.searchQuery)
			if len(runes) > 0 {
				u.searchQuery = string(runes[:len(runes)-1])
				u.selected = 0
				u.scrollOffset = 0
			}
		default:
			if isPrintableInput(data) {
				u.searchQuery += data
				u.selected = 0
				u.scrollOffset = 0
			}
		}
		if u.requestRender != nil {
			u.requestRender()
		}
		return
	}

	// 3. Normal navigation mode.
	switch {
	case tui.MatchesKeyID(data, "escape"):
		if u.searchQuery != "" {
			u.searchQuery = ""
			u.selected = 0
			u.scrollOffset = 0
		} else if u.onClose != nil {
			u.onClose()
			return
		}
	case tui.MatchesKeyID(data, "ctrl+c"), data == "q":
		if u.onClose != nil {
			u.onClose()
			return
		}
	case data == "/":
		u.searchMode = true
		u.statusMsg = ""
	case tui.MatchesKeyID(data, "tab"):
		u.searchQuery = ""
		u.activeCat = (u.activeCat + 1) % len(upiSettingsCategories)
		u.selected = 0
		u.scrollOffset = 0
	case tui.MatchesKeyID(data, "shift+tab"):
		u.searchQuery = ""
		u.activeCat = (u.activeCat - 1 + len(upiSettingsCategories)) % len(upiSettingsCategories)
		u.selected = 0
		u.scrollOffset = 0
	case len(data) == 1 && data[0] >= '1' && data[0] <= '7':
		u.searchQuery = ""
		u.activeCat = int(data[0] - '1')
		u.selected = 0
		u.scrollOffset = 0
	case tui.MatchesKeyID(data, "up"), data == "k":
		if u.selected > 0 {
			u.selected--
		}
	case tui.MatchesKeyID(data, "down"), data == "j":
		if u.selected+1 < len(indices) {
			u.selected++
		}
	case tui.MatchesKeyID(data, "left"), data == "h":
		u.searchQuery = ""
		u.activeCat = (u.activeCat - 1 + len(upiSettingsCategories)) % len(upiSettingsCategories)
		u.selected = 0
		u.scrollOffset = 0
	case tui.MatchesKeyID(data, "right"), data == "l":
		u.searchQuery = ""
		u.activeCat = (u.activeCat + 1) % len(upiSettingsCategories)
		u.selected = 0
		u.scrollOffset = 0
	case tui.MatchesKeyID(data, "enter"), data == "\r", data == "\n", data == " ":
		u.activateCurrentItem(indices)
	case data == "r":
		if it := u.currentItem(indices); it != nil && it.Reset != nil {
			if err := it.Reset(); err != nil {
				u.statusMsg = "Reset failed: " + err.Error()
				u.statusIsError = true
			} else {
				u.statusMsg = fmt.Sprintf("Reset %s -> %s", it.JSONKey, it.DefaultValue)
				u.statusIsError = false
			}
		}
	}

	if u.requestRender != nil {
		u.requestRender()
	}
}

func (u *UpiSettingsMenu) findByID(id string) *upiSettingItem {
	for i := range u.items {
		if u.items[i].ID == id {
			return &u.items[i]
		}
	}
	return nil
}

func cycleChoice(choices []string, current string, delta int) string {
	if len(choices) == 0 {
		return current
	}
	idx := 0
	for i, c := range choices {
		if c == current {
			idx = i
			break
		}
	}
	return choices[(idx+delta+len(choices))%len(choices)]
}

func (u *UpiSettingsMenu) activateCurrentItem(indices []int) {
	it := u.currentItem(indices)
	if it == nil {
		return
	}
	switch it.Kind {
	case upiSettingBool:
		cur := it.Get()
		next := "true"
		if cur == "true" {
			next = "false"
		}
		if err := it.Set(next); err != nil {
			u.statusMsg = "Save failed: " + err.Error()
			u.statusIsError = true
		} else {
			u.statusMsg = fmt.Sprintf("Saved %s = %s", it.JSONKey, next)
			u.statusIsError = false
		}
	case upiSettingChoice:
		if len(it.Choices) == 0 {
			return
		}
		cur := it.Get()
		u.adjustMode = true
		u.adjustItemID = it.ID
		u.adjustOrigVal = cur
		u.adjustCurVal = cur
		u.statusMsg = "Use ←/→ to change " + it.Label + " — Enter to save, Esc to cancel"
		u.statusIsError = false
	case upiSettingText:
		u.editMode = true
		u.editItemID = it.ID
		cur := it.Get()
		if cur == "(unset)" {
			cur = ""
		}
		u.editBuf = cur
		u.statusMsg = "Editing " + it.JSONKey + " — Enter to save, Esc to cancel"
		u.statusIsError = false
	}
}

func isPrintableInput(s string) bool {
	if s == "" || strings.HasPrefix(s, "\x1b") {
		return false
	}
	for _, r := range s {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

// Render draws the fullscreen OMP-style Obsidian & Gold settings menu.
func (u *UpiSettingsMenu) Render(width int) []string {
	if width < 24 {
		width = 24
	}
	rows := 24
	if u.rowsFn != nil {
		if r := u.rowsFn(); r > 0 {
			rows = r
		}
	}
	if rows < 10 {
		rows = 10
	}

	accent := "\x1b[38;2;212;169;83m" // brushed µPi gold
	accentBold := "\x1b[1;38;2;212;169;83m"
	pillActive := "\x1b[1;38;2;18;18;20;48;2;212;169;83m"
	dim := "\x1b[38;2;130;132;140m"
	text := "\x1b[38;2;228;228;232m"
	valueFg := "\x1b[38;2;126;214;168m"
	errFg := "\x1b[38;2;235;111;146m"
	border := "\x1b[38;2;72;74;82m"
	selBg := "\x1b[48;2;36;36;40m"
	rst := "\x1b[0m"

	innerW := width - 2
	if innerW < 10 {
		innerW = 10
	}

	frameLine := func(content string) string {
		vis := widthx.VisibleWidth(content)
		if vis > innerW {
			content = widthx.TruncateToWidth(content, innerW, "…", false)
			vis = widthx.VisibleWidth(content)
		}
		pad := innerW - vis
		if pad < 0 {
			pad = 0
		}
		return border + "│" + rst + content + strings.Repeat(" ", pad) + border + "│" + rst
	}

	// Top border with title
	title := " µPi Settings "
	rightHint := " [/ search · Esc close] "
	if u.searchMode {
		rightHint = fmt.Sprintf(" [search: %s▌] ", u.searchQuery)
	} else if u.searchQuery != "" {
		rightHint = fmt.Sprintf(" [filter: %q · Esc clear] ", u.searchQuery)
	}
	dashCount := innerW - widthx.VisibleWidth(title) - widthx.VisibleWidth(rightHint) - 1
	if dashCount < 1 {
		dashCount = 1
	}
	topLine := border + "╭─" + rst + accentBold + title + rst + border + strings.Repeat("─", dashCount) + rst + dim + rightHint + rst + border + "╮" + rst
	if widthx.VisibleWidth(topLine) > width {
		topLine = widthx.TruncateToWidth(topLine, width, "", false) + rst
	}

	// Category tab bar
	var tabBuf strings.Builder
	tabBuf.WriteByte(' ')
	for i, name := range upiSettingsCategories {
		label := fmt.Sprintf(" %d:%s ", i+1, name)
		if u.searchQuery == "" && i == u.activeCat {
			tabBuf.WriteString(pillActive + label + rst + " ")
		} else {
			tabBuf.WriteString(dim + label + rst + " ")
		}
	}
	tabLine := frameLine(tabBuf.String())
	sepLine := border + "├" + strings.Repeat("─", innerW) + "┤" + rst

	// Body height: reserve 3 top lines (top, tabs, sep) + 5 bottom lines (sep, desc title, desc line, status, bottom)
	bodyH := rows - 8
	if bodyH < 3 {
		bodyH = 3
	}

	indices := u.filteredItems()
	u.clampSelection(len(indices))
	if u.selected < u.scrollOffset {
		u.scrollOffset = u.selected
	}
	if u.selected >= u.scrollOffset+bodyH {
		u.scrollOffset = u.selected - bodyH + 1
	}
	if u.scrollOffset < 0 {
		u.scrollOffset = 0
	}

	lines := make([]string, 0, rows)
	lines = append(lines, topLine, tabLine, sepLine)

	if len(indices) == 0 {
		lines = append(lines, frameLine("  "+dim+"No matching settings found. Press Esc to clear search."+rst))
		for i := 1; i < bodyH; i++ {
			lines = append(lines, frameLine(""))
		}
	} else {
		for row := 0; row < bodyH; row++ {
			idxPos := u.scrollOffset + row
			if idxPos >= len(indices) {
				lines = append(lines, frameLine(""))
				continue
			}
			it := &u.items[indices[idxPos]]
			isSel := idxPos == u.selected
			val := it.Get()
			modified := val != it.DefaultValue

			prefix := "   "
			if isSel {
				prefix = " " + accentBold + "❯ " + rst
			}
			catBadge := ""
			if u.searchQuery != "" {
				catBadge = dim + "[" + upiSettingsCategories[it.Category] + "] " + rst
			}
			modMark := ""
			if modified {
				modMark = accent + "*" + rst
			}

			valDisplay := val
			valColor := valueFg
			if u.editMode && u.editItemID == it.ID {
				valDisplay = "[" + u.editBuf + "▌]"
				valColor = accentBold
			} else if u.adjustMode && u.adjustItemID == it.ID {
				valDisplay = fmt.Sprintf("◀ %s ▶", u.adjustCurVal)
				valColor = accentBold
			} else if isSel {
				if it.Kind == upiSettingText {
					valDisplay = fmt.Sprintf("[Enter edit] %s", val)
				} else if it.Kind == upiSettingChoice {
					valDisplay = fmt.Sprintf("[Enter] %s", val)
				} else {
					valDisplay = fmt.Sprintf("[Enter toggle] %s", val)
				}
			}

			leftStr := prefix + catBadge + text + it.Label + rst + modMark
			rightStr := valColor + valDisplay + rst + " "
			leftW := widthx.VisibleWidth(leftStr)
			rightW := widthx.VisibleWidth(rightStr)
			gap := innerW - leftW - rightW
			if gap < 2 {
				maxLeft := innerW - rightW - 2
				if maxLeft < 8 {
					maxLeft = 8
				}
				leftStr = widthx.TruncateToWidth(leftStr, maxLeft, "…", false) + rst
				gap = innerW - widthx.VisibleWidth(leftStr) - rightW
				if gap < 1 {
					gap = 1
				}
			}
			rowStr := leftStr + strings.Repeat(" ", gap) + rightStr
			if isSel {
				rowStr = selBg + rowStr + rst
			}
			lines = append(lines, frameLine(rowStr))
		}
	}

	// Description & key panel
	lines = append(lines, sepLine)
	if cur := u.currentItem(indices); cur != nil {
		keyPart := dim + "key: " + cur.JSONKey + "  (default: " + cur.DefaultValue + ")" + rst
		headerLeft := " " + accentBold + cur.Label + rst
		gap := innerW - widthx.VisibleWidth(headerLeft) - widthx.VisibleWidth(keyPart) - 1
		if gap < 2 {
			gap = 2
		}
		lines = append(lines, frameLine(headerLeft+strings.Repeat(" ", gap)+keyPart))
		lines = append(lines, frameLine(" "+dim+cur.Description+rst))
	} else {
		lines = append(lines, frameLine(""))
		lines = append(lines, frameLine(""))
	}

	// Status / flash line
	if u.statusMsg != "" {
		col := accent
		if u.statusIsError {
			col = errFg
		}
		lines = append(lines, frameLine(" "+col+u.statusMsg+rst))
	} else {
		lines = append(lines, frameLine(" "+dim+fmt.Sprintf("Category %d/%d · %d setting(s) shown · changes save immediately to settings.json",
			u.activeCat+1, len(upiSettingsCategories), len(indices))+rst))
	}

	// Bottom border with key hints
	footer := " ←→ tab · ↑↓ select · Enter edit/toggle · / search · r reset · Esc close "
	if u.adjustMode {
		footer = " ←→ change value · Enter save · Esc cancel "
	} else if u.editMode {
		footer = " type value · Enter save · Esc cancel "
	}
	fDash := innerW - widthx.VisibleWidth(footer) - 1
	if fDash < 1 {
		fDash = 1
	}
	bottomLine := border + "╰─" + rst + dim + footer + rst + border + strings.Repeat("─", fDash) + "╯" + rst
	if widthx.VisibleWidth(bottomLine) > width {
		bottomLine = widthx.TruncateToWidth(bottomLine, width, "", false) + rst
	}
	lines = append(lines, bottomLine)

	u.dirty = false
	return lines
}

// buildUpiSettingsItems constructs all 7 categories of settings with live getters, setters, and reset handlers.
func buildUpiSettingsItems(m *InteractiveMode, sm *SettingsManager) []upiSettingItem {
	themes := availableSettingsThemes()
	if len(themes) == 0 {
		themes = []string{"upi-dark", "dark", "light", "system"}
	}
	modelChoices := []string{"(inherit)"}
	if m != nil && m.opts.ModelRegistry != nil {
		for _, entry := range m.opts.ModelRegistry.GetAvailable() {
			if entry.ProviderID != "" && entry.ModelID != "" {
				modelChoices = append(modelChoices, entry.ProviderID+"/"+entry.ModelID)
			}
		}
	}

	boolGet := func(fn func() bool) func() string {
		return func() string { return boolSettingValue(fn()) }
	}
	boolSet := func(fn func(bool) error) func(string) error {
		return func(v string) error { return fn(v == "true") }
	}
	extraBoolItem := func(id string, cat int, label, jsonKey, desc string, def bool, path ...string) upiSettingItem {
		return upiSettingItem{
			ID:           id,
			Category:     cat,
			Label:        label,
			JSONKey:      jsonKey,
			Description:  desc,
			DefaultValue: boolSettingValue(def),
			Kind:         upiSettingBool,
			Get:          func() string { return boolSettingValue(sm.GetExtraBool(def, path...)) },
			Set:          func(v string) error { return sm.SetExtraPath(v == "true", path...) },
			Reset:        func() error { return sm.SetExtraPath(nil, path...) },
		}
	}
	extraIntChoiceItem := func(id string, cat int, label, jsonKey, desc string, def int, choices []string, path ...string) upiSettingItem {
		return upiSettingItem{
			ID:           id,
			Category:     cat,
			Label:        label,
			JSONKey:      jsonKey,
			Description:  desc,
			DefaultValue: strconv.Itoa(def),
			Kind:         upiSettingChoice,
			Choices:      choices,
			Get:          func() string { return strconv.Itoa(sm.GetExtraInt(def, path...)) },
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetExtraPath(n, path...)
			},
			Reset: func() error { return sm.SetExtraPath(nil, path...) },
		}
	}

	return []upiSettingItem{
		// ==================== 1. DISPLAY ====================
		{
			ID:           "theme",
			Category:     0,
			Label:        "Theme",
			JSONKey:      "theme",
			Description:  "Color theme for the TUI (default: upi-dark). Previews live as you cycle.",
			DefaultValue: "upi-dark",
			Kind:         upiSettingChoice,
			Choices:      themes,
			Get: func() string {
				if t := sm.GetTheme(); t != "" {
					return t
				}
				return "upi-dark"
			},
			OnPreview: func(v string) {
				if m != nil {
					m.previewTheme(v)
				}
			},
			Set: func(v string) error {
				if err := sm.SetTheme(v); err != nil {
					return err
				}
				if m != nil {
					m.previewTheme(v)
				}
				return nil
			},
			Reset: func() error {
				if err := sm.SetTheme("upi-dark"); err != nil {
					return err
				}
				if m != nil {
					m.previewTheme("upi-dark")
				}
				return nil
			},
		},
		{
			ID:           "upi-live-activity",
			Category:     0,
			Label:        "Live Activity drawer on start",
			JSONKey:      "upi.liveActivityExpanded",
			Description:  "Whether the Live Activity drawer (Alt+A) starts expanded when launching µPi.",
			DefaultValue: "true",
			Kind:         upiSettingBool,
			Get:          func() string { return boolSettingValue(sm.GetLiveActivityExpanded()) },
			Set: func(v string) error {
				on := v == "true"
				if err := sm.SetExtraPath(on, "upi", "liveActivityExpanded"); err != nil {
					return err
				}
				if m != nil && m.upiLiveHUD != nil {
					m.upiLiveHUD.SetExpanded(on)
				}
				return nil
			},
			Reset: func() error {
				if err := sm.SetExtraPath(nil, "upi", "liveActivityExpanded"); err != nil {
					return err
				}
				if m != nil && m.upiLiveHUD != nil {
					m.upiLiveHUD.SetExpanded(true)
				}
				return nil
			},
		},
		{
			ID:           "upi-hub-view",
			Category:     0,
			Label:        "Hub default view",
			JSONKey:      "upi.hubDefaultView",
			Description:  "Default view when opening Fullscreen Hub (Alt+J): Hydra split-grid or classic list.",
			DefaultValue: "grid",
			Kind:         upiSettingChoice,
			Choices:      []string{"grid", "list"},
			Get:          func() string { return sm.GetHubDefaultView() },
			Set:          func(v string) error { return sm.SetExtraPath(v, "upi", "hubDefaultView") },
			Reset:        func() error { return sm.SetExtraPath(nil, "upi", "hubDefaultView") },
		},
		{
			ID:           "collapse-tool-calls",
			Category:     0,
			Label:        "Collapse tool calls",
			JSONKey:      "collapseToolCalls",
			Description:  "Collapse verbose tool call outputs into compact one-line summaries (Ctrl+O expands).",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetCollapseToolCalls),
			Set:          boolSet(sm.SetCollapseToolCalls),
			Reset:        func() error { return sm.SetCollapseToolCalls(false) },
		},
		{
			ID:           "collapse-thinking",
			Category:     0,
			Label:        "Collapse thinking blocks",
			JSONKey:      "collapseThinking",
			Description:  "Collapse reasoning/thinking blocks by default while keeping them expandable.",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetCollapseThinking),
			Set:          boolSet(sm.SetCollapseThinking),
			Reset:        func() error { return sm.SetCollapseThinking(false) },
		},
		{
			ID:           "hide-thinking",
			Category:     0,
			Label:        "Hide thinking blocks",
			JSONKey:      "hideThinkingBlock",
			Description:  "Completely hide model thinking blocks from the chat transcript view.",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetHideThinkingBlock),
			Set:          boolSet(sm.SetHideThinkingBlock),
			Reset:        func() error { return sm.SetHideThinkingBlock(false) },
		},
		{
			ID:           "show-images",
			Category:     0,
			Label:        "Show inline images",
			JSONKey:      "terminal.showImages",
			Description:  "Render inline images in terminals that support Kitty/iTerm2 graphics protocols.",
			DefaultValue: "true",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetShowImages),
			Set:          boolSet(sm.SetShowImages),
			Reset:        func() error { return sm.SetShowImages(true) },
		},
		{
			ID:           "auto-resize-images",
			Category:     0,
			Label:        "Auto-resize images",
			JSONKey:      "images.autoResize",
			Description:  "Automatically downscale oversized images before sending to vision models.",
			DefaultValue: "true",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetImageAutoResize),
			Set:          boolSet(sm.SetImageAutoResize),
			Reset:        func() error { return sm.SetImageAutoResize(true) },
		},
		{
			ID:           "block-images",
			Category:     0,
			Label:        "Block images from model",
			JSONKey:      "images.blockImages",
			Description:  "Prevent image attachments from being sent to LLM providers.",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetBlockImages),
			Set:          boolSet(sm.SetBlockImages),
			Reset:        func() error { return sm.SetBlockImages(false) },
		},
		{
			ID:           "mermaid-mode",
			Category:     0,
			Label:        "Mermaid rendering",
			JSONKey:      "markdown.mermaid",
			Description:  "When Mermaid fenced blocks render as ASCII diagrams: streaming, final, or off.",
			DefaultValue: "streaming",
			Kind:         upiSettingChoice,
			Choices:      []string{"streaming", "final", "off"},
			Get:          func() string { return string(sm.GetMermaidRenderingMode()) },
			Set:          func(v string) error { return sm.SetMermaidRenderingMode(MermaidRenderingMode(v)) },
			Reset:        func() error { return sm.SetMermaidRenderingMode(MermaidRenderingStreaming) },
		},
		{
			ID:           "tui-mode",
			Category:     0,
			Label:        "TUI mode",
			JSONKey:      "tuiMode",
			Description:  "Terminal layout mode: regular scrollback or fullscreen alternate screen.",
			DefaultValue: "regular",
			Kind:         upiSettingChoice,
			Choices:      []string{"regular", "fullscreen"},
			Get:          func() string { return string(sm.GetTuiMode()) },
			Set:          func(v string) error { return sm.SetTuiMode(tui.TuiMode(v)) },
			Reset:        func() error { return sm.SetTuiMode(tui.TuiMode("regular")) },
		},
		{
			ID:           "show-nyan-cat",
			Category:     0,
			Label:        "Show Nyan Cat widget",
			JSONKey:      "showNyanCat",
			Description:  "Display the animated Nyan Cat indicator during long autonomous runs.",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetShowNyanCat),
			Set:          boolSet(sm.SetShowNyanCat),
			Reset:        func() error { return sm.SetShowNyanCat(false) },
		},
		{
			ID:           "quiet-startup",
			Category:     0,
			Label:        "Quiet startup",
			JSONKey:      "quietStartup",
			Description:  "Reduce startup banner verbosity (false, header, or true).",
			DefaultValue: "false",
			Kind:         upiSettingChoice,
			Choices:      []string{"false", "header", "true"},
			Get:          func() string { return sm.GetQuietStartup().String() },
			Set: func(v string) error {
				switch v {
				case "true":
					return sm.SetQuietStartup(QuietStartupTrue)
				case "header":
					return sm.SetQuietStartup(QuietStartupHeader)
				default:
					return sm.SetQuietStartup(QuietStartupFalse)
				}
			},
			Reset: func() error { return sm.SetQuietStartup(QuietStartupFalse) },
		},
		{
			ID:           "hardware-cursor",
			Category:     0,
			Label:        "Show hardware cursor",
			JSONKey:      "showHardwareCursor",
			Description:  "Show the terminal's native hardware cursor inside the editor.",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetShowHardwareCursor),
			Set:          boolSet(sm.SetShowHardwareCursor),
			Reset:        func() error { return sm.SetShowHardwareCursor(false) },
		},
		{
			ID:           "fullscreen-scrollbar",
			Category:     0,
			Label:        "Fullscreen scrollbar",
			JSONKey:      "fullscreen.scrollbar",
			Description:  "Scrollbar visibility in fullscreen TUI mode: auto, always, or never.",
			DefaultValue: "auto",
			Kind:         upiSettingChoice,
			Choices:      []string{"auto", "always", "never"},
			Get:          func() string { return sm.GetFullscreenScrollbar() },
			Set:          func(v string) error { return sm.SetFullscreenScrollbar(v) },
			Reset:        func() error { return sm.SetFullscreenScrollbar("auto") },
		},
		{
			ID:           "fullscreen-copy",
			Category:     0,
			Label:        "Fullscreen copy on select",
			JSONKey:      "fullscreen.copyOnSelect",
			Description:  "Automatically copy selected text to clipboard in fullscreen mode.",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetFullscreenCopyOnSelect),
			Set:          boolSet(sm.SetFullscreenCopyOnSelect),
			Reset:        func() error { return sm.SetFullscreenCopyOnSelect(false) },
		},
		{
			ID:           "editor-padding-x",
			Category:     0,
			Label:        "Editor horizontal padding",
			JSONKey:      "editorPaddingX",
			Description:  "Left/right padding (in cells) inside the input editor (0-3).",
			DefaultValue: "0",
			Kind:         upiSettingChoice,
			Choices:      []string{"0", "1", "2", "3"},
			Get:          func() string { return strconv.Itoa(sm.GetEditorPaddingX()) },
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetEditorPaddingX(n)
			},
			Reset: func() error { return sm.SetEditorPaddingX(0) },
		},
		{
			ID:           "image-width-cells",
			Category:     0,
			Label:        "Inline image width (cells)",
			JSONKey:      "terminal.imageWidthCells",
			Description:  "Maximum width in terminal cells for inline rendered images.",
			DefaultValue: "60",
			Kind:         upiSettingChoice,
			Choices:      []string{"40", "60", "80", "100", "120"},
			Get:          func() string { return strconv.Itoa(sm.GetImageWidthCells()) },
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetImageWidthCells(n)
			},
			Reset: func() error { return sm.SetImageWidthCells(60) },
		},

		// ==================== 2. MODELS & CONTEXT ====================
		{
			ID:           "thinking-level",
			Category:     1,
			Label:        "Default thinking level",
			JSONKey:      "defaultThinkingLevel",
			Description:  "Global default reasoning effort when starting a new session.",
			DefaultValue: "medium",
			Kind:         upiSettingChoice,
			Choices:      []string{"off", "minimal", "low", "medium", "high", "xhigh"},
			Get: func() string {
				if lv := string(sm.GetDefaultThinkingLevel()); lv != "" {
					return lv
				}
				return "medium"
			},
			Set:   func(v string) error { return sm.SetDefaultThinkingLevel(ai.ThinkingLevel(v)) },
			Reset: func() error { return sm.SetDefaultThinkingLevel("medium") },
		},
		{
			ID:           "autocompact",
			Category:     1,
			Label:        "Auto-compaction",
			JSONKey:      "compaction.enabled",
			Description:  "Automatically compact older turns into a summary when nearing the context limit.",
			DefaultValue: "true",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetCompactionEnabled),
			Set:          boolSet(sm.SetCompactionEnabled),
			Reset:        func() error { return sm.SetCompactionEnabled(true) },
		},
		{
			ID:           "compaction-limit",
			Category:     1,
			Label:        "Compaction context cap",
			JSONKey:      "compaction.maxContextTokens",
			Description:  "Optional cap (in tokens) at which auto-compaction triggers (0 = full model window).",
			DefaultValue: "0",
			Kind:         upiSettingChoice,
			Choices:      []string{"0", "32000", "64000", "128000", "200000"},
			Get: func() string {
				v, _ := sm.GetCompactionMaxContextTokens()
				return strconv.Itoa(v)
			},
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetCompactionMaxContextTokens(n)
			},
			Reset: func() error { return sm.SetCompactionMaxContextTokens(0) },
		},
		{
			ID:           "compaction-percent",
			Category:     1,
			Label:        "Compaction context percent",
			JSONKey:      "compaction.maxContextPercent",
			Description:  "Auto-compact at % of model context window (default: 70%; 0 = full model window).",
			DefaultValue: "70",
			Kind:         upiSettingChoice,
			Choices:      []string{"0", "50", "60", "70", "75", "80", "85", "90"},
			Get: func() string {
				v, _ := sm.GetCompactionMaxContextPercent()
				return strconv.Itoa(v)
			},
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetCompactionMaxContextPercent(n)
			},
			Reset: func() error { return sm.SetCompactionMaxContextPercent(70) },
		},
		{
			ID:           "compaction-reserve",
			Category:     1,
			Label:        "Compaction reserve tokens",
			JSONKey:      "compaction.reserveTokens",
			Description:  "Headroom tokens reserved for model output before auto-compaction triggers.",
			DefaultValue: "16384",
			Kind:         upiSettingChoice,
			Choices:      []string{"8000", "16384", "24000", "32000"},
			Get: func() string {
				v, _ := sm.GetCompactionReserveTokens()
				return strconv.Itoa(v)
			},
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetCompactionReserveTokens(n)
			},
			Reset: func() error { return sm.SetCompactionReserveTokens(16384) },
		},
		{
			ID:           "compaction-keep-recent",
			Category:     1,
			Label:        "Compaction keep-recent tokens",
			JSONKey:      "compaction.keepRecentTokens",
			Description:  "Recent conversation tokens kept verbatim when compacting older turns.",
			DefaultValue: "20000",
			Kind:         upiSettingChoice,
			Choices:      []string{"10000", "20000", "32000", "48000"},
			Get: func() string {
				v, _ := sm.GetCompactionKeepRecentTokens()
				return strconv.Itoa(v)
			},
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetCompactionKeepRecentTokens(n)
			},
			Reset: func() error { return sm.SetCompactionKeepRecentTokens(20000) },
		},
		extraIntChoiceItem(
			"upi-max-tokens", 1,
			"Default session token budget", "upi.maxTokens",
			"Opt-in total token cap per session (0 = off; same as --max-tokens).",
			0, []string{"0", "1000000", "2000000", "4000000", "8000000"},
			"upi", "maxTokens",
		),
		extraIntChoiceItem(
			"upi-token-meter-interval", 1,
			"Per-turn resource meter interval", "upi.tokenMeterInterval",
			"Append a 1-line context/token/cost/time meter to the model every N tool turns (1 = every turn, 0 = off).",
			1, []string{"1", "5", "10", "0"},
			"upi", "tokenMeterInterval",
		),
		{
			ID:           "cache-warming",
			Category:     1,
			Label:        "Cache warming mode",
			JSONKey:      "cacheWarming.mode",
			Description:  "Keep provider prompt caches warm during idle pauses.",
			DefaultValue: "off",
			Kind:         upiSettingChoice,
			Choices:      []string{"off", "auto", "on"},
			Get:          func() string { return string(sm.GetCacheWarmingMode()) },
			Set:          func(v string) error { return sm.SetCacheWarmingMode(CacheWarmingMode(v)) },
			Reset:        func() error { return sm.SetCacheWarmingMode("off") },
		},
		{
			ID:           "cache-miss-notices",
			Category:     1,
			Label:        "Show cache-miss notices",
			JSONKey:      "showCacheMissNotices",
			Description:  "Show a notice when a turn misses the provider prompt cache.",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetShowCacheMissNotices),
			Set:          boolSet(sm.SetShowCacheMissNotices),
			Reset:        func() error { return sm.SetShowCacheMissNotices(false) },
		},
		{
			ID:           "transport",
			Category:     1,
			Label:        "Streaming transport",
			JSONKey:      "transport",
			Description:  "Network transport protocol for LLM streaming (sse or websocket).",
			DefaultValue: "sse",
			Kind:         upiSettingChoice,
			Choices:      []string{"sse", "websocket", "auto"},
			Get:          func() string { return sm.GetTransport() },
			Set:          func(v string) error { return sm.SetTransport(v) },
			Reset:        func() error { return sm.SetTransport("sse") },
		},
		{
			ID:           "http-idle-timeout",
			Category:     1,
			Label:        "HTTP idle timeout (ms)",
			JSONKey:      "httpIdleTimeoutMs",
			Description:  "Streaming idle timeout in milliseconds (raise for slow local Radiance/vLLM models).",
			DefaultValue: "120000",
			Kind:         upiSettingChoice,
			Choices:      []string{"30000", "60000", "120000", "300000", "600000"},
			Get: func() string {
				v, _ := sm.GetHttpIdleTimeoutMs()
				return strconv.Itoa(v)
			},
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetHttpIdleTimeoutMs(float64(n))
			},
			Reset: func() error { return sm.SetHttpIdleTimeoutMs(120000) },
		},

		// ==================== 3. SUBAGENTS ====================
		extraIntChoiceItem(
			"subagents-max-concurrent", 2,
			"Max concurrent subagents", "subagents.maxConcurrent",
			"Maximum simultaneously running subagents per root session (applies to /swarm, /teamwork, /hydra).",
			8, []string{"2", "4", "6", "8", "10", "12", "16"},
			"subagents", "maxConcurrent",
		),
		extraIntChoiceItem(
			"subagents-max-depth", 2,
			"Max nesting depth", "subagents.maxDepth",
			"Maximum subagent nesting depth (root=0 -> 1 -> 2 -> 3).",
			3, []string{"1", "2", "3", "4", "5"},
			"subagents", "maxDepth",
		),
		extraBoolItem(
			"subagents-cache-reuse", 2,
			"Forked subagent cache reuse", "subagents.cacheReuse",
			"Allow forked subagents to reuse the parent conversation prefix for provider KV-cache hits.",
			true, "subagents", "cacheReuse",
		),
		{
			ID:           "subagents-tier-fast",
			Category:     2,
			Label:        "Tier model: fast",
			JSONKey:      "subagents.tiers.fast",
			Description:  "Model used when a subagent requests the 'fast' tier (or inherit parent model).",
			DefaultValue: "(inherit)",
			Kind:         upiSettingChoice,
			Choices:      modelChoices,
			Get:          func() string { return sm.GetExtraString("(inherit)", "subagents", "tiers", "fast") },
			Set: func(v string) error {
				if v == "(inherit)" {
					return sm.SetExtraPath(nil, "subagents", "tiers", "fast")
				}
				return sm.SetExtraPath(v, "subagents", "tiers", "fast")
			},
			Reset: func() error { return sm.SetExtraPath(nil, "subagents", "tiers", "fast") },
		},
		{
			ID:           "subagents-tier-balanced",
			Category:     2,
			Label:        "Tier model: balanced",
			JSONKey:      "subagents.tiers.balanced",
			Description:  "Model used when a subagent requests the 'balanced' tier (or inherit parent model).",
			DefaultValue: "(inherit)",
			Kind:         upiSettingChoice,
			Choices:      modelChoices,
			Get:          func() string { return sm.GetExtraString("(inherit)", "subagents", "tiers", "balanced") },
			Set: func(v string) error {
				if v == "(inherit)" {
					return sm.SetExtraPath(nil, "subagents", "tiers", "balanced")
				}
				return sm.SetExtraPath(v, "subagents", "tiers", "balanced")
			},
			Reset: func() error { return sm.SetExtraPath(nil, "subagents", "tiers", "balanced") },
		},
		{
			ID:           "subagents-tier-strong",
			Category:     2,
			Label:        "Tier model: strong",
			JSONKey:      "subagents.tiers.strong",
			Description:  "Model used when a subagent requests the 'strong' tier (or inherit parent model).",
			DefaultValue: "(inherit)",
			Kind:         upiSettingChoice,
			Choices:      modelChoices,
			Get:          func() string { return sm.GetExtraString("(inherit)", "subagents", "tiers", "strong") },
			Set: func(v string) error {
				if v == "(inherit)" {
					return sm.SetExtraPath(nil, "subagents", "tiers", "strong")
				}
				return sm.SetExtraPath(v, "subagents", "tiers", "strong")
			},
			Reset: func() error { return sm.SetExtraPath(nil, "subagents", "tiers", "strong") },
		},

		// ==================== 4. WORKFLOWS ====================
		extraIntChoiceItem(
			"wf-swarm-concurrent", 3,
			"/swarm max concurrent workers", "workflows.swarm.maxConcurrent",
			"Maximum worker units running in parallel during /swarm fan-out.",
			8, []string{"2", "4", "6", "8", "10", "12", "16"},
			"workflows", "swarm", "maxConcurrent",
		),
		extraIntChoiceItem(
			"wf-swarm-retries", 3,
			"/swarm max retries", "workflows.swarm.maxRetries",
			"Automatic retry attempts for failed /swarm work units (0 disables retries).",
			1, []string{"0", "1", "2", "3", "5"},
			"workflows", "swarm", "maxRetries",
		),
		extraBoolItem(
			"wf-swarm-auditor", 3,
			"/swarm adversarial auditor", "workflows.swarm.runAuditorAgent",
			"Run an independent adversarial auditor during swarm_collect synthesis.",
			true, "workflows", "swarm", "runAuditorAgent",
		),
		extraIntChoiceItem(
			"wf-hydra-peers", 3,
			"/hydra default peers", "workflows.hydra.defaultPeers",
			"Default number of parallel research peers when running /hydra <question> without a count.",
			3, []string{"2", "3", "4", "5", "6", "7", "8"},
			"workflows", "hydra", "defaultPeers",
		),
		extraIntChoiceItem(
			"wf-goal-duration", 3,
			"/goal default max duration (min)", "workflows.goal.maxDurationMin",
			"Optional wall-clock limit in minutes for /goal runs (0 = unlimited).",
			0, []string{"0", "30", "60", "120", "240"},
			"workflows", "goal", "maxDurationMin",
		),
		extraBoolItem(
			"wf-goal-verifier", 3,
			"/goal independent verifier", "workflows.goal.runVerifierAgent",
			"Run an independent verifier subagent when /goal claims completion.",
			true, "workflows", "goal", "runVerifierAgent",
		),
		extraIntChoiceItem(
			"wf-teamwork-workers", 3,
			"/teamwork max workers", "workflows.teamwork.maxWorkers",
			"Suggested maximum parallel worker subagents for /teamwork orchestrators.",
			4, []string{"2", "3", "4", "6", "8"},
			"workflows", "teamwork", "maxWorkers",
		),
		extraBoolItem(
			"wf-teamwork-automerge", 3,
			"/teamwork auto squash-merge", "workflows.teamwork.autoSquashMerge",
			"Allow /teamwork orchestrator to auto squash-merge verified worker worktrees.",
			true, "workflows", "teamwork", "autoSquashMerge",
		),
		{
			ID:           "checks-enabled",
			Category:     3,
			Label:        "Background checks after edits",
			JSONKey:      "checks.enabled",
			Description:  "Run background compiler/linter checks automatically after file edits.",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetChecksEnabled),
			Set:          boolSet(sm.SetChecksEnabled),
			Reset:        func() error { return sm.SetChecksEnabled(false) },
		},

		// ==================== 5. TOOLS & WEB ====================
		extraBoolItem(
			"websearch-enabled", 4,
			"Web search enabled", "webSearch.enabled",
			"Enable zero-config web_search and SSRF-hardened web_fetch tools (restart session to reload).",
			true, "webSearch", "enabled",
		),
		{
			ID:           "websearch-searxng-url",
			Category:     4,
			Label:        "SearXNG endpoint URL",
			JSONKey:      "webSearch.searxngUrl",
			Description:  "Optional self-hosted SearXNG URL (leave unset for zero-config DuckDuckGo + Wikipedia).",
			DefaultValue: "(unset)",
			Kind:         upiSettingText,
			Get:          func() string { return sm.GetExtraString("(unset)", "webSearch", "searxngUrl") },
			Set: func(v string) error {
				if strings.TrimSpace(v) == "" {
					return sm.SetExtraPath(nil, "webSearch", "searxngUrl")
				}
				return sm.SetExtraPath(strings.TrimSpace(v), "webSearch", "searxngUrl")
			},
			Reset: func() error { return sm.SetExtraPath(nil, "webSearch", "searxngUrl") },
		},
		extraBoolItem(
			"chatrecall-enabled", 4,
			"Chat Recall (chat_search / chat_read)", "chatRecall.enabled",
			"Allow on-demand search & read of compacted turns from the current active branch.",
			true, "chatRecall", "enabled",
		),
		extraIntChoiceItem(
			"chatrecall-maxchars", 4,
			"Chat Recall default read budget", "chatRecall.defaultMaxChars",
			"Default character budget for chat_read responses (hard-capped at 16000).",
			6000, []string{"4000", "6000", "10000", "16000"},
			"chatRecall", "defaultMaxChars",
		),
		{
			ID:           "memory-enabled",
			Category:     4,
			Label:        "Persistent /memory enabled",
			JSONKey:      "memory.json: enabled",
			Description:  "Enable opt-in persistent cross-session memory extension (/memory; stored in memory.json).",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          func() string { return boolSettingValue(memory.LoadSettings().Enabled) },
			Set:          func(v string) error { return memory.SaveEnabled(v == "true") },
			Reset:        func() error { return memory.SaveEnabled(false) },
		},
		extraBoolItem(
			"radiance-autodiscover", 4,
			"Radiance local auto-discovery", "radiance.autoDiscover",
			"Automatically probe local Radiance inference server (localhost) on startup.",
			true, "radiance", "autoDiscover",
		),
		extraBoolItem(
			"upi-loop-detector", 4,
			"Stuck tool-call loop detector", "upi.loopDetector",
			"Detect repeated identical tool calls/outputs or ping-pong loops with 1-shot nudge + hard stop.",
			true, "upi", "loopDetector",
		),
		extraBoolItem(
			"upi-turn-snapshots", 4,
			"Per-turn workspace snapshots (/undo)", "upi.turnSnapshots",
			"Checkpoint workspace files in a private shadow git repo before each turn so /undo can revert agent edits.",
			true, "upi", "turnSnapshots",
		),

		// ==================== 6. INPUT & KEYS ====================
		{
			ID:           "steering-mode",
			Category:     5,
			Label:        "Steering mode",
			JSONKey:      "steeringMode",
			Description:  "How queued mid-turn steering messages are delivered: all or one-at-a-time.",
			DefaultValue: "all",
			Kind:         upiSettingChoice,
			Choices:      []string{"all", "one-at-a-time"},
			Get:          func() string { return sm.GetSteeringMode() },
			Set:          func(v string) error { return sm.SetSteeringMode(v) },
			Reset:        func() error { return sm.SetSteeringMode("all") },
		},
		{
			ID:           "followup-mode",
			Category:     5,
			Label:        "Follow-up mode",
			JSONKey:      "followUpMode",
			Description:  "How queued follow-up messages are delivered after a turn finishes.",
			DefaultValue: "all",
			Kind:         upiSettingChoice,
			Choices:      []string{"all", "one-at-a-time"},
			Get:          func() string { return sm.GetFollowUpMode() },
			Set:          func(v string) error { return sm.SetFollowUpMode(v) },
			Reset:        func() error { return sm.SetFollowUpMode("all") },
		},
		{
			ID:           "double-escape",
			Category:     5,
			Label:        "Double-Escape action",
			JSONKey:      "doubleEscapeAction",
			Description:  "Action triggered by pressing Escape twice quickly on an empty prompt.",
			DefaultValue: "tree",
			Kind:         upiSettingChoice,
			Choices:      []string{"tree", "fork", "none"},
			Get:          func() string { return sm.GetDoubleEscapeAction() },
			Set:          func(v string) error { return sm.SetDoubleEscapeAction(v) },
			Reset:        func() error { return sm.SetDoubleEscapeAction("tree") },
		},
		{
			ID:           "skill-commands",
			Category:     5,
			Label:        "Enable skill slash commands",
			JSONKey:      "enableSkillCommands",
			Description:  "Expose discovered skills as /skill-name commands in slash autocomplete.",
			DefaultValue: "true",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetEnableSkillCommands),
			Set:          boolSet(sm.SetEnableSkillCommands),
			Reset:        func() error { return sm.SetEnableSkillCommands(true) },
		},
		{
			ID:           "tree-filter-mode",
			Category:     5,
			Label:        "Tree filter mode",
			JSONKey:      "treeFilterMode",
			Description:  "Default entry filter in the /tree session browser.",
			DefaultValue: "default",
			Kind:         upiSettingChoice,
			Choices:      []string{"default", "no-tools", "user-only", "labeled-only", "all"},
			Get:          func() string { return sm.GetTreeFilterMode() },
			Set:          func(v string) error { return sm.SetTreeFilterMode(v) },
			Reset:        func() error { return sm.SetTreeFilterMode("default") },
		},
		{
			ID:           "autocomplete-max-visible",
			Category:     5,
			Label:        "Autocomplete max visible",
			JSONKey:      "autocompleteMaxVisible",
			Description:  "Maximum number of completion rows shown in slash/file autocomplete.",
			DefaultValue: "5",
			Kind:         upiSettingChoice,
			Choices:      []string{"5", "8", "10", "15", "20"},
			Get:          func() string { return strconv.Itoa(sm.GetAutocompleteMaxVisible()) },
			Set: func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil {
					return err
				}
				return sm.SetAutocompleteMaxVisible(n)
			},
			Reset: func() error { return sm.SetAutocompleteMaxVisible(5) },
		},

		// ==================== 7. PRIVACY & SAFETY ====================
		{
			ID:           "project-trust",
			Category:     6,
			Label:        "Default project trust",
			JSONKey:      "defaultProjectTrust",
			Description:  "Trust policy for untrusted workspace extensions/scripts: ask, always, or never.",
			DefaultValue: "ask",
			Kind:         upiSettingChoice,
			Choices:      []string{"ask", "always", "never"},
			Get:          func() string { return string(sm.GetDefaultProjectTrust()) },
			Set:          func(v string) error { return sm.SetDefaultProjectTrust(DefaultProjectTrust(v)) },
			Reset:        func() error { return sm.SetDefaultProjectTrust(DefaultProjectTrust("ask")) },
		},
		{
			ID:           "mask-secret-input",
			Category:     6,
			Label:        "Mask secret input",
			JSONKey:      "maskSecretInput",
			Description:  "Mask API keys and secret tokens typed into interactive prompts.",
			DefaultValue: "true",
			Kind:         upiSettingBool,
			Get:          func() string { return boolSettingValue(sm.GetSettings().GetMaskSecretInput()) },
			Set:          boolSet(sm.SetMaskSecretInput),
			Reset:        func() error { return sm.SetMaskSecretInput(true) },
		},
		{
			ID:           "install-telemetry",
			Category:     6,
			Label:        "Install telemetry",
			JSONKey:      "enableInstallTelemetry",
			Description:  "Send anonymous install telemetry pings (off by default).",
			DefaultValue: "false",
			Kind:         upiSettingBool,
			Get:          boolGet(sm.GetEnableInstallTelemetry),
			Set:          boolSet(sm.SetEnableInstallTelemetry),
			Reset:        func() error { return sm.SetEnableInstallTelemetry(false) },
		},
	}
}

func availableSettingsThemes() []string {
	return []string{"upi-dark", "dark", "light", "system"}
}

// runUpiFullscreenSettings opens µPi's OMP-style fullscreen categorized settings menu as an overlay
// and blocks until closed (or aborted via nested modal scope).
func (m *InteractiveMode) runUpiFullscreenSettings() {
	if m.tuiInst == nil || m.opts.SettingsManager == nil {
		return
	}
	endModal := m.beginUpiModalScope()
	defer endModal()

	finished := false
	rowsFn := func() int {
		h := m.tuiInst.Height()
		if h <= 0 {
			return 24
		}
		return h
	}
	var handle *tui.OverlayHandle
	menu := NewUpiSettingsMenu(m, m.opts.SettingsManager, rowsFn, func() {
		finished = true
	})
	spec := tui.OverlaySpec{
		Anchor:    "bottom-left",
		Width:     &tui.OverlayValue{Value: 100, Percent: true},
		MaxHeight: &tui.OverlayValue{Value: 100, Percent: true},
	}
	handle = m.tuiInst.ShowOverlay(menu, spec.Options())
	defer func() {
		if handle != nil {
			handle.Hide()
		}
		m.tuiInst.RequestRender()
	}()
	m.tuiInst.Render()

	inputCh, releaseInput := m.acquireModalInputChannel()
	defer releaseInput()
	for !finished {
		buf, ok := m.readModalInputFor(menu, inputCh)
		if !ok {
			return
		}
		for _, chunk := range dropKeyReleases(menu, []string{string(buf)}) {
			menu.HandleInput(chunk)
			if finished {
				break
			}
		}
		m.tuiInst.Render()
	}
}
