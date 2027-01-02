package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
)

func TestStreamRepetitionGuard_DetectsThinkingAndTextLoops(t *testing.T) {
	t.Run("long thinking paragraph 4x", func(t *testing.T) {
		g := newStreamRepetitionGuard(DefaultLoopDetectorConfig())
		para := "Wait, let me re-read the file carefully to check whether the lock is held before calling the callback in handleUpdate, because otherwise we might deadlock.\n"
		if len(para) < streamRepLongPeriodBytes {
			t.Fatalf("test fixture too short: %d", len(para))
		}
		for i := 1; i <= 3; i++ {
			if _, hit := g.observeThinking(0, para); hit {
				t.Fatalf("triggered too early on repetition %d", i)
			}
		}
		h, hit := g.observeThinking(0, para)
		if !hit || h.kind != "thinking" || h.contentIndex != 0 || h.repeats < 4 || h.periodBytes != len(para) {
			t.Fatalf("expected thinking loop hit on 4th repeat, got hit=%v %+v", hit, h)
		}
	})

	t.Run("short thinking sentence 5x", func(t *testing.T) {
		g := newStreamRepetitionGuard(DefaultLoopDetectorConfig())
		sent := "Let me check the error in handleUpdate again carefully right now.\n"
		for i := 1; i <= 4; i++ {
			if _, hit := g.observeThinking(0, sent); hit {
				t.Fatalf("triggered too early on repetition %d", i)
			}
		}
		h, hit := g.observeThinking(0, sent)
		if !hit || h.kind != "thinking" || h.repeats < 5 {
			t.Fatalf("expected thinking loop hit on 5th repeat, got hit=%v %+v", hit, h)
		}
	})

	t.Run("long text paragraph 6x", func(t *testing.T) {
		g := newStreamRepetitionGuard(DefaultLoopDetectorConfig())
		para := "To fix this issue, we should first inspect the configuration loader and make sure that all default values are populated before validation runs.\n"
		for i := 1; i <= 5; i++ {
			if _, hit := g.observeText(0, para); hit {
				t.Fatalf("triggered too early on repetition %d", i)
			}
		}
		h, hit := g.observeText(0, para)
		if !hit || h.kind != "text" || h.repeats < 6 {
			t.Fatalf("expected text loop hit on 6th repeat, got hit=%v %+v", hit, h)
		}
	})

	t.Run("content index change resets streak", func(t *testing.T) {
		g := newStreamRepetitionGuard(DefaultLoopDetectorConfig())
		para := "Wait, let me re-read the file carefully to check whether the lock is held before calling the callback in handleUpdate, because otherwise we might deadlock.\n"
		for i := 0; i < 3; i++ {
			if _, hit := g.observeThinking(0, para); hit {
				t.Fatalf("unexpected hit on block 0 iter %d", i)
			}
		}
		// New ThinkingContent block at index 2 must reset the rolling buffer so it does not falsely merge across blocks.
		if _, hit := g.observeThinking(2, para); hit {
			t.Fatal("content index change should reset streak instead of merging across blocks")
		}
	})

	t.Run("window rollover past 16KiB with UTF-8", func(t *testing.T) {
		g := newStreamRepetitionGuard(DefaultLoopDetectorConfig())
		// Fill > 16 KiB with unique multi-byte UTF-8 lines first.
		for i := 0; i < 400; i++ {
			line := "Überprüfung Schritt " + strings.Repeat("ä", i%7) + " " + time.Duration(i).String() + " — alles verschieden.\n"
			if _, hit := g.observeThinking(0, line); hit {
				t.Fatalf("false positive during UTF-8 rollover at line %d", i)
			}
		}
		loopUnit := "Achtung: prüfe erneut ob der Mutex in session.go vor syncActiveWorkflowTools gehalten wird, sonst droht ein Deadlock im Worker.\n"
		for i := 1; i <= 3; i++ {
			if _, hit := g.observeThinking(0, loopUnit); hit {
				t.Fatalf("too early after rollover at rep %d", i)
			}
		}
		if h, hit := g.observeThinking(0, loopUnit); !hit || h.repeats < 4 {
			t.Fatalf("expected loop detection after >16KiB UTF-8 rollover, got hit=%v %+v", hit, h)
		}
	})
}

func TestStreamRepetitionGuard_NoFalsePositivesOnDividersTablesAndCode(t *testing.T) {
	g := newStreamRepetitionGuard(DefaultLoopDetectorConfig())

	// Markdown table borders and ASCII dividers repeated 20x must never trigger.
	divider := strings.Repeat("=", 80) + "\n"
	tableBorder := "|---|---|---|---|---|---|---|---|---|---|---|---|\n"
	for i := 0; i < 20; i++ {
		if h, hit := g.observeText(0, divider); hit {
			t.Fatalf("false positive on ASCII divider: %+v", h)
		}
		if h, hit := g.observeText(0, tableBorder); hit {
			t.Fatalf("false positive on markdown table border: %+v", h)
		}
	}

	// Normal varied Go code with repeated idioms must never trigger.
	code := `
func step1() error {
	v, err := loadA()
	if err != nil {
		return err
	}
	return useA(v)
}
func step2() error {
	v, err := loadB()
	if err != nil {
		return err
	}
	return useB(v)
}
func step3() error {
	v, err := loadC()
	if err != nil {
		return err
	}
	return useC(v)
}
`
	if h, hit := g.observeText(0, code); hit {
		t.Fatalf("false positive on normal Go code: %+v", h)
	}
}

