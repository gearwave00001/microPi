// SPDX-License-Identifier: MIT

package coding

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

func TestParseTokenBudget(t *testing.T) {
	valid := []struct {
		raw  string
		want int
	}{
		{"0", 0},
		{"0k", 0},
		{"0M", 0},
		{"4000000", 4_000_000},
		{"4_000_000", 4_000_000},
		{"4M", 4_000_000},
		{"4m", 4_000_000},
		{"500k", 500_000},
		{"500K", 500_000},
		{"1.5m", 1_500_000},
		{"2.5K", 2_500},
		{" 42k ", 42_000},
	}
	for _, tc := range valid {
		got, err := ParseTokenBudget(tc.raw)
		if err != nil {
			t.Errorf("ParseTokenBudget(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseTokenBudget(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"-1",
		"-5k",
		"++5",
		"+-5",
		"abc",
		"4g",
		"4mm",
		"k",
		"M",
		"_100",
		"100_",
		"4__0",
		"1.5",
		"4_k",
	}
	for _, raw := range invalid {
		if got, err := ParseTokenBudget(raw); err == nil {
			t.Errorf("ParseTokenBudget(%q) = %d, want error", raw, got)
		}
	}
}

func TestFormatTokenMeterLine(t *testing.T) {
	ctxTok := 42_000
	stats := SessionStats{
		AssistantMessages: 15,
		Tokens: SessionStatsTokens{
			Input:      110_200,
			Output:     28_400,
			CacheRead:  1_280_000,
			CacheWrite: 2_000,
			Total:      1_420_000,
		},
		ContextUsage: &SessionContextUsage{
			Tokens:        &ctxTok,
			ContextWindow: 262_144,
		},
	}

	gotNoCap := formatTokenMeterLine(stats, 0, 0)
	wantNoCap := "[µPi meter: 15 API calls | total 1.42M tok (in 110.2k, out 28.4k, cache_read 1.28M, cache_write 2.0k) | ctx 42k/262k (16%)]"
	if gotNoCap != wantNoCap {
		t.Errorf("without cap:\ngot:  %q\nwant: %q", gotNoCap, wantNoCap)
	}

	gotWithCap := formatTokenMeterLine(stats, 4_000_000, 0)
	wantWithCap := "[µPi meter: 15 API calls | total 1.42M / 4.00M tok (35.5% of budget) (in 110.2k, out 28.4k, cache_read 1.28M, cache_write 2.0k) | ctx 42k/262k (16%)]"
	if gotWithCap != wantWithCap {
		t.Errorf("with cap:\ngot:  %q\nwant: %q", gotWithCap, wantWithCap)
	}

	statsWithCost := stats
	statsWithCost.Cost = 0.042
	gotWithCostAndTime := formatTokenMeterLine(statsWithCost, 0, 72*time.Second)
	wantWithCostAndTime := "[µPi meter: 15 API calls | total 1.42M tok (in 110.2k, out 28.4k, cache_read 1.28M, cache_write 2.0k) | $0.042 | ctx 42k/262k (16%) | 1m12s]"
	if gotWithCostAndTime != wantWithCostAndTime {
		t.Errorf("with cost+time:\ngot:  %q\nwant: %q", gotWithCostAndTime, wantWithCostAndTime)
	}

	statsNoCtx := stats
	statsNoCtx.AssistantMessages = 1
	statsNoCtx.ContextUsage = nil
	gotNoCtx := formatTokenMeterLine(statsNoCtx, 0, 0)
	if strings.Contains(gotNoCtx, "ctx") {
		t.Errorf("expected ctx omitted when ContextUsage is nil, got %q", gotNoCtx)
	}
	if !strings.Contains(gotNoCtx, "1 API call |") {
		t.Errorf("expected singular '1 API call |', got %q", gotNoCtx)
	}

	statsNilTok := stats
	statsNilTok.ContextUsage = &SessionContextUsage{Tokens: nil, ContextWindow: 128_000}
	gotNilTok := formatTokenMeterLine(statsNilTok, 0, 0)
	if strings.Contains(gotNilTok, "ctx") {
		t.Errorf("expected ctx omitted when ContextUsage.Tokens is nil, got %q", gotNilTok)
	}
}

type meterDummyTool struct {
	name string
}

func (d meterDummyTool) Name() string  { return d.name }
func (d meterDummyTool) Label() string { return d.name }
func (d meterDummyTool) Schema() ai.ToolSchema {
	return ai.ToolSchema{Name: d.name, Description: "dummy meter test tool", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}
}
func (d meterDummyTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeSequential }
func (d meterDummyTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "ok"}}}, nil
}

