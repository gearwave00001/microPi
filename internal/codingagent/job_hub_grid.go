package codingagent

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

const (
	gridMaxPanes    = 16
	gridMinPaneW    = 28
	gridMinPaneH    = 6
	gridBoardMinW   = 104
	gridBoardWidthP = 30 // percentage of total width for the right Message Board
)

// gridMaxDivisionsU32 returns how many cells of at least minCell (separated by 1-cell dividers)
// fit inside span, always at least 1.
// gridBodyHeightU32 computes the body row budget inside a Hub Grid of height rows
// (reserving 3 header lines + 2 footer lines = 5 chrome rows).
func gridBodyHeightU32(rows uint32) uint32 {
	if rows <= 6 {
		return 1
	}
	return rows - 5
}

// gridBoardWidthU64 computes the clamped width (30%, within [minBoard, maxBoard])
// of the right-hand Message Board column using uint64 arithmetic to avoid uint32 overflow.
func gridBoardWidthU64(totalWidth, minBoard, maxBoard uint64) uint64 {
	if (totalWidth*30)/100 < minBoard {
		if minBoard > maxBoard {
			return maxBoard
		}
		return minBoard
	}
	if (totalWidth*30)/100 > maxBoard {
		return maxBoard
	}
	return (totalWidth * 30) / 100
}

func gridMaxDivisionsU32(span, minCell uint32) uint32 {
	if minCell == 0 || span < minCell {
		return 1
	}
	step := uint64(minCell) + 1
	divs := (uint64(span) + 1) / step
	if divs < 1 {
		return 1
	}
	return uint32(divs)
}

// gridPageStartU32 returns the first item index of the page containing selected for a page of size capacity.
func gridPageStartU32(selected, capacity uint32) uint32 {
	if capacity == 0 {
		return 0
	}
	return (selected / capacity) * capacity
}

// gridLayout computes (cols, rows) for n panes inside (width, height),
// inspired by Perplexity Hydra's src/chat/grid.rs layout heuristic.
func gridLayout(n, width, height int) (int, int) {
	if n <= 1 {
		return 1, 1
	}
	if n > gridMaxPanes {
		n = gridMaxPanes
	}
	maxCols := int(gridMaxDivisionsU32(uint32(max(0, width)), gridMinPaneW))
	maxRows := int(gridMaxDivisionsU32(uint32(max(0, height)), gridMinPaneH))

	cols := 1
	for cols*cols < n {
		cols++
	}
	if n == 8 && maxRows >= 4 && maxCols >= 2 {
		cols = 2
	}
	if cols > maxCols {
		cols = maxCols
	}
	if cols > n {
		cols = n
	}
	rows := (n + cols - 1) / cols
	if rows > maxRows {
		rows = maxRows
	}
	return max(1, cols), max(1, rows)
}

// shareSpan divides total across parts cells, giving remainder to the last parts.
func shareSpan(total, parts int) []int {
	if parts <= 0 {
		return nil
	}
	if total < 0 {
		total = 0
	}
	out := make([]int, parts)
	base := total / parts
	rem := total % parts
	for i := range parts {
		out[i] = base
		if i >= parts-rem {
			out[i]++
		}
	}
	return out
}

