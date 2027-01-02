package coding

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	icodingagent "github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/codingagent/compaction"
)

// messageIdentity returns the pointer that identifies one in-memory message,
// or nil for messages without one (custom messages).
func messageIdentity(message agent.AgentMessage) any {
	switch {
	case message.System != nil:
		return message.System
	case message.User != nil:
		return message.User
	case message.Assistant != nil:
		return message.Assistant
	case message.ToolResult != nil:
		return message.ToolResult
	}
	return nil
}

// rememberMessageEntry records the Session entry that persisted message.
func (s *Session) rememberMessageEntry(message agent.AgentMessage, entryID string) {
	key := messageIdentity(message)
	if key == nil || entryID == "" {
		return
	}
	s.entryIDsMu.Lock()
	if s.entryIDsByMessage == nil {
		s.entryIDsByMessage = make(map[any]string)
	}
	s.entryIDsByMessage[key] = entryID
	s.entryIDsMu.Unlock()
}

// refreshContext replaces the agent's finalized transcript with the canonical
// Session projection and re-indexes each projected message by its source
// entry (agent-session.ts _refreshFinalizedContext). The caller serializes
// with the agent loop.
func (s *Session) refreshContext() {
	s.refreshProjectedContext(true)
}

// refreshReplacementContext installs only the incoming Session's canonical
// projection. An outgoing instruction baseline belongs to the old Session and
// must not cross a resume or switch boundary.
func (s *Session) refreshReplacementContext() {
	s.refreshProjectedContext(false)
}

func (s *Session) refreshProjectedContext(preserveInstructionBaseline bool) {
	// The agent's transcript shares the messages of the kept projection, as the requests do: the history is held once, not once for the agent and once for the projection.
	projection := s.inner.Load().BuildSessionProjectionView()
	ids := make(map[any]string, len(projection.Messages))
	for _, entry := range projection.Entries {
		for _, message := range entry.Messages {
			if key := messageIdentity(message); key != nil {
				ids[key] = entry.SourceEntry.Base().ID
			}
		}
	}
	s.entryIDsMu.Lock()
	// Projection creates new message objects. Preserve the observed turn's IDs only until post-run recovery consumes it.
	if key := messageIdentity(agent.AgentMessage{Assistant: s.lastAssistantMessage}); key != nil {
		if id, found := s.entryIDsByMessage[key]; found {
			ids[key] = id
		}
	}
	s.entryIDsByMessage = ids
	s.entryIDsMu.Unlock()
	if preserveInstructionBaseline {
		restoreAgentMessages(s.agent, projection.Messages)
		return
	}
	s.agent.SetMessages(projection.Messages)
}

// RefreshContext refreshes the agent's finalized transcript from the canonical
// Session projection (agent-session.ts refreshContext). Call it after
// appending entries to Inner() directly.
func (s *Session) RefreshContext() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshContext()
}

// findPersistedMessageEntryID resolves the Session entry that persisted an
// in-memory message (agent-session.ts _findPersistedMessageEntryId). A
// message not indexed at persistence or refresh time resolves through its
// position in the agent transcript, which follows the projection.
func (s *Session) findPersistedMessageEntryID(message agent.AgentMessage) (string, bool) {
	key := messageIdentity(message)
	if key == nil {
		return "", false
	}
	s.entryIDsMu.Lock()
	id, found := s.entryIDsByMessage[key]
	s.entryIDsMu.Unlock()
	if found {
		return id, true
	}
	in := s.inner.Load()
	if message.ToolResult != nil {
		// The newest projected entries are the turn's own: the kept projection extends by each append, so the lookup reads them without projecting the history, and a match ends the walk.
		projection := in.BuildSessionProjectionView()
		for _, entry := range slices.Backward(projection.Entries) {
			for _, projected := range entry.Messages {
				if projected.ToolResult != nil && projected.ToolResult.ToolCallID == message.ToolResult.ToolCallID {
					s.rememberMessageEntry(message, entry.SourceEntry.Base().ID)
					return entry.SourceEntry.Base().ID, true
				}
			}
		}
	}
	messageIndex := slices.IndexFunc(s.agent.Messages(), func(candidate agent.AgentMessage) bool {
		return messageIdentity(candidate) == key
	})
	if messageIndex < 0 {
		return "", false
	}
	projection := in.BuildSessionProjectionView()
	// Restoring a transcript without a system entry prepends the current
	// baseline. It has no persisted entry and shifts projected positions.
	messages := s.agent.Messages()
	if len(messages) > 0 && messages[0].System != nil && (len(projection.Messages) == 0 || projection.Messages[0].System == nil) {
		messageIndex--
	}
	if messageIndex < 0 {
		return "", false
	}
	projectedIndex := 0
	for _, entry := range projection.Entries {
		for _, projected := range entry.Messages {
			if projectedIndex == messageIndex {
				if projected.Role() != message.Role() {
					return "", false
				}
				s.rememberMessageEntry(message, entry.SourceEntry.Base().ID)
				return entry.SourceEntry.Base().ID, true
			}
			projectedIndex++
		}
	}
	return "", false
}

