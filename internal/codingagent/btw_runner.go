// µPi: BtwRunner executes ephemeral read-only /btw side-conversation turns with KV-cache prefix reuse.
package codingagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent/tools"
)

// BtwCallbacks receives streaming updates and lifecycle events from a BtwRunner turn.
type BtwCallbacks struct {
	OnDelta     func(delta string)
	OnToolStart func(toolCallID, toolName, argsSummary string)
	OnToolEnd   func(toolCallID, toolName string, isError bool)
	OnDone      func()
	OnError     func(err error)
}

// BtwRunner manages an isolated, read-only side-conversation agent forked from a parent agent's
// completed-turn prefix for KV-cache reuse without mutating parent state or session persistence.
type BtwRunner struct {
	sideAgent        *agent.Agent
	callbacks        BtwCallbacks
	branchContext    string
	initialPrefixLen int

	baseCtx    context.Context
	baseCancel context.CancelFunc

	closeCh chan struct{}
	cbCh    chan func()

	mu         sync.Mutex
	closed     bool
	closedFlag atomic.Bool
	inFlight   bool
	firstSent  bool
	turnCancel context.CancelFunc
	unsub      func()
	turnWg     sync.WaitGroup
}

// NewBtwRunner snapshots the parent agent's prompt, tools, model, thinking configuration, stream
// function, API key resolver, provider hooks, and completed-turn message prefix into an ephemeral
// side agent.
func NewBtwRunner(parent *agent.Agent, callbacks BtwCallbacks) (*BtwRunner, error) {
	return NewBtwRunnerWithContext(parent, "", callbacks)
}

// SetModel overrides the side-conversation agent's model and clamps its thinking level
// (used when modelRoles.btw or subagents.tiers.fast is configured).
func (r *BtwRunner) SetModel(m *ai.Model, thinking ai.ThinkingLevel) {
	if r == nil || r.sideAgent == nil || m == nil {
		return
	}
	cp := *m
	r.sideAgent.SetModel(&cp)
	target := r.sideAgent.ThinkingLevel()
	if thinking != "" {
		target = ai.ModelThinkingLevel(thinking)
	}
	r.sideAgent.SetThinkingLevel(ai.ClampThinkingLevel(&cp, target))
}

// NewBtwRunnerWithContext creates a BtwRunner optionally seeded with branch-discussion context
// injected into the first side-conversation turn (preserving KV-cache prefix reuse on the parent messages).
func NewBtwRunnerWithContext(parent *agent.Agent, branchContext string, callbacks BtwCallbacks) (*BtwRunner, error) {
	if parent == nil {
		return nil, errors.New("btw: parent agent is nil")
	}
	parentModel := parent.Model()
	if parentModel == nil {
		return nil, errors.New("btw: parent agent model is nil")
	}
	modelCopy := *parentModel

	var thinkingBudgets *ai.ThinkingBudgets
	if tb := parent.ThinkingBudgets(); tb != nil {
		tbCopy := *tb
		thinkingBudgets = &tbCopy
	}

	sysPrompt := parent.SystemPrompt()
	isolatedTools := isolateBtwTools(parent.Tools())
	prefix := agent.CompletedTurnPrefix(parent.MessagesSnapshot())

	sideAgent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model:         &modelCopy,
			ThinkingLevel: parent.ThinkingLevel(),
			Tools:         isolatedTools,
			SystemPrompt:  sysPrompt,
			Messages:      prefix,
		},
		ThinkingBudgets:       thinkingBudgets,
		Transport:             parent.Transport(),
		SessionID:             parent.SessionID(),
		StreamFn:              parent.EffectiveStreamFunction(),
		GetAPIKey:             parent.GetAPIKeyFunc(),
		ConvertToLlm:          parent.ConvertToLlm(),
		TransformLLMMessages:  parent.TransformLLMMessagesHook(),
		Identity:              parent.Identity(),
		MaxRetryDelayMs:       parent.MaxRetryDelayMs(),
		OnResponse:            parent.OnResponse(),
		OnProviderStreamEvent: parent.OnProviderStreamEvent(),
		ToolExecution:         parent.ToolExecutionMode(),
		BeforeToolCallHooks:   []agent.BeforeToolCallHook{btwReadOnlyGuard()},
	})
	if err != nil {
		return nil, fmt.Errorf("btw: create side agent: %w", err)
	}
	if override, ok := parent.SystemPromptOverride(); ok {
		sideAgent.SetSystemPrompt(override)
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	r := &BtwRunner{
		sideAgent:        sideAgent,
		callbacks:        callbacks,
		branchContext:    strings.TrimSpace(branchContext),
		initialPrefixLen: len(sideAgent.MessagesSnapshot()),
		baseCtx:          baseCtx,
		baseCancel:       baseCancel,
		closeCh:          make(chan struct{}),
		cbCh:             make(chan func(), 64),
	}
	go r.runCallbacks()
	r.unsub = sideAgent.Subscribe(r.handleEvent)
	return r, nil
}

