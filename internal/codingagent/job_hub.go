// Job hub: the session's background jobs, as in oh-my-pi's agent hub, without subagents.
//
// A list of the jobs, newest first, with the selected one's details and the end of its output below; Enter shows its
// whole output (what the bash tool keeps: the first lines and the end), x stops it. Running jobs update live.
//
// Ports microPi packages/coding-agent/src/modes/interactive/components/job-hub.ts.

package codingagent

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

// jobHubRefresh is how often the hub draws again while it is open: running times and output change on their own.
const jobHubRefresh = 500 * time.Millisecond

// jobHubBackgroundAfter is the bash tool's default time before a command moves to the background (tools defaultBashBackgroundAfter,
// Pi DEFAULT_AUTO_BACKGROUND_SECONDS), named in the empty-list hint.
const jobHubBackgroundAfter = 120 * time.Second

// jobStatusKey is the footer status key of the running-jobs line.
const jobStatusKey = "pi-jobs"

type jobStatusStyle struct {
	mark  string
	color string
}

var jobStatusStyles = map[jobs.JobStatus]jobStatusStyle{
	jobs.StatusRunning:        {mark: "●", color: "accent"},
	jobs.StatusIdle:           {mark: "○", color: "warning"},
	jobs.StatusWaitingInput:   {mark: "?", color: "warning"},
	jobs.StatusWaitingMessage: {mark: "◌", color: "muted"},
	jobs.StatusDone:           {mark: "✓", color: "success"},
	jobs.StatusFailed:         {mark: "✗", color: "error"},
	jobs.StatusTimedOut:       {mark: "⏱", color: "warning"},
	jobs.StatusKilled:         {mark: "■", color: "muted"},
}

// formatJobDuration formats d as "12s", "3m 4s" or "1h 2m".
func formatJobDuration(d time.Duration) string {
	s := max(0, int(d/time.Second))
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	m := s / 60
	if m < 60 {
		return fmt.Sprintf("%dm %ds", m, s%60)
	}
	return fmt.Sprintf("%dh %dm", m/60, m%60)
}

func jobStatusLabel(job jobs.Job) string {
	if job.Status == jobs.StatusFailed && job.ExitCode != nil {
		return "exit " + strconv.Itoa(*job.ExitCode)
	}
	return string(job.Status)
}

func jobHubPadded(text string, width int) string {
	return widthx.TruncateToWidth(text, width, "...", true)
}

func oneLineCommand(command string) string {
	return strings.Join(strings.Fields(command), " ")
}

func jobOutputLines(output string) []string {
	return strings.Split(strings.TrimSuffix(output, "\n"), "\n")
}

func jobClockTime(t time.Time) string {
	return t.Format("3:04:05 PM")
}

// JobHubOptions configures a JobHubComponent.
type JobHubOptions struct {
	// Rows is the number of rows the hub may take.
	Rows func() int
	// RequestRender asks for a frame. It is called from the manager's goroutines and the refresh timer.
	RequestRender func()
	OnClose       func()
	// AutoGrid starts the hub in the Hydra-style multi-pane Grid + Message Board when >= 2 active subagents exist.
	AutoGrid bool
}

type hubRow struct {
	job   jobs.Job
	depth int
}

// JobHubComponent shows the session's background jobs and subagents over the whole screen until it is closed.
type JobHubComponent struct {
	focused  bool
	selected int
	// selectedID is the selected job: the list is rebuilt newest first on every key and frame, so a job started meanwhile moves the others
	// down, and the selection follows its job rather than its index.
	selectedID string
	// showOutput shows the selected job's whole output/transcript, scrolled outputScroll lines up from its end.
	showOutput   bool
	outputScroll int
	// showFeed shows the chronological inter-agent message feed (teamwork/swarm chat) across all agents.
	showFeed   bool
	feedScroll int
	// showGrid shows the Hydra-inspired multi-pane live agent grid + right-hand Message Board.
	showGrid     bool
	lastGridCols int
	// composingMsg activates inline steer/message entry for a selected subagent.
	composingMsg bool
	msgTargetID  string
	msgInput     string
	msgNotice    string
	jobs         *jobs.Manager
	options      JobHubOptions
	now          func() time.Time
	stop         chan struct{}
	disposeOnce  sync.Once
	unsubscribe  func()
}

// NewJobHubComponent builds the hub over mgr. It redraws while jobs run until Dispose.
func NewJobHubComponent(mgr *jobs.Manager, options JobHubOptions) *JobHubComponent {
	if mgr == nil {
		mgr = jobs.NewManager()
	}
	h := &JobHubComponent{jobs: mgr, options: options, now: time.Now, stop: make(chan struct{})}
	// Auto-enable Grid + Message Board in µPi mode when opening the Hub with >= 2 active subagents.
	if options.AutoGrid {
		activeAgents := 0
		for _, j := range mgr.List() {
			if j.EffectiveKind() == jobs.KindSubagent && !j.Status.IsTerminal() {
				activeAgents++
			}
		}
		if activeAgents >= 2 {
			h.showGrid = true
		}
	}
	h.unsubscribe = mgr.Subscribe(func(jobs.Event) { h.requestRender() })
	go func() {
		ticker := time.NewTicker(jobHubRefresh)
		defer ticker.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-ticker.C:
				if len(mgr.Running()) > 0 {
					h.requestRender()
				}
			}
		}
	}()
	return h
}