func meterToolCall(id, toolName string, input, output, cacheRead, cacheWrite int) scriptedResponse {
	total := input + output + cacheRead + cacheWrite
	return func([]ai.Message) *ai.AssistantMessage {
		return &ai.AssistantMessage{
			Content:    []ai.AssistantContentBlock{ai.ToolCall{ID: id, Name: toolName, Arguments: ai.JsonObject{}}},
			Provider:   "faux",
			Model:      "faux-1",
			StopReason: ai.StopReasonToolUse,
			Usage: ai.Usage{
				Input:       input,
				Output:      output,
				CacheRead:   cacheRead,
				CacheWrite:  cacheWrite,
				TotalTokens: total,
			},
			Timestamp: time.Now().UnixMilli(),
		}
	}
}

func meterReply(text string, input, output int) scriptedResponse {
	return func([]ai.Message) *ai.AssistantMessage {
		return &ai.AssistantMessage{
			Content:    []ai.AssistantContentBlock{ai.TextContent{Text: text}},
			Provider:   "faux",
			Model:      "faux-1",
			StopReason: ai.StopReasonStop,
			Usage: ai.Usage{
				Input:       input,
				Output:      output,
				TotalTokens: input + output,
			},
			Timestamp: time.Now().UnixMilli(),
		}
	}
}

func TestSessionMeterDefaultUnlimited(t *testing.T) {
	tool := meterDummyTool{name: "noop"}
	h := newRecoveryHarness(t, harnessOptions{
		tools: []agent.AgentTool{tool},
	},
		meterToolCall("c1", "noop", 100, 20, 0, 0),
		meterToolCall("c2", "noop", 100, 20, 0, 0),
		meterToolCall("c3", "noop", 100, 20, 0, 0),
		meterToolCall("c4", "noop", 100, 20, 0, 0),
		meterToolCall("c5", "noop", 100, 20, 0, 0),
		meterReply("all done", 100, 20),
	)

	if h.session.MaxTokens() != 0 {
		t.Fatalf("default MaxTokens = %d, want 0", h.session.MaxTokens())
	}

	promptHarness(t, h, "run 5 tools then finish")

	if got := h.provider.callCount(); got != 6 {
		t.Fatalf("model calls = %d, want 6", got)
	}
	meterMsgs := customTypes(h, TokenMeterMessageType)
	if len(meterMsgs) != 5 {
		t.Fatalf("token-meter messages = %d, want 5 (default every-turn interval=1); all custom=%v", len(meterMsgs), customTypes(h, ""))
	}
	if budgetMsgs := customTypes(h, TokenBudgetMessageType); len(budgetMsgs) != 0 {
		t.Fatalf("token-budget messages = %d, want 0 when MaxTokens==0", len(budgetMsgs))
	}
	var foundMeter map[string]any
	for _, m := range h.session.Messages() {
		if m.Custom != nil && m.Custom["customType"] == TokenMeterMessageType {
			foundMeter = m.Custom
		}
	}
	content, _ := foundMeter["content"].(string)
	if !strings.HasPrefix(content, "[µPi meter: 5 API calls | total 600 tok") {
		t.Errorf("meter content = %q, want prefix for 5 API calls / 600 tok", content)
	}
	if foundMeter["display"] != false {
		t.Errorf("meter display = %v, want false", foundMeter["display"])
	}
	if last := lastAssistant(h); last == nil || last.StopReason != ai.StopReasonStop {
		t.Fatalf("last assistant = %+v, want StopReasonStop", last)
	}
}