func (h *JobHubComponent) renderGrid(t *tui.Theme, list []hubRow, width, rows int) []string {
	rule := t.Fg("border", strings.Repeat("─", max(0, width)))
	mode := t.GetColorMode()
	reset := "\x1b[0m"
	roleByID := h.roleLookup()
	msgs := h.jobs.Messages("")

	running, idle, ended := 0, 0, 0
	for _, r := range list {
		switch {
		case r.job.Status == jobs.StatusRunning:
			running++
		case !r.job.Status.IsTerminal():
			idle++
		default:
			ended++
		}
	}
	title := t.Bold("Hub · Grid") + t.Fg("muted", fmt.Sprintf("  %d running · %d idle · %d ended · %d msgs", running, idle, ended, len(msgs)))

	bodyH := int(gridBodyHeightU32(uint32(max(0, rows))))
	if len(list) == 0 {
		h.lastGridCols = 0
		lines := []string{
			rule,
			jobHubPadded(title, width),
			rule,
			jobHubPadded(t.Fg("muted", "No active agents or background jobs. Start /teamwork, /swarm, or invoke_subagent to populate the Grid."), width),
		}
		for len(lines) < rows-2 {
			lines = append(lines, "")
		}
		lines = append(lines, rule)
		if h.composingMsg {
			prompt := t.Fg("accent", fmt.Sprintf("message %s: ", h.msgTargetID)) + h.msgInput + "█"
			lines = append(lines, jobHubPadded(prompt, width))
		} else {
			lines = append(lines, jobHubPadded(h.gridFooterHints(t, len(msgs), false, false, false), width))
		}
		return lines[:min(len(lines), rows)]
	}

	showBoard := width >= gridBoardMinW
	boardW := 0
	gridW := width
	if showBoard {
		boardW = int(gridBoardWidthU64(uint64(width), 30, 46))
		gridW = width - boardW - 1
	}

	cols, gridRows := gridLayout(len(list), gridW, bodyH)
	h.lastGridCols = cols
	capacity := max(1, cols*gridRows)
	pageStart := int(gridPageStartU32(uint32(max(0, h.selected)), uint32(capacity)))
	if pageStart >= len(list) {
		pageStart = 0
	}
	visible := list[pageStart:min(len(list), pageStart+capacity)]

	colWidths := shareSpan(max(cols, gridW-(cols-1)), cols)
	rowHeights := shareSpan(max(gridRows, bodyH-(gridRows-1)), gridRows)
	now := h.now()

	gridLines := make([]string, 0, bodyH)
	divCol := t.Fg("border", "│")
	for gr := range gridRows {
		rh := rowHeights[gr]
		paneCols := make([][]string, cols)
		for gc := range cols {
			idx := gr*cols + gc
			cw := colWidths[gc]
			if idx < len(visible) {
				paneCols[gc] = h.renderGridPane(t, visible[idx].job, pageStart+idx == h.selected, cw, rh, now, roleByID, mode)
			} else {
				empty := make([]string, rh)
				blank := strings.Repeat(" ", cw)
				for k := range rh {
					empty[k] = blank
				}
				paneCols[gc] = empty
			}
		}
		for lineIdx := range rh {
			var b strings.Builder
			for gc := range cols {
				if gc > 0 {
					b.WriteString(divCol)
				}
				b.WriteString(paneCols[gc][lineIdx])
				b.WriteString(reset)
			}
			gridLines = append(gridLines, widthx.TruncateToWidth(b.String(), gridW, "", false)+reset)
		}
		if gr < gridRows-1 {
			var sep strings.Builder
			for gc := range cols {
				if gc > 0 {
					sep.WriteString("┼")
				}
				sep.WriteString(strings.Repeat("─", colWidths[gc]))
			}
			gridLines = append(gridLines, t.Fg("border", widthx.TruncateToWidth(sep.String(), gridW, "", false)))
		}
	}
	for len(gridLines) < bodyH {
		gridLines = append(gridLines, strings.Repeat(" ", gridW))
	}
	gridLines = gridLines[:bodyH]

	var body []string
	if showBoard {
		boardLines := h.renderGridMessageBoard(t, msgs, roleByID, boardW, bodyH, mode)
		vbar := t.Fg("border", "│")
		body = make([]string, bodyH)
		for i := range bodyH {
			gl := padToExactWidth(gridLines[i], gridW)
			bl := padToExactWidth(boardLines[i], boardW)
			body[i] = gl + reset + vbar + bl + reset
		}
	} else {
		body = make([]string, bodyH)
		for i := range bodyH {
			body[i] = gridLines[i] + reset
		}
	}

	lines := make([]string, 0, rows)
	lines = append(lines, rule, jobHubPadded(title, width), rule)
	lines = append(lines, body...)
	lines = append(lines, rule)
	if h.composingMsg {
		prompt := t.Fg("accent", fmt.Sprintf("message %s: ", h.msgTargetID)) + h.msgInput + "█"
		lines = append(lines, jobHubPadded(prompt, width))
	} else {
		job, ok := h.current(list)
		canMessage := ok && job.EffectiveKind() == jobs.KindSubagent && !job.Status.IsTerminal()
		canStop := ok && !job.Status.IsTerminal()
		lines = append(lines, jobHubPadded(h.gridFooterHints(t, len(msgs), ok, canMessage, canStop), width))
	}
	return lines[:min(len(lines), rows)]
}