func (h *JobHubComponent) requestRender() {
	if h.options.RequestRender != nil {
		h.options.RequestRender()
	}
}

func (h *JobHubComponent) rows() int {
	if h.options.Rows == nil {
		return 24
	}
	return h.options.Rows()
}

// SetFocused implements tui.Focusable.
func (h *JobHubComponent) SetFocused(focused bool) { h.focused = focused }

// listRows returns jobs newest-first, nesting child subagents directly beneath their parent.
func (h *JobHubComponent) listRows() []hubRow {
	raw := h.jobs.List()
	slices.Reverse(raw)
	byID := make(map[string]bool, len(raw))
	children := make(map[string][]jobs.Job)
	for _, j := range raw {
		byID[j.ID] = true
	}
	var roots []jobs.Job
	for _, j := range raw {
		if j.ParentID != "" && j.ParentID != j.ID && byID[j.ParentID] {
			children[j.ParentID] = append(children[j.ParentID], j)
		} else {
			roots = append(roots, j)
		}
	}
	out := make([]hubRow, 0, len(raw))
	visited := make(map[string]bool, len(raw))
	var walk func(j jobs.Job, depth int)
	walk = func(j jobs.Job, depth int) {
		if visited[j.ID] {
			return
		}
		visited[j.ID] = true
		out = append(out, hubRow{job: j, depth: depth})
		for _, child := range children[j.ID] {
			walk(child, depth+1)
		}
	}
	for _, r := range roots {
		walk(r, 0)
	}
	// Include any cyclic nodes that had no root ancestor.
	for _, j := range raw {
		if !visited[j.ID] {
			walk(j, 0)
		}
	}
	return out
}

func (h *JobHubComponent) current(list []hubRow) (jobs.Job, bool) {
	if i := slices.IndexFunc(list, func(r hubRow) bool { return r.job.ID == h.selectedID }); i >= 0 {
		h.selected = i
	}
	h.selected = min(h.selected, max(0, len(list)-1))
	if len(list) == 0 {
		return jobs.Job{}, false
	}
	h.selectedID = list[h.selected].job.ID
	return list[h.selected].job, true
}

// selectIndex selects the job at index i of list.
func (h *JobHubComponent) selectIndex(list []hubRow, i int) {
	h.selected = max(0, min(len(list)-1, i))
	if h.selected < len(list) {
		h.selectedID = list[h.selected].job.ID
	}
}

