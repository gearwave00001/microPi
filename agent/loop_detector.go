package agent

import (
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
)

// µPi: deterministic stuck-/doom-loop detector with 1-shot corrective nudge,
// inspired by Grok Build's IdenticalToolCallRun and OpenHands' StuckDetector.
// Bare agent loops leave LoopDetector nil for upstream PiG parity; coding.Session
// wires DefaultLoopDetectorConfig unless disabled via MICROPI_LOOP_DETECTOR=0 or
// PI_LOOP_DETECTOR=0.

// ErrLoopDetected reports that the agent loop stopped because the model remained
// stuck in a repeated tool-call loop past the hard-stop threshold.
var ErrLoopDetected = errors.New("agent stopped after repeated stuck tool calls")

const (
	defaultActionErrorNudgeAt = 3
	defaultActionErrorStopAt  = 4
	defaultReadOnlyNudgeAt    = 4
	defaultReadOnlyStopAt     = 20
	defaultGeneralNudgeAt     = 8
	defaultGeneralStopAt      = 12
	defaultAlternatingNudgeAt = 6
	defaultAlternatingStopAt  = 8

	maxNudgeErrorSnippetRunes = 200
)

// LoopDetectorConfig configures µPi's deterministic stuck-/doom-loop detector.
// Zero values fall back to DefaultLoopDetectorConfig's thresholds. A negative
// threshold disables that specific rule.
type LoopDetectorConfig struct {
	// ActionErrorNudgeAt and ActionErrorStopAt count consecutive turns where the
	// same failing tool call (canonical name + args, IsError == true) repeats.
	// Defaults: 3 (1-shot nudge), 4 (hard stop).
	ActionErrorNudgeAt int
	ActionErrorStopAt  int

	// ReadOnlyNudgeAt and ReadOnlyStopAt count consecutive identical turns where
	// every tool call in the turn targets a tool in ReadOnlyTools.
	// Defaults: 4 (1-shot nudge), 20 (hard stop).
	ReadOnlyNudgeAt int
	ReadOnlyStopAt  int

	// GeneralNudgeAt and GeneralStopAt count consecutive identical turns for
	// general (non-read-only) tool calls.
	// Defaults: 8 (1-shot nudge), 12 (hard stop).
	GeneralNudgeAt int
	GeneralStopAt  int

	// AlternatingNudgeAt and AlternatingStopAt count consecutive turns forming an
	// alternating [A, B, A, B, ...] ping-pong cycle with matching actions and results.
	// Defaults: 6 (3 cycles, 1-shot nudge), 8 (4 cycles, hard stop).
	AlternatingNudgeAt int
	AlternatingStopAt  int

	// ReadOnlyTools names tools classified into the tighter read-only tier.
	// When nil, defaults to read, grep, find, ls, project_search.
	ReadOnlyTools map[string]bool

	// µPi: StateObservingTools names tools whose successful (!IsError) calls observe
	// external state and reset active loop streaks (e.g. wait, subagent_wait).
	// Failed calls still count toward loop detection. When nil, defaults to
	// wait, subagent_wait.
	StateObservingTools []string

	// µPi: BookkeepingTools names tools that are transparent to loop detection
	// on success (!IsError) (neither increment nor reset active streaks, e.g.
	// todo_write, plan). Failed calls still count toward loop detection.
	// When nil, defaults to todo_write, plan.
	BookkeepingTools []string
}

// DefaultLoopDetectorConfig returns µPi's default loop detector thresholds.
func DefaultLoopDetectorConfig() *LoopDetectorConfig {
	return &LoopDetectorConfig{
		ActionErrorNudgeAt:  defaultActionErrorNudgeAt,
		ActionErrorStopAt:   defaultActionErrorStopAt,
		ReadOnlyNudgeAt:     defaultReadOnlyNudgeAt,
		ReadOnlyStopAt:      defaultReadOnlyStopAt,
		GeneralNudgeAt:      defaultGeneralNudgeAt,
		GeneralStopAt:       defaultGeneralStopAt,
		AlternatingNudgeAt:  defaultAlternatingNudgeAt,
		AlternatingStopAt:   defaultAlternatingStopAt,
		ReadOnlyTools:       defaultReadOnlyTools(),
		StateObservingTools: defaultStateObservingToolNames(),
		BookkeepingTools:    defaultBookkeepingToolNames(),
	}
}

