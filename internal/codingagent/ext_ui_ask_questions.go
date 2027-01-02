// µPi: native TUI dialog component for extension.AskQuestionsUIContext (ask_question, /grill-me, /plan, /goal, /teamwork).

package codingagent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

// AskQuestionsComponentOptions supplies the app actions the dialog runs while
// it owns terminal input. They stay local to AskQuestions so other dialogs keep
// their own key handling.
type AskQuestionsComponentOptions struct {
	OnToggleToolsExpanded func()
	OnToggleThinking      func()
}

// AskQuestionsComponent renders one or more structured questions in the TUI editor slot,
// supporting single-select, multi-select, recommended badges, inline write-in ("Other"), and Skip.
type AskQuestionsComponent struct {
	req           extension.AskQuestionsRequest
	step          int
	cursor        int
	selected      []map[int]bool
	writeIns      []string
	skipped       []bool
	editingWrite  bool
	writeEditor   *tui.Editor
	countdownSecs int
	countdown     *tui.CountdownTimer
	done          bool
	cancelled     bool
	focused       bool

	onToggleToolsExpanded func()
	onToggleThinking      func()
}

// NewAskQuestionsComponent creates a new structured-question dialog for req.
func NewAskQuestionsComponent(req extension.AskQuestionsRequest, opts ...AskQuestionsComponentOptions) *AskQuestionsComponent {
	n := len(req.Questions)
	sel := make([]map[int]bool, n)
	for i := range sel {
		sel[i] = make(map[int]bool)
	}
	ed := tui.NewEditor()
	c := &AskQuestionsComponent{
		req:         req,
		selected:    sel,
		writeIns:    make([]string, n),
		skipped:     make([]bool, n),
		writeEditor: ed,
	}
	if len(opts) > 0 {
		c.onToggleToolsExpanded = opts[0].OnToggleToolsExpanded
		c.onToggleThinking = opts[0].OnToggleThinking
	}
	// µPi: reuse the full multi-line wrapping tui.Editor for "Other" write-in answers so cursor
	// movement, word jumps, kill-ring, paste, and line wrapping match the main user prompt.
	ed.OnSubmit = func(text string) {
		if !c.editingWrite {
			return
		}
		c.writeIns[c.step] = text
		c.editingWrite = false
		c.writeEditor.SetFocused(false)
		if q, ok := c.currentQuestion(); ok && !q.MultiSelect && strings.TrimSpace(text) != "" {
			c.selected[c.step] = make(map[int]bool)
			c.skipped[c.step] = false
			c.advanceStep()
		}
	}
	if n == 0 {
		c.done = true
	}
	return c
}

// SetFocused implements tui.Focusable.
func (c *AskQuestionsComponent) SetFocused(focused bool) {
	c.focused = focused
	if c.writeEditor != nil {
		c.writeEditor.SetFocused(focused && c.editingWrite)
	}
}

// Invalidate implements tui.Component.
func (c *AskQuestionsComponent) Invalidate() {}

// Done reports whether the dialog has finished (submitted or cancelled).
func (c *AskQuestionsComponent) Done() bool { return c.done }

// Cancelled reports whether the user cancelled or timed out the dialog.
func (c *AskQuestionsComponent) Cancelled() bool { return c.cancelled }

// Response builds the final AskQuestionsResponse from collected answers.
func (c *AskQuestionsComponent) Response() extension.AskQuestionsResponse {
	if c.cancelled {
		return extension.AskQuestionsResponse{Cancelled: true}
	}
	answers := make([]extension.AskQuestionAnswer, len(c.req.Questions))
	for i, q := range c.req.Questions {
		ans := extension.AskQuestionAnswer{
			ID:       q.ID,
			Question: q.Question,
			Skipped:  c.skipped[i],
			WriteIn:  strings.TrimSpace(c.writeIns[i]),
		}
		if !ans.Skipped {
			for idx, opt := range q.Options {
				if c.selected[i][idx] {
					ans.Selected = append(ans.Selected, opt.Label)
				}
			}
		}
		answers[i] = ans
	}
	return extension.AskQuestionsResponse{Answers: answers}
}