func TestSessionMeterConfigurableIntervals(t *testing.T) {
	tool := meterDummyTool{name: "noop"}
	t.Run("every 5 turns", func(t *testing.T) {
		h := newRecoveryHarness(t, harnessOptions{tools: []agent.AgentTool{tool}},
			meterToolCall("c1", "noop", 100, 20, 0, 0),
			meterToolCall("c2", "noop", 100, 20, 0, 0),
			meterToolCall("c3", "noop", 100, 20, 0, 0),
			meterToolCall("c4", "noop", 100, 20, 0, 0),
			meterToolCall("c5", "noop", 100, 20, 0, 0),
			meterReply("all done", 100, 20),
		)
		h.session.SetTokenMeterInterval(5)
		promptHarness(t, h, "run 5 tools")
		if got := len(customTypes(h, TokenMeterMessageType)); got != 1 {
			t.Fatalf("interval=5: token-meter messages = %d, want 1", got)
		}
	})
	t.Run("disabled interval 0", func(t *testing.T) {
		h := newRecoveryHarness(t, harnessOptions{tools: []agent.AgentTool{tool}},
			meterToolCall("c1", "noop", 100, 20, 0, 0),
			meterToolCall("c2", "noop", 100, 20, 0, 0),
			meterReply("all done", 100, 20),
		)
		h.session.SetTokenMeterInterval(0)
		promptHarness(t, h, "run 2 tools")
		if got := len(customTypes(h, TokenMeterMessageType)); got != 0 {
			t.Fatalf("interval=0: token-meter messages = %d, want 0", got)
		}
	})
	t.Run("env MICROPI_TOKEN_METER_INTERVAL", func(t *testing.T) {
		t.Setenv("MICROPI_TOKEN_METER_INTERVAL", "2")
		h := newRecoveryHarness(t, harnessOptions{tools: []agent.AgentTool{tool}},
			meterToolCall("c1", "noop", 100, 20, 0, 0),
			meterToolCall("c2", "noop", 100, 20, 0, 0),
			meterToolCall("c3", "noop", 100, 20, 0, 0),
			meterToolCall("c4", "noop", 100, 20, 0, 0),
			meterReply("all done", 100, 20),
		)
		promptHarness(t, h, "run 4 tools")
		if got := len(customTypes(h, TokenMeterMessageType)); got != 2 {
			t.Fatalf("env interval=2: token-meter messages = %d, want 2", got)
		}
	})
}

func TestSessionMeterZeroUsageAndFinalTurnEmitNothing(t *testing.T) {
	tool := meterDummyTool{name: "noop"}
	h := newRecoveryHarness(t, harnessOptions{
		tools: []agent.AgentTool{tool},
	},
		fauxToolCall("noop"),
		fauxToolCall("noop"),
		fauxToolCall("noop"),
		fauxToolCall("noop"),
		fauxToolCall("noop"),
		fauxReply("done", ai.StopReasonStop, 0),
	)

	promptHarness(t, h, "run 5 zero-usage tools")

	if got := customTypes(h, TokenMeterMessageType); len(got) != 0 {
		t.Fatalf("expected 0 token-meter messages on zero-usage turns, got %d", len(got))
	}
	if got := customTypes(h, TokenBudgetMessageType); len(got) != 0 {
		t.Fatalf("expected 0 token-budget messages on zero-usage turns, got %d", len(got))
	}
}