func defaultReadOnlyTools() map[string]bool {
	return map[string]bool{
		"read":           true,
		"grep":           true,
		"find":           true,
		"ls":             true,
		"project_search": true,
		"web_search":     true,
		"web_fetch":      true,
		"chat_search":    true,
		"chat_read":      true,
	}
}

func defaultStateObservingToolNames() []string {
	return []string{"wait", "subagent_wait"}
}

func defaultBookkeepingToolNames() []string {
	return []string{"todo_write", "plan", "update_steps"}
}

func toolNameSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}

func resolveThreshold(configured, fallback int) int {
	if configured == 0 {
		return fallback
	}
	return configured
}

type loopAction int

const (
	loopActionNone loopAction = iota
	loopActionNudge
	loopActionStop
)

type loopDecision struct {
	action  loopAction
	rule    string
	message string
}

type turnFingerprint struct {
	stepSig     string
	resultHash  uint64
	primaryTool string
}

type loopDetector struct {
	actionErrorNudgeAt  int
	actionErrorStopAt   int
	readOnlyNudgeAt     int
	readOnlyStopAt      int
	generalNudgeAt      int
	generalStopAt       int
	alternatingNudgeAt  int
	alternatingStopAt   int
	readOnlyTools       map[string]bool
	stateObservingTools map[string]bool
	bookkeepingTools    map[string]bool
	historyCap          int

	// Rule 1: repeating action-error streak.
	lastErrorSig string
	errorStreak  int
	errorNudged  bool

	// Rule 2: identical tool-call streak.
	lastStepSig     string
	identicalStreak int
	identicalNudged bool

	// Rule 3: alternating [A, B] ping-pong cycle.
	history    []turnFingerprint
	altPairSig string
	altNudged  bool
}

func newLoopDetector(cfg *LoopDetectorConfig) *loopDetector {
	if cfg == nil {
		return nil
	}
	roTools := defaultReadOnlyTools()
	if cfg.ReadOnlyTools != nil {
		roTools = maps.Clone(cfg.ReadOnlyTools)
	}
	stateTools := toolNameSet(defaultStateObservingToolNames())
	if cfg.StateObservingTools != nil {
		stateTools = toolNameSet(cfg.StateObservingTools)
	}
	bookTools := toolNameSet(defaultBookkeepingToolNames())
	if cfg.BookkeepingTools != nil {
		bookTools = toolNameSet(cfg.BookkeepingTools)
	}
	altNudge := resolveThreshold(cfg.AlternatingNudgeAt, defaultAlternatingNudgeAt)
	altStop := resolveThreshold(cfg.AlternatingStopAt, defaultAlternatingStopAt)
	historyCap := max(altStop, altNudge, defaultAlternatingStopAt)
	return &loopDetector{
		actionErrorNudgeAt:  resolveThreshold(cfg.ActionErrorNudgeAt, defaultActionErrorNudgeAt),
		actionErrorStopAt:   resolveThreshold(cfg.ActionErrorStopAt, defaultActionErrorStopAt),
		readOnlyNudgeAt:     resolveThreshold(cfg.ReadOnlyNudgeAt, defaultReadOnlyNudgeAt),
		readOnlyStopAt:      resolveThreshold(cfg.ReadOnlyStopAt, defaultReadOnlyStopAt),
		generalNudgeAt:      resolveThreshold(cfg.GeneralNudgeAt, defaultGeneralNudgeAt),
		generalStopAt:       resolveThreshold(cfg.GeneralStopAt, defaultGeneralStopAt),
		alternatingNudgeAt:  altNudge,
		alternatingStopAt:   altStop,
		readOnlyTools:       roTools,
		stateObservingTools: stateTools,
		bookkeepingTools:    bookTools,
		historyCap:          historyCap,
	}
}

// reset clears all active loop streaks (called on user prompt, steering, follow-up, or text-only turn).
func (d *loopDetector) reset() {
	if d == nil {
		return
	}
	d.lastErrorSig = ""
	d.errorStreak = 0
	d.errorNudged = false
	d.lastStepSig = ""
	d.identicalStreak = 0
	d.identicalNudged = false
	d.history = d.history[:0]
	d.altPairSig = ""
	d.altNudged = false
}