// StartCountdown starts an optional dialog expiration timer matching dialogCountdown.
func (c *AskQuestionsComponent) StartCountdown(timeout time.Duration, dispatch func(func()), onTick, onExpire func()) {
	if timeout <= 0 {
		return
	}
	c.Dispose()
	c.countdown = tui.NewCountdownTimer(timeout, dispatch, func(secs int) {
		c.countdownSecs = secs
		if onTick != nil {
			onTick()
		}
	}, func() {
		if !c.done {
			c.done = true
			c.cancelled = true
		}
		if onExpire != nil {
			onExpire()
		}
	})
}

// Dispose stops any active countdown timer.
func (c *AskQuestionsComponent) Dispose() {
	if c.countdown != nil {
		c.countdown.Dispose()
		c.countdown = nil
	}
}

func (c *AskQuestionsComponent) currentQuestion() (extension.AskQuestionItem, bool) {
	if c.step < 0 || c.step >= len(c.req.Questions) {
		return extension.AskQuestionItem{}, false
	}
	return c.req.Questions[c.step], true
}

// rowCount returns options + optional write-in row + skip row (+ confirm row in multi-select).
func (c *AskQuestionsComponent) rowIndices(q extension.AskQuestionItem) (writeInIdx, skipIdx, confirmIdx, total int) {
	n := len(q.Options)
	writeInIdx = -1
	confirmIdx = -1
	next := n
	if q.AllowWriteIn {
		writeInIdx = next
		next++
	}
	if q.MultiSelect {
		confirmIdx = next
		next++
	}
	skipIdx = next
	next++
	return writeInIdx, skipIdx, confirmIdx, next
}

func (c *AskQuestionsComponent) startWriteEdit() {
	c.editingWrite = true
	if c.writeEditor != nil {
		c.writeEditor.SetText(c.writeIns[c.step])
		c.writeEditor.SetFocused(true)
	}
}

func (c *AskQuestionsComponent) advanceStep() {
	c.editingWrite = false
	if c.writeEditor != nil {
		c.writeEditor.SetFocused(false)
	}
	if c.step+1 >= len(c.req.Questions) {
		c.done = true
		return
	}
	c.step++
	c.cursor = 0
}

func stripBracketedPaste(data string) string {
	data = strings.ReplaceAll(data, "\x1b[200~", "")
	data = strings.ReplaceAll(data, "\x1b[201~", "")
	return data
}

func toggleOption(sel map[int]bool, idx int) {
	if sel[idx] {
		delete(sel, idx)
	} else {
		sel[idx] = true
	}
}

// askQuestionsMatchesNonPrintableBinding reports whether data is bound to
// action by a key that cannot be typed as text. Write-in mode keeps printable
// bindings as answer text, but control and named keys still run app actions.
func askQuestionsMatchesNonPrintableBinding(kb *tui.TUIKeybindingsManager, data, action string) bool {
	for _, key := range kb.GetKeys(action) {
		if isGenericPrintableKeyID(key) {
			continue
		}
		if tui.MatchesKeyID(data, key) {
			return true
		}
	}
	return false
}

