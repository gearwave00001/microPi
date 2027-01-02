package subagents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// verdictScript is a provider with scripted replies, so a test can play a judge: a verdict tool call, an
// invalid one, plain prose, or (nil) a failed request.
type verdictScript struct {
	handler func(transcript ai.TranscriptContext, callNum int) []ai.AssistantContentBlock
	calls   atomic.Int32
}

func (p *verdictScript) ID() string   { return "faux-verdict" }
func (p *verdictScript) Close() error { return nil }

func (p *verdictScript) Stream(_ context.Context, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	blocks := p.handler(transcript, int(p.calls.Add(1)))
	if blocks == nil {
		return nil, errors.New("provider down")
	}
	msg := &ai.AssistantMessage{Provider: p.ID(), Model: "faux-verdict", StopReason: ai.StopReasonStop}
	for _, b := range blocks {
		if _, ok := b.(ai.ToolCall); ok {
			msg.StopReason = ai.StopReasonToolUse
			break
		}
	}
	msg.Content = blocks
	s := ai.NewAssistantMessageEventStream()
	_ = s.Push(ai.StartEvent{Partial: msg})
	for i, b := range msg.Content {
		switch v := b.(type) {
		case ai.TextContent:
			_ = s.Push(ai.TextStartEvent{ContentIndex: i})
			_ = s.Push(ai.TextDeltaEvent{ContentIndex: i, Delta: v.Text})
			_ = s.Push(ai.TextEndEvent{ContentIndex: i, Content: v.Text})
		case ai.ToolCall:
			_ = s.Push(ai.ToolCallStartEvent{ContentIndex: i})
			_ = s.Push(ai.ToolCallEndEvent{ContentIndex: i, ToolCall: v})
		}
	}
	_ = s.Push(ai.DoneEvent{Reason: msg.StopReason, Message: msg})
	return s, nil
}

func verdictCall(id, decision, summary string) []ai.AssistantContentBlock {
	return []ai.AssistantContentBlock{ai.ToolCall{ID: id, Name: "verdict", Arguments: map[string]any{"decision": decision, "summary": summary}}}
}

// toolResult returns the text and error flag of the result of the tool call callID, and whether it exists.
func toolResult(transcript ai.TranscriptContext, callID string) (text string, isError, ok bool) {
	for _, m := range transcript.Messages() {
		if tr, isResult := m.(ai.ToolResultMessage); isResult && tr.ToolCallID == callID {
			for _, b := range tr.Content {
				if tc, isText := b.(ai.TextContent); isText {
					text += tc.Text
				}
			}
			return text, tr.IsError, true
		}
	}
	return "", false, false
}

func hasToolResult(transcript ai.TranscriptContext, callID string) bool {
	_, _, ok := toolResult(transcript, callID)
	return ok
}

// resultText is the text content of a tool result.
func resultText(res extension.AgentToolResult) string {
	var text string
	for _, b := range res.Content {
		if tc, ok := b.(ai.TextContent); ok {
			text += tc.Text
		}
	}
	return text
}

func lastUserText(transcript ai.TranscriptContext) string {
	for i := len(transcript.Messages()) - 1; i >= 0; i-- {
		um, ok := transcript.Messages()[i].(ai.UserMessage)
		if !ok {
			continue
		}
		switch c := um.Content.(type) {
		case ai.UserText:
			return string(c)
		case ai.UserContentBlocks:
			for _, b := range c {
				if tc, isText := b.(ai.TextContent); isText {
					return tc.Text
				}
			}
		}
	}
	return ""
}