func TestSessionMeterBudgetWarningsAndHardStop(t *testing.T) {
	tool := meterDummyTool{name: "noop"}
	h := newRecoveryHarness(t, harnessOptions{
		tools: []agent.AgentTool{tool},
	},
		meterToolCall("c1", "noop", 180, 20, 0, 0), // total 200 (20%)
		meterToolCall("c2", "noop", 180, 20, 0, 0), // total 400 (40%)
		meterToolCall("c3", "noop", 180, 20, 0, 0), // total 600 (60%) -> early meter at call 3
		meterToolCall("c4", "noop", 200, 20, 0, 0), // total 820 (82%) -> 80% warning
		meterToolCall("c5", "noop", 90, 10, 0, 0),  // total 920 (92%) -> 90% warning (no duplicate meter)
		meterToolCall("c6", "noop", 110, 20, 0, 0), // total 1050 (105%) -> hard stop
		meterReply("should never run", 10, 10),
	)
	h.session.SetMaxTokens(1000)

	promptHarness(t, h, "work until budget hits")

	if got := h.provider.callCount(); got != 6 {
		t.Fatalf("model calls = %d, want 6 (must stop cleanly without calling turn 7)", got)
	}

	var meterContents []string
	var softWarnings []string
	var hardStops []string
	for _, m := range h.session.Messages() {
		if m.Custom == nil {
			continue
		}
		ct, _ := m.Custom["customType"].(string)
		content, _ := m.Custom["content"].(string)
		display, _ := m.Custom["display"].(bool)
		switch ct {
		case TokenMeterMessageType:
			meterContents = append(meterContents, content)
		case TokenBudgetMessageType:
			if display {
				hardStops = append(hardStops, content)
			} else {
				softWarnings = append(softWarnings, content)
			}
		}
	}

	if len(meterContents) != 3 || !strings.Contains(meterContents[2], "3 API calls | total 600 / 1.0k tok (60.0% of budget)") {
		t.Fatalf("meterContents = %v, want 3 per-turn meters (calls 1-3, no duplicate on warning turns 4-5)", meterContents)
	}
	if len(softWarnings) != 2 {
		t.Fatalf("softWarnings = %v, want 2 (80%% and 90%%)", softWarnings)
	}
	if !strings.Contains(softWarnings[0], "82.0%") || !strings.Contains(softWarnings[0], "Stop opening new work and wrap up cleanly.") {
		t.Errorf("first soft warning = %q", softWarnings[0])
	}
	if !strings.Contains(softWarnings[1], "92.0%") || !strings.Contains(softWarnings[1], "Stop opening new work and wrap up cleanly.") {
		t.Errorf("second soft warning = %q", softWarnings[1])
	}
	if len(hardStops) != 1 {
		t.Fatalf("hardStops = %v, want 1 displayed hard stop notice", hardStops)
	}
	if !strings.Contains(hardStops[0], "Token budget reached (1.1k / 1.0k tokens") || !strings.Contains(hardStops[0], "stopping run.") {
		t.Errorf("hard stop notice = %q", hardStops[0])
	}
	if !h.session.tokenBudgetStopped() || !h.session.TokenBudgetStopped() {
		t.Errorf("expected tokenBudgetStopped() and TokenBudgetStopped() == true after hard stop")
	}

	// Follow-up prompt while stopped must fail cleanly without another API call.
	callsBefore := h.provider.callCount()
	if err := h.session.Prompt(context.Background(), "follow-up past budget"); err == nil {
		t.Fatalf("expected follow-up prompt to fail while TokenBudgetStopped() is true")
	}
	if got := h.provider.callCount(); got != callsBefore {
		t.Fatalf("provider calls after rejected follow-up = %d, want %d", got, callsBefore)
	}

	// Raising the budget resets the stopped flag.
	h.session.SetMaxTokens(2000)
	if h.session.tokenBudgetStopped() || h.session.TokenBudgetStopped() {
		t.Errorf("expected tokenBudgetStopped() and TokenBudgetStopped() == false after raising MaxTokens")
	}
}

type meterTerminateTool struct {
	name string
}

func (d meterTerminateTool) Name() string  { return d.name }
func (d meterTerminateTool) Label() string { return d.name }
func (d meterTerminateTool) Schema() ai.ToolSchema {
	return ai.ToolSchema{Name: d.name, Description: "terminating meter test tool", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}
}
func (d meterTerminateTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeSequential }
func (d meterTerminateTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	return agent.AgentToolResult{
		Content:   []ai.ToolResultMessageContent{ai.TextContent{Text: "done"}},
		Terminate: true,
	}, nil
}