func agentAccentRGB(agentID string) [3]uint8 {
	if agentID == "" || agentID == jobs.RootAgentID {
		return [3]uint8{0xE2, 0xE6, 0xEE}
	}
	var h uint32
	for i := range len(agentID) {
		h = h*31 + uint32(agentID[i])
	}
	if n, err := parseTrailingAgentIndex(agentID); err == nil && n > 0 {
		h = uint32(n - 1)
	}
	return agentColorPalette[h%uint32(len(agentColorPalette))]
}

func parseTrailingAgentIndex(id string) (int, error) {
	i := len(id)
	for i > 0 && id[i-1] >= '0' && id[i-1] <= '9' {
		i--
	}
	if i == len(id) {
		return 0, fmt.Errorf("no digits")
	}
	return strconv.Atoi(id[i:])
}

// renderGridPane renders one split pane styled like a miniature µPi chat terminal:
//   - Top O2-style slate header bar with colored agent pill, status & elapsed time
//   - Wrapped chat bubbles (user/inbox cards on charcoal slate, clean assistant prose,
//     compact human-readable tool call summaries instead of raw JSON)
//   - Bottom mini prompt/status line matching µPi's main terminal feel
func (h *JobHubComponent) renderGridPane(t *tui.Theme, j jobs.Job, selected bool, w, hgt int, now time.Time, roleByID map[string]string, mode tui.TerminalColorMode) []string {
	if hgt <= 0 || w <= 0 {
		return nil
	}
	reset := "\x1b[0m"
	pal := upiChromePaletteFor(t.WithColorMode(mode))
	barBg := pal.barBg
	cardBg := pal.cardBg
	goldFg := pal.accent

	style := jobStatusStyles[j.Status]
	if style.color == "" {
		style = jobStatusStyle{mark: "?", color: "muted"}
	}
	end := now
	if j.EndedAt != nil {
		end = *j.EndedAt
	}
	elapsed := formatJobDuration(end.Sub(j.StartedAt))

	label := j.Role
	if label == "" {
		label = j.ID
	}
	rgb := agentAccentRGB(j.ID)
	agentFg := upiAnsiRGB(rgb[0], rgb[1], rgb[2], false, mode)
	agentBg := upiAnsiRGB(rgb[0], rgb[1], rgb[2], true, mode)
	darkFg := upiContrastInk(tui.RgbColor{R: float64(rgb[0]), G: float64(rgb[1]), B: float64(rgb[2])}, mode)

	// Row 0: Miniature µPi Powerline-style header bar
	var leftHead string
	if selected {
		leftHead = barBg + agentBg + darkFg + "\x1b[1m › " + label + " " + reset + barBg
	} else {
		leftHead = barBg + " " + agentFg + "\x1b[1m" + label + reset + barBg
	}
	if j.ID != label {
		leftHead += " " + t.Fg("dim", j.ID) + barBg
	}
	rightHead := barBg + t.Fg(style.color, style.mark+" "+jobStatusLabel(j)) + barBg + " " + t.Fg("dim", elapsed) + " "
	lw := widthx.VisibleWidth(leftHead)
	rw := widthx.VisibleWidth(rightHead)
	var headerLine string
	if lw+rw+1 <= w {
		headerLine = leftHead + strings.Repeat(" ", w-lw-rw) + rightHead + reset
	} else {
		headerLine = widthx.TruncateToWidth(leftHead+" "+rightHead, w, "…", false) + reset
	}

	out := make([]string, 0, hgt)
	out = append(out, padToExactWidth(headerLine, w))
	if hgt == 1 {
		return out
	}

	// Reserve 1 bottom row for the mini µPi prompt/status line when pane height >= 4.
	hasMiniFooter := hgt >= 4
	bodyRoom := hgt - 1
	if hasMiniFooter {
		bodyRoom--
	}

	// Format the agent's transcript as clean wrapped µPi chat messages.
	chatLines := formatPaneChatLines(t, h.jobs.Output(j.ID), j.ID, roleByID, w, cardBg, mode)
	if len(chatLines) == 0 {
		task := oneLineCommand(j.Command)
		if task != "" {
			chatLines = append(chatLines, padToExactWidth(" "+t.Fg("dim", widthx.TruncateToWidth(task, max(1, w-2), "…", false)), w))
		}
	}
	if len(chatLines) > bodyRoom {
		chatLines = chatLines[len(chatLines)-bodyRoom:]
	}
	out = append(out, chatLines...)

	blank := strings.Repeat(" ", w)
	for len(out) < hgt-boolToInt(hasMiniFooter) {
		out = append(out, blank)
	}

	if hasMiniFooter {
		var footLeft string
		state := oneLineCommand(j.StateDetail)
		switch {
		case j.Status == jobs.StatusRunning && state != "":
			footLeft = " " + goldFg + "◐ " + t.Fg("muted", state)
		case j.Status == jobs.StatusRunning:
			footLeft = " " + goldFg + "◐ " + t.Fg("muted", "working…")
		case !j.Status.IsTerminal() && j.EffectiveKind() == jobs.KindSubagent:
			footLeft = " " + agentFg + "µ› " + t.Fg("dim", "idle")
		default:
			footLeft = " " + t.Fg("dim", jobStatusLabel(j))
		}
		footRight := ""
		if selected {
			footRight = t.Fg("dim", "↵ chat ")
		}
		flw := widthx.VisibleWidth(footLeft)
		frw := widthx.VisibleWidth(footRight)
		var footLine string
		if footRight != "" && flw+frw+1 <= w {
			footLine = footLeft + strings.Repeat(" ", w-flw-frw) + footRight
		} else {
			footLine = widthx.TruncateToWidth(footLeft, w, "…", false)
		}
		out = append(out, padToExactWidth(footLine, w))
	}

	return out[:hgt]
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// formatPaneChatLines turns raw subagent/job transcript output into clean, wrapped
// µPi-style chat blocks (charcoal user/inbox cards, clean assistant text, compact tool rows).
func formatPaneChatLines(t *tui.Theme, raw, ownerID string, roleByID map[string]string, width int, cardBg string, mode tui.TerminalColorMode) []string {
	rawLines := jobOutputLines(raw)
	reset := "\x1b[0m"
	ownerCol := agentAccentFg(ownerID, mode)
	wrapW := max(10, width-4)
	var out []string

	skipNextDeliveredBody := false
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Deduplicate the synthetic "[user] [Message from agent X, delivered by µPi...]:"
		// wrapper and all consecutive non-"[" continuation lines that follow it.
		if strings.HasPrefix(line, "[user] [Message from agent ") {
			skipNextDeliveredBody = true
			continue
		}
		if skipNextDeliveredBody {
			if !strings.HasPrefix(line, "[") {
				continue
			}
			skipNextDeliveredBody = false
		}

		switch {
		case strings.HasPrefix(line, "[message] from "):
			after := strings.TrimPrefix(line, "[message] from ")
			sender, body, _ := strings.Cut(after, ":")
			senderID := strings.TrimSpace(sender)
			col := agentAccentFg(senderID, mode)
			label := roleByID[senderID]
			if label == "" {
				label = senderID
			}
			// Styled charcoal message card with left accent bar in sender's color.
			bar := cardBg + col + "▎" + reset + cardBg
			head := padToExactWidth(" "+bar+" "+col+"\x1b[1m✉ "+label+reset+cardBg, width) + reset
			out = append(out, head)
			for _, wl := range widthx.WrapTextWithAnsi(strings.TrimSpace(body), wrapW) {
				row := " " + bar + " " + t.Fg("text", wl)
				reBg := strings.ReplaceAll(row, "\x1b[0m", "\x1b[0m"+cardBg)
				out = append(out, padToExactWidth(reBg, width)+reset)
			}
			out = append(out, strings.Repeat(" ", width))

		case strings.HasPrefix(line, "[assistant]"):
			body := strings.TrimSpace(strings.TrimPrefix(line, "[assistant]"))
			if body == "" {
				continue
			}
			bar := ownerCol + "▎" + reset
			for _, wl := range widthx.WrapTextWithAnsi(body, wrapW) {
				out = append(out, padToExactWidth(" "+bar+" "+t.Fg("text", wl), width))
			}
			out = append(out, strings.Repeat(" ", width))

		case strings.HasPrefix(line, "[tool]"):
			summary := summarizeHubToolLine(strings.TrimSpace(strings.TrimPrefix(line, "[tool]")), roleByID)
			row := " " + t.Fg("accent", "▸ ") + t.Fg("muted", widthx.TruncateToWidth(summary, max(6, width-4), "…", false))
			out = append(out, padToExactWidth(row, width))

		case strings.HasPrefix(line, "[user]"):
			body := strings.TrimSpace(strings.TrimPrefix(line, "[user]"))
			if body == "" {
				continue
			}
			bar := cardBg + t.Fg("mdLink", "▎") + cardBg
			for _, wl := range widthx.WrapTextWithAnsi(body, wrapW) {
				row := " " + bar + " " + t.Fg("muted", wl)
				reBg := strings.ReplaceAll(row, "\x1b[0m", "\x1b[0m"+cardBg)
				out = append(out, padToExactWidth(reBg, width)+reset)
			}
			out = append(out, strings.Repeat(" ", width))

		default:
			for _, wl := range widthx.WrapTextWithAnsi(trimmed, wrapW) {
				out = append(out, padToExactWidth("   "+t.Fg("toolOutput", wl), width))
			}
		}
	}
	// Trim trailing blank spacer line.
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return out
}