// µPi: guards that a judge launched with InvokeSpec.Verdict is told in its system prompt to record its decision
// through the verdict tool and nowhere else, that the call ends its turn, and that the decision reaches the
// caller: as InvokeResult.Verdict, in the JSON result of invoke_subagent(wait: true), and in the hub report of
// an asynchronous judge.
func TestVerdictToolRecordsDecisionAndEndsTurn(t *testing.T) {
	var callsAfterVerdict int
	var judgePromptOK bool
	script := &verdictScript{handler: func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if _, _, done := toolResult(transcript, "v1"); !done {
			sys, user := ai.GetCurrentSystemPrompt(transcript.Messages()), lastUserText(transcript)
			// Judge mode is a system-prompt section; the task arrives unchanged and nothing asks for a text verdict.
			judgePromptOK = strings.Contains(sys, "Judge mode:\n- Your decision reaches the caller only through the verdict tool") &&
				strings.Contains(sys, "do not close it with a verdict line") &&
				user == "audit the goal" && !strings.Contains(sys+user, "VERDICT")
			return verdictCall("v1", "pass", "All requirements verified.")
		}
		callsAfterVerdict++
		return []ai.AssistantContentBlock{ai.TextContent{Text: "must not be requested"}}
	}}
	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	mgr := ForSession(rootSess)
	ctx := context.Background()

	res, err := mgr.InvokeAndWait(ctx, InvokeSpec{
		TypeName:     "auditor",
		Role:         "Goal Auditor",
		Prompt:       "audit the goal",
		OneShot:      true,
		SilentParent: true,
		Verdict:      true,
	})
	if err != nil {
		t.Fatalf("InvokeAndWait: %v", err)
	}
	if !judgePromptOK {
		t.Fatal("expected judge mode in the judge's system prompt, an unchanged task, and no text-verdict wording")
	}
	if callsAfterVerdict != 0 {
		t.Fatalf("model called %d time(s) after the verdict call; the call must end the judge's turn", callsAfterVerdict)
	}
	if !res.Verdict.Passed() || res.Verdict.Failed() || res.Verdict.Summary != "All requirements verified." {
		t.Fatalf("Verdict = %+v, want pass with the recorded summary", res.Verdict)
	}
	if res.Output != "[verdict: pass] All requirements verified." {
		t.Fatalf("Output = %q, want the recorded verdict as the judge's output", res.Output)
	}
	if got := res.VerdictExplanation(); got != "All requirements verified." {
		t.Fatalf("VerdictExplanation() = %q, want the recorded summary", got)
	}

	// invoke_subagent(wait: true) with verdict: true returns the decision in its JSON result.
	args, _ := json.Marshal(map[string]any{
		"wait": true,
		"subagents": []map[string]any{{
			"type_name": "auditor",
			"role":      "Gate Judge",
			"prompt":    "audit again",
			"verdict":   true,
		}},
	})
	toolRes, err := mgr.executeInvoke(ctx, jobs.RootAgentID, 0, args)
	if err != nil {
		t.Fatalf("executeInvoke: %v", err)
	}
	if text := resultText(toolRes); !strings.Contains(text, `"decision": "pass"`) {
		t.Fatalf("invoke_subagent result lacks the recorded verdict:\n%s", text)
	}

	// An asynchronous judge reports the recorded verdict to its parent over the hub. Earlier judges are drained
	// first so the wait below returns on this one's report alone.
	rootSess.BackgroundJobs().TakeUnreported(jobs.ReportedWait)
	if _, err := mgr.Invoke(ctx, InvokeSpec{
		TypeName: "verifier",
		Role:     "Async Judge",
		Prompt:   "audit asynchronously",
		Verdict:  true,
	}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	outcome, taken := rootSess.BackgroundJobs().WaitAndTakeUnreported(ctx, 5*time.Second, jobs.ReportedWait)
	if outcome != jobs.OutcomeEnded {
		t.Fatalf("WaitAndTakeUnreported = %q, want ended", outcome)
	}
	var reported bool
	for _, j := range taken {
		if strings.Contains(j.PendingReport, "[verdict: pass] All requirements verified.") {
			reported = true
		}
	}
	if !reported {
		t.Fatalf("no hub report carried the recorded verdict: %+v", taken)
	}
}