// HandleInput processes terminal key input using TUI keybindings.
func (c *AskQuestionsComponent) HandleInput(data string) {
	if c.done {
		return
	}
	q, ok := c.currentQuestion()
	if !ok {
		c.done = true
		return
	}
	kb := tui.GetTUIKeybindings()
	writeInIdx, skipIdx, confirmIdx, total := c.rowIndices(q)

	// µPi: the dialog owns input while open, so app actions are matched here
	// rather than in the global router. In write-in mode only non-printable
	// bindings toggle: printable remaps belong to the answer text.
	if c.editingWrite {
		switch {
		case askQuestionsMatchesNonPrintableBinding(kb, data, "app.tools.expand"):
			if c.onToggleToolsExpanded != nil {
				c.onToggleToolsExpanded()
			}
			return
		case askQuestionsMatchesNonPrintableBinding(kb, data, "app.thinking.toggle"):
			if c.onToggleThinking != nil {
				c.onToggleThinking()
			}
			return
		}
	} else {
		switch {
		case kb.Matches(data, "app.tools.expand"):
			if c.onToggleToolsExpanded != nil {
				c.onToggleToolsExpanded()
			}
			return
		case kb.Matches(data, "app.thinking.toggle"):
			if c.onToggleThinking != nil {
				c.onToggleThinking()
			}
			return
		}
	}

	if c.editingWrite {
		if kb.Matches(data, tui.KBSelectCancel) {
			if c.writeEditor != nil {
				c.writeIns[c.step] = c.writeEditor.GetExpandedText()
				c.writeEditor.SetFocused(false)
			}
			c.editingWrite = false
			return
		}
		if c.writeEditor != nil {
			c.writeEditor.HandleInput(data)
			if c.editingWrite {
				c.writeIns[c.step] = c.writeEditor.GetExpandedText()
			}
		}
		return
	}

	switch {
	case kb.Matches(data, tui.KBSelectCancel):
		c.done = true
		c.cancelled = true
	case c.step > 0 && (tui.MatchesKeyID(data, "shift+tab") || tui.MatchesKeyID(data, "left")):
		c.step--
		c.cursor = 0
	case kb.Matches(data, tui.KBSelectUp):
		if c.cursor > 0 {
			c.cursor--
		} else {
			c.cursor = total - 1
		}
	case kb.Matches(data, tui.KBSelectDown):
		c.cursor = (c.cursor + 1) % total
	case (data == " " || tui.MatchesKeyID(data, "space")) && q.MultiSelect:
		if c.cursor >= 0 && c.cursor < len(q.Options) {
			toggleOption(c.selected[c.step], c.cursor)
			c.skipped[c.step] = false
		} else if c.cursor == writeInIdx {
			c.startWriteEdit()
		}
	case kb.Matches(data, tui.KBSelectConfirm):
		switch {
		case c.cursor == skipIdx:
			c.selected[c.step] = make(map[int]bool)
			c.writeIns[c.step] = ""
			c.skipped[c.step] = true
			c.advanceStep()
		case c.cursor == writeInIdx:
			c.startWriteEdit()
		case c.cursor == confirmIdx:
			c.skipped[c.step] = false
			c.advanceStep()
		case c.cursor >= 0 && c.cursor < len(q.Options):
			if q.MultiSelect {
				// Toggle if nothing selected yet, otherwise confirm current selections.
				if len(c.selected[c.step]) == 0 && strings.TrimSpace(c.writeIns[c.step]) == "" {
					c.selected[c.step][c.cursor] = true
				}
				c.skipped[c.step] = false
				c.advanceStep()
			} else {
				c.selected[c.step] = map[int]bool{c.cursor: true}
				c.writeIns[c.step] = ""
				c.skipped[c.step] = false
				c.advanceStep()
			}
		}
	default:
		// Digit shortcuts 1-9 jump directly to option 1..9.
		if len(data) == 1 && data[0] >= '1' && data[0] <= '9' {
			idx := int(data[0] - '1')
			if idx < len(q.Options) {
				c.cursor = idx
				if q.MultiSelect {
					toggleOption(c.selected[c.step], idx)
					c.skipped[c.step] = false
				} else {
					c.selected[c.step] = map[int]bool{idx: true}
					c.writeIns[c.step] = ""
					c.skipped[c.step] = false
					c.advanceStep()
				}
			}
		}
	}
}

