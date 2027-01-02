// SPDX-License-Identifier: MIT

package coding

import (
	"context"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

const (
	// TokenMeterMessageType is the customType of µPi's periodic KV-cache-friendly self-meter message.
	TokenMeterMessageType = "token-meter"
	// TokenBudgetMessageType is the customType of µPi's opt-in token budget soft warnings and hard stop notice.
	TokenBudgetMessageType = "token-budget"

	defaultTokenMeterInterval = 1
	tokenMeterEarly           = 3
)

// sessionMeterState tracks one-shot budget warnings, hard-stop emission, and tool-batch
// termination tracking per Session. Guarded by Session.meterMu.
type sessionMeterState struct {
	warned80           bool
	warned90           bool
	budgetStopped      bool
	turnToolCount      int
	turnToolTerminated int
	startedAt          time.Time
	intervalSet        bool
	intervalOverride   int
}

// resetTurnToolTermination clears per-turn tool-batch termination counters.
func (s *Session) resetTurnToolTermination() {
	if s == nil {
		return
	}
	s.meterMu.Lock()
	s.meter.turnToolCount = 0
	s.meter.turnToolTerminated = 0
	s.meterMu.Unlock()
}

// recordTurnToolResult records whether one executed tool call requested termination.
func (s *Session) recordTurnToolResult(terminated bool) {
	if s == nil {
		return
	}
	s.meterMu.Lock()
	s.meter.turnToolCount++
	if terminated {
		s.meter.turnToolTerminated++
	}
	s.meterMu.Unlock()
}

// takeTurnToolTerminated consumes per-turn tool-batch termination counters and reports
// whether a non-empty batch had every tool result request termination.
func (s *Session) takeTurnToolTerminated(expectedCount int) bool {
	if s == nil {
		return false
	}
	s.meterMu.Lock()
	count := s.meter.turnToolCount
	term := s.meter.turnToolTerminated
	s.meter.turnToolCount = 0
	s.meter.turnToolTerminated = 0
	s.meterMu.Unlock()
	return expectedCount > 0 && count == expectedCount && term == expectedCount
}

// MaxTokens returns the session's opt-in token budget (0 = unlimited/disabled).
func (s *Session) MaxTokens() int {
	if s == nil {
		return 0
	}
	return int(s.maxTokens.Load())
}

// SetMaxTokens updates the session's opt-in token budget (values <= 0 disable it).
// Changing the budget resets one-shot warning and hard-stop flags.
func (s *Session) SetMaxTokens(limit int) {
	if s == nil {
		return
	}
	if limit < 0 {
		limit = 0
	}
	s.meterMu.Lock()
	prev := int(s.maxTokens.Swap(int64(limit)))
	if prev != limit {
		s.meter.warned80 = false
		s.meter.warned90 = false
		s.meter.budgetStopped = false
	}
	s.meterMu.Unlock()
}

// TokenBudgetStopped reports whether the session's opt-in token budget hard stop has fired.
func (s *Session) TokenBudgetStopped() bool {
	return s.tokenBudgetStopped()
}

func (s *Session) tokenBudgetStopped() bool {
	if s == nil || s.maxTokens.Load() <= 0 {
		return false
	}
	s.meterMu.Lock()
	defer s.meterMu.Unlock()
	return s.meter.budgetStopped
}

func (s *Session) tokenBudgetExceededError() error {
	cap := s.MaxTokens()
	stats := s.GetSessionStats()
	return fmt.Errorf("token budget reached (%s / %s tokens); increase --max-tokens (SetMaxTokens) or start a new session to continue",
		formatCompactTokens(stats.Tokens.Total),
		formatCompactTokens(cap),
	)
}

// ParseTokenBudget parses an opt-in token budget string such as "4000000", "4M", "4m",
// "500k", "500K", or "4_000_000". "0" (including "0k"/"0m") returns (0, nil) meaning disabled.
// Negative values, empty strings, unknown suffixes, and overflows return an error.
func ParseTokenBudget(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty token budget")
	}
	if strings.HasPrefix(s, "+") {
		s = s[1:]
		if strings.HasPrefix(s, "+") {
			return 0, fmt.Errorf("invalid token budget %q", raw)
		}
	}
	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("token budget must be non-negative: %q", raw)
	}
	if strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
		return 0, fmt.Errorf("invalid token budget %q", raw)
	}

	multiplier := int64(1)
	hasSuffix := false
	if n := len(s); n > 0 {
		switch s[n-1] {
		case 'k', 'K':
			multiplier = 1_000
			s = s[:n-1]
			hasSuffix = true
		case 'm', 'M':
			multiplier = 1_000_000
			s = s[:n-1]
			hasSuffix = true
		}
	}
	if s == "" || strings.HasSuffix(s, "_") {
		return 0, fmt.Errorf("invalid token budget %q", raw)
	}
	numStr := strings.ReplaceAll(s, "_", "")
	if numStr == "" {
		return 0, fmt.Errorf("invalid token budget %q", raw)
	}

	if strings.Contains(numStr, ".") {
		if !hasSuffix {
			return 0, fmt.Errorf("invalid token budget %q (fractional values require k/m suffix)", raw)
		}
		f, err := strconv.ParseFloat(numStr, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			return 0, fmt.Errorf("invalid token budget %q", raw)
		}
		scaled := f * float64(multiplier)
		if scaled >= float64(math.MaxInt) {
			return 0, fmt.Errorf("token budget overflows int: %q", raw)
		}
		return int(math.Round(scaled)), nil
	}

	v, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid token budget %q", raw)
	}
	if v > math.MaxInt/multiplier {
		return 0, fmt.Errorf("token budget overflows int: %q", raw)
	}
	return int(v * multiplier), nil
}

func formatCompactTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return strconv.Itoa(n)
	}
}

func formatContextTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%dk", int(math.Round(float64(n)/1_000)))
	default:
		return strconv.Itoa(n)
	}
}

// SetTokenMeterInterval overrides how often µPi appends the 1-line resource meter
// on continuing tool turns: 1 = every turn, N > 1 = every N turns, 0 = disabled.
func (s *Session) SetTokenMeterInterval(n int) {
	if s == nil {
		return
	}
	if n < 0 {
		n = 0
	}
	s.meterMu.Lock()
	s.meter.intervalSet = true
	s.meter.intervalOverride = n
	s.meterMu.Unlock()
}

// TokenMeterInterval returns the active turn-meter interval (1 = every turn, 0 = off).
func (s *Session) TokenMeterInterval() int {
	return s.effectiveTokenMeterInterval()
}

func (s *Session) effectiveTokenMeterInterval() int {
	if s == nil {
		return 0
	}
	s.meterMu.Lock()
	if s.meter.intervalSet {
		v := s.meter.intervalOverride
		s.meterMu.Unlock()
		return v
	}
	s.meterMu.Unlock()
	if raw := strings.TrimSpace(os.Getenv("MICROPI_TOKEN_METER_INTERVAL")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n < 0 {
				return 0
			}
			return n
		}
	}
	if sm := s.SettingsManager(); sm != nil {
		return sm.GetTokenMeterInterval()
	}
	return defaultTokenMeterInterval
}

func (s *Session) meterElapsed() time.Duration {
	if s == nil {
		return 0
	}
	s.meterMu.Lock()
	started := s.meter.startedAt
	if started.IsZero() {
		started = time.Now()
		s.meter.startedAt = started
	}
	s.meterMu.Unlock()
	if d := time.Since(started); d > 0 {
		return d
	}
	return 0
}

func formatMeterCost(cost float64) string {
	switch {
	case cost < 0.01:
		return fmt.Sprintf("$%.4f", cost)
	case cost < 1.0:
		return fmt.Sprintf("$%.3f", cost)
	default:
		return fmt.Sprintf("$%.2f", cost)
	}
}

