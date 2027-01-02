// µPi: tests for branch-discussion BtwRunner summarization/transcript and BtwModalComponent finish triggers.
package codingagent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

func TestBtwRunner_BranchContextSummarizeAndTranscript(t *testing.T) {
	var mu sync.Mutex
	var prompts []string
	callNum := 0

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model:        &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
			SystemPrompt: "base system prompt",
			Messages: []agent.AgentMessage{
				{User: &agent.UserMessage{Role: agent.RoleUser, Content: ai.UserText("initial parent ask"), Timestamp: 1}},
				{Assistant: &agent.AssistantMessage{
					Role:       agent.RoleAssistant,
					StopReason: ai.StopReasonStop,
					Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "initial parent reply"}},
					Timestamp:  2,
				}},
			},
		},
		StreamFn: func(_ context.Context, _ *ai.Model, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
			mu.Lock()
			callNum++
			n := callNum
			for _, m := range transcript.Messages() {
				if um, ok := m.(ai.UserMessage); ok {
					switch c := um.Content.(type) {
					case ai.UserText:
						prompts = append(prompts, string(c))
					case ai.UserContentBlocks:
						for _, blk := range c {
							if tc, ok := blk.(ai.TextContent); ok {
								prompts = append(prompts, tc.Text)
							}
						}
					}
				}
			}
			mu.Unlock()
			if n == 1 {
				return newBtwTextStream("Returning 403 keeps built-in checklists immutable while letting orgs add calibration samples."), nil
			}
			return newBtwTextStream("- Built-in checklist drafts return HTTP 403 (built_in_read_only).\n- Evaluating published built-in versions with org-owned samples is allowed."), nil
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	parentLenBefore := len(parent.MessagesSnapshot())

	doneCh := make(chan struct{}, 1)
	runner, err := NewBtwRunnerWithContext(parent, "Ambiguity: built-in draft evaluation", BtwCallbacks{
		OnDone: func() { doneCh <- struct{}{} },
	})
	if err != nil {
		t.Fatalf("NewBtwRunnerWithContext: %v", err)
	}
	defer runner.Close()

	if err := runner.Send("What happens if an org admin evaluates a built-in draft?"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first branch turn")
	}

	summary, err := runner.Summarize(context.Background(), "")
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if !strings.Contains(summary, "HTTP 403") {
		t.Fatalf("Summary = %q, want HTTP 403 clause", summary)
	}

	// Parent agent transcript must remain untouched.
	if got := len(parent.MessagesSnapshot()); got != parentLenBefore {
		t.Fatalf("parent messages mutated: got %d, want %d", got, parentLenBefore)
	}

	// First turn prompt included branch-discussion-context; Transcript strips wrappers cleanly.
	mu.Lock()
	joinedPrompts := strings.Join(prompts, "\n---\n")
	mu.Unlock()
	if !strings.Contains(joinedPrompts, "<branch-discussion-context>") {
		t.Fatalf("expected branch-discussion-context wrapper in first prompt")
	}
	if !strings.Contains(joinedPrompts, "<branch-discussion-summarize>") {
		t.Fatalf("expected summarize instruction on final turn")
	}

	transcript := runner.Transcript()
	if len(transcript) < 2 {
		t.Fatalf("expected at least 2 transcript turns, got %d", len(transcript))
	}
	if transcript[0].Role != "user" || strings.Contains(transcript[0].Text, "<btw-side-conversation>") {
		t.Fatalf("expected clean unwrapped first user turn, got %+v", transcript[0])
	}
}

func TestBtwModalComponent_FinishTriggersAndBanner(t *testing.T) {
	finished := 0
	submitted := []string{}
	m := NewBtwModalComponent(BtwModalOptions{
		ModelName:     "test-model",
		InitialBanner: "Topic: Built-in draft policy",
		FinishEnabled: true,
		Rows:          func() int { return 18 },
		OnSubmit:      func(q string) { submitted = append(submitted, q) },
		OnFinish:      func() { finished++ },
	})

	rendered := strings.Join(m.Render(100), "\n")
	if !strings.Contains(rendered, "Topic: Built-in draft policy") {
		t.Fatalf("expected InitialBanner in render:\n%s", rendered)
	}
	if !strings.Contains(rendered, "/done") || !strings.Contains(rendered, "finish & summarize") {
		t.Fatalf("expected finish hint in footer:\n%s", rendered)
	}

	// Typing "/done" + Enter triggers OnFinish without calling OnSubmit.
	for _, r := range "/done" {
		m.HandleInput(string(r))
	}
	m.HandleInput("\r")
	if finished != 1 || len(submitted) != 0 {
		t.Fatalf("after /done: finished=%d submitted=%v, want finished=1 submitted=[]", finished, submitted)
	}

	// Ctrl+D (KBEditorDeleteCharForward default) on empty input triggers OnFinish.
	m.HandleInput("\x04")
	if finished != 2 {
		t.Fatalf("after Ctrl+D on empty input: finished=%d, want 2", finished)
	}

	// Ctrl+D when input is non-empty must NOT trigger OnFinish.
	m.HandleInput("x")
	m.HandleInput("\x04")
	if finished != 2 {
		t.Fatalf("Ctrl+D with non-empty input must not trigger OnFinish: finished=%d", finished)
	}

	// SetSummarizing updates header badge and blocks further submits.
	m.SetSummarizing(true)
	sumRender := strings.Join(m.Render(100), "\n")
	if !strings.Contains(sumRender, "summarizing") {
		t.Fatalf("expected summarizing badge in render:\n%s", sumRender)
	}
	m.HandleInput("\r")
	if len(submitted) != 0 {
		t.Fatalf("expected Enter ignored while summarizing, got submitted=%v", submitted)
	}
}