// observe records one completed assistant turn + its tool results and returns
// whether the loop should continue normally, inject a 1-shot nudge, or hard stop.
func (d *loopDetector) observe(assistant *AssistantMessage, toolResults []ToolResultMessage) loopDecision {
	if d == nil || assistant == nil {
		return loopDecision{}
	}

	stepSig, primaryTool, allReadOnly, hasStateObserving, allBookkeeping, toolCount := buildStepSignature(
		assistant.Content, d.readOnlyTools, d.stateObservingTools, d.bookkeepingTools,
	)
	if toolCount == 0 {
		d.reset()
		return loopDecision{}
	}

	hasError, errorTool, errorSnippet := summarizeToolErrors(toolResults)
	// µPi: strict priority inspired by deepseek-harness repeat-tool-reminder:
	// 1. Successful state-observing calls (e.g. wait, subagent_wait) reset repeat chains.
	// 2. Successful bookkeeping-only turns (e.g. todo_write, plan) are transparent (neither increment nor reset).
	// 3. Normal tracking (including failed state-observing and failed bookkeeping calls).
	if !hasError && hasStateObserving {
		d.reset()
		return loopDecision{}
	}
	if !hasError && allBookkeeping {
		return loopDecision{}
	}

	resultHash := hashToolResults(toolResults)

	// Update Rule 1: repeating action-error streak.
	if hasError {
		if stepSig == d.lastErrorSig {
			d.errorStreak++
		} else {
			d.lastErrorSig = stepSig
			d.errorStreak = 1
			d.errorNudged = false
		}
	} else {
		d.lastErrorSig = ""
		d.errorStreak = 0
		d.errorNudged = false
	}

	// Update Rule 2: identical tool-call streak.
	if stepSig == d.lastStepSig {
		d.identicalStreak++
	} else {
		d.lastStepSig = stepSig
		d.identicalStreak = 1
		d.identicalNudged = false
	}

	// Update Rule 3: alternating [A, B] ping-pong history.
	if len(d.history) >= d.historyCap && d.historyCap > 0 {
		copy(d.history, d.history[1:])
		d.history[len(d.history)-1] = turnFingerprint{
			stepSig:     stepSig,
			resultHash:  resultHash,
			primaryTool: primaryTool,
		}
	} else if d.historyCap > 0 {
		d.history = append(d.history, turnFingerprint{
			stepSig:     stepSig,
			resultHash:  resultHash,
			primaryTool: primaryTool,
		})
	}
	altLen, altPairSig, altToolA, altToolB := d.alternatingRun()
	if altPairSig == "" || altPairSig != d.altPairSig {
		d.altPairSig = altPairSig
		d.altNudged = false
	}

	identicalNudgeAt := d.generalNudgeAt
	identicalStopAt := d.generalStopAt
	identicalRule := "identical-general"
	if allReadOnly {
		identicalNudgeAt = d.readOnlyNudgeAt
		identicalStopAt = d.readOnlyStopAt
		identicalRule = "identical-readonly"
	}

	// Priority 1: hard-stop checks across all enabled rules.
	if d.actionErrorStopAt > 0 && d.errorStreak >= d.actionErrorStopAt {
		tool := primaryTool
		if errorTool != "" {
			tool = errorTool
		}
		return loopDecision{
			action:  loopActionStop,
			rule:    "action-error",
			message: fmt.Sprintf("tool %q failed %d consecutive times with identical arguments", tool, d.errorStreak),
		}
	}
	if identicalStopAt > 0 && d.identicalStreak >= identicalStopAt {
		return loopDecision{
			action:  loopActionStop,
			rule:    identicalRule,
			message: fmt.Sprintf("tool %q called %d consecutive times with identical arguments", primaryTool, d.identicalStreak),
		}
	}
	if d.alternatingStopAt > 0 && altLen >= d.alternatingStopAt {
		return loopDecision{
			action:  loopActionStop,
			rule:    "alternating",
			message: fmt.Sprintf("alternating tool-call loop between %q and %q persisted for %d turns with identical results", altToolA, altToolB, altLen),
		}
	}

	// Priority 2: 1-shot nudge checks across all enabled rules.
	if d.actionErrorNudgeAt > 0 && d.errorStreak >= d.actionErrorNudgeAt && !d.errorNudged {
		d.errorNudged = true
		tool := primaryTool
		if errorTool != "" {
			tool = errorTool
		}
		return loopDecision{
			action:  loopActionNudge,
			rule:    "action-error",
			message: formatActionErrorNudge(tool, d.errorStreak, errorSnippet),
		}
	}
	if identicalNudgeAt > 0 && d.identicalStreak >= identicalNudgeAt && !d.identicalNudged {
		d.identicalNudged = true
		return loopDecision{
			action:  loopActionNudge,
			rule:    identicalRule,
			message: formatIdenticalCallNudge(primaryTool, d.identicalStreak, allReadOnly),
		}
	}
	if d.alternatingNudgeAt > 0 && altLen >= d.alternatingNudgeAt && !d.altNudged {
		d.altNudged = true
		return loopDecision{
			action:  loopActionNudge,
			rule:    "alternating",
			message: formatAlternatingNudge(altToolA, altToolB, altLen),
		}
	}

	return loopDecision{}
}

