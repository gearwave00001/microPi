package codingagent

import (
	"context"
	"io"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/tui"
)

type stubAbortSession struct {
	InteractiveSessionHandle
	aborted int
}

func (s *stubAbortSession) RequestAbort()   { s.aborted++ }
func (s *stubAbortSession) Inner() *Session { return nil }

// µPi: guards that runs started outside InteractiveMode.startTurn (e.g. plan approval via
// pi.SendUserMessage) transition UI busy state on AgentStartEvent so Esc aborts the run
// instead of becoming a no-op, and restore idle state on AgentSettledEvent.
func TestInteractiveMode_ExtensionStartedRunSyncsIdleAndAllowsEscapeAbort(t *testing.T) {
	a, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model: &ai.Model{ID: "test-model"},
		},
		StreamFn: func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
			return newBtwTextStream("ok"), nil
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	stubSess := &stubAbortSession{}
	m := &InteractiveMode{
		agent:       a,
		editor:      tui.NewEditor(),
		keybindings: DefaultKeybindingsManager(),
		tuiInst:     tui.NewWithOutput(io.Discard, 120, 40),
		isIdle:      true,
		opts: InteractiveModeOptions{
			SessionHandle: stubSess,
		},
	}

	// Extension-started run emits AgentStartEvent without InteractiveMode.startTurn.
	m.handleAgentEvent(agent.AgentStartEvent{})
	if m.isIdle {
		t.Fatal("expected m.isIdle = false after AgentStartEvent from extension-started run")
	}

	// Pressing Esc while the extension-started run is active must abort the session.
	if err := m.dispatchKey(context.Background(), "\x1b"); err != nil {
		t.Fatalf("dispatchKey(Esc): %v", err)
	}
	if stubSess.aborted != 1 {
		t.Fatalf("RequestAbort calls = %d, want 1", stubSess.aborted)
	}

	// AgentSettledEvent restores idle when no startTurn owns the lifecycle.
	m.handleAgentEvent(agent.AgentSettledEvent{})
	if !m.isIdle {
		t.Fatal("expected m.isIdle = true after AgentSettledEvent")
	}
}