// HandleInput implements tui.InputHandler.
func (h *JobHubComponent) HandleInput(data string) {
	kb := tui.GetTUIKeybindings()
	// µPi: pressing the hub keybinding (default Alt+J) while open minimizes back to the bottom dock.
	if kb.Matches(data, string(AppJobsHub)) || tui.MatchesKeyID(data, "alt+1") {
		if h.options.OnClose != nil {
			h.options.OnClose()
		}
		return
	}
	list := h.listRows()
	job, ok := h.current(list)

	if h.composingMsg {
		switch {
		case kb.Matches(data, tui.KBSelectCancel):
			h.composingMsg, h.msgInput, h.msgTargetID = false, "", ""
		case kb.Matches(data, tui.KBSelectConfirm):
			text := strings.TrimSpace(h.msgInput)
			target := h.msgTargetID
			h.composingMsg, h.msgInput, h.msgTargetID = false, "", ""
			if text != "" && target != "" {
				if _, err := h.jobs.SendMessage(jobs.RootAgentID, target, text); err != nil {
					h.msgNotice = "send failed: " + err.Error()
				} else {
					h.msgNotice = "sent message to " + target
				}
			}
		case kb.Matches(data, tui.KBEditorDeleteCharBack) || tui.MatchesKeyID(data, "backspace"):
			if len(h.msgInput) > 0 {
				r := []rune(h.msgInput)
				h.msgInput = string(r[:len(r)-1])
			}
		default:
			if !h.appendMessageChars(data) {
				return
			}
		}
		h.requestRender()
		return
	}

	if h.showFeed {
		page := max(1, h.rows()-5)
		switch {
		case kb.Matches(data, tui.KBSelectCancel) || data == "f" || data == "F":
			h.showFeed, h.feedScroll = false, 0
		case kb.Matches(data, tui.KBSelectUp) || kb.Matches(data, string(AppJobsUp)):
			h.feedScroll++
		case kb.Matches(data, tui.KBSelectDown) || kb.Matches(data, string(AppJobsDown)):
			h.feedScroll = max(0, h.feedScroll-1)
		case kb.Matches(data, tui.KBSelectPageUp):
			h.feedScroll += page
		case kb.Matches(data, tui.KBSelectPageDown):
			h.feedScroll = max(0, h.feedScroll-page)
		default:
			return
		}
		h.requestRender()
		return
	}

	if h.showOutput && !ok {
		h.showOutput, h.outputScroll = false, 0
	}
	if h.showOutput {
		page := max(1, h.rows()-5)
		// µPi: when viewing an active subagent's chat, accept direct chat typing right in the view.
		if ok && job.EffectiveKind() == jobs.KindSubagent && !job.Status.IsTerminal() {
			switch {
			case kb.Matches(data, tui.KBSelectCancel):
				if h.msgInput != "" {
					h.msgInput = ""
				} else {
					h.showOutput, h.outputScroll, h.msgNotice = false, 0, ""
				}
			case kb.Matches(data, tui.KBSelectConfirm):
				text := strings.TrimSpace(h.msgInput)
				h.msgInput = ""
				if text != "" {
					if _, err := h.jobs.SendMessage(jobs.RootAgentID, job.ID, text); err != nil {
						h.msgNotice = "send failed: " + err.Error()
					} else {
						h.msgNotice = "sent to " + job.ID
						h.outputScroll = 0
					}
				}
			case kb.Matches(data, tui.KBEditorDeleteCharBack) || tui.MatchesKeyID(data, "backspace"):
				if len(h.msgInput) > 0 {
					r := []rune(h.msgInput)
					h.msgInput = string(r[:len(r)-1])
				}
			case kb.Matches(data, tui.KBSelectUp):
				h.outputScroll++
			case kb.Matches(data, tui.KBSelectDown):
				h.outputScroll = max(0, h.outputScroll-1)
			case kb.Matches(data, tui.KBSelectPageUp):
				h.outputScroll += page
			case kb.Matches(data, tui.KBSelectPageDown):
				h.outputScroll = max(0, h.outputScroll-page)
			default:
				if !h.appendMessageChars(data) {
					return
				}
			}
			h.requestRender()
			return
		}
		switch {
		case kb.Matches(data, tui.KBSelectCancel) || kb.Matches(data, tui.KBSelectConfirm):
			h.showOutput, h.outputScroll = false, 0
		case kb.Matches(data, tui.KBSelectUp) || kb.Matches(data, string(AppJobsUp)):
			h.outputScroll++
		case kb.Matches(data, tui.KBSelectDown) || kb.Matches(data, string(AppJobsDown)):
			h.outputScroll = max(0, h.outputScroll-1)
		case kb.Matches(data, tui.KBSelectPageUp):
			h.outputScroll += page
		case kb.Matches(data, tui.KBSelectPageDown):
			h.outputScroll = max(0, h.outputScroll-page)
		case kb.Matches(data, string(AppJobsStop)) && ok && !job.Status.IsTerminal():
			h.jobs.Kill(job.ID)
		default:
			return
		}
		h.requestRender()
		return
	}
	if kb.Matches(data, tui.KBSelectCancel) {
		if h.options.OnClose != nil {
			h.options.OnClose()
		}
		return
	}
	h.msgNotice = ""
	switch {
	case kb.Matches(data, tui.KBSelectUp) || kb.Matches(data, string(AppJobsUp)):
		step := 1
		if h.showGrid && h.lastGridCols > 1 {
			step = h.lastGridCols
		}
		h.selectIndex(list, h.selected-step)
	case kb.Matches(data, tui.KBSelectDown) || kb.Matches(data, string(AppJobsDown)):
		step := 1
		if h.showGrid && h.lastGridCols > 1 {
			step = h.lastGridCols
		}
		h.selectIndex(list, h.selected+step)
	case tui.MatchesKeyID(data, "left") || tui.MatchesKeyID(data, "shift+tab"):
		h.selectIndex(list, h.selected-1)
	case tui.MatchesKeyID(data, "right") || tui.MatchesKeyID(data, "tab"):
		h.selectIndex(list, h.selected+1)
	case kb.Matches(data, tui.KBSelectConfirm) && ok:
		h.showOutput, h.outputScroll, h.msgInput = true, 0, ""
	case kb.Matches(data, string(AppJobsStop)) && ok && !job.Status.IsTerminal():
		h.jobs.Kill(job.ID)
	case kb.Matches(data, string(AppJobsMessage)) && ok && job.EffectiveKind() == jobs.KindSubagent && !job.Status.IsTerminal():
		h.composingMsg = true
		h.msgTargetID = job.ID
		h.msgInput = ""
	case data == "g" || data == "G":
		h.showGrid = !h.showGrid
	case data == "f" || data == "F":
		h.showFeed, h.feedScroll = true, 0
	default:
		return
	}
	h.requestRender()
}

func (h *JobHubComponent) appendMessageChars(data string) bool {
	cleaned := stripBracketedPaste(data)
	cleaned = strings.ReplaceAll(cleaned, "\r\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\r", " ")
	if len(cleaned) > 0 && cleaned[0] >= 0x20 && cleaned[0] != 0x7f {
		h.msgInput += cleaned
		return true
	}
	return false
}