func TestAgentLoop_StreamThinkingLoopAbortsEarlyTrimsHistoryAndRecovers(t *testing.T) {
	para := "Wait, let me double check whether the mutex in session.go is locked before calling syncActiveWorkflowTools because that could deadlock.\n"
	var chunksEmitted atomic.Int32
	var providerCanceled atomic.Bool
	var turn atomic.Int32

	streamFn := func(ctx context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		s := ai.NewAssistantMessageEventStream()
		curTurn := turn.Add(1)
		go func() {
			defer s.End(nil)
			if curTurn == 1 {
				partial := &ai.AssistantMessage{
					Content: []ai.AssistantContentBlock{ai.ThinkingContent{Thinking: ""}},
				}
				_ = s.Push(ai.StartEvent{Partial: partial})
				_ = s.Push(ai.ThinkingStartEvent{ContentIndex: 0, Partial: partial})
				var acc strings.Builder
				for i := 0; i < 30; i++ {
					if ctx.Err() != nil {
						providerCanceled.Store(true)
						return
					}
					acc.WriteString(para)
					chunksEmitted.Add(1)
					snap := &ai.AssistantMessage{
						Content: []ai.AssistantContentBlock{ai.ThinkingContent{Thinking: acc.String()}},
					}
					_ = s.Push(ai.ThinkingDeltaEvent{ContentIndex: 0, Delta: para, Partial: snap})
					time.Sleep(2 * time.Millisecond)
				}
				final := &ai.AssistantMessage{
					Content:    []ai.AssistantContentBlock{ai.ThinkingContent{Thinking: acc.String()}},
					StopReason: ai.StopReasonStop,
				}
				_ = s.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: final})
				return
			}
			// Turn 2: clean recovery after user follow-up.
			final := &ai.AssistantMessage{
				Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "Back on track!"}},
				StopReason: ai.StopReasonStop,
			}
			_ = s.Push(ai.StartEvent{Partial: final})
			_ = s.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: final})
		}()
		return s, nil
	}

	a := mustNewAgent(AgentOptions{
		Model:        &ai.Model{ID: "test-model", ProviderMeta: ai.ProviderMetadata{ProviderID: "mock", API: "mock"}},
		StreamFn:     streamFn,
		LoopDetector: DefaultLoopDetectorConfig(),
	})

	msgs, err := a.Send(context.Background(), "Investigate the lock")
	if !errors.Is(err, ErrLoopDetected) {
		t.Fatalf("Turn 1 Send err = %v, want ErrLoopDetected", err)
	}
	// Give the producer goroutine a moment to observe cancellation.
	deadline := time.Now().Add(2 * time.Second)
	for !providerCanceled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !providerCanceled.Load() {
		t.Fatal("expected provider streamCtx to be canceled early on thinking loop")
	}
	if got := chunksEmitted.Load(); got >= 20 {
		t.Fatalf("expected early abort before 20 chunks, emitted %d", got)
	}

	// Verify the recorded assistant message trimmed the repetition tail.
	var lastThinking string
	for _, m := range msgs {
		if m.Assistant != nil {
			for _, blk := range m.Assistant.Content {
				if tc, ok := blk.(ai.ThinkingContent); ok {
					lastThinking = tc.Thinking
				}
			}
		}
	}
	// Verify the recorded assistant message kept exactly 1 copy of para + trimmed marker (not 0 and not >1!).
	if !strings.Contains(lastThinking, "[stopped: repeated thinking loop detected") {
		t.Fatalf("expected trimmed repetition marker in transcript thinking, got %q", lastThinking)
	}
	if got := strings.Count(lastThinking, strings.TrimSpace(para)); got != 1 {
		t.Fatalf("expected exactly 1 retained copy of para in trimmed transcript, found %d in %q", got, lastThinking)
	}

	// Turn 2: follow-up user message recovers cleanly.
	if _, err := a.Send(context.Background(), "Try a different angle"); err != nil {
		t.Fatalf("Turn 2 Send err = %v, want nil", err)
	}

	// Parity check: when LoopDetector is nil, streaming repeats do NOT abort.
	var parityTurn atomic.Int32
	parityAgent := mustNewAgent(AgentOptions{
		Model: &ai.Model{ID: "test-model", ProviderMeta: ai.ProviderMetadata{ProviderID: "mock", API: "mock"}},
		StreamFn: func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
			parityTurn.Add(1)
			s := ai.NewAssistantMessageEventStream()
			go func() {
				defer s.End(nil)
				full := strings.Repeat(para, 6)
				partial := &ai.AssistantMessage{Content: []ai.AssistantContentBlock{ai.ThinkingContent{Thinking: full}}}
				_ = s.Push(ai.StartEvent{Partial: partial})
				_ = s.Push(ai.ThinkingDeltaEvent{ContentIndex: 0, Delta: full, Partial: partial})
				final := &ai.AssistantMessage{Content: []ai.AssistantContentBlock{ai.ThinkingContent{Thinking: full}}, StopReason: ai.StopReasonStop}
				_ = s.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: final})
			}()
			return s, nil
		},
		LoopDetector: nil,
	})
	if _, err := parityAgent.Send(context.Background(), "no loop detector"); err != nil {
		t.Fatalf("nil LoopDetector must not abort streaming repeats, got %v", err)
	}
}