func TestSessionMeterDoesNotRestartTerminatingTurn(t *testing.T) {
	tool := meterTerminateTool{name: "stop_now"}
	h := newRecoveryHarness(t, harnessOptions{
		tools: []agent.AgentTool{tool},
	},
		meterToolCall("c1", "stop_now", 400, 50, 0, 0),
		meterToolCall("c2", "stop_now", 400, 50, 0, 0), // 900/1000 = 90%, but tool returns Terminate: true
		meterReply("should never run", 10, 10),
	)
	h.session.SetMaxTokens(1000)

	// First turn uses a non-terminating setup? Actually turn 1 itself terminates, so verify single call and no steer.
	promptHarness(t, h, "stop immediately")

	if got := h.provider.callCount(); got != 1 {
		t.Fatalf("model calls = %d, want 1 (terminating tool turn must not be restarted)", got)
	}
	// Verify with explicit FinishTurn AgentTurnEnd as well on a normal tool turn hitting 85%.
	noop := meterDummyTool{name: "noop"}
	h2 := newRecoveryHarness(t, harnessOptions{
		tools: []agent.AgentTool{noop},
	},
		meterToolCall("c1", "noop", 800, 50, 0, 0), // 85% -> would emit 80% warning if turn continued
		meterReply("should never run", 10, 10),
	)
	h2.session.SetMaxTokens(1000)
	prevHook := h2.session.Agent().FinishTurnHook()
	h2.session.Agent().SetFinishTurn(func(ctx context.Context, turn agent.AgentTurnContext) (*agent.AgentTurnDecision, error) {
		return &agent.AgentTurnDecision{Action: agent.AgentTurnEnd}, nil
	})
	// Re-install boundary hooks so Session wraps our ending hook as previous.
	_ = prevHook
	h2.session.installAgentBoundaryHooks()

	promptHarness(t, h2, "end via finish hook")

	if got := h2.provider.callCount(); got != 1 {
		t.Fatalf("FinishTurn end: model calls = %d, want 1", got)
	}
	if warnings := customTypes(h2, TokenBudgetMessageType); len(warnings) != 0 {
		t.Fatalf("expected no steered token-budget warning on ending turn, got %d", len(warnings))
	}

	// Verify blocked BeforeToolCall hook with Terminate: true (which skips PrepareToolResult)
	// still records termination via ToolExecutionEndEvent and suppresses steered budget warnings.
	h3 := newRecoveryHarness(t, harnessOptions{
		tools: []agent.AgentTool{noop},
	},
		meterToolCall("c1", "noop", 800, 50, 0, 0), // 85% -> would emit 80% warning if turn not marked terminating
		meterReply("should never run", 10, 10),
	)
	h3.session.SetMaxTokens(1000)
	h3.session.Agent().AddBeforeToolCallHook(func(context.Context, string, string, json.RawMessage) agent.ToolCallHookResult {
		return agent.ToolCallHookResult{Block: true, Reason: "blocked with terminate", Terminate: true}
	})

	promptHarness(t, h3, "blocked terminating tool")

	if got := h3.provider.callCount(); got != 1 {
		t.Fatalf("blocked terminating BeforeToolCall: model calls = %d, want 1", got)
	}
	if warnings := customTypes(h3, TokenBudgetMessageType); len(warnings) != 0 {
		t.Fatalf("expected no steered token-budget warning on blocked terminating tool turn, got %d", len(warnings))
	}
}

func TestSessionMeterReplaceInnerResetsState(t *testing.T) {
	h := newRecoveryHarness(t, harnessOptions{})
	h.session.SetMaxTokens(1000)
	h.session.meterMu.Lock()
	h.session.meter = sessionMeterState{warned80: true, warned90: true, budgetStopped: true}
	h.session.meterMu.Unlock()

	if !h.session.TokenBudgetStopped() {
		t.Fatal("expected TokenBudgetStopped() == true before ReplaceInner")
	}
	h.session.ReplaceInner(h.session.Inner())
	if h.session.TokenBudgetStopped() {
		t.Fatal("expected TokenBudgetStopped() == false after ReplaceInner")
	}
	h.session.meterMu.Lock()
	state := h.session.meter
	h.session.meterMu.Unlock()
	if state.warned80 || state.warned90 || state.budgetStopped {
		t.Fatalf("expected meter flags reset after ReplaceInner, got %+v", state)
	}
}

func TestSessionMeterSetMaxTokensPreservesTurnToolTracking(t *testing.T) {
	h := newRecoveryHarness(t, harnessOptions{})
	h.session.SetMaxTokens(1000)
	h.session.meterMu.Lock()
	h.session.meter = sessionMeterState{
		warned80:           true,
		warned90:           true,
		budgetStopped:      true,
		turnToolCount:      2,
		turnToolTerminated: 2,
	}
	h.session.meterMu.Unlock()

	h.session.SetMaxTokens(2000)

	h.session.meterMu.Lock()
	state := h.session.meter
	h.session.meterMu.Unlock()
	if state.warned80 || state.warned90 || state.budgetStopped {
		t.Fatalf("expected budget flags cleared after SetMaxTokens, got %+v", state)
	}
	if state.turnToolCount != 2 || state.turnToolTerminated != 2 {
		t.Fatalf("expected turn tool counters preserved after SetMaxTokens, got %+v", state)
	}
	if !h.session.takeTurnToolTerminated(2) {
		t.Fatal("expected takeTurnToolTerminated(2) == true after mid-turn SetMaxTokens")
	}
}