// Render implements tui.Component.
func (h *JobHubComponent) Render(width int) []string {
	t := tui.ActiveTheme()
	rows := max(8, h.rows())
	list := h.listRows()
	job, ok := h.current(list)
	if h.showFeed {
		return h.renderFeed(t, width, rows)
	}
	if ok && h.showOutput {
		return h.renderOutput(t, job, width, rows)
	}
	if h.showGrid {
		return h.renderGrid(t, list, width, rows)
	}

	running := 0
	idle := 0
	ended := 0
	hasSubagents := false
	for _, r := range list {
		j := r.job
		if j.EffectiveKind() == jobs.KindSubagent {
			hasSubagents = true
		}
		switch {
		case j.Status == jobs.StatusRunning:
			running++
		case !j.Status.IsTerminal():
			idle++
		default:
			ended++
		}
	}
	rule := t.Fg("border", strings.Repeat("─", max(0, width)))
	var titleLine string
	if hasSubagents {
		titleLine = t.Bold("Hub") + t.Fg("muted", fmt.Sprintf("  %d running · %d idle · %d ended", running, idle, ended))
	} else {
		titleLine = t.Bold("Jobs") + t.Fg("muted", fmt.Sprintf("  %d running · %d ended", running, ended))
	}
	lines := []string{
		rule,
		jobHubPadded(titleLine, width),
		rule,
	}

	now := h.now()
	if len(list) == 0 {
		lines = append(lines,
			jobHubPadded(t.Fg("muted", fmt.Sprintf("No background jobs or subagents in this session. A bash command still running after %d minutes,", jobHubBackgroundAfter/time.Minute)), width),
			jobHubPadded(t.Fg("muted", "a command started with background: true, or an invoked subagent shows up here."), width),
		)
	}
	// Up to a third of the rows for the list, the rest for the selected job.
	listRows := min(len(list), max(3, rows/3))
	first := min(max(0, h.selected-listRows+1), max(0, len(list)-listRows))
	for i := first; i < first+listRows && i < len(list); i++ {
		r := list[i]
		j := r.job
		style := jobStatusStyles[j.Status]
		if style.color == "" {
			style = jobStatusStyle{mark: "?", color: "muted"}
		}
		pointer := " "
		if i == h.selected {
			pointer = t.Fg("accent", "›")
		}
		end := now
		if j.EndedAt != nil {
			end = *j.EndedAt
		}
		elapsed := formatJobDuration(end.Sub(j.StartedAt))
		indent := ""
		if r.depth > 0 {
			indent = strings.Repeat("  ", r.depth-1) + "└ "
		}
		head := fmt.Sprintf("%s %s%s %-5s %s %s  ", pointer, indent, t.Fg(style.color, style.mark), j.ID,
			t.Fg(style.color, fmt.Sprintf("%-9s", jobStatusLabel(j))), t.Fg("muted", fmt.Sprintf("%7s", elapsed)))
		summary := oneLineCommand(j.Command)
		if j.EffectiveKind() == jobs.KindSubagent {
			label := j.Role
			if label == "" {
				label = j.AgentType
			}
			coloredLabel := agentAccentFg(j.ID, t.GetColorMode()) + "\x1b[1m[" + label + "]\x1b[0m"
			rest := summary
			if j.StateDetail != "" {
				rest = fmt.Sprintf("%s (%s)", summary, j.StateDetail)
			}
			if i != h.selected {
				rest = t.Fg("text", rest)
			}
			summary = coloredLabel + " " + rest
		} else if i != h.selected {
			summary = t.Fg("text", summary)
		}
		lines = append(lines, jobHubPadded(head+summary, width))
	}

	if ok {
		maxBodyLines := rows - 2
		if len(lines)+2 <= maxBodyLines {
			lines = append(lines, rule)
			var details []string
			if job.EffectiveKind() == jobs.KindSubagent {
				modelPart := ""
				if job.Model != "" {
					modelPart = t.Fg("muted", "  model ") + job.Model
					if job.ThinkingLevel != "" {
						modelPart += " (" + job.ThinkingLevel + ")"
					}
				}
				branchPart := ""
				if job.WorktreeBranch != "" {
					branchPart = t.Fg("muted", "  worktree ") + job.WorktreeBranch
				}
				transcript := job.TranscriptPath
				if transcript == "" {
					transcript = "(in memory)"
				}
				details = []string{
					t.Fg("muted", "role") + " " + job.Role + t.Fg("muted", " (") + job.AgentType + t.Fg("muted", ")") + modelPart,
					t.Fg("muted", "cwd") + " " + job.CWD + branchPart,
					t.Fg("muted", "started") + " " + jobClockTime(job.StartedAt) + t.Fg("muted", "  task ") + oneLineCommand(job.Command),
					t.Fg("muted", "transcript") + " " + transcript,
				}
			} else {
				pid := ""
				if job.PID != 0 {
					pid = t.Fg("muted", "  pid ") + strconv.Itoa(job.PID)
				}
				endedStr := ""
				if job.EndedAt != nil {
					endedStr = t.Fg("muted", "  ended ") + jobClockTime(*job.EndedAt)
				}
				outputFile := job.OutputFile
				if outputFile == "" {
					outputFile = "(in memory)"
				}
				reported := ""
				if job.ReportedBy != "" {
					reported = t.Fg("muted", "  · reported to the agent")
				}
				details = []string{
					t.Fg("muted", "command") + " " + oneLineCommand(job.Command),
					t.Fg("muted", "cwd") + " " + job.CWD + pid,
					t.Fg("muted", "started") + " " + jobClockTime(job.StartedAt) + t.Fg("muted", "  background since ") + jobClockTime(job.BackgroundedAt) + endedStr,
					t.Fg("muted", "output") + " " + outputFile + reported,
				}
			}
			for _, line := range details {
				if len(lines) >= maxBodyLines {
					break
				}
				lines = append(lines, jobHubPadded(line, width))
			}
			if len(lines)+2 <= maxBodyLines {
				lines = append(lines, rule)
				if room := maxBodyLines - len(lines); room > 0 {
					roleByID := h.roleLookup()
					output := jobOutputLines(h.jobs.Output(job.ID))
					shown := output[max(0, len(output)-room):]
					for _, line := range shown {
						lines = append(lines, jobHubPadded(colorizeHubOutputLine(t, line, job.ID, roleByID), width))
					}
					for i := len(shown); i < room; i++ {
						lines = append(lines, "")
					}
				}
			}
		}
	}

	lines = append(lines, rule)
	if h.composingMsg {
		prompt := t.Fg("accent", fmt.Sprintf("message %s: ", h.msgTargetID)) + h.msgInput + "█"
		lines = append(lines, jobHubPadded(prompt, width))
		return lines[:min(len(lines), rows)]
	}
	sep := t.Fg("muted", " · ")
	hints := []string{tui.RawKeyHint("↑↓", "select"), tui.KeyHint(tui.ActionKeyText(tui.KBSelectConfirm), "output")}
	if ok && job.EffectiveKind() == jobs.KindSubagent && !job.Status.IsTerminal() {
		hints = append(hints, tui.KeyHint(tui.ActionKeyText(string(AppJobsMessage)), "message"))
	}
	if ok && !job.Status.IsTerminal() {
		hints = append(hints, tui.KeyHint(tui.ActionKeyText(string(AppJobsStop)), "stop"))
	}
	hints = append(hints, tui.RawKeyHint("g", "grid"))
	if msgCount := len(h.jobs.Messages("")); msgCount > 0 {
		hints = append(hints, tui.RawKeyHint("f", fmt.Sprintf("feed (%d)", msgCount)))
	} else {
		hints = append(hints, tui.RawKeyHint("f", "feed"))
	}
	hints = append(hints, tui.KeyHint(tui.ActionKeyText(tui.KBSelectCancel), "close"))
	footer := strings.Join(hints, sep)
	if h.msgNotice != "" {
		footer = t.Fg("accent", h.msgNotice) + sep + footer
	}
	lines = append(lines, jobHubPadded(footer, width))
	return lines[:min(len(lines), rows)]
}