// µPi: guards the verdict tool's validation and scope: a decision outside pass/fail and an empty summary fail the
// call and record nothing, so the judge stays in its turn and a gate sees no verdict; a subagent launched without
// InvokeSpec.Verdict has no verdict tool to call.
func TestVerdictToolRejectsInvalidCallsAndIsJudgeOnly(t *testing.T) {
	var maybeText, emptyText string
	var maybeErr, emptyErr bool
	script := &verdictScript{handler: func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		switch {
		case !hasToolResult(transcript, "v-maybe"):
			return verdictCall("v-maybe", "maybe", "undecided")
		case !hasToolResult(transcript, "v-empty"):
			return verdictCall("v-empty", "fail", "  ")
		default:
			maybeText, maybeErr, _ = toolResult(transcript, "v-maybe")
			emptyText, emptyErr, _ = toolResult(transcript, "v-empty")
			return []ai.AssistantContentBlock{ai.TextContent{Text: "gave up without a verdict"}}
		}
	}}
	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	mgr := ForSession(rootSess)
	ctx := context.Background()

	res, err := mgr.InvokeAndWait(ctx, InvokeSpec{
		TypeName: "auditor", Role: "Judge", Prompt: "audit", OneShot: true, SilentParent: true, Verdict: true,
	})
	if err != nil {
		t.Fatalf("InvokeAndWait: %v", err)
	}
	// The decision is rejected by the tool schema's enum before the call runs.
	if !maybeErr || !strings.Contains(maybeText, `expected one of ["pass","fail"]`) {
		t.Fatalf("invalid decision: isError=%v text=%q", maybeErr, maybeText)
	}
	if !emptyErr || !strings.Contains(emptyText, "verdict summary is required") {
		t.Fatalf("empty summary: isError=%v text=%q", emptyErr, emptyText)
	}
	if res.Verdict != nil {
		t.Fatalf("Verdict = %+v, want none after rejected calls", res.Verdict)
	}
	wantExplanation := "no verdict recorded: the judge ended its turn without calling the verdict tool (asked again 2 time(s))"
	if got := res.VerdictExplanation(); got != wantExplanation {
		t.Fatalf("VerdictExplanation() = %q, want %q", got, wantExplanation)
	}

	// Without InvokeSpec.Verdict the same call is refused and nothing is recorded.
	var refusedText string
	var refusedErr bool
	plain := &verdictScript{handler: func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if !hasToolResult(transcript, "v1") {
			return verdictCall("v1", "pass", "smuggled")
		}
		refusedText, refusedErr, _ = toolResult(transcript, "v1")
		return []ai.AssistantContentBlock{ai.TextContent{Text: "no verdict tool here"}}
	}}
	root2, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), plain)
	plainRes, err := ForSession(root2).InvokeAndWait(ctx, InvokeSpec{
		TypeName: "auditor", Role: "Worker", Prompt: "work", OneShot: true, SilentParent: true,
	})
	if err != nil {
		t.Fatalf("InvokeAndWait (no verdict): %v", err)
	}
	if !refusedErr || !strings.Contains(strings.ToLower(refusedText), "verdict") {
		t.Fatalf("verdict call without the tool: isError=%v text=%q", refusedErr, refusedText)
	}
	if plainRes.Verdict != nil {
		t.Fatalf("Verdict = %+v, want none for a subagent without the verdict tool", plainRes.Verdict)
	}
}