// Render draws the dialog bounded to width.
func (c *AskQuestionsComponent) Render(width int) []string {
	if width <= 0 {
		width = 80
	}
	t := tui.ActiveTheme()
	rule := t.Fg("border", strings.Repeat("─", width))
	q, ok := c.currentQuestion()
	if !ok {
		return []string{rule, rule}
	}

	header := c.req.Title
	if header == "" {
		header = "Question"
	}
	if len(c.req.Questions) > 1 {
		header = fmt.Sprintf("%s (%d/%d)", header, c.step+1, len(c.req.Questions))
	}
	if c.countdownSecs > 0 {
		header = fmt.Sprintf("%s (%ds)", header, c.countdownSecs)
	}

	lines := []string{
		rule,
		widthx.TruncateToWidth(" "+t.Fg("accent", t.Bold(header)), width, "...", true),
	}
	// µPi: render optional global and per-question context wrapped above the question.
	ctxText := strings.TrimSpace(c.req.Context)
	if qCtx := strings.TrimSpace(q.Context); qCtx != "" {
		if ctxText != "" && ctxText != qCtx {
			ctxText += "\n" + qCtx
		} else {
			ctxText = qCtx
		}
	}
	if ctxText != "" {
		ctxPrefix := " " + t.Fg("border", "│") + " "
		ctxWrapWidth := max(1, width-3)
		for _, cLine := range widthx.WrapTextWithAnsi(ctxText, ctxWrapWidth) {
			lines = append(lines, widthx.TruncateToWidth(ctxPrefix+t.Fg("muted", cLine), width, "...", true))
		}
	}
	// µPi: word-wrap long question text instead of truncating to a single line.
	qWrapWidth := max(1, width-1)
	for _, qLine := range widthx.WrapTextWithAnsi(q.Question, qWrapWidth) {
		lines = append(lines, widthx.TruncateToWidth(" "+t.Bold(qLine), width, "...", true))
	}
	if q.MultiSelect {
		lines = append(lines, widthx.TruncateToWidth(" "+t.Fg("muted", "Select one or more options (Space to toggle, Enter to confirm)"), width, "...", true))
	}

	writeInIdx, skipIdx, confirmIdx, _ := c.rowIndices(q)
	for i, opt := range q.Options {
		pointer := " "
		if i == c.cursor && !c.editingWrite {
			pointer = t.Fg("accent", "›")
		}
		prefix := fmt.Sprintf("%d. ", i+1)
		if q.MultiSelect {
			if c.selected[c.step][i] {
				prefix = "[x] "
			} else {
				prefix = "[ ] "
			}
		}
		label := opt.Label
		if opt.Recommended && !strings.Contains(strings.ToLower(label), "(recommended)") {
			label += " " + t.Fg("success", "(Recommended)")
		}
		if opt.Description != "" {
			label += " " + t.Fg("muted", "— "+opt.Description)
		}
		lead := fmt.Sprintf(" %s %s", pointer, t.Fg("muted", prefix))
		leadW := widthx.VisibleWidth(lead)
		optWrapWidth := max(1, width-leadW)
		wrapped := widthx.WrapTextWithAnsi(label, optWrapWidth)
		indent := strings.Repeat(" ", leadW)
		for li, part := range wrapped {
			if li == 0 {
				lines = append(lines, widthx.TruncateToWidth(lead+part, width, "...", true))
			} else {
				lines = append(lines, widthx.TruncateToWidth(indent+part, width, "...", true))
			}
		}
	}

	if writeInIdx >= 0 {
		pointer := " "
		if c.cursor == writeInIdx || c.editingWrite {
			pointer = t.Fg("accent", "›")
		}
		val := c.writeIns[c.step]
		switch {
		case c.editingWrite && c.writeEditor != nil:
			lines = append(lines, widthx.TruncateToWidth(fmt.Sprintf(" %s %s", pointer, t.Fg("accent", "Other (editing — full editor, Enter to apply, Esc to leave):")), width, "...", true))
			lines = append(lines, c.writeEditor.Render(width)...)
		case val != "":
			lead := fmt.Sprintf(" %s %s", pointer, "Other: ")
			leadW := widthx.VisibleWidth(lead)
			wrapped := widthx.WrapTextWithAnsi(t.Fg("accent", val), max(1, width-leadW))
			indent := strings.Repeat(" ", leadW)
			for li, part := range wrapped {
				if li == 0 {
					lines = append(lines, widthx.TruncateToWidth(lead+part, width, "...", true))
				} else {
					lines = append(lines, widthx.TruncateToWidth(indent+part, width, "...", true))
				}
			}
		default:
			lines = append(lines, widthx.TruncateToWidth(fmt.Sprintf(" %s %s", pointer, t.Fg("muted", "Other (type custom answer)")), width, "...", true))
		}
	}

	if confirmIdx >= 0 {
		pointer := " "
		if c.cursor == confirmIdx && !c.editingWrite {
			pointer = t.Fg("accent", "›")
		}
		lines = append(lines, widthx.TruncateToWidth(fmt.Sprintf(" %s %s", pointer, t.Fg("accent", "Submit selection")), width, "...", true))
	}

	pointer := " "
	if c.cursor == skipIdx && !c.editingWrite {
		pointer = t.Fg("accent", "›")
	}
	lines = append(lines, widthx.TruncateToWidth(fmt.Sprintf(" %s %s", pointer, t.Fg("muted", "Skip")), width, "...", true))

	var hint string
	if c.editingWrite {
		hint = tui.KeyHint(tui.ActionKeyText(tui.KBSelectConfirm), "apply") + t.Fg("muted", " · ") + tui.KeyHint(tui.ActionKeyText(tui.KBSelectCancel), "back")
	} else {
		parts := []string{tui.RawKeyHint("↑↓", "move")}
		if c.step > 0 {
			parts = append(parts, tui.RawKeyHint("←/shift+tab", "prev"))
		}
		if q.MultiSelect {
			parts = append(parts, tui.RawKeyHint("space", "toggle"))
		}
		parts = append(parts,
			tui.KeyHint(tui.ActionKeyText(tui.KBSelectConfirm), "select"),
			tui.KeyHint(tui.ActionKeyText(tui.KBAltScreenPageUp)+"/"+tui.ActionKeyText(tui.KBAltScreenPageDown), "scroll"),
			tui.KeyHint(tui.ActionKeyText(tui.KBSelectCancel), "cancel"),
		)
		hint = strings.Join(parts, t.Fg("muted", " · "))
	}
	lines = append(lines, widthx.TruncateToWidth(" "+hint, width, "...", true), rule)
	return lines
}