func (h *JobHubComponent) renderOutput(t *tui.Theme, job jobs.Job, width, rows int) []string {
	directChat := job.EffectiveKind() == jobs.KindSubagent && !job.Status.IsTerminal()
	chromeRows := 4
	if directChat {
		chromeRows = 5
	}
	output := jobOutputLines(h.jobs.Output(job.ID))
	room := max(1, rows-chromeRows)
	h.outputScroll = min(h.outputScroll, max(0, len(output)-room))
	end := len(output) - h.outputScroll
	shown := output[max(0, end-room):end]
	rule := t.Fg("border", strings.Repeat("─", max(0, width)))
	header := t.Bold(job.ID) + "  " + t.Fg("muted", oneLineCommand(job.Command))
	if directChat && job.Role != "" {
		header = t.Bold(job.ID) + " " + t.Fg("accent", "· "+job.Role) + "  " + t.Fg("muted", oneLineCommand(job.Command))
	}
	roleByID := h.roleLookup()
	lines := []string{rule, jobHubPadded(header, width)}
	for _, line := range shown {
		lines = append(lines, jobHubPadded(colorizeHubOutputLine(t, line, job.ID, roleByID), width))
	}
	targetBodyLines := rows - 2
	if directChat {
		targetBodyLines = rows - 3
	}
	for len(lines) < targetBodyLines {
		lines = append(lines, "")
	}
	lines = append(lines, rule)
	if directChat {
		prompt := t.Fg("accent", job.ID+" ❯ ") + h.msgInput + "█"
		lines = append(lines, jobHubPadded(prompt, width))
		sep := t.Fg("muted", " · ")
		position := ""
		if h.outputScroll > 0 {
			position = t.Fg("muted", fmt.Sprintf("%d lines above the end · ", h.outputScroll))
		}
		notice := ""
		if h.msgNotice != "" {
			notice = t.Fg("accent", h.msgNotice) + sep
		}
		hints := tui.RawKeyHint("↑↓ pgup pgdn", "scroll") + sep +
			tui.KeyHint(tui.ActionKeyText(tui.KBSelectConfirm), "send") + sep +
			tui.KeyHint(tui.ActionKeyText(tui.KBSelectCancel), "back") + sep +
			tui.KeyHint(tui.ActionKeyText(string(AppJobsHub)), "minimize")
		return append(lines, jobHubPadded(notice+position+hints, width))
	}
	position := ""
	if h.outputScroll > 0 {
		position = t.Fg("muted", fmt.Sprintf("%d lines above the end · ", h.outputScroll))
	}
	hints := tui.RawKeyHint("↑↓ pgup pgdn", "scroll") + t.Fg("muted", " · ") + tui.KeyHint(tui.ActionKeyText(tui.KBSelectCancel), "back")
	return append(lines, jobHubPadded(position+hints, width))
}

