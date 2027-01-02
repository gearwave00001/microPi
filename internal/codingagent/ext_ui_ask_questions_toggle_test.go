package codingagent

// µPi: app toggles must survive AskQuestions owning terminal input. These
// tests drive the same owner-loop path as a real dialog, not just HandleInput.

import (
	"context"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
)

func askQuestionsRequest() extension.AskQuestionsRequest {
	return extension.AskQuestionsRequest{
		Title: "Clarify",
		Questions: []extension.AskQuestionItem{{
			ID:           "q1",
			Question:     "Pick one",
			AllowWriteIn: true,
			Options:      []extension.AskQuestionOption{{Label: "A"}, {Label: "B"}},
		}},
	}
}

func runAskQuestionsProbe(
	t *testing.T,
	m *InteractiveMode,
	req extension.AskQuestionsRequest,
	input []string,
) (extension.AskQuestionsResponse, error) {
	t.Helper()
	type callResult struct {
		response extension.AskQuestionsResponse
		err      error
	}
	resultCh := make(chan callResult, 1)
	go func() {
		response, err := (&ExtUIContext{m: m}).AskQuestions(context.Background(), req)
		resultCh <- callResult{response: response, err: err}
	}()

	select {
	case task := <-m.uiTaskCh:
		task()
	case <-time.After(time.Second):
		t.Fatal("AskQuestions did not post its dialog to the UI loop")
	}
	if m.shownExtensionDialog() == nil {
		t.Fatal("AskQuestions dialog was not installed on the UI loop")
	}
	for _, key := range input {
		if err := m.dispatchKey(context.Background(), key); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case result := <-resultCh:
		return result.response, result.err
	case <-time.After(time.Second):
		t.Fatal("AskQuestions dialog did not resolve")
	}
	return extension.AskQuestionsResponse{}, nil
}

func assertAskQuestionsAnswer(t *testing.T, response extension.AskQuestionsResponse, err error) {
	t.Helper()
	if err != nil || response.Cancelled || len(response.Answers) != 1 {
		t.Fatalf("AskQuestions = %+v, %v; want one uncancelled answer", response, err)
	}
	if len(response.Answers[0].Selected) != 1 || response.Answers[0].Selected[0] != "A" {
		t.Fatalf("answer = %+v; want selected A", response.Answers[0])
	}
}

// TestAskQuestionsAppTogglesThroughOwnerLoop guards that the installed dialog
// runs both app actions, reaches the transcript owner state, and still returns
// the submitted answer.
func TestAskQuestionsAppTogglesThroughOwnerLoop(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	NewKeybindingsManager("") // installs app.* definitions in the TUI manager

	m, _ := newExtensionDialogProbe(t)
	toolsBefore, thinkingBefore := m.toolsExpanded, m.hideThinking
	response, err := runAskQuestionsProbe(t, m, askQuestionsRequest(), []string{"\x0f", "\x14", "\r"})
	assertAskQuestionsAnswer(t, response, err)
	if m.toolsExpanded == toolsBefore || m.hideThinking == thinkingBefore {
		t.Fatalf("toggles did not reach owner: tools=%v thinking=%v", m.toolsExpanded, m.hideThinking)
	}
}

// TestAskQuestionsRemappedTogglesThroughOwnerLoop guards that configured keys,
// not hard-coded control bytes, run the app actions from the dialog.
func TestAskQuestionsRemappedTogglesThroughOwnerLoop(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	NewKeybindingsManagerFromBindings(map[string][]KeyID{
		"app.tools.expand":    {"ctrl+e"},
		"app.thinking.toggle": {"ctrl+r"},
	}, "")

	m, _ := newExtensionDialogProbe(t)
	toolsBefore, thinkingBefore := m.toolsExpanded, m.hideThinking
	response, err := runAskQuestionsProbe(t, m, askQuestionsRequest(), []string{
		"\x05", "\x12", // remapped ctrl+e, ctrl+r
		"\x0f", "\x14", // old defaults are no longer bound
		"\r",
	})
	assertAskQuestionsAnswer(t, response, err)
	if !m.toolsExpanded || m.hideThinking == thinkingBefore {
		t.Fatalf("remapped toggles did not reach owner: tools=%v (was %v) thinking=%v (was %v)",
			m.toolsExpanded, toolsBefore, m.hideThinking, thinkingBefore)
	}
}

// TestAskQuestionsPrintableRemapInWriteIn guards that a printable app binding
// stays answer text while write-in is active, and toggles once the field is
// exited. The owner state must change only once.
func TestAskQuestionsPrintableRemapInWriteIn(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	NewKeybindingsManagerFromBindings(map[string][]KeyID{"app.tools.expand": {"x"}}, "")

	m, _ := newExtensionDialogProbe(t)
	toolsBefore := m.toolsExpanded
	response, err := runAskQuestionsProbe(t, m, askQuestionsRequest(), []string{
		"\x1b[B", "\x1b[B", "\r", // move to Other (two options) and enter write-in
		"x",        // printable binding: answer text, no toggle
		"\x1b",     // leave write-in
		"x",        // outside write-in: same binding toggles
		"\r", "\r", // re-enter write-in, then confirm its text
	})
	if err != nil || response.Cancelled || len(response.Answers) != 1 {
		t.Fatalf("AskQuestions = %+v, %v; want one uncancelled answer", response, err)
	}
	if response.Answers[0].WriteIn != "x" {
		t.Fatalf("write-in = %q; want x", response.Answers[0].WriteIn)
	}
	if m.toolsExpanded == toolsBefore {
		t.Fatal("printable binding did not toggle outside write-in")
	}
}