func TestSessionMeterHardStopShortCircuitsPostRunCompactionAndChecks(t *testing.T) {
	h := newRecoveryHarness(t, harnessOptions{})
	h.session.SetMaxTokens(100)
	h.session.meterMu.Lock()
	h.session.meter.budgetStopped = true
	h.session.meterMu.Unlock()

	// checkCompactionDecision must short-circuit without calling compact callback.
	compactCalled := false
	msg := &agent.AssistantMessage{StopReason: ai.StopReasonStop, Timestamp: time.Now().UnixMilli()}
	cont, err := h.session.checkCompactionDecision(context.Background(), msg, true, func(context.Context, string, bool) (bool, error) {
		compactCalled = true
		return true, nil
	})
	if err != nil || cont || compactCalled {
		t.Fatalf("checkCompactionDecision while budget stopped: cont=%v err=%v compactCalled=%v", cont, err, compactCalled)
	}

	// runBeforeSettleBoundary must return false, nil immediately.
	cont, err = h.session.runBeforeSettleBoundary(context.Background())
	if err != nil || cont {
		t.Fatalf("runBeforeSettleBoundary while budget stopped: cont=%v err=%v", cont, err)
	}

	// handlePostAgentRun must return false, nil even with a retryable error message.
	h.session.lastAssistantMessage = &agent.AssistantMessage{
		StopReason:   ai.StopReasonError,
		ErrorMessage: "503 Service Unavailable",
	}
	cont, err = h.session.handlePostAgentRun(context.Background())
	if err != nil || cont {
		t.Fatalf("handlePostAgentRun while budget stopped: cont=%v err=%v", cont, err)
	}
}

func TestParseTokenBudgetFloatOverflow(t *testing.T) {
	// 9223372036854775808.0 == float64(math.MaxInt) must be rejected as overflowing int.
	if got, err := ParseTokenBudget("9223372036854.775808M"); err == nil {
		t.Fatalf("ParseTokenBudget at float64(math.MaxInt) = %d, want overflow error", got)
	}
}

func TestCutOffDoesNotResetOnAbortOrEmptyStopAndSkipsOverflow(t *testing.T) {
	var c cutOffResponses
	cutOff := &agent.AssistantMessage{
		StopReason: ai.StopReasonLength,
		Content:    []ai.AssistantContentBlock{ai.ThinkingContent{Thinking: "still thinking"}},
		Usage:      &ai.Usage{Output: 1000, TotalTokens: 1000},
	}
	if n := c.answerForModel(cutOff, 1000, nil); n == nil {
		t.Fatal("expected first cut-off notice")
	}
	if c.inARow.Load() != 1 {
		t.Fatalf("inARow = %d, want 1", c.inARow.Load())
	}

	// Aborted response must NOT reset counters.
	c.answerForModel(&agent.AssistantMessage{StopReason: ai.StopReasonAborted}, 1000, nil)
	if c.inARow.Load() != 1 {
		t.Fatalf("StopReasonAborted reset inARow to %d", c.inARow.Load())
	}

	// Empty StopReasonStop must NOT reset counters.
	c.answerForModel(&agent.AssistantMessage{StopReason: ai.StopReasonStop, Content: []ai.AssistantContentBlock{ai.TextContent{Text: "   "}}}, 1000, nil)
	if c.inARow.Load() != 1 {
		t.Fatalf("empty StopReasonStop reset inARow to %d", c.inARow.Load())
	}

	// Overflow length stop (Output==0 with input >= 99% of contextWindow) must return nil from answerCutOff.
	overflowModel := &ai.Model{Capabilities: ai.ModelCapabilities{ContextWindow: 1000, MaxOutputTokens: 0}}
	overflowMsg := &agent.AssistantMessage{
		StopReason: ai.StopReasonLength,
		Content:    []ai.AssistantContentBlock{ai.ThinkingContent{Thinking: "x"}},
		Usage:      &ai.Usage{Input: 1000, Output: 0, TotalTokens: 1000},
	}
	if n := c.answerForModel(overflowMsg, 0, overflowModel); n != nil {
		t.Fatalf("expected nil notice for context overflow cut-off, got %+v", n)
	}
}