// summarizeHubToolLine formats raw "[tool] name {json}" into a clean 1-line summary
// like "send_message → Coder: Runde 1..." or "bash: go test ./...".
func summarizeHubToolLine(raw string, roleByID map[string]string) string {
	name, argStr, hasArgs := strings.Cut(raw, " ")
	if !hasArgs {
		return name
	}
	argStr = strings.TrimSpace(argStr)
	var args map[string]any
	if err := json.Unmarshal([]byte(argStr), &args); err == nil {
		switch name {
		case "send_message":
			rec, _ := args["recipient"].(string)
			if role := roleByID[rec]; role != "" {
				rec = role
			}
			msg, _ := args["message"].(string)
			msg = oneLineCommand(msg)
			if rec != "" && msg != "" {
				return fmt.Sprintf("send_message → %s: %s", rec, msg)
			}
			if rec != "" {
				return "send_message → " + rec
			}
		case "bash":
			if cmd, _ := args["command"].(string); cmd != "" {
				return "$ " + oneLineCommand(cmd)
			}
		case "edit", "write", "read":
			if p, _ := args["path"].(string); p != "" {
				return name + " " + p
			}
		}
	}
	return name + " " + oneLineCommand(argStr)
}

// renderGridMessageBoard renders the Hydra-inspired right-hand Message Board column
// with colored ▎ cards, newest messages at the bottom.
func (h *JobHubComponent) renderGridMessageBoard(t *tui.Theme, msgs []jobs.HubMessage, roleByID map[string]string, w, hgt int, mode tui.TerminalColorMode) []string {
	if hgt <= 0 || w <= 0 {
		return nil
	}
	reset := "\x1b[0m"
	out := make([]string, 0, hgt)

	leftT := " " + t.Bold("Message Board")
	rightT := t.Fg("dim", fmt.Sprintf("%d sent ", len(msgs)))
	gap := max(1, w-widthx.VisibleWidth(leftT)-widthx.VisibleWidth(rightT))
	out = append(out, padToExactWidth(leftT+strings.Repeat(" ", gap)+rightT, w))
	if hgt > 1 {
		out = append(out, t.Fg("border", strings.Repeat("─", w)))
	}
	if hgt <= 2 {
		return out[:hgt]
	}

	if len(msgs) == 0 {
		out = append(out, padToExactWidth(" "+t.Fg("dim", "Waiting for agent messages..."), w))
		blank := strings.Repeat(" ", w)
		for len(out) < hgt {
			out = append(out, blank)
		}
		return out
	}

	avail := hgt - len(out)
	var cards [][]string
	wrapW := max(8, w-4)
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		from := roleByID[msg.From]
		if from == "" {
			from = msg.From
		}
		to := roleByID[msg.To]
		if to == "" {
			to = msg.To
		}
		fromCol := agentAccentFg(msg.From, mode)
		toCol := agentAccentFg(msg.To, mode)
		bar := fromCol + "▎" + reset

		bodyWrapped := widthx.WrapTextWithAnsi(oneLineCommand(msg.Body), wrapW)
		if len(bodyWrapped) > 3 {
			bodyWrapped = bodyWrapped[:3]
			bodyWrapped[2] = widthx.TruncateToWidth(bodyWrapped[2], max(1, wrapW-1), "", false) + "…"
		}
		sepRow := 0
		if len(cards) > 0 {
			sepRow = 1
		}
		needed := 1 + len(bodyWrapped) + sepRow
		if needed > avail {
			break
		}
		avail -= needed

		ts := jobClockTime(msg.CreatedAt)
		headL := " " + bar + " " + fromCol + "\x1b[1m" + from + reset + t.Fg("dim", "→") + toCol + to + reset
		headR := t.Fg("dim", ts) + " "
		hgap := max(1, w-widthx.VisibleWidth(headL)-widthx.VisibleWidth(headR))
		card := make([]string, 0, needed)
		card = append(card, padToExactWidth(widthx.TruncateToWidth(headL+strings.Repeat(" ", hgap)+headR, w, "…", false), w))
		for _, bl := range bodyWrapped {
			card = append(card, padToExactWidth(" "+bar+" "+t.Fg("text", bl), w))
		}
		if sepRow > 0 {
			card = append(card, strings.Repeat(" ", w))
		}
		cards = append(cards, card)
	}

	for i := len(cards) - 1; i >= 0; i-- {
		out = append(out, cards[i]...)
	}
	blank := strings.Repeat(" ", w)
	for len(out) < hgt {
		out = append(out, blank)
	}
	return out[:hgt]
}