// alternatingRun returns the length of the trailing [A, B, A, B, ...] cycle where
// both stepSig and resultHash match at alternating positions and A.stepSig != B.stepSig.
func (d *loopDetector) alternatingRun() (length int, pairSig, toolA, toolB string) {
	n := len(d.history)
	if n < 2 {
		return 0, "", "", ""
	}
	last := d.history[n-1]
	prev := d.history[n-2]
	if last.stepSig == prev.stepSig {
		return 0, "", "", ""
	}
	count := 2
	for i := n - 3; i >= 0; i-- {
		expected := prev
		if (n-1-i)%2 == 0 {
			expected = last
		}
		if d.history[i].stepSig != expected.stepSig || d.history[i].resultHash != expected.resultHash {
			break
		}
		count++
	}
	if count < 4 {
		// µPi: fewer than 2 full [A, B] cycles is not an alternating loop; return 0 so
		// low AlternatingNudgeAt values (< 4) never emit empty tool names or repeat nudges.
		return 0, "", "", ""
	}
	if prev.stepSig < last.stepSig {
		pairSig = prev.stepSig + "\x1d" + last.stepSig
		toolA, toolB = prev.primaryTool, last.primaryTool
	} else {
		pairSig = last.stepSig + "\x1d" + prev.stepSig
		toolA, toolB = last.primaryTool, prev.primaryTool
	}
	return count, pairSig, toolA, toolB
}

func buildStepSignature(blocks []ai.AssistantContentBlock, readOnlyTools, stateObservingTools, bookkeepingTools map[string]bool) (sig, primaryTool string, allReadOnly, hasStateObserving, allBookkeeping bool, count int) {
	allReadOnly = true
	allBookkeeping = true
	var single string
	var multi []string

	for _, block := range blocks {
		tc, ok := block.(ai.ToolCall)
		if !ok {
			continue
		}
		if count == 0 {
			primaryTool = tc.Name
		}
		if !readOnlyTools[tc.Name] {
			allReadOnly = false
		}
		if stateObservingTools[tc.Name] {
			hasStateObserving = true
		}
		if !bookkeepingTools[tc.Name] {
			allBookkeeping = false
		}
		raw, _ := tc.ArgumentsJSON()
		part := tc.Name + "\x1f" + canonicalToolCallArgs(raw)
		if count == 0 {
			single = part
		} else {
			if count == 1 {
				multi = make([]string, 0, 4)
				multi = append(multi, single)
			}
			multi = append(multi, part)
		}
		count++
	}

	if count == 0 {
		return "", "", false, false, false, 0
	}
	if count == 1 {
		return single, primaryTool, allReadOnly, hasStateObserving, allBookkeeping, 1
	}
	slices.Sort(multi)
	return strings.Join(multi, "\x1e"), primaryTool, allReadOnly, hasStateObserving, allBookkeeping, count
}

func canonicalToolCallArgs(raw []byte) string {
	if canon, ok := canonicalArgs(raw); ok {
		return canon
	}
	return strings.TrimSpace(string(raw))
}

func summarizeToolErrors(results []ToolResultMessage) (hasError bool, toolName, snippet string) {
	for i := range results {
		if !results[i].IsError {
			continue
		}
		hasError = true
		if toolName == "" {
			toolName = results[i].ToolName
			snippet = truncateSnippet(strings.TrimSpace(results[i].Text()), maxNudgeErrorSnippetRunes)
		}
	}
	return hasError, toolName, snippet
}

