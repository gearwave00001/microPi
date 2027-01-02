package codingagent

import (
	"context"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/tui"
)

func TestDoubleEnterForceSendsQueuedSteeringMessage(t *testing.T) {
	m, baseCtx := newCustomEditorDispatchMode(t)
	ctx, cancel := context.WithCancel(baseCtx)
	t.Cleanup(cancel)
	ag, err := agent.NewAgent(agent.AgentOptions{
		StreamFn: func(context.Context, *ai.Model, ai.TranscriptContext, ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
			return ai.NewAssistantMessageEventStream(), nil
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	abortCtx, abortFn := context.WithCancel(ctx)
	m.agent = ag
	m.pendingMessagesContainer = tui.NewContainer()
	m.runCtx = ctx
	m.abortCtx = abortCtx
	m.abortFn = abortFn
	settled := make(chan struct{})
	m.turnSettled = settled
	t.Cleanup(func() { close(settled) })
	m.turnActive.Store(true)
	m.setupEditorSubmitHandler(ctx)

	// Empty Enter with no queued messages must be a no-op (must NOT abort).
	m.editor.OnSubmit("")
	if abortCtx.Err() != nil {
		t.Fatal("empty Enter without queued messages must not abort active run")
	}
	if len(m.heldPrompts) != 0 {
		t.Fatalf("expected 0 heldPrompts, got %d", len(m.heldPrompts))
	}

	// Queue a steering message (as 1st Enter does while streaming).
	ag.Steer(agent.AgentMessage{
		User: &agent.UserMessage{
			Role:    agent.RoleUser,
			Content: ai.UserText("switch to plan B"),
		},
	})

	// 2nd Enter on empty editor must dequeue, schedule heldPrompt, and abort active run.
	m.editor.OnSubmit("")

	if abortCtx.Err() == nil {
		t.Fatal("expected active run to be aborted on double-Enter force-send")
	}
	if steering, followUps := ag.PendingMessages(); len(steering) != 0 || len(followUps) != 0 {
		t.Fatalf("expected agent queues cleared, got steering=%d followUps=%d", len(steering), len(followUps))
	}
	if len(m.heldPrompts) != 1 || m.heldPrompts[0].text != "switch to plan B" {
		t.Fatalf("expected heldPrompts=['switch to plan B'], got %+v", m.heldPrompts)
	}

	// 3rd Enter while settling is a harmless no-op.
	if m.forceSendQueuedMessages(ctx) {
		t.Fatal("expected 3rd Enter with empty queue to be a no-op")
	}
}