func (h *JobHubComponent) gridFooterHints(t *tui.Theme, msgCount int, hasSel, canMessage, canStop bool) string {
	sep := t.Fg("muted", " · ")
	hints := []string{
		tui.RawKeyHint("↑↓←→/tab", "select"),
	}
	if hasSel {
		hints = append(hints, tui.KeyHint(tui.ActionKeyText(tui.KBSelectConfirm), "chat/output"))
	}
	if canMessage {
		hints = append(hints, tui.KeyHint(tui.ActionKeyText(string(AppJobsMessage)), "message"))
	}
	if canStop {
		hints = append(hints, tui.KeyHint(tui.ActionKeyText(string(AppJobsStop)), "stop"))
	}
	hints = append(hints,
		tui.RawKeyHint("g", "list view"),
		tui.RawKeyHint("f", fmt.Sprintf("feed (%d)", msgCount)),
		tui.KeyHint(tui.ActionKeyText(tui.KBSelectCancel), "close"),
	)
	footer := strings.Join(hints, sep)
	if h.msgNotice != "" {
		footer = t.Fg("accent", h.msgNotice) + sep + footer
	}
	return footer
}

func padToExactWidth(s string, width int) string {
	clipped := widthx.TruncateToWidth(s, width, "", false)
	if pad := width - widthx.VisibleWidth(clipped); pad > 0 {
		return clipped + strings.Repeat(" ", pad)
	}
	return clipped
}