// isInAgentTranscript reports whether message is one of the agent's current
// in-memory messages.
func (s *Session) isInAgentTranscript(message agent.AgentMessage) bool {
	key := messageIdentity(message)
	return key != nil && slices.ContainsFunc(s.agent.Messages(), func(candidate agent.AgentMessage) bool {
		return messageIdentity(candidate) == key
	})
}

var errUnresolvedRecoveryTarget = errors.New("Cannot persist recovery omission because a projected message has no source entry")

// omitRecoveryAttempt durably omits a failed final attempt and its tool
// results from model context with context_edit entries, keeping them in raw
// history (agent-session.ts _omitRecoveryAttempt). The tool results are found
// in the agent transcript itself, so the pair stays together whether the
// attempt comes from the current run or a resumed session (Pi #11227): an
// unpaired result fails the next request.
func (s *Session) omitRecoveryAttempt(message *agent.AssistantMessage) error {
	toolCallIDs := make(map[string]struct{})
	for _, block := range message.Content {
		if call, ok := block.(ai.ToolCall); ok {
			toolCallIDs[call.ID] = struct{}{}
		}
	}
	// A context edit replaces the projected copy, so match it by source entry as well.
	entryID, entryFound := s.findPersistedMessageEntryID(agent.AgentMessage{Assistant: message})
	messages := s.agent.Messages()
	index := slices.IndexFunc(messages, func(m agent.AgentMessage) bool {
		if m.Assistant == message {
			return true
		}
		if !entryFound {
			return false
		}
		key := messageIdentity(m)
		if key == nil {
			return false
		}
		s.entryIDsMu.Lock()
		id, found := s.entryIDsByMessage[key]
		s.entryIDsMu.Unlock()
		return found && id == entryID
	})
	targets := []agent.AgentMessage{{Assistant: message}}
	if index >= 0 {
		for _, m := range messages[index+1:] {
			if m.Assistant != nil {
				break
			}
			if m.ToolResult != nil {
				if _, paired := toolCallIDs[m.ToolResult.ToolCallID]; paired {
					targets = append(targets, m)
				}
			}
		}
	}
	targetIDs := make([]string, len(targets))
	for i, target := range targets {
		id, found := s.findPersistedMessageEntryID(target)
		if !found && s.isInAgentTranscript(target) {
			return errUnresolvedRecoveryTarget
		}
		targetIDs[i] = id
	}
	in := s.inner.Load()
	for _, targetID := range targetIDs {
		if targetID == "" {
			continue
		}
		editID, err := in.AppendContextEdit(targetID, nil)
		if err != nil {
			return err
		}
		if entry, ok := in.GetEntry(editID); ok {
			s.emitOrderedEvent(agent.EntryAppendedEvent{Entry: entry.Raw()})
		}
	}
	s.refreshContext()
	return nil
}

// runPostAgentRuns repeats post-run handling and continuations until the run settles (agent-session.ts _runAgentPrompt loop). Session abort and caller cancellation both stop continuation. The caller holds s.mu.
func (s *Session) runPostAgentRuns(ctx context.Context, messages []agent.AgentMessage, runErr error) ([]agent.AgentMessage, error) {
	return s.runPostAgentRunsWith(ctx, messages, runErr, func(ctx context.Context) ([]agent.AgentMessage, error) {
		s.mu.Unlock()
		defer s.mu.Lock()
		return s.agent.ContinueMessages(ctx)
	})
}

// runPostAgentRunsWith is runPostAgentRuns with the continuation supplied by
// the caller, which decides whether the Session lock is held across it.
func (s *Session) runPostAgentRunsWith(ctx context.Context, messages []agent.AgentMessage, runErr error, resume func(context.Context) ([]agent.AgentMessage, error)) ([]agent.AgentMessage, error) {
	for !s.agentRunAborted(ctx) && !s.tokenBudgetStopped() {
		continueRun, err := s.handlePostAgentRun(ctx)
		if err != nil {
			return messages, err
		}
		if s.tokenBudgetStopped() {
			break
		}
		if !continueRun && !s.agentRunAborted(ctx) {
			// µPi: errors the checks of this run's edits report come as queued messages, which make the run go on (agent-session.ts
			// _startRun, _waitForChecks).
			s.waitForChecks(ctx)
			if s.agentRunAborted(ctx) || s.tokenBudgetStopped() {
				break
			}
			continueRun, err = s.runBeforeSettleBoundary(ctx)
			if err != nil {
				return messages, err
			}
		}
		if !continueRun || s.agentRunAborted(ctx) || s.tokenBudgetStopped() {
			break
		}
		messages, runErr = resume(ctx)
	}
	if s.agentRunAborted(ctx) || s.tokenBudgetStopped() {
		s.finishCancelledRetry()
	}
	return messages, runErr
}