func formatMeterElapsed(d time.Duration) string {
	sec := int(d.Round(time.Second) / time.Second)
	if sec < 1 {
		return ""
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	min := sec / 60
	remSec := sec % 60
	if min < 60 {
		return fmt.Sprintf("%dm%02ds", min, remSec)
	}
	hr := min / 60
	remMin := min % 60
	return fmt.Sprintf("%dh%02dm", hr, remMin)
}

func formatTokenMeterLine(stats SessionStats, maxTokens int, elapsed time.Duration) string {
	callWord := "calls"
	if stats.AssistantMessages == 1 {
		callWord = "call"
	}
	var totalPart string
	if maxTokens > 0 {
		pct := float64(stats.Tokens.Total) * 100 / float64(maxTokens)
		totalPart = fmt.Sprintf("total %s / %s tok (%.1f%% of budget)",
			formatCompactTokens(stats.Tokens.Total),
			formatCompactTokens(maxTokens),
			pct,
		)
	} else {
		totalPart = fmt.Sprintf("total %s tok", formatCompactTokens(stats.Tokens.Total))
	}
	breakdown := fmt.Sprintf("(in %s, out %s, cache_read %s, cache_write %s)",
		formatCompactTokens(stats.Tokens.Input),
		formatCompactTokens(stats.Tokens.Output),
		formatCompactTokens(stats.Tokens.CacheRead),
		formatCompactTokens(stats.Tokens.CacheWrite),
	)
	var b strings.Builder
	fmt.Fprintf(&b, "[µPi meter: %d API %s | %s %s", stats.AssistantMessages, callWord, totalPart, breakdown)
	if stats.Cost > 0 {
		fmt.Fprintf(&b, " | %s", formatMeterCost(stats.Cost))
	}
	if stats.ContextUsage != nil && stats.ContextUsage.Tokens != nil {
		if stats.ContextUsage.ContextWindow > 0 {
			pct := float64(*stats.ContextUsage.Tokens) * 100 / float64(stats.ContextUsage.ContextWindow)
			fmt.Fprintf(&b, " | ctx %s/%s (%.0f%%)",
				formatContextTokens(*stats.ContextUsage.Tokens),
				formatContextTokens(stats.ContextUsage.ContextWindow),
				pct,
			)
		} else {
			fmt.Fprintf(&b, " | ctx %s/%s",
				formatContextTokens(*stats.ContextUsage.Tokens),
				formatContextTokens(stats.ContextUsage.ContextWindow),
			)
		}
	}
	if elapsedStr := formatMeterElapsed(elapsed); elapsedStr != "" {
		fmt.Fprintf(&b, " | %s", elapsedStr)
	}
	b.WriteByte(']')
	return b.String()
}

func newMeterCustomMessage(customType, content string, display bool) agent.AgentMessage {
	return agent.AgentMessage{Custom: map[string]any{
		"role":       agent.RoleCustom,
		"customType": customType,
		"content":    content,
		"display":    display,
		"timestamp":  time.Now().UnixMilli(),
	}}.WithOrderRecord()
}

// shouldEmitTokenMeter reports whether the periodic 1-line resource meter should
// be steered on a continuing tool turn. Verified by gpi.json.
func shouldEmitTokenMeter(assistantMessages, interval, cap uint64, onIntervalBoundary, warnedThisTurn bool) bool {
	if warnedThisTurn || interval == 0 || assistantMessages == 0 {
		return false
	}
	if onIntervalBoundary {
		return true
	}
	return cap > 0 && assistantMessages == 3
}

// tokenBudgetExceeded reports whether an opt-in token cap (cap > 0) has been reached.
func tokenBudgetExceeded(total, cap uint64) bool {
	return cap > 0 && total >= cap
}

// tokenBudgetWarnLevel returns the one-shot soft warning tier to emit:
// 2 for >= 90%, 1 for >= 80%, and 0 when disabled, below threshold, or already warned.
// Uses overflow-free quotient/remainder arithmetic equivalent to 10*total >= 9*cap
// and 5*total >= 4*cap over unbounded natural numbers.
func tokenBudgetWarnLevel(total, cap uint64, warned80, warned90 bool) uint8 {
	if cap == 0 {
		return 0
	}
	q10 := cap / 10
	r10 := cap % 10
	thresh90 := 9*q10 + (9*r10+9)/10
	if !warned90 && total >= thresh90 {
		return 2
	}
	q5 := cap / 5
	r5 := cap % 5
	thresh80 := 4*q5 + (4*r5+4)/5
	if !warned80 && !warned90 && total >= thresh80 {
		return 1
	}
	return 0
}

// onTurnEndMeter runs on each completed turn from dispatchTurnEndBoundary (even with no extensions).
// It enforces only the opt-in hard token budget stop (when maxTokens > 0).
// Returns true when the hard budget stop has fired and the run must stop immediately.
// Soft warnings and periodic self-meter steering run via maybeSteerTokenMeter after FinishTurn
// confirms the turn is actually continuing.
func (s *Session) onTurnEndMeter(event agent.TurnEndEvent) bool {
	if s == nil || event.Message.Assistant == nil {
		return false
	}
	cap := s.MaxTokens()
	if cap <= 0 {
		return false
	}
	stats := s.GetSessionStats()
	if stats.Tokens.Total < 0 || !tokenBudgetExceeded(uint64(stats.Tokens.Total), uint64(cap)) {
		return false
	}
	s.meterMu.Lock()
	emitNotice := !s.meter.budgetStopped
	s.meter.budgetStopped = true
	s.meterMu.Unlock()
	if emitNotice {
		msg := fmt.Sprintf(
			"Token budget reached (%s / %s tokens; in %s, out %s, cache_read %s, cache_write %s); stopping run.",
			formatCompactTokens(stats.Tokens.Total),
			formatCompactTokens(cap),
			formatCompactTokens(stats.Tokens.Input),
			formatCompactTokens(stats.Tokens.Output),
			formatCompactTokens(stats.Tokens.CacheRead),
			formatCompactTokens(stats.Tokens.CacheWrite),
		)
		// Persist and display the notice on TurnEndEvent without triggering another turn.
		//portlint:allow ctxbackground boundary notice runs without a caller cancellation context
		_ = s.SendCustomMessage(context.Background(), extension.CustomMessageRef{
			CustomType: TokenBudgetMessageType,
			Content:    msg,
			Display:    true,
		}, &extension.SendMessageOptions{TriggerTurn: new(false)})
	}
	if s.agent != nil {
		s.agent.Abort()
	}
	return true
}

// maybeSteerTokenMeter emits one-shot soft warnings at 80% and 90% of the budget and the periodic
// KV-cache-friendly self-meter line on continuing tool turns with non-zero usage.
// Callers must only invoke this when the turn is not ending (no AgentTurnEnd, not terminated,
// not error/aborted, and tokenBudgetStopped is false).
func (s *Session) maybeSteerTokenMeter(event agent.TurnEndEvent) {
	if s == nil || event.Message.Assistant == nil || s.agent == nil {
		return
	}
	// µPi: drop any stale queued token-meter so passive meters can never accumulate a steering
	// backlog or wake up an assistant after a non-tool stop=stop turn.
	s.agent.DropQueuedSteeringCustomType(TokenMeterMessageType)
	if s.tokenBudgetStopped() || len(event.ToolResults) == 0 {
		return
	}
	cap := s.MaxTokens()
	stats := s.GetSessionStats()
	if stats.Tokens.Total <= 0 {
		return
	}

	warnedThisTurn := false
	if cap > 0 {
		pct := float64(stats.Tokens.Total) * 100 / float64(cap)
		var warningMsg string
		s.meterMu.Lock()
		level := tokenBudgetWarnLevel(uint64(stats.Tokens.Total), uint64(cap), s.meter.warned80, s.meter.warned90)
		switch level {
		case 2:
			s.meter.warned90 = true
			s.meter.warned80 = true
			warningMsg = fmt.Sprintf(
				"Token budget at %.1f%% (%s / %s tokens; in %s, out %s, cache_read %s, cache_write %s). Stop opening new work and wrap up cleanly.",
				pct,
				formatCompactTokens(stats.Tokens.Total),
				formatCompactTokens(cap),
				formatCompactTokens(stats.Tokens.Input),
				formatCompactTokens(stats.Tokens.Output),
				formatCompactTokens(stats.Tokens.CacheRead),
				formatCompactTokens(stats.Tokens.CacheWrite),
			)
		case 1:
			s.meter.warned80 = true
			warningMsg = fmt.Sprintf(
				"Token budget at %.1f%% (%s / %s tokens; in %s, out %s, cache_read %s, cache_write %s). Stop opening new work and wrap up cleanly.",
				pct,
				formatCompactTokens(stats.Tokens.Total),
				formatCompactTokens(cap),
				formatCompactTokens(stats.Tokens.Input),
				formatCompactTokens(stats.Tokens.Output),
				formatCompactTokens(stats.Tokens.CacheRead),
				formatCompactTokens(stats.Tokens.CacheWrite),
			)
		}
		s.meterMu.Unlock()
		if warningMsg != "" {
			s.agent.Steer(newMeterCustomMessage(TokenBudgetMessageType, warningMsg, false))
			warnedThisTurn = true
		}
	}

	interval := s.effectiveTokenMeterInterval()
	if stats.AssistantMessages > 0 && interval > 0 && cap >= 0 &&
		!s.agent.HasQueuedSteering() &&
		shouldEmitTokenMeter(uint64(stats.AssistantMessages), uint64(interval), uint64(cap), stats.AssistantMessages%interval == 0, warnedThisTurn) {
		line := formatTokenMeterLine(stats, cap, s.meterElapsed())
		s.agent.Steer(newMeterCustomMessage(TokenMeterMessageType, line, false))
	}
}