// ModelLabel returns the model's display name, or its ID if no display name is set.
func (r *BtwRunner) ModelLabel() string {
	if r == nil || r.sideAgent == nil {
		return ""
	}
	m := r.sideAgent.Model()
	if m == nil {
		return ""
	}
	if name := strings.TrimSpace(m.DisplayName); name != "" {
		return name
	}
	return m.ID
}

// Send validates the question and starts an asynchronous side-conversation turn on a background goroutine.
func (r *BtwRunner) Send(question string) error {
	if r == nil {
		return errors.New("btw: runner is nil")
	}
	trimmed := strings.TrimSpace(question)
	if trimmed == "" {
		return errors.New("btw: question must not be empty")
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("btw: runner is closed")
	}
	if r.inFlight {
		r.mu.Unlock()
		return errors.New("btw: turn already in flight")
	}
	r.inFlight = true
	isFirst := !r.firstSent
	r.firstSent = true
	turnCtx, turnCancel := context.WithCancel(r.baseCtx)
	r.turnCancel = turnCancel
	r.turnWg.Add(1)
	r.mu.Unlock()

	prompt := trimmed
	if isFirst {
		prompt = wrapFirstBtwQuestion(trimmed, r.branchContext)
	}

	go func() {
		defer r.turnWg.Done()
		defer turnCancel()

		prevLen := len(r.sideAgent.MessagesSnapshot())
		err := r.sideAgent.Prompt(turnCtx, prompt)
		msgs := r.sideAgent.MessagesSnapshot()

		var tail []agent.AgentMessage
		if len(msgs) > prevLen {
			tail = msgs[prevLen:]
		}
		turnErr := r.resolveTurnError(err, tail)

		r.mu.Lock()
		r.inFlight = false
		r.turnCancel = nil
		if turnErr != nil && isFirst && !hasAssistantReply(tail) {
			r.firstSent = false
		}
		r.mu.Unlock()

		if r.closedFlag.Load() {
			return
		}
		if turnErr != nil {
			r.enqueueCallback(func() {
				if r.callbacks.OnError != nil {
					r.callbacks.OnError(turnErr)
				}
			})
			return
		}
		r.enqueueCallback(func() {
			if r.callbacks.OnDone != nil {
				r.callbacks.OnDone()
			}
		})
	}()

	return nil
}

// Summarize runs a final synchronous turn on the branch-conversation side agent to distill
// the agreed requirements and decisions from the discussion into a concise response.
func (r *BtwRunner) Summarize(ctx context.Context, instruction string) (string, error) {
	if r == nil {
		return "", errors.New("btw: runner is nil")
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", errors.New("btw: runner is closed")
	}
	if r.inFlight {
		r.mu.Unlock()
		return "", errors.New("btw: turn already in flight")
	}
	r.inFlight = true
	turnCtx, turnCancel := context.WithCancel(r.baseCtx)
	if ctx != nil {
		stop := context.AfterFunc(ctx, turnCancel)
		defer stop()
	}
	r.turnCancel = turnCancel
	r.turnWg.Add(1)
	r.mu.Unlock()

	defer func() {
		turnCancel()
		r.mu.Lock()
		r.inFlight = false
		r.turnCancel = nil
		r.mu.Unlock()
		r.turnWg.Done()
	}()

	prompt := strings.TrimSpace(instruction)
	if prompt == "" {
		prompt = defaultBranchSummarizePrompt
	}

	prevLen := len(r.sideAgent.MessagesSnapshot())
	err := r.sideAgent.Prompt(turnCtx, prompt)
	msgs := r.sideAgent.MessagesSnapshot()

	var tail []agent.AgentMessage
	if len(msgs) > prevLen {
		tail = msgs[prevLen:]
	}
	if turnErr := r.resolveTurnError(err, tail); turnErr != nil {
		return "", turnErr
	}
	summary := extractAssistantReplyText(tail)
	if summary == "" {
		return "", errors.New("btw: summarize turn returned empty output")
	}
	return summary, nil
}