// µPi: guards the verdict nudge: a judge that ends its turn without a verdict is asked again, up to
// maxVerdictNudges times. A verdict recorded on a nudge is returned like a first-turn one, a judge that keeps
// ending without one runs out of nudges and has no verdict, and a failed turn is not nudged.
func TestVerdictToolNudgesJudgeWithoutVerdict(t *testing.T) {
	const nudgeMarker = "You ended your turn without calling the verdict tool"
	const noVerdict = "no verdict recorded: the judge ended its turn without calling the verdict tool"
	cases := []struct {
		name         string
		handler      func(transcript ai.TranscriptContext) []ai.AssistantContentBlock
		wantCalls    int32
		wantDecision string // "" when no verdict is recorded
		wantNudges   int
		wantErr      string
		wantOutput   string
		wantExpl     string // VerdictExplanation()
	}{
		{
			name: "records on the first nudge",
			handler: func(transcript ai.TranscriptContext) []ai.AssistantContentBlock {
				if strings.Contains(lastUserText(transcript), nudgeMarker) {
					return verdictCall("v1", "fail", "Requirement 2 is untested.")
				}
				return []ai.AssistantContentBlock{ai.TextContent{Text: "I reviewed everything."}}
			},
			wantCalls: 2, wantDecision: VerdictFail, wantNudges: 1,
			wantOutput: "[verdict: fail] Requirement 2 is untested.", wantExpl: "Requirement 2 is untested.",
		},
		{
			name: "runs out of nudges",
			handler: func(ai.TranscriptContext) []ai.AssistantContentBlock {
				return []ai.AssistantContentBlock{ai.TextContent{Text: "I cannot decide."}}
			},
			wantCalls: 1 + int32(maxVerdictNudges), wantNudges: maxVerdictNudges, wantOutput: "I cannot decide.",
			wantExpl: noVerdict + fmt.Sprintf(" (asked again %d time(s))", maxVerdictNudges),
		},
		{
			name:      "does not nudge a failed turn",
			handler:   func(ai.TranscriptContext) []ai.AssistantContentBlock { return nil },
			wantCalls: 1, wantErr: "provider down", wantOutput: "Error: provider down",
			wantExpl: noVerdict + "\nError: provider down",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := &verdictScript{handler: func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
				return tc.handler(transcript)
			}}
			rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
			res, err := ForSession(rootSess).InvokeAndWait(context.Background(), InvokeSpec{
				TypeName: "auditor", Role: "Judge", Prompt: "audit", OneShot: true, SilentParent: true, Verdict: true,
			})
			if err != nil {
				t.Fatalf("InvokeAndWait: %v", err)
			}
			if got := script.calls.Load(); got != tc.wantCalls {
				t.Fatalf("model calls = %d, want %d", got, tc.wantCalls)
			}
			if res.VerdictNudges != tc.wantNudges {
				t.Fatalf("VerdictNudges = %d, want %d", res.VerdictNudges, tc.wantNudges)
			}
			if tc.wantDecision == "" && res.Verdict != nil {
				t.Fatalf("Verdict = %+v, want none", res.Verdict)
			}
			if tc.wantDecision != "" && (res.Verdict == nil || res.Verdict.Decision != tc.wantDecision) {
				t.Fatalf("Verdict = %+v, want %q", res.Verdict, tc.wantDecision)
			}
			if res.Output != tc.wantOutput {
				t.Fatalf("Output = %q, want %q", res.Output, tc.wantOutput)
			}
			if tc.wantErr == "" && res.Error != "" || tc.wantErr != "" && !strings.Contains(res.Error, tc.wantErr) {
				t.Fatalf("Error = %q, want %q", res.Error, tc.wantErr)
			}
			if res.VerdictExplanation() != tc.wantExpl {
				t.Fatalf("VerdictExplanation() = %q, want %q", res.VerdictExplanation(), tc.wantExpl)
			}
		})
	}
}