// handlePostAgentRun applies retry, recovery, and compaction to one finished
// low-level run and reports whether the agent should continue
// (agent-session.ts _handlePostAgentRun).
func (s *Session) handlePostAgentRun(ctx context.Context) (bool, error) {
	message := s.lastAssistantMessage
	s.lastAssistantMessage = nil
	if s.tokenBudgetStopped() || s.agentRunAborted(ctx) {
		s.finishCancelledRetry()
		return false, nil
	}
	if message == nil {
		return s.agent.HasQueuedMessages(), nil
	}
	unsupportedThinkingMatched := message.StopReason == ai.StopReasonError && len(parseSupportedThinkingLevelWire(message.ErrorMessage)) > 0
	if s.canRecoverUnsupportedThinking(message) {
		model := s.modelForMessage(message)
		if model == nil {
			model = s.agent.Model()
		}
		if s.cutOffResponses.learnUnsupportedThinking(message, model) {
			if err := s.omitRecoveryAttempt(message); err != nil {
				return false, err
			}
			return !s.agentRunAborted(ctx), nil
		}
	}
	mediaLimitMatched := message.StopReason == ai.StopReasonError && parseMediaLimitMessage(message).kind != mediaLimitNone
	if s.canRecoverMediaLimit(message) {
		model := s.modelForMessage(message)
		if model == nil {
			model = s.limitsModel()
		}
		if s.mediaLimits.learn(message, model) {
			if err := s.omitRecoveryAttempt(message); err != nil {
				return false, err
			}
			return !s.agentRunAborted(ctx), nil
		}
	}
	if !unsupportedThinkingMatched && !mediaLimitMatched && s.isRetryableSessionError(message) {
		retrying, err := s.prepareRetry(ctx, message)
		if err != nil {
			return false, err
		}
		if retrying {
			s.failedResponse.Store(message)
			if s.agentRunAborted(ctx) {
				s.finishCancelledRetry()
			}
			return !s.agentRunAborted(ctx), nil
		}
		fellBack, err := s.tryModelFallback(ctx, message)
		if err != nil {
			return false, err
		}
		if fellBack {
			s.failedResponse.Store(message)
			if s.agentRunAborted(ctx) {
				s.finishCancelledRetry()
			}
			return !s.agentRunAborted(ctx), nil
		}
	}
	if s.agentRunAborted(ctx) {
		s.finishCancelledRetry()
		return false, nil
	}
	if message.StopReason == ai.StopReasonError || s.isRetryableEmptyResponse(message) {
		attempt := s.retryAttempt.Swap(0)
		wasFallback := s.fallbackActive.Swap(false)
		if attempt > 0 || wasFallback {
			if attempt == 0 {
				attempt = 1
			}
			finalError := message.ErrorMessage
			if finalError == "" && s.isRetryableEmptyResponse(message) {
				finalError = emptyResponseRetryError
			}
			s.emitEvent(agent.AutoRetryEndEvent{Success: false, Attempt: int(attempt), FinalError: finalError})
		}
	}
	compacted, err := s.checkCompaction(ctx, message, true)
	if err != nil {
		return false, err
	}
	if compacted {
		return !s.agentRunAborted(ctx), nil
	}
	return !s.agentRunAborted(ctx) && s.agent.HasQueuedMessages(), nil
}