// Transcript returns the user and assistant turns recorded during this side conversation
// (excluding the inherited parent prefix).
func (r *BtwRunner) Transcript() []extension.BranchDiscussTurn {
	if r == nil || r.sideAgent == nil {
		return nil
	}
	msgs := r.sideAgent.MessagesSnapshot()
	if len(msgs) <= r.initialPrefixLen {
		return nil
	}
	var out []extension.BranchDiscussTurn
	for _, m := range msgs[r.initialPrefixLen:] {
		if m.User != nil {
			txt := stripBtwWrapper(extractUserMessageText(m.User))
			if txt != "" {
				out = append(out, extension.BranchDiscussTurn{Role: "user", Text: txt})
			}
		} else if m.Assistant != nil {
			txt := extractSingleAssistantText(m.Assistant)
			if txt != "" {
				out = append(out, extension.BranchDiscussTurn{Role: "assistant", Text: txt})
			}
		}
	}
	return out
}

const defaultBranchSummarizePrompt = `<branch-discussion-summarize>
The user is satisfied with this branch discussion and ready to lock the requirements.
Summarize ONLY the concrete decisions, rules, edge cases, constraints, and explicit non-goals agreed upon during this discussion.
Write concise, direct technical prose (bulleted clauses where helpful) suitable as the authoritative answer to the pending clarification question. Do not include conversational filler.
</branch-discussion-summarize>`