// µPi: guards judge mode on a forked judge: the fork keeps the parent's system prompt for KV-cache reuse, so
// the judge instructions travel in the fork's user message instead, and the fork's tool allowlist, copied from
// the parent, is extended with the verdict tool.
func TestVerdictToolForkedJudgeGetsInstructionsInUserPrompt(t *testing.T) {
	var sysHasInstructions, gotInstructions bool
	script := &verdictScript{handler: func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if strings.Contains(lastUserText(transcript), "<subagent-fork-context>") {
			sysHasInstructions = strings.Contains(ai.GetCurrentSystemPrompt(transcript.Messages()), "Judge mode:")
			gotInstructions = strings.Contains(lastUserText(transcript), judgeInstructions)
			return verdictCall("v1", "pass", "Forked judge verified the work.")
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "parent turn complete"}}
	}}
	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	if _, err := rootSess.Send(context.Background(), "parent work"); err != nil {
		t.Fatalf("parent turn: %v", err)
	}
	res, err := ForSession(rootSess).InvokeAndWait(context.Background(), InvokeSpec{
		Role: "Forked Judge", Prompt: "audit the parent's work", Fork: true, Verdict: true, OneShot: true,
	})
	if err != nil {
		t.Fatalf("InvokeAndWait: %v", err)
	}
	if sysHasInstructions || !gotInstructions {
		t.Fatalf("forked judge: judge instructions in system prompt = %v, in user message = %v; want only the user message", sysHasInstructions, gotInstructions)
	}
	if !res.Verdict.Passed() {
		t.Fatalf("forked judge: %+v (model calls %d), want a pass verdict", res, script.calls.Load())
	}
}

// µPi: C3 regression — InvokeAndWait must hold *subagentInstance directly so fast OneShot judges
// that exit and delete themselves from m.instances never lose their Verdict, Output, or Error.
func TestInvokeAndWaitFastOneShotRetainsVerdict(t *testing.T) {
	script := &verdictScript{handler: func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return verdictCall("v1", "pass", "fast one-shot verified")
	}}
	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	mgr := ForSession(rootSess)
	for i := 0; i < 15; i++ {
		res, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
			TypeName:     "auditor",
			Role:         "Fast Judge",
			Prompt:       "quick check",
			OneShot:      true,
			SilentParent: true,
			Verdict:      true,
		})
		if err != nil {
			t.Fatalf("iter %d: InvokeAndWait: %v", i, err)
		}
		if !res.Verdict.Passed() || res.Output != "[verdict: pass] fast one-shot verified" {
			t.Fatalf("iter %d: lost verdict/output: %+v", i, res)
		}
	}
}

// µPi: H5 regression — verdict batched with other tool calls must still end the judge turn
// with zero additional model calls, and block further tool calls once the verdict is recorded.
func TestVerdictToolBatchedWithOtherToolEndsTurn(t *testing.T) {
	cases := []struct {
		name         string
		verdictFirst bool
	}{
		{name: "read then verdict", verdictFirst: false},
		{name: "verdict then read", verdictFirst: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var modelCalls atomic.Int32
			script := &verdictScript{handler: func(transcript ai.TranscriptContext, callNum int) []ai.AssistantContentBlock {
				modelCalls.Add(1)
				if callNum > 1 {
					return []ai.AssistantContentBlock{ai.TextContent{Text: "must not be called after verdict"}}
				}
				readCall := ai.ToolCall{ID: "r1", Name: "send_message", Arguments: map[string]any{"recipient": "root", "message": "side note"}}
				vCall := ai.ToolCall{ID: "v1", Name: "verdict", Arguments: map[string]any{"decision": "pass", "summary": "batched pass"}}
				if tc.verdictFirst {
					return []ai.AssistantContentBlock{vCall, readCall}
				}
				return []ai.AssistantContentBlock{readCall, vCall}
			}}
			rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
			res, err := ForSession(rootSess).InvokeAndWait(context.Background(), InvokeSpec{
				TypeName:     "auditor",
				Role:         "Batched Judge",
				Prompt:       "audit with batch",
				OneShot:      true,
				SilentParent: true,
				Verdict:      true,
			})
			if err != nil {
				t.Fatalf("InvokeAndWait: %v", err)
			}
			if !res.Verdict.Passed() {
				t.Fatalf("expected pass verdict, got %+v", res)
			}
			if got := modelCalls.Load(); got != 1 {
				t.Fatalf("model called %d times, want 1 (verdict must end turn even when batched)", got)
			}
		})
	}
}