// prepareRetry schedules one automatic retry of a retryable error: it emits
// auto_retry_start, omits the failed attempt, and waits out the backoff
// (agent-session.ts _prepareRetry). It reports false when retries are
// disabled or exhausted, or when the wait is cancelled.
func (s *Session) prepareRetry(ctx context.Context, message *agent.AssistantMessage) (bool, error) {
	s.retryMu.Lock()
	schedule := s.retrySchedule
	s.retryMu.Unlock()
	wait, err := s.retryPrefix(schedule, func() (*sessionRetryWait, error) {
		cfg := s.SettingsManager().GetRetrySettings()
		if !cfg.Enabled || s.agentRunAborted(ctx) {
			return nil, nil
		}
		attempt := int(s.retryAttempt.Add(1))
		if attempt > cfg.MaxRetries {
			s.retryAttempt.Add(-1)
			return nil, nil
		}
		var delayMs int
		// pig additive (D654): an installed decider chooses the delay in place of the exponential schedule (agent-session.ts:3951).
		if decider := icodingagent.DefaultRetryDecider(); decider != nil {
			decision, ok := s.takePendingRetryDecision(message)
			if !ok {
				decision = decider(attempt, cfg.MaxRetries, message.LLMMessage())
			}
			if !decision.Retry {
				s.retryAttempt.Add(-1)
				return nil, nil
			}
			delayMs = decision.DelayMs
		} else {
			delayMs = ai.RetryDelayMs(ai.RetryPolicy{BaseDelayMs: cfg.BaseDelayMs, MaxAgentDelayMs: &cfg.MaxAgentDelayMs}, attempt)
		}
		errorMessage := message.ErrorMessage
		if errorMessage == "" {
			if s.isRetryableEmptyResponse(message) {
				errorMessage = emptyResponseRetryError
			} else {
				errorMessage = "Unknown error"
			}
		}
		retryCtx, cancel := context.WithCancel(ctx)
		wait := &sessionRetryWait{session: s, ctx: retryCtx, cancel: cancel, schedule: schedule, done: make(chan retryWaitResult, 1)}
		// Publish the cancellation owner before another Go goroutine can observe auto_retry_start. The queued host prefix still emits start and omission in Pi's order.
		s.retryMu.Lock()
		s.retryCancel = wait
		s.retryMu.Unlock()
		s.emitEvent(agent.AutoRetryStartEvent{Attempt: attempt, MaxAttempts: cfg.MaxRetries, DelayMs: delayMs, ErrorMessage: errorMessage})
		if err := s.omitRecoveryAttempt(message); err != nil {
			cancel()
			s.retryMu.Lock()
			if s.retryCancel == wait {
				s.retryCancel = nil
			}
			s.retryMu.Unlock()
			return nil, err
		}
		wait.timer = time.NewTimer(time.Duration(delayMs) * time.Millisecond)
		return wait, nil
	})
	if err != nil || wait == nil {
		return false, err
	}
	defer wait.cancel()
	defer wait.timer.Stop()
	s.mu.Unlock()
	retry, err := wait.await()
	s.mu.Lock()
	return retry, err
}

// µPi: error label used in AutoRetryStartEvent / AutoRetryEndEvent when retrying
// a silent empty StopReasonStop assistant response.
const emptyResponseRetryError = "Empty response from model"

func (s *Session) isRetryableSessionError(message *agent.AssistantMessage) bool {
	if icodingagent.DefaultRetryDecider() != nil {
		return message != nil && message.StopReason == ai.StopReasonError && !icodingagent.IsContextOverflow(message, s.contextWindowFor(message))
	}
	if icodingagent.IsRetryableError(message, s.contextWindowFor(message)) {
		return true
	}
	// µPi: retry silent empty StopReasonStop responses (no text, thinking, or tool calls).
	return s.isRetryableEmptyResponse(message)
}

// µPi: isRetryableEmptyResponse reports whether message is a silent empty StopReasonStop
// response eligible for automatic retry (disabled via MICROPI_RETRY_EMPTY_RESPONSE=0).
func (s *Session) isRetryableEmptyResponse(message *agent.AssistantMessage) bool {
	if !icodingagent.RetryEmptyResponseEnabled() || icodingagent.DefaultRetryDecider() != nil {
		return false
	}
	return icodingagent.IsEmptyAssistantResponse(message) && !icodingagent.IsContextOverflow(message, s.contextWindowFor(message))
}

// µPi: willRetryEmptyResponse mirrors willRetryAfterAgentEnd for empty StopReasonStop retries.
func (s *Session) willRetryEmptyResponse(message *agent.AssistantMessage) bool {
	if s.services == nil || s.SettingsManager() == nil {
		return false
	}
	retryCfg := s.SettingsManager().GetRetrySettings()
	nextAttempt := int(s.retryAttempt.Load()) + 1
	if !retryCfg.Enabled || nextAttempt > retryCfg.MaxRetries {
		return s.hasAvailableModelFallback() && s.isRetryableEmptyResponse(message)
	}
	return s.isRetryableEmptyResponse(message)
}

func modelFallbackKey(m *ai.Model) string {
	if m == nil {
		return ""
	}
	p := strings.ToLower(strings.TrimSpace(providerID(m)))
	id := strings.ToLower(strings.TrimSpace(m.ID))
	if p == "" {
		return id
	}
	return p + "/" + id
}

func (s *Session) resetFallbackTried() {
	s.fallbackMu.Lock()
	clear(s.fallbackTried)
	s.fallbackGen++
	s.fallbackMu.Unlock()
}