// agentColorPalette holds 6 calm, distinct, 256-color-safe accent colors so each
// agent (sub1, sub2, sub3, ...) gets a consistent visual identity across the Hub,
// Live Activity drawer, and Agent Message Feed.
var agentColorPalette = [][3]uint8{
	{0xD4, 0xA9, 0x53}, // brushed gold
	{0x82, 0xB1, 0xD8}, // steel blue
	{0x7D, 0xC4, 0x9A}, // sage emerald
	{0xB8, 0xA3, 0xD8}, // soft lavender
	{0xD8, 0xA8, 0x78}, // warm sand
	{0xD9, 0x82, 0x8B}, // muted coral
}

func agentAccentFg(agentID string, mode tui.TerminalColorMode) string {
	rgb := agentAccentRGB(agentID)
	return upiAnsiRGB(rgb[0], rgb[1], rgb[2], false, mode)
}

func (h *JobHubComponent) roleLookup() map[string]string {
	roleByID := map[string]string{jobs.RootAgentID: "root"}
	for _, j := range h.jobs.List() {
		if j.Role != "" {
			roleByID[j.ID] = j.Role
		} else {
			roleByID[j.ID] = j.ID
		}
	}
	return roleByID
}

// colorizeHubOutputLine highlights transcript prefixes ([assistant], [message] from <agent>,
// [tool], [user]) with per-agent colors so you can immediately tell who said what in the Hub.
func colorizeHubOutputLine(t *tui.Theme, line, ownerID string, roleByID map[string]string) string {
	mode := t.GetColorMode()
	reset := "\x1b[0m"
	switch {
	case strings.HasPrefix(line, "[assistant]"):
		col := agentAccentFg(ownerID, mode)
		rest := strings.TrimPrefix(line, "[assistant]")
		label := roleByID[ownerID]
		if label == "" {
			label = "assistant"
		}
		return col + "▎ \x1b[1m" + label + reset + t.Fg("text", rest) + reset
	case strings.HasPrefix(line, "[message] from "):
		after := strings.TrimPrefix(line, "[message] from ")
		sender, body, hasColon := strings.Cut(after, ":")
		senderID := strings.TrimSpace(sender)
		col := agentAccentFg(senderID, mode)
		label := roleByID[senderID]
		if label == "" {
			label = senderID
		}
		if hasColon {
			return col + "▎ \x1b[1m✉ " + label + reset + t.Fg("dim", ":") + t.Fg("text", body) + reset
		}
		return col + "▎ \x1b[1m✉ " + after + reset
	case strings.HasPrefix(line, "[tool]"):
		rest := strings.TrimPrefix(line, "[tool]")
		return t.Fg("accent", "⚙ tool") + t.Fg("muted", rest) + reset
	case strings.HasPrefix(line, "[user] [Message from agent "):
		after := strings.TrimPrefix(line, "[user] [Message from agent ")
		senderID, _, _ := strings.Cut(after, ",")
		senderID = strings.TrimSpace(senderID)
		col := agentAccentFg(senderID, mode)
		label := roleByID[senderID]
		if label == "" {
			label = senderID
		}
		return col + "▎ " + t.Fg("dim", "[inbox from "+label+"]") + reset
	case strings.HasPrefix(line, "[user]"):
		rest := strings.TrimPrefix(line, "[user]")
		return t.Fg("mdLink", "▸ user") + t.Fg("muted", rest) + reset
	default:
		return t.Fg("toolOutput", line) + reset
	}
}

func (h *JobHubComponent) renderFeed(t *tui.Theme, width, rows int) []string {
	msgs := h.jobs.Messages("")
	mode := t.GetColorMode()
	reset := "\x1b[0m"
	roleByID := map[string]string{jobs.RootAgentID: "root"}
	for _, j := range h.jobs.List() {
		if j.Role != "" {
			roleByID[j.ID] = j.Role
		} else {
			roleByID[j.ID] = j.ID
		}
	}
	rule := t.Fg("border", strings.Repeat("─", max(0, width)))
	header := t.Bold("Agent Message Feed") + t.Fg("muted", fmt.Sprintf("  %d messages", len(msgs)))

	var bodyLines []string
	if len(msgs) == 0 {
		bodyLines = append(bodyLines,
			jobHubPadded(t.Fg("muted", "No inter-agent messages yet."), width),
			jobHubPadded(t.Fg("muted", "When agents talk via /teamwork, /swarm, or send_message, their live conversation appears here."), width),
		)
	} else {
		wrapW := max(16, width-5)
		for _, msg := range msgs {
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
			ts := jobClockTime(msg.CreatedAt)
			msgHead := bar + " " + fromCol + "\x1b[1m● " + from + reset +
				t.Fg("dim", " → ") +
				toCol + "\x1b[1m" + to + reset +
				"  " + t.Fg("dim", ts)
			bodyLines = append(bodyLines, jobHubPadded(msgHead, width))
			for _, rawLine := range strings.Split(strings.TrimSpace(msg.Body), "\n") {
				for _, wrapped := range widthx.WrapTextWithAnsi(rawLine, wrapW) {
					bodyLines = append(bodyLines, jobHubPadded(bar+"   "+t.Fg("text", wrapped), width))
				}
			}
			bodyLines = append(bodyLines, "")
		}
	}

	room := max(1, rows-4)
	h.feedScroll = min(h.feedScroll, max(0, len(bodyLines)-room))
	end := len(bodyLines) - h.feedScroll
	shown := bodyLines[max(0, end-room):end]

	lines := []string{rule, jobHubPadded(header, width)}
	lines = append(lines, shown...)
	for len(lines) < rows-2 {
		lines = append(lines, "")
	}
	lines = append(lines, rule)
	position := ""
	if h.feedScroll > 0 {
		position = t.Fg("muted", fmt.Sprintf("%d lines above the end · ", h.feedScroll))
	}
	sep := t.Fg("muted", " · ")
	hints := tui.RawKeyHint("↑↓ pgup pgdn", "scroll") + sep +
		tui.RawKeyHint("f / esc", "back to hub") + sep +
		tui.KeyHint(tui.ActionKeyText(string(AppJobsHub)), "close")
	return append(lines, jobHubPadded(position+hints, width))
}