func TestInspectImageSidecallThinkingAndMaxTokens(t *testing.T) {
	t.Run("off supported uses off and 2048 maxTokens", func(t *testing.T) {
		var gotOpts ai.StreamOptions
		model := &ai.Model{
			ID:           "vision-reasoner",
			ProviderMeta: ai.ProviderMetadata{ProviderID: "test", Reasoning: true},
			Capabilities: ai.ModelCapabilities{SupportsImages: true, MaxOutputTokens: 8192},
		}
		h := newRecoveryHarness(t, harnessOptions{})
		h.session.Agent().SetModel(model)
		h.session.Agent().SetStreamFunction(func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, opts ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
			gotOpts = opts
			s := ai.NewAssistantMessageEventStream()
			msg := ai.AssistantMessage{
				StopReason: ai.StopReasonStop,
				Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "looks good"}},
			}
			s.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: &msg})
			s.End(&msg)
			return s, nil
		})
		ans, err := h.session.inspectImageSidecall(context.Background(), "", sessionImageFixture(t), "check")
		if err != nil || ans != "looks good" {
			t.Fatalf("inspectImageSidecall = %q, %v", ans, err)
		}
		if gotOpts.MaxTokens != 2048 || gotOpts.Thinking != "" || gotOpts.ThinkingEnabled == nil || *gotOpts.ThinkingEnabled {
			t.Fatalf("unexpected StreamOptions: %+v (ThinkingEnabled=%v)", gotOpts, gotOpts.ThinkingEnabled)
		}
	})

	t.Run("always-thinking clamps to lowest supported and caps MaxTokens", func(t *testing.T) {
		var gotOpts ai.StreamOptions
		lowStr := "low"
		model := &ai.Model{
			ID:               "always-thinker",
			ProviderMeta:     ai.ProviderMetadata{ProviderID: "test", Reasoning: true},
			Capabilities:     ai.ModelCapabilities{SupportsImages: true, MaxOutputTokens: 1024},
			ThinkingLevelMap: ai.ThinkingLevelMap{ai.ThinkingOff: nil, ai.ThinkingMinimal: nil, ai.ThinkingLow: &lowStr},
		}
		h := newRecoveryHarness(t, harnessOptions{})
		h.session.Agent().SetModel(model)
		h.session.Agent().SetStreamFunction(func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, opts ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
			gotOpts = opts
			s := ai.NewAssistantMessageEventStream()
			msg := ai.AssistantMessage{
				StopReason: ai.StopReasonStop,
				Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}},
			}
			s.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: &msg})
			s.End(&msg)
			return s, nil
		})
		if _, err := h.session.inspectImageSidecall(context.Background(), "", sessionImageFixture(t), "check"); err != nil {
			t.Fatal(err)
		}
		if gotOpts.MaxTokens != 1024 || gotOpts.Thinking != ai.ThinkingLevel(ai.ThinkingLow) || !gotOpts.IsReasoning {
			t.Fatalf("unexpected StreamOptions: %+v", gotOpts)
		}
	})
}

// µPi: guards that concurrent steering messages (e.g. background-job reports) during tool turns
// never cause passive token-meter messages to build a steering backlog or wake up the model after
// a final stop=stop turn.
func TestSessionMeterDoesNotBacklogOrWakeFinishedTurn(t *testing.T) {
	var injected int
	var h *recoveryHarness
	steerInjectingTool := meterSteerTool{
		name: "noop",
		onRun: func() {
			injected++
			if injected <= 3 {
				h.session.Agent().Steer(newMeterCustomMessage("background-job", "subagent finished", false))
			}
		},
	}
	h = newRecoveryHarness(t, harnessOptions{
		tools: []agent.AgentTool{steerInjectingTool},
	},
		meterToolCall("c1", "noop", 100, 20, 0, 0),
		meterToolCall("c2", "noop", 100, 20, 0, 0),
		meterToolCall("c3", "noop", 100, 20, 0, 0),
		meterReply("all done", 100, 20),
		meterReply("unexpected extra wake-up", 100, 20),
	)

	promptHarness(t, h, "run 3 tools with concurrent background steers then finish")

	if got := h.provider.callCount(); got != 4 {
		t.Fatalf("model calls = %d, want 4 (passive token-meter must not wake finished stop=stop turn)", got)
	}
	if last := lastAssistant(h); last == nil || last.StopReason != ai.StopReasonStop {
		t.Fatalf("last assistant = %+v, want StopReasonStop", last)
	}
}

type meterSteerTool struct {
	name  string
	onRun func()
}

func (m meterSteerTool) Name() string  { return m.name }
func (m meterSteerTool) Label() string { return m.name }
func (m meterSteerTool) Schema() ai.ToolSchema {
	return ai.ToolSchema{Name: m.name, Description: "noop", Parameters: map[string]any{"type": "object"}}
}
func (m meterSteerTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeSequential }
func (m meterSteerTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	if m.onRun != nil {
		m.onRun()
	}
	return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "ok"}}}, nil
}