// hasAvailableModelFallback reports whether settings.modelFallbacks has at least
// one resolvable entry not yet tried in the current failure chain.
func (s *Session) hasAvailableModelFallback() bool {
	if s.services == nil || s.SettingsManager() == nil {
		return false
	}
	fallbacks := s.SettingsManager().GetModelFallbacks()
	if len(fallbacks) == 0 {
		return false
	}
	curKey := modelFallbackKey(s.Model())
	s.fallbackMu.Lock()
	defer s.fallbackMu.Unlock()
	for _, raw := range fallbacks {
		spec := strings.TrimSpace(raw)
		if spec == "" || spec == "(none)" || spec == "(inherit)" {
			continue
		}
		candidate := s.resolveFallbackModel(spec)
		if candidate == nil {
			continue
		}
		key := modelFallbackKey(candidate)
		if key == "" || key == curKey {
			continue
		}
		if _, tried := s.fallbackTried[key]; tried {
			continue
		}
		return true
	}
	return false
}

// resolveRoleModel resolves a configured system role model (e.g. "vision", "compaction")
// from settings.modelRoles and verifies auth. Returns nil if unset, unavailable, or unauthenticated.
func (s *Session) resolveRoleModel(ctx context.Context, role string) *ai.Model {
	if s == nil || s.services == nil || s.SettingsManager() == nil {
		return nil
	}
	spec := s.SettingsManager().GetModelRole(role)
	if spec == "" {
		return nil
	}
	candidate := s.resolveFallbackModel(spec)
	if candidate == nil {
		return nil
	}
	if s.modelRuntime != nil {
		if err := s.checkModelAuth(ctx, candidate); err != nil {
			return nil
		}
	}
	return candidate
}

func modelSupportsImageInput(m *ai.Model) bool {
	if m == nil {
		return false
	}
	if m.Input != nil {
		return slices.Contains(m.Input, "image")
	}
	return m.Capabilities.SupportsImages
}

func userContentHasImage(content any) bool {
	switch blocks := content.(type) {
	case ai.UserContentBlocks:
		for _, b := range blocks {
			if _, isImg := b.(ai.ImageContent); isImg {
				return true
			}
		}
	case []ai.UserContentBlock:
		for _, b := range blocks {
			if _, isImg := b.(ai.ImageContent); isImg {
				return true
			}
		}
	}
	return false
}

func messageHasImageContent(msg ai.Message) bool {
	switch m := msg.(type) {
	case ai.UserMessage:
		return userContentHasImage(m.Content)
	case *ai.UserMessage:
		return m != nil && userContentHasImage(m.Content)
	case ai.ToolResultMessage:
		for _, b := range m.Content {
			if _, isImg := b.(ai.ImageContent); isImg {
				return true
			}
		}
	case *ai.ToolResultMessage:
		if m == nil {
			return false
		}
		for _, b := range m.Content {
			if _, isImg := b.(ai.ImageContent); isImg {
				return true
			}
		}
	}
	return false
}

type skipVisionRoutingKey struct{}

func withSkipVisionRouting(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipVisionRoutingKey{}, true)
}

// transcriptNeedsVisionModel reports whether this request should be routed to the
// dedicated vision role model: true when the active turn (messages after the last
// assistant reply) carries image content, or when the active model cannot accept
// images and any message in the transcript carries image content.
func transcriptNeedsVisionModel(transcript ai.TranscriptContext, activeModel *ai.Model) bool {
	msgs := transcript.Messages()
	if len(msgs) == 0 {
		return false
	}
	// Check the current turn (trailing user / tool-result messages since last assistant message).
	for i := len(msgs) - 1; i >= 0; i-- {
		switch msgs[i].(type) {
		case ai.AssistantMessage, *ai.AssistantMessage:
			goto checkTextOnly
		}
		if messageHasImageContent(msgs[i]) {
			return true
		}
	}
checkTextOnly:
	// If the active model is text-only, also route if any earlier message still carries an image.
	if !modelSupportsImageInput(activeModel) {
		for _, msg := range msgs {
			if messageHasImageContent(msg) {
				return true
			}
		}
	}
	return false
}