func hashToolResults(results []ToolResultMessage) uint64 {
	h := fnv.New64a()
	for i := range results {
		_, _ = h.Write([]byte(results[i].ToolName))
		if results[i].IsError {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
		for _, block := range results[i].Content {
			if text, ok := block.(ai.TextContent); ok {
				_, _ = h.Write([]byte(normalizeTruncatedOutputPaths(text.Text)))
			}
		}
		_, _ = h.Write([]byte{0x1e})
	}
	return h.Sum64()
}

// µPi: normalizeTruncatedOutputPaths strips ephemeral temp file paths inside
// "[Showing ... Full output: <path> (full sha256: <hex>)]" notices before hashing
// tool results, while preserving any "(full sha256: <hex>)" digest. Identical
// truncated outputs with different temp paths hash identically (true loops caught),
// while outputs mutating past the truncation window produce different digests.
func normalizeTruncatedOutputPaths(s string) string {
	const marker = "Full output: "
	if !strings.Contains(s, marker) {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	rest := s
	for {
		idx := strings.Index(rest, marker)
		if idx < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:idx+len(marker)])
		after := rest[idx+len(marker):]
		bracketStart := strings.LastIndexByte(rest[:idx], '[')
		if bracketStart < 0 || !strings.HasPrefix(rest[bracketStart:], "[Showing ") ||
			strings.IndexByte(rest[bracketStart:idx], ']') >= 0 ||
			strings.IndexByte(rest[bracketStart:idx], '\n') >= 0 {
			rest = after
			continue
		}
		closeIdx := strings.IndexByte(after, ']')
		if closeIdx < 0 || strings.IndexByte(after[:closeIdx], '\n') >= 0 {
			rest = after
			continue
		}
		pathEnd := closeIdx
		if shaIdx := strings.Index(after[:closeIdx], " (full sha256:"); shaIdx >= 0 {
			pathEnd = shaIdx
		}
		out.WriteString("<temp-path>")
		rest = after[pathEnd:]
	}
	return out.String()
}

func truncateSnippet(s string, maxRunes int) string {
	if s == "" {
		return ""
	}
	// Collapse newlines to spaces so the warning stays compact.
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func formatActionErrorNudge(tool string, count int, errSnippet string) string {
	if errSnippet != "" {
		return fmt.Sprintf("You have called %q with the exact same arguments %d times in a row and it failed each time (%s). Do not repeat this call unchanged. Inspect the error, change your strategy or arguments, or stop and explain the blocker.", tool, count, errSnippet)
	}
	return fmt.Sprintf("You have called %q with the exact same arguments %d times in a row and it failed each time. Do not repeat this call unchanged. Change your strategy or arguments, or stop and explain the blocker.", tool, count)
}

func formatIdenticalCallNudge(tool string, count int, readOnly bool) string {
	if readOnly {
		return fmt.Sprintf("You have repeated the exact same read-only %q call %d times in a row. You already have this output in context; do not re-read unchanged data. Use what you observed to take a different next step, or stop and report your findings.", tool, count)
	}
	return fmt.Sprintf("You have called %q with the exact same arguments %d times in a row. Do not repeat the same call unchanged. Change your approach, verify whether the goal is already met, or stop and explain what is blocking progress.", tool, count)
}

func formatAlternatingNudge(toolA, toolB string, count int) string {
	return fmt.Sprintf("You have been alternating between %q and %q for %d consecutive turns with identical arguments and results. Break out of this cycle: change your approach, try a different command or target, or stop and explain the blocker.", toolA, toolB, count)
}

func newLoopWarningMessage(content string) AgentMessage {
	return AgentMessage{Custom: map[string]any{
		"role":       RoleCustom,
		"customType": LoopWarningMessageType,
		"content":    content,
		"display":    true,
		"timestamp":  time.Now().UnixMilli(),
	}}.WithOrderRecord()
}

func hasUserMessage(msgs []AgentMessage) bool {
	for i := range msgs {
		if msgs[i].User != nil {
			return true
		}
	}
	return false
}

// µPi: background job and subagent completion notifications arrive as RoleCustom
// steering messages with customType == "background-job"; reset loop streaks on arrival.
func hasBackgroundJobMessage(msgs []AgentMessage) bool {
	for i := range msgs {
		if msgs[i].Custom != nil && msgs[i].Custom["role"] == RoleCustom && msgs[i].Custom["customType"] == "background-job" {
			return true
		}
	}
	return false
}