var _ extension.AskQuestionsUIContext = (*ExtUIContext)(nil)

// AskQuestions presents a structured multi-choice/multi-select/write-in dialog in the TUI editor slot.
func (u *ExtUIContext) AskQuestions(ctx context.Context, req extension.AskQuestionsRequest) (extension.AskQuestionsResponse, error) {
	if len(req.Questions) == 0 {
		return extension.AskQuestionsResponse{}, nil
	}
	comp := NewAskQuestionsComponent(req, AskQuestionsComponentOptions{
		OnToggleToolsExpanded: u.m.toggleAllTools,
		OnToggleThinking:      u.m.toggleThinkingVisibility,
	})
	opts := extension.ExtensionUIDialogOptions{Timeout: req.TimeoutMs}
	title := req.Title
	if title == "" {
		title = req.Questions[0].Question
	}
	_, err := u.runDialog(
		ctx,
		comp,
		comp.HandleInput,
		func() (string, bool, bool) {
			return "", comp.Done(), comp.Cancelled()
		},
		dialogCountdown{timeout: dialogTimeout(opts), start: comp.StartCountdown, dispose: comp.Dispose},
		BlockedStatus{Kind: tui.ProgramStatusKindQuestion, Message: title},
	)
	if err != nil {
		return extension.AskQuestionsResponse{Cancelled: true}, err
	}
	return comp.Response(), nil
}