// visionRoleStreamFn transparently routes image-bearing turns to settings.modelRoles.vision
// when configured and authenticated, leaving pure text turns on the active model.
func visionRoleStreamFn(next agent.StreamFn, session func() *Session) agent.StreamFn {
	return func(ctx context.Context, model *ai.Model, transcript ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		if skip, _ := ctx.Value(skipVisionRoutingKey{}).(bool); !skip {
			if s := session(); s != nil && transcriptNeedsVisionModel(transcript, model) {
				vm := s.resolveRoleModel(ctx, "vision")
				var visionRoleThinking ai.ThinkingLevel
				if sm := s.SettingsManager(); sm != nil {
					visionRoleThinking = sm.GetModelRoleThinkingLevel("vision")
				}
				if vm == nil && visionRoleThinking != "" {
					vm = model
				}
				if vm != nil && (!ai.ModelsAreEqual(model, vm) || visionRoleThinking != "") {
					// Avoid leaking the primary provider's API key, cost rates, or thinking flags to the vision model.
					if !strings.EqualFold(providerID(model), providerID(vm)) {
						options.APIKey = ""
					}
					options.ModelCost = vm.CostRates()
					options.GoogleThinking = nil
					options.ThinkingEnabled = nil
					lvl := s.ThinkingLevel()
					if visionRoleThinking != "" {
						lvl = ai.ModelThinkingLevel(visionRoleThinking)
					} else if sm := s.SettingsManager(); sm != nil {
						if perModel := sm.GetModelThinkingLevel(providerID(vm), vm.ID); perModel != "" {
							lvl = ai.ModelThinkingLevel(perModel)
						}
					}
					clamped := ai.ClampThinkingLevel(vm, lvl)
					options.Thinking = clamped.ReasoningOption()
					options.IsReasoning = vm.ProviderMeta.Reasoning || vm.Capabilities.MaxThinking != ""
					if clamped == ai.ThinkingOff {
						if vm.ProviderMeta.API == ai.APIGoogleGenerativeAI || vm.ProviderMeta.API == ai.APIGoogleVertex {
							options.GoogleThinking = &ai.GoogleThinkingOptions{Enabled: false}
						} else {
							options.ThinkingEnabled = new(false)
						}
					}
					model = vm
				}
			}
		}
		return next(ctx, model, transcript, options)
	}
}

// resolveFallbackModel resolves a "provider/model" or bare "model" string from
// the session's model runtime or registry.
func (s *Session) resolveFallbackModel(spec string) *ai.Model {
	spec = strings.TrimSpace(spec)
	if spec == "" || spec == "(none)" || spec == "(inherit)" {
		return nil
	}
	if prov, id, ok := strings.Cut(spec, "/"); ok {
		prov = strings.TrimSpace(prov)
		id = strings.TrimSpace(id)
		if prov == "" || id == "" {
			return nil
		}
		if s.modelRuntime != nil {
			if m := s.modelRuntime.GetModel(prov, id); m != nil {
				return m
			}
			for _, m := range s.modelRuntime.GetAvailableSnapshot() {
				if m != nil && strings.EqualFold(providerID(m), prov) && strings.EqualFold(m.ID, id) {
					return m
				}
			}
		}
		if s.modelRegistry != nil {
			if m := s.modelRegistry.Find(prov, id); m != nil {
				return m
			}
		}
		return nil
	}
	// Bare model ID: prefer the active model's provider, then any available snapshot.
	if cur := s.Model(); cur != nil && s.modelRuntime != nil {
		if m := s.modelRuntime.GetModel(providerID(cur), spec); m != nil {
			return m
		}
	}
	if s.modelRuntime != nil {
		for _, m := range s.modelRuntime.GetAvailableSnapshot() {
			if m != nil && strings.EqualFold(m.ID, spec) {
				return m
			}
		}
	}
	return nil
}