// µPi: H5 regression — custom roles with explicit tools: [...] still get send_message and
// (when spec.Verdict is true) verdict in both normal and fork mode.
func TestVerdictToolCustomRoleAllowlist(t *testing.T) {
	script := &verdictScript{handler: func(transcript ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if strings.Contains(ai.GetCurrentSystemPrompt(transcript.Messages()), "Judge mode:") || strings.Contains(lastUserText(transcript), "<subagent-fork-context>") {
			return verdictCall("v1", "pass", "custom role verdict ok")
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "parent turn complete"}}
	}}
	rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
	if _, err := rootSess.Send(context.Background(), "seed parent turn"); err != nil {
		t.Fatalf("parent turn: %v", err)
	}
	mgr := ForSession(rootSess)
	if err := mgr.DefineRole(RoleSpec{
		Name:         "custom-narrow-judge",
		Description:  "Narrow judge",
		SystemPrompt: "Judge strictly.",
		Tools:        []string{"read"},
		ReadOnlyBash: true,
	}); err != nil {
		t.Fatalf("DefineRole: %v", err)
	}
	for _, fork := range []bool{false, true} {
		mode := "non-fork"
		if fork {
			mode = "fork"
		}
		t.Run(mode, func(t *testing.T) {
			res, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
				TypeName:     "custom-narrow-judge",
				Role:         "Narrow Judge",
				Prompt:       "audit with narrow allowlist",
				Fork:         fork,
				OneShot:      true,
				SilentParent: true,
				Verdict:      true,
			})
			if err != nil {
				t.Fatalf("InvokeAndWait (%s): %v", mode, err)
			}
			if !res.Verdict.Passed() {
				t.Fatalf("%s: expected pass verdict with explicit tools allowlist, got %+v", mode, res)
			}
		})
	}
}

// µPi: guards structured clause-traced blocking_findings / advisory_findings validation on the
// verdict tool and ensures SilentParent: true OneShot subagents do not leak background-job
// completion steers into the parent session.
func TestVerdictStructuredFindingsAndSilentParentEnd(t *testing.T) {
	t.Run("pass rejects blocking_findings but allows advisory_findings", func(t *testing.T) {
		calls := 0
		script := &verdictScript{handler: func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
			calls++
			if calls == 1 {
				return []ai.AssistantContentBlock{ai.ToolCall{
					ID:   "v-bad",
					Name: "verdict",
					Arguments: map[string]any{
						"decision": "pass",
						"summary":  "looks ok",
						"blocking_findings": []map[string]any{{
							"clause_ref": "R1",
							"evidence":   "actually broken",
						}},
					},
				}}
			}
			return []ai.AssistantContentBlock{ai.ToolCall{
				ID:   "v-ok",
				Name: "verdict",
				Arguments: map[string]any{
					"decision":          "pass",
					"summary":           "All frozen clauses verified.",
					"advisory_findings": []string{"Consider stricter DTO bounds in future slice."},
				},
			}}
		}}
		rootSess, _ := newTestRootSessionWithProvider(t, t.TempDir(), t.TempDir(), script)
		mgr := ForSession(rootSess)
		res, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
			TypeName:     "auditor",
			Role:         "Scoped Judge",
			Prompt:       "audit",
			OneShot:      true,
			SilentParent: true,
			Verdict:      true,
		})
		if err != nil {
			t.Fatalf("InvokeAndWait: %v", err)
		}
		if !res.Verdict.Passed() || len(res.Verdict.AdvisoryFindings) != 1 {
			t.Fatalf("unexpected verdict: %+v", res.Verdict)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2 (first pass-with-blockers rejected)", calls)
		}
		if rootSess.Agent().HasQueuedSteering() {
			t.Fatal("SilentParent OneShot judge leaked a background-job steer into parent steering queue")
		}
	})
}