// Invalidate implements tui.Component; the hub keeps no render cache.
func (h *JobHubComponent) Invalidate() {}

// Dispose stops the refresh timer and the manager subscription.
func (h *JobHubComponent) Dispose() {
	h.disposeOnce.Do(func() {
		close(h.stop)
		h.unsubscribe()
	})
}

// JobHubDockComponent renders the minimized single-line Hub dock directly below the TUI footer
// whenever at least one background job or subagent exists in the session and the hub is minimized.
// µPi: minimized bottom hub dock below the status bar.
type JobHubDockComponent struct {
	jobs       *jobs.Manager
	hubKey     func() string
	isExpanded func() bool
}

// NewJobHubDockComponent creates a minimized bottom dock bar backed by mgr.
func NewJobHubDockComponent(mgr *jobs.Manager, hubKey func() string, isExpanded func() bool) *JobHubDockComponent {
	return &JobHubDockComponent{jobs: mgr, hubKey: hubKey, isExpanded: isExpanded}
}

// Invalidate implements tui.Component.
func (d *JobHubDockComponent) Invalidate() {}

// Render implements tui.Component. Returns nil when no jobs/subagents exist or when the hub is expanded.
func (d *JobHubDockComponent) Render(width int) []string {
	if d == nil || d.jobs == nil || width <= 0 {
		return nil
	}
	if d.isExpanded != nil && d.isExpanded() {
		return nil
	}
	list := d.jobs.List()
	if len(list) == 0 {
		return nil
	}
	slices.Reverse(list)
	t := tui.ActiveTheme()
	var parts []string
	parts = append(parts, t.Fg("accent", "▲ HUB"))
	const maxItems = 4
	for i, j := range list {
		if i >= maxItems {
			parts = append(parts, t.Fg("muted", fmt.Sprintf("+%d more", len(list)-maxItems)))
			break
		}
		style := jobStatusStyles[j.Status]
		if style.color == "" {
			style = jobStatusStyle{mark: "?", color: "muted"}
		}
		label := oneLineCommand(j.Command)
		if j.EffectiveKind() == jobs.KindSubagent {
			if j.Role != "" {
				label = j.Role
			} else if j.AgentType != "" {
				label = j.AgentType
			}
		}
		if len([]rune(label)) > 18 {
			label = string([]rune(label)[:17]) + "…"
		}
		parts = append(parts, fmt.Sprintf("%s %s %s", t.Fg(style.color, style.mark), j.ID, t.Fg("muted", label)))
	}
	keyText := ""
	if d.hubKey != nil {
		keyText = d.hubKey()
	}
	right := ""
	if keyText != "" {
		right = t.Fg("dim", "("+keyText+" expand)")
	}
	left := strings.Join(parts, "  ")
	if right == "" {
		return []string{jobHubPadded(left, width)}
	}
	rightW := widthx.VisibleWidth(right)
	leftBudget := width - rightW - 2
	if leftBudget <= 8 {
		return []string{jobHubPadded(left+" "+right, width)}
	}
	leftTrunc := widthx.TruncateToWidth(left, leftBudget, "…", false)
	gap := max(1, width-widthx.VisibleWidth(leftTrunc)-rightW)
	return []string{jobHubPadded(leftTrunc+strings.Repeat(" ", gap)+right, width)}
}

// jobStatusText is the footer status text while jobs run or subagents are idle, or "" when none is active.
func jobStatusText(mgr *jobs.Manager, hubKey string) string {
	running := 0
	idle := 0
	for _, j := range mgr.List() {
		switch {
		case j.Status == jobs.StatusRunning:
			running++
		case !j.Status.IsTerminal() && j.EffectiveKind() == jobs.KindSubagent:
			idle++
		}
	}
	if running == 0 && idle == 0 {
		return ""
	}
	t := tui.ActiveTheme()
	var text string
	switch {
	case running > 0 && idle > 0:
		text = fmt.Sprintf("%s %d running · %d idle", t.Fg("accent", "●"), running, idle)
	case running > 0:
		noun := "jobs"
		if running == 1 {
			noun = "job"
		}
		text = fmt.Sprintf("%s %d %s running", t.Fg("accent", "●"), running, noun)
	default:
		noun := "subagents"
		if idle == 1 {
			noun = "subagent"
		}
		text = fmt.Sprintf("%s %d %s idle", t.Fg("warning", "○"), idle, noun)
	}
	if hubKey != "" {
		text += t.Fg("dim", " ("+hubKey+")")
	}
	return text
}