func extractAssistantReplyText(tail []agent.AgentMessage) string {
	var parts []string
	for _, m := range tail {
		if m.Assistant == nil {
			continue
		}
		if txt := extractSingleAssistantText(m.Assistant); txt != "" {
			parts = append(parts, txt)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

func extractSingleAssistantText(a *agent.AssistantMessage) string {
	if a == nil {
		return ""
	}
	var b strings.Builder
	for _, blk := range a.Content {
		if tc, ok := blk.(ai.TextContent); ok && tc.Text != "" {
			b.WriteString(tc.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

func extractUserMessageText(u *agent.UserMessage) string {
	if u == nil {
		return ""
	}
	switch c := u.Content.(type) {
	case ai.UserText:
		return strings.TrimSpace(string(c))
	case ai.UserContentBlocks:
		var b strings.Builder
		for _, blk := range c {
			if tc, ok := blk.(ai.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		return strings.TrimSpace(b.String())
	default:
		return ""
	}
}

func stripBtwWrapper(text string) string {
	for _, endTag := range []string{"</branch-discussion-context>", "</btw-side-conversation>"} {
		if idx := strings.LastIndex(text, endTag); idx >= 0 {
			text = strings.TrimSpace(text[idx+len(endTag):])
		}
	}
	return strings.TrimSpace(text)
}

// Close aborts any in-flight side-conversation turn, unsubscribes event listeners, and waits
// for active turn goroutines to settle without affecting the parent agent or waiting on the
// callback goroutine (so Close is safe to call from inside any callback). Close is idempotent.
func (r *BtwRunner) Close() {
	if r == nil {
		return
	}

	r.mu.Lock()
	alreadyClosed := r.closed
	r.closed = true
	r.closedFlag.Store(true)
	baseCancel := r.baseCancel
	turnCancel := r.turnCancel
	unsub := r.unsub
	r.unsub = nil
	r.mu.Unlock()

	if !alreadyClosed {
		close(r.closeCh)
		if baseCancel != nil {
			baseCancel()
		}
		if turnCancel != nil {
			turnCancel()
		}
		if r.sideAgent != nil {
			r.sideAgent.Abort()
		}
		if unsub != nil {
			unsub()
		}
	}
	r.turnWg.Wait()
}

func (r *BtwRunner) runCallbacks() {
	for {
		select {
		case <-r.closeCh:
			return
		case fn := <-r.cbCh:
			if r.closedFlag.Load() {
				return
			}
			if fn != nil {
				fn()
			}
		}
	}
}

func (r *BtwRunner) enqueueCallback(fn func()) {
	if fn == nil || r.closedFlag.Load() {
		return
	}
	select {
	case r.cbCh <- fn:
	case <-r.closeCh:
	}
}

func (r *BtwRunner) handleEvent(_ context.Context, ev agent.AgentEvent) error {
	if r.closedFlag.Load() {
		return nil
	}
	switch e := ev.(type) {
	case agent.MessageUpdateEvent:
		if delta, ok := e.AssistantMessageEvent.(ai.TextDeltaEvent); ok && delta.Delta != "" {
			if r.callbacks.OnDelta != nil {
				d := delta.Delta
				r.enqueueCallback(func() {
					r.callbacks.OnDelta(d)
				})
			}
		}
	case agent.ToolExecutionStartEvent:
		if r.callbacks.OnToolStart != nil {
			id, name, summary := e.ToolCallID, e.ToolName, summarizeBtwToolArgs(e.ToolName, e.Args)
			r.enqueueCallback(func() {
				r.callbacks.OnToolStart(id, name, summary)
			})
		}
	case agent.ToolExecutionEndEvent:
		if r.callbacks.OnToolEnd != nil {
			id, name, isErr := e.ToolCallID, e.ToolName, e.IsError
			r.enqueueCallback(func() {
				r.callbacks.OnToolEnd(id, name, isErr)
			})
		}
	}
	return nil
}

func (r *BtwRunner) resolveTurnError(promptErr error, tail []agent.AgentMessage) error {
	if promptErr != nil {
		return promptErr
	}
	for _, m := range tail {
		if m.Assistant == nil {
			continue
		}
		if m.Assistant.StopReason == ai.StopReasonError || m.Assistant.StopReason == ai.StopReasonAborted {
			msg := strings.TrimSpace(m.Assistant.ErrorMessage)
			if msg == "" {
				msg = strings.TrimSpace(r.sideAgent.ErrorMessage())
			}
			if msg == "" {
				msg = fmt.Sprintf("btw: turn ended with stop reason %s", m.Assistant.StopReason)
			}
			return errors.New(msg)
		}
	}
	if errMsg := strings.TrimSpace(r.sideAgent.ErrorMessage()); errMsg != "" {
		return errors.New(errMsg)
	}
	return nil
}

func hasAssistantReply(tail []agent.AgentMessage) bool {
	for _, m := range tail {
		if m.Assistant != nil && m.Assistant.StopReason != ai.StopReasonError && m.Assistant.StopReason != ai.StopReasonAborted {
			return true
		}
	}
	return false
}

func unwrapBtwTool(t agent.AgentTool) agent.AgentTool {
	for t != nil {
		u, ok := t.(interface{ Unwrap() agent.AgentTool })
		if !ok {
			break
		}
		next := u.Unwrap()
		if next == nil || next == t {
			break
		}
		t = next
	}
	return t
}

func isolateBtwTools(src []agent.AgentTool) []agent.AgentTool {
	if len(src) == 0 {
		return nil
	}
	out := make([]agent.AgentTool, len(src))
	for i, t := range src {
		switch typed := unwrapBtwTool(t).(type) {
		case *tools.BashTool:
			cp := *typed
			cp.BackgroundJobs = nil
			cp.Tracker = nil
			cp.Checks = nil
			cp.PTY = nil
			if typed.ShellState != nil {
				cwd, _ := typed.ShellState.Snapshot()
				if cwd == "" {
					cwd = typed.ShellState.InitialCWD()
				}
				cp.ShellState = tools.NewShellState(cwd)
			}
			out[i] = &btwIsolatedTool{orig: t, exec: &cp}
		case *tools.ReadTool:
			cp := *typed
			cp.Tracker = nil
			cp.Checks = nil
			out[i] = &btwIsolatedTool{orig: t, exec: &cp}
		default:
			out[i] = t
		}
	}
	return out
}

// btwIsolatedTool delegates schema/metadata methods to orig (preserving KV-cache identical
// tool definitions) while executing against an isolated tool clone.
type btwIsolatedTool struct {
	orig agent.AgentTool
	exec agent.AgentTool
}

func (w *btwIsolatedTool) Name() string          { return w.orig.Name() }
func (w *btwIsolatedTool) Label() string         { return w.orig.Label() }
func (w *btwIsolatedTool) Schema() ai.ToolSchema { return w.orig.Schema() }
func (w *btwIsolatedTool) ExecutionMode() agent.ToolExecutionMode {
	return w.orig.ExecutionMode()
}
func (w *btwIsolatedTool) Execute(ctx context.Context, toolCallID string, params json.RawMessage, onUpdate agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	return w.exec.Execute(ctx, toolCallID, params, onUpdate)
}
func (w *btwIsolatedTool) BorrowedSchema() ai.ToolSchema {
	if b, ok := w.orig.(interface{ BorrowedSchema() ai.ToolSchema }); ok {
		return b.BorrowedSchema()
	}
	return w.orig.Schema()
}
func (w *btwIsolatedTool) ArgumentSchema() json.RawMessage {
	if p, ok := w.orig.(interface{ ArgumentSchema() json.RawMessage }); ok {
		return p.ArgumentSchema()
	}
	if p, ok := w.exec.(interface{ ArgumentSchema() json.RawMessage }); ok {
		return p.ArgumentSchema()
	}
	if declared := w.orig.Schema(); declared.Parameters != nil {
		if encoded, err := declared.ParametersJSON(); err == nil {
			return encoded
		}
	}
	return json.RawMessage("{}")
}
func (w *btwIsolatedTool) OutputSchema() json.RawMessage {
	if p, ok := w.orig.(agent.OutputSchemaProvider); ok {
		return p.OutputSchema()
	}
	return nil
}
func (w *btwIsolatedTool) PrepareArguments(raw json.RawMessage) (json.RawMessage, error) {
	if p, ok := w.exec.(agent.ArgumentPreparer); ok {
		return p.PrepareArguments(raw)
	}
	if p, ok := w.orig.(agent.ArgumentPreparer); ok {
		return p.PrepareArguments(raw)
	}
	return raw, nil
}

func wrapFirstBtwQuestion(question, branchContext string) string {
	if branchContext != "" {
		return "<btw-side-conversation>\n" +
			"This is an ephemeral, read-only branch discussion started to explore an open design ambiguity with the user.\n" +
			"Help the user explore trade-offs, edge cases, and codebase constraints using only read-only inspection. Do not modify files or run mutating commands.\n" +
			"</btw-side-conversation>\n\n" +
			"<branch-discussion-context>\n" + branchContext + "\n</branch-discussion-context>\n\n" +
			question
	}
	return "<btw-side-conversation>\n" +
		"This is an ephemeral, read-only side conversation started via /btw.\n" +
		"Answer concisely using only read-only inspection. Do not modify files or run mutating commands.\n" +
		"</btw-side-conversation>\n\n" +
		question
}

var btwReadOnlyTools = map[string]struct{}{
	"read":           {},
	"grep":           {},
	"find":           {},
	"ls":             {},
	"project_search": {},
	"pdf_info":       {},
	"pdf_to_images":  {},
}

func btwReadOnlyGuard() agent.BeforeToolCallHook {
	return func(_ context.Context, _, toolName string, args json.RawMessage) agent.ToolCallHookResult {
		if _, ok := btwReadOnlyTools[toolName]; ok {
			return agent.ToolCallHookResult{}
		}
		if toolName == "bash" {
			var bashArgs struct {
				Command         string `json:"command"`
				TTY             bool   `json:"tty"`
				Background      bool   `json:"background"`
				RunInBackground bool   `json:"run_in_background"`
			}
			if err := json.Unmarshal(args, &bashArgs); err != nil {
				return agent.ToolCallHookResult{
					Block:  true,
					Reason: "/btw side conversations are read-only; invalid bash arguments are blocked",
				}
			}
			if bashArgs.TTY {
				return agent.ToolCallHookResult{
					Block:  true,
					Reason: "/btw side conversations are read-only; interactive tty bash is blocked",
				}
			}
			if bashArgs.Background || bashArgs.RunInBackground {
				return agent.ToolCallHookResult{
					Block:  true,
					Reason: "/btw side conversations are read-only; background bash is blocked",
				}
			}
			if strings.TrimSpace(bashArgs.Command) == "" || !tools.IsReadOnlyCommandStateful(bashArgs.Command) {
				return agent.ToolCallHookResult{
					Block:  true,
					Reason: fmt.Sprintf("/btw side conversations are read-only; mutating bash command %q is blocked", bashArgs.Command),
				}
			}
			return agent.ToolCallHookResult{}
		}
		return agent.ToolCallHookResult{
			Block:  true,
			Reason: fmt.Sprintf("/btw side conversations are read-only; tool %q is blocked", toolName),
		}
	}
}

func summarizeBtwToolArgs(toolName string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) == 0 {
		return truncateSingleLine(string(raw), 80)
	}
	var key string
	switch toolName {
	case "read", "ls", "pdf_info", "pdf_to_images":
		key = "path"
	case "grep":
		key = "pattern"
	case "find":
		if _, ok := obj["pattern"]; ok {
			key = "pattern"
		} else {
			key = "path"
		}
	case "project_search":
		key = "query"
	case "bash":
		key = "command"
	}
	if key != "" {
		if val, ok := obj[key].(string); ok && val != "" {
			return truncateSingleLine(val, 80)
		}
	}
	return truncateSingleLine(string(raw), 80)
}

func truncateSingleLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}