// tryModelFallback switches the session to the next available, authenticated
// model in settings.modelFallbacks after retries on the current model are
// exhausted. Expects s.mu to be held on entry and returns with s.mu held.
func (s *Session) tryModelFallback(ctx context.Context, message *agent.AssistantMessage) (bool, error) {
	if s.services == nil || s.SettingsManager() == nil || s.agentRunAborted(ctx) {
		return false, nil
	}
	fallbacks := s.SettingsManager().GetModelFallbacks()
	if len(fallbacks) == 0 {
		return false, nil
	}

	cur := s.Model()
	failedLabel := "current model"
	if cur != nil {
		if p := providerID(cur); p != "" {
			failedLabel = p + "/" + cur.ID
		} else if cur.ID != "" {
			failedLabel = cur.ID
		}
	}

	// Mark the failing model as tried and snapshot fallbackGen so a concurrent manual
	// SetModel aborts this fallback instead of being overwritten.
	s.fallbackMu.Lock()
	if s.fallbackTried == nil {
		s.fallbackTried = make(map[string]struct{})
	}
	if curKey := modelFallbackKey(cur); curKey != "" {
		s.fallbackTried[curKey] = struct{}{}
	}
	gen := s.fallbackGen
	s.fallbackMu.Unlock()

	// Unlock s.mu while performing auth checks and model switch (which may emit
	// extension events or acquire other locks), mirroring prepareRetry.
	s.mu.Unlock()
	var chosen *ai.Model
	for slotIdx, raw := range fallbacks {
		if s.agentRunAborted(ctx) {
			break
		}
		spec := strings.TrimSpace(raw)
		if spec == "" || spec == "(none)" || spec == "(inherit)" {
			continue
		}
		candidate := s.resolveFallbackModel(spec)
		if candidate == nil {
			continue
		}
		key := modelFallbackKey(candidate)
		s.fallbackMu.Lock()
		if s.fallbackGen != gen {
			s.fallbackMu.Unlock()
			s.mu.Lock()
			return false, nil
		}
		_, alreadyTried := s.fallbackTried[key]
		s.fallbackMu.Unlock()
		if alreadyTried {
			continue
		}
		if s.modelRuntime != nil {
			if err := s.checkModelAuth(ctx, candidate); err != nil {
				continue
			}
		}
		if s.agentRunAborted(ctx) {
			break
		}
		s.fallbackMu.Lock()
		if s.fallbackGen != gen {
			s.fallbackMu.Unlock()
			s.mu.Lock()
			return false, nil
		}
		if s.fallbackTried == nil {
			s.fallbackTried = make(map[string]struct{})
		}
		s.fallbackTried[key] = struct{}{}
		s.fallbackMu.Unlock()

		// Switch model for this session WITHOUT persisting over the user's global default,
		// honoring ctx cancellation during model_select hooks and any per-slot thinking override.
		var fbThinking *ai.ModelThinkingLevel
		if sm := s.SettingsManager(); sm != nil {
			if lv := sm.GetModelRoleThinkingLevel(fmt.Sprintf("fallback:%d", slotIdx)); lv != "" {
				ml := ai.ClampThinkingLevel(candidate, ai.ModelThinkingLevel(lv))
				fbThinking = &ml
			}
		}
		complete, err := s.beginModelChangeWithThinking(ctx, candidate, extension.ModelSelectSourceCycle, fbThinking)
		if err != nil {
			continue
		}
		if complete != nil {
			complete()
		}
		chosen = candidate
		break
	}
	s.mu.Lock()
	if chosen == nil || s.agentRunAborted(ctx) {
		return false, nil
	}

	// Omit the failed attempt BEFORE mutating retry state or emitting AutoRetryStartEvent.
	if err := s.omitRecoveryAttempt(message); err != nil {
		return false, err
	}

	nextLabel := chosen.ID
	if p := providerID(chosen); p != "" {
		nextLabel = p + "/" + chosen.ID
	}
	errSummary := strings.TrimSpace(message.ErrorMessage)
	if errSummary == "" && s.isRetryableEmptyResponse(message) {
		errSummary = emptyResponseRetryError
	}
	if len(errSummary) > 120 {
		errSummary = errSummary[:117] + "..."
	}
	notice := fmt.Sprintf("Model %s failed; falling back to %s", failedLabel, nextLabel)
	if errSummary != "" {
		notice = fmt.Sprintf("Model %s failed (%s); falling back to %s", failedLabel, errSummary, nextLabel)
	}

	// Give the fallback model a fresh retry budget (retryAttempt = 0) while marking
	// fallbackActive = true so noteAssistantMessageEnd / finishCancelledRetry always
	// emit a balanced AutoRetryEndEvent to close the retry/fallback banner.
	maxAttempts := s.SettingsManager().GetRetrySettings().MaxRetries
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	s.retryAttempt.Store(0)
	s.fallbackActive.Store(true)
	s.emitEvent(agent.AutoRetryStartEvent{
		Attempt:      1,
		MaxAttempts:  maxAttempts,
		DelayMs:      0,
		ErrorMessage: notice,
	})
	return true, nil
}

func (s *Session) takePendingRetryDecision(message *agent.AssistantMessage) (ai.RetryDecision, bool) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	msg, decision := s.retryPendingMsg, s.retryPendingDecision
	s.retryPendingMsg, s.retryPendingDecision = nil, nil
	if msg == message && decision != nil {
		return *decision, true
	}
	return ai.RetryDecision{}, false
}

// finishCancelledRetry ends an in-progress retry sequence after an abort.
func (s *Session) finishCancelledRetry() {
	attempt := s.retryAttempt.Swap(0)
	wasFallback := s.fallbackActive.Swap(false)
	if attempt > 0 || wasFallback {
		if attempt == 0 {
			attempt = 1
		}
		s.emitEvent(agent.AutoRetryEndEvent{Success: false, Attempt: int(attempt), FinalError: "Retry cancelled"})
	}
}