// showJobHub opens the session's background job & subagent hub as a bottom split drawer
// (anchored at the bottom so the main chat stays visible above), until minimized via Alt+J or Escape.
func (m *InteractiveMode) showJobHub() {
	if m.jobHub != nil || m.opts.BackgroundJobs == nil || m.tuiInst == nil {
		return
	}
	var handle *tui.OverlayHandle
	var hub *JobHubComponent
	hubHeight := func() int {
		h := m.tuiInst.Height()
		if h <= 0 {
			h = 24
		}
		if m.opts.MicroPiUI {
			// µPi: full-height Hub so the user can browse agents, read full transcripts,
			// and chat directly with subagents across the entire terminal.
			return h
		}
		// Stock drawer takes ~55% of terminal height so root chat stays visible above.
		return min(h, max(10, h*55/100))
	}
	autoGrid := m.opts.MicroPiUI
	if autoGrid && m.opts.SettingsManager != nil && m.opts.SettingsManager.GetHubDefaultView() == "list" {
		autoGrid = false
	}
	hub = NewJobHubComponent(m.opts.BackgroundJobs, JobHubOptions{
		Rows:          hubHeight,
		RequestRender: m.requestRender,
		AutoGrid:      autoGrid,
		OnClose: func() {
			hub.Dispose()
			if handle != nil {
				handle.Hide()
			}
			m.jobHub = nil
			m.requestRender()
		},
	})
	m.jobHub = hub
	spec := tui.OverlaySpec{
		Anchor:    "bottom-left",
		Width:     &tui.OverlayValue{Value: 100, Percent: true},
		MaxHeight: &tui.OverlayValue{Value: 55, Percent: true},
	}
	if m.opts.MicroPiUI {
		spec.MaxHeight = &tui.OverlayValue{Value: 100, Percent: true}
	}
	handle = m.tuiInst.ShowOverlay(hub, spec.Options())
	m.requestRender()
}

// jobHubDockComponent returns the minimized bottom Hub dock component mounted below the footer.
// µPi: renders below m.statusLine as soon as any background job or subagent exists.
func (m *InteractiveMode) jobHubDockComponent() tui.Component {
	if m.jobHubDock == nil {
		m.jobHubDock = NewJobHubDockComponent(
			m.opts.BackgroundJobs,
			func() string {
				if m.keybindings != nil {
					return m.keybindings.KeyText(string(AppJobsHub))
				}
				return "alt+j"
			},
			func() bool { return m.jobHub != nil },
		)
	}
	return m.jobHubDock
}

// subscribeJobStatus keeps the footer's running-jobs status current, until the mode stops.
func (m *InteractiveMode) subscribeJobStatus() {
	m.attachJobStatus(m.opts.BackgroundJobs)
	m.onStop(func() error {
		if m.jobStatusUnsub != nil {
			m.jobStatusUnsub()
			m.jobStatusUnsub = nil
		}
		if m.jobHub != nil {
			m.jobHub.Dispose()
			m.jobHub = nil
		}
		return nil
	})
}

func (m *InteractiveMode) attachJobStatus(mgr *jobs.Manager) {
	if m.jobStatusUnsub != nil {
		m.jobStatusUnsub()
		m.jobStatusUnsub = nil
	}
	if mgr == nil {
		return
	}
	show := func() {
		m.updateStatusOnOwner(func() {
			if m.statusLine != nil && !m.opts.MicroPiUI {
				hubKey := ""
				if m.keybindings != nil {
					hubKey = m.keybindings.KeyText(string(AppJobsHub))
				}
				m.statusLine.SetExtensionStatus(jobStatusKey, jobStatusText(mgr, hubKey))
			}
			if m.tuiInst != nil {
				m.requestRender()
			}
		})
	}
	m.jobStatusUnsub = mgr.Subscribe(func(jobs.Event) { show() })
	show()
}

// rebindBackgroundJobs switches the Hub drawer, dock, and footer status subscription to mgr.
// µPi: guards #65 where /teamwork subagents started after a session swap (/new, /resume, /fork)
// lived on the new session's jobs.Manager while the Hub UI still read the startup manager.
func (m *InteractiveMode) rebindBackgroundJobs(mgr *jobs.Manager) {
	if mgr == nil || mgr == m.opts.BackgroundJobs {
		return
	}
	m.opts.BackgroundJobs = mgr
	if m.jobHubDock != nil {
		m.jobHubDock.jobs = mgr
	}
	if m.jobHub != nil {
		if onClose := m.jobHub.options.OnClose; onClose != nil {
			onClose()
		} else {
			m.jobHub.Dispose()
			m.jobHub = nil
		}
		m.showJobHub()
	}
	m.attachJobStatus(mgr)
}