// assistantEndNote records the agent-goroutine decisions for one assistant
// message_end: whether the run would retry it if it ends the run, and the
// attempt count of a retry sequence it ended successfully (zero if none).
type assistantEndNote struct {
	willRetry  bool
	retryEnded int32
}

// noteAssistantMessageEnd applies Pi's assistant message_end bookkeeping: a
// response that is neither an error nor a length stop re-arms overflow
// recovery, and a non-error response ends an automatic retry sequence. It runs
// on the agent goroutine when the message persists, before post-run handling
// can commit another retry.
func (s *Session) noteAssistantMessageEnd(message *agent.AssistantMessage) assistantEndNote {
	// µPi: include empty StopReasonStop retries in willRetry and guard retryAttempt so it
	// is not reset to 0 while an empty-response retry sequence is active or exhausting.
	retryEmpty := !s.tokenBudgetStopped() && s.willRetryEmptyResponse(message)
	note := assistantEndNote{willRetry: s.willRetryAfterAgentEnd(message) || retryEmpty}
	if message.StopReason != ai.StopReasonError && message.StopReason != ai.StopReasonLength {
		s.overflowRecoveryAttempted.Store(false)
	}
	if message.StopReason != ai.StopReasonError && !s.isRetryableEmptyResponse(message) {
		note.retryEnded = s.retryAttempt.Swap(0)
		if s.fallbackActive.Swap(false) && note.retryEnded == 0 {
			note.retryEnded = 1
		}
		s.mediaLimits.resetRetries()
		s.resetFallbackTried()
	}
	return note
}

func (s *Session) pushAssistantEnd(note assistantEndNote) {
	s.assistantEndsMu.Lock()
	s.assistantEnds = append(s.assistantEnds, note)
	s.assistantEndsMu.Unlock()
}

// popAssistantEnd returns the note for the next forwarded assistant
// message_end. Messages that never persisted have no note.
func (s *Session) popAssistantEnd() assistantEndNote {
	s.assistantEndsMu.Lock()
	defer s.assistantEndsMu.Unlock()
	if len(s.assistantEnds) == 0 {
		return assistantEndNote{}
	}
	note := s.assistantEnds[0]
	s.assistantEnds = s.assistantEnds[1:]
	return note
}

// contextWindowFor is the context window that applies to message: the window of the model that produced it, else of the selected model.
//
// upstream: agent-session.ts:3613 (_isRetryableError)
func (s *Session) contextWindowFor(message *agent.AssistantMessage) int {
	model := s.modelForMessage(message)
	if model == nil {
		model = s.Model()
	}
	if model == nil {
		return 0
	}
	return model.Capabilities.ContextWindow
}

func (s *Session) contextWindow() int {
	model := s.Model()
	if model == nil {
		return 0
	}
	return model.Capabilities.ContextWindow
}

func (s *Session) currentBranch() []icodingagent.SessionEntry {
	return s.inner.Load().GetContextBranch()
}

// compactionSettings returns the compaction settings for the current model,
// with its compaction.modelOverrides entry applied (upstream
// getCompactionSettings(this.model)).
func (s *Session) compactionSettings() (compaction.CompactionSettings, error) {
	cfg, err := s.SettingsManager().GetCompactionSettings(s.Model())
	if err != nil {
		return compaction.CompactionSettings{}, err
	}
	// µPi (710e4993): maxContextTokens caps the threshold (settings-manager.ts getCompactionSettings).
	maxContext, err := s.SettingsManager().GetCompactionMaxContextTokens(s.Model())
	if err != nil {
		return compaction.CompactionSettings{}, err
	}
	// µPi: maxContextPercent caps the threshold as a percentage (1..100) of the active model's context window.
	maxContextPercent, err := s.SettingsManager().GetCompactionMaxContextPercent(s.Model())
	if err != nil {
		return compaction.CompactionSettings{}, err
	}
	// µPi (a4146262): the summary's output cap, set or scaled with the summarizer's window (settings-manager.ts getCompactionSettings).
	summaryMax, scaleSummary, err := s.SettingsManager().GetCompactionSummaryMaxTokens(s.Model())
	if err != nil {
		return compaction.CompactionSettings{}, err
	}
	return compaction.CompactionSettings{
		Enabled:                       cfg.Enabled,
		ReserveTokens:                 cfg.ReserveTokens,
		KeepRecentTokens:              cfg.KeepRecentTokens,
		MaxContextTokens:              maxContext,
		MaxContextPercent:             maxContextPercent,
		SummaryMaxTokens:              summaryMax,
		ScaleSummaryWithContextWindow: scaleSummary,
	}, nil
}

func estimateMessagesTokens(messages []agent.AgentMessage) int {
	tokens := 0
	for _, message := range messages {
		tokens += compaction.EstimateTokens(message)
	}
	return tokens
}
