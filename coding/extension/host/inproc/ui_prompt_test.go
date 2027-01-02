package inproc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
	"github.com/MichaelKinsy/PiG/coding/extension/host/invocation"
)

// promptUI is a real (non-noop) UI surface whose dialogs return fixed
// answers. Select can run a nested prompt or block until released.
type promptUI struct {
	extension.UIContext
	nested  func(ctx context.Context)
	release chan struct{}
}

func newPromptUI() *promptUI { return &promptUI{UIContext: extension.NoopUIContext} }

func (u *promptUI) Select(ctx context.Context, _ string, _ []string, _ extension.ExtensionUIDialogOptions) (string, error) {
	if u.nested != nil {
		u.nested(ctx)
	}
	if u.release != nil {
		select {
		case <-u.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "picked", nil
}
func (u *promptUI) Confirm(context.Context, string, string, extension.ExtensionUIDialogOptions) (bool, error) {
	return true, nil
}
func (u *promptUI) Input(context.Context, string, string, extension.ExtensionUIDialogOptions) (string, error) {
	return "typed", nil
}
func (u *promptUI) Editor(context.Context, string, string) (string, error) { return "edited", nil }
func (u *promptUI) Custom(context.Context, extension.CustomFactory, *extension.CustomOptions) (any, error) {
	return nil, errors.New("custom failed")
}

// promptRecorder collects ui_prompt_start/ui_prompt_end deliveries.
type promptRecorder struct {
	mu     sync.Mutex
	events []string
	seen   chan struct{}
}

func newPromptRecorder() *promptRecorder { return &promptRecorder{seen: make(chan struct{}, 64)} }

func (p *promptRecorder) record(line string) {
	p.mu.Lock()
	p.events = append(p.events, line)
	p.mu.Unlock()
	p.seen <- struct{}{}
}

func (p *promptRecorder) wait(t *testing.T, n int) []string {
	t.Helper()
	for range n {
		select {
		case <-p.seen:
		case <-time.After(5 * time.Second):
			t.Fatalf("waited for %d prompt events, have %v", n, p.snapshot())
		}
	}
	return p.snapshot()
}

func (p *promptRecorder) snapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.events...)
}

func promptExtension(path string, rec *promptRecorder) extension.Extension {
	ext := newFakeExtension(path)
	ext.Handlers["ui_prompt_start"] = []extension.HandlerFn{func(args ...any) (any, error) {
		event := args[0].(extension.UIPromptStartEvent)
		rec.record(fmt.Sprintf("%s:%s:%s:%s:%s", path, event.Type, event.Reason, event.Kind, event.Title))
		return nil, nil
	}}
	ext.Handlers["ui_prompt_end"] = []extension.HandlerFn{func(args ...any) (any, error) {
		event := args[0].(extension.UIPromptEndEvent)
		rec.record(fmt.Sprintf("%s:%s:%s:%s:%s", path, event.Type, event.Reason, event.Kind, event.Title))
		return nil, nil
	}}
	return ext
}

func runnerUI(t *testing.T, r *inproc.Runner) extension.UIContext {
	t.Helper()
	ui, err := extension.FromContext(r.DispatchContext(context.Background())).UI()
	if err != nil {
		t.Fatal(err)
	}
	return ui
}

// Every blocking dialog reports one start/end pair with its kind; custom
// carries no title, matching upstream wrapUIPromptContext.
func TestUIPrompt_EachDialogReportsStartAndEnd(t *testing.T) {
	rec := newPromptRecorder()
	r := inproc.NewRunner([]extension.Extension{promptExtension("a", rec)}, ".")
	r.SetUIContext(newPromptUI())
	ui := runnerUI(t, r)
	ctx := context.Background()

	if got, _ := ui.Select(ctx, "Pick", []string{"x"}, extension.ExtensionUIDialogOptions{}); got != "picked" {
		t.Fatalf("select = %q", got)
	}
	_, _ = ui.Confirm(ctx, "Sure", "message", extension.ExtensionUIDialogOptions{})
	_, _ = ui.Input(ctx, "Name", "placeholder", extension.ExtensionUIDialogOptions{})
	_, _ = ui.Editor(ctx, "Edit", "prefill")
	if _, err := ui.Custom(ctx, nil, nil); err == nil {
		t.Fatal("custom error was swallowed by the prompt scope")
	}
	got := rec.wait(t, 10)
	want := []string{
		"a:ui_prompt_start:ui_prompt:select:Pick", "a:ui_prompt_end:ui_prompt:select:Pick",
		"a:ui_prompt_start:ui_prompt:confirm:Sure", "a:ui_prompt_end:ui_prompt:confirm:Sure",
		"a:ui_prompt_start:ui_prompt:input:Name", "a:ui_prompt_end:ui_prompt:input:Name",
		"a:ui_prompt_start:ui_prompt:editor:Edit", "a:ui_prompt_end:ui_prompt:editor:Edit",
		"a:ui_prompt_start:ui_prompt:custom:", "a:ui_prompt_end:ui_prompt:custom:",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events =\n%v\nwant\n%v", got, want)
	}
}

// A prompt opened while another is pending raises the depth only. The end
// event repeats the outer prompt, as upstream's activeUIPrompt does.
func TestUIPrompt_NestedPromptReportsOuterOnly(t *testing.T) {
	rec := newPromptRecorder()
	r := inproc.NewRunner([]extension.Extension{promptExtension("a", rec)}, ".")
	ui := newPromptUI()
	r.SetUIContext(ui)
	wrapped := runnerUI(t, r)
	ui.nested = func(ctx context.Context) {
		_, _ = wrapped.Input(ctx, "Inner", "", extension.ExtensionUIDialogOptions{})
	}

	_, _ = wrapped.Select(context.Background(), "Outer", nil, extension.ExtensionUIDialogOptions{})
	got := rec.wait(t, 2)
	want := []string{"a:ui_prompt_start:ui_prompt:select:Outer", "a:ui_prompt_end:ui_prompt:select:Outer"}
	if !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	select {
	case <-rec.seen:
		t.Fatalf("nested prompt emitted extra events: %v", rec.snapshot())
	case <-time.After(50 * time.Millisecond):
	}
}

// Concurrent prompts share one depth: the second begins while the first is
// open, so only one pair is reported, ending with the first prompt's kind.
func TestUIPrompt_OverlappingPromptsShareOneScope(t *testing.T) {
	rec := newPromptRecorder()
	r := inproc.NewRunner([]extension.Extension{promptExtension("a", rec)}, ".")
	endFirst := r.BeginUIPrompt(extension.UIPromptKindSelect, "First")
	endSecond := r.BeginUIPrompt(extension.UIPromptKindConfirm, "Second")
	endFirst()
	endFirst() // ignored: end runs once
	endSecond()
	got := rec.wait(t, 2)
	want := []string{"a:ui_prompt_start:ui_prompt:select:First", "a:ui_prompt_end:ui_prompt:select:First"}
	if !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// Upstream queues prompt emissions as FIFO microtasks. For Go in-process
// handlers, completion is the only observable suspension boundary; the next
// event is admitted after the prior handler body returns.
func TestUIPrompt_SynchronousHandlerInvocationIsFIFO(t *testing.T) {
	events := make(chan string, 3)
	ext := newFakeExtension("ordered")
	ext.Handlers["ui_prompt_start"] = []extension.HandlerFn{
		func(...any) (any, error) {
			events <- "start-1"
			return nil, nil
		},
		func(...any) (any, error) {
			events <- "start-2"
			return nil, nil
		},
	}
	ext.Handlers["ui_prompt_end"] = []extension.HandlerFn{func(...any) (any, error) {
		events <- "end"
		return nil, nil
	}}
	r := inproc.NewRunner([]extension.Extension{ext}, ".")
	defer r.Invalidate("test done")

	r.BeginUIPrompt(extension.UIPromptKindInput, "ordered")()
	got := []string{<-events, <-events, <-events}
	want := []string{"start-1", "start-2", "end"}
	if !slices.Equal(got, want) {
		t.Fatalf("handler body order = %v, want %v", got, want)
	}
}

// A subprocess handler acknowledges when its synchronous body returns or
// reaches an awaited operation, so suspended start work does not delay end.
func TestUIPrompt_DialogDoesNotAwaitHandlers(t *testing.T) {
	rec := newPromptRecorder()
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	started := make(chan struct{})
	ext := promptExtension("a", rec)
	record := ext.Handlers["ui_prompt_start"][0]
	ext.Handlers["ui_prompt_start"] = []extension.HandlerFn{func(args ...any) (any, error) {
		dispatchCtx, _ := args[1].(context.Context)
		invocation.Acknowledge(dispatchCtx)
		close(started)
		<-release
		return record(args...)
	}}
	r := inproc.NewRunner([]extension.Extension{ext}, ".")
	r.SetUIContext(newPromptUI())
	ui := runnerUI(t, r)

	answered := make(chan string, 1)
	go func() {
		got, _ := ui.Select(context.Background(), "Pick", nil, extension.ExtensionUIDialogOptions{})
		answered <- got
	}()
	<-started
	select {
	case got := <-answered:
		if got != "picked" {
			t.Fatalf("select = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dialog waited for the ui_prompt_start handler")
	}
	events := rec.wait(t, 1)
	if len(events) != 1 || events[0] != "a:ui_prompt_end:ui_prompt:select:Pick" {
		t.Fatalf("end did not complete while start suspended: %v", events)
	}
	unblock()
	got := rec.wait(t, 1)
	want := []string{"a:ui_prompt_end:ui_prompt:select:Pick", "a:ui_prompt_start:ui_prompt:select:Pick"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// A cancelled prompt still ends. A failing handler is reported through the
// error listeners and does not stop later extensions.
func TestUIPrompt_CancellationEndsAndHandlerErrorsAreReported(t *testing.T) {
	rec := newPromptRecorder()
	failing := newFakeExtension("failing")
	failing.Handlers["ui_prompt_start"] = []extension.HandlerFn{func(...any) (any, error) {
		return nil, errors.New("start-boom")
	}}
	r := inproc.NewRunner([]extension.Extension{failing, promptExtension("b", rec)}, ".")
	errs := make(chan *extension.ExtensionError, 4)
	r.AddErrorListener(func(err *extension.ExtensionError) { errs <- err })
	ui := newPromptUI()
	ui.release = make(chan struct{})
	r.SetUIContext(ui)
	wrapped := runnerUI(t, r)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := wrapped.Select(ctx, "Pick", nil, extension.ExtensionUIDialogOptions{})
		done <- err
	}()
	rec.wait(t, 1)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("select err = %v, want context.Canceled", err)
	}
	got := rec.wait(t, 1)
	want := []string{"b:ui_prompt_start:ui_prompt:select:Pick", "b:ui_prompt_end:ui_prompt:select:Pick"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	select {
	case err := <-errs:
		if err.ExtensionPath != "failing" || err.Event != "ui_prompt_start" || err.Error != "start-boom" {
			t.Fatalf("error = %+v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler error was not reported")
	}
}

// Print mode binds no UI surface, so its no-op dialogs report nothing, and
// a runner invalidated by reload dispatches nothing further.
func TestUIPrompt_NoUIAndStaleRunnerReportNothing(t *testing.T) {
	rec := newPromptRecorder()
	r := inproc.NewRunner([]extension.Extension{promptExtension("a", rec)}, ".")
	r.SetUIContext(nil)
	if r.HasUI() {
		t.Fatal("nil UI context reported HasUI")
	}
	_, _ = runnerUI(t, r).Select(context.Background(), "Pick", nil, extension.ExtensionUIDialogOptions{})

	stale := inproc.NewRunner([]extension.Extension{promptExtension("stale", rec)}, ".")
	stale.SetUIContext(newPromptUI())
	stale.Invalidate("")
	stale.BeginUIPrompt(extension.UIPromptKindInput, "late")()
	select {
	case <-rec.seen:
		t.Fatalf("events without UI or after invalidation: %v", rec.snapshot())
	case <-time.After(100 * time.Millisecond):
	}
}

// The wire payload omits an empty title, as upstream spreads title only when
// it is truthy.
func TestUIPromptEvents_JSONShape(t *testing.T) {
	for _, tc := range []struct {
		event any
		want  string
	}{
		{extension.UIPromptStartEvent{Type: "ui_prompt_start", Reason: "ui_prompt", Kind: extension.UIPromptKindSelect, Title: "Pick"},
			`{"type":"ui_prompt_start","reason":"ui_prompt","kind":"select","title":"Pick"}`},
		{extension.UIPromptEndEvent{Type: "ui_prompt_end", Reason: "ui_prompt", Kind: extension.UIPromptKindCustom},
			`{"type":"ui_prompt_end","reason":"ui_prompt","kind":"custom"}`},
	} {
		got, err := json.Marshal(tc.event)
		if err != nil || string(got) != tc.want {
			t.Fatalf("marshal = %s, %v; want %s", got, err, tc.want)
		}
	}
}

func TestUIPrompt_InvalidationCancelsActiveHandler(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	ext := newFakeExtension("owned-cancellation")
	ext.Handlers["ui_prompt_start"] = []extension.HandlerFn{func(args ...any) (any, error) {
		close(started)
		<-args[1].(context.Context).Done()
		close(stopped)
		return nil, nil
	}}
	r := inproc.NewRunner([]extension.Extension{ext}, ".")
	end := r.BeginUIPrompt(extension.UIPromptKindInput, "Owned")
	defer end()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	r.Invalidate("replacement")
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("invalidation did not cancel handler")
	}
}

type askQuestionsPromptUI struct {
	*promptUI
	askFn              func(ctx context.Context, req extension.AskQuestionsRequest) (extension.AskQuestionsResponse, error)
	clearedWorking     bool
	clearedHiddenThink bool
	clearedStatusKey   string
	inputNoPlaceholder bool
	editorNoPrefill    bool
	selectValueCalled  bool
}

func (u *askQuestionsPromptUI) AskQuestions(ctx context.Context, req extension.AskQuestionsRequest) (extension.AskQuestionsResponse, error) {
	return u.askFn(ctx, req)
}
func (u *askQuestionsPromptUI) ClearWorkingMessage()      { u.clearedWorking = true }
func (u *askQuestionsPromptUI) ClearHiddenThinkingLabel() { u.clearedHiddenThink = true }
func (u *askQuestionsPromptUI) ClearStatus(key string)    { u.clearedStatusKey = key }
func (u *askQuestionsPromptUI) InputWithoutPlaceholder(_ context.Context, _ string, _ extension.ExtensionUIDialogOptions) (string, error) {
	u.inputNoPlaceholder = true
	return "no-ph", nil
}
func (u *askQuestionsPromptUI) EditorWithoutPrefill(_ context.Context, _ string) (string, error) {
	u.editorNoPrefill = true
	return "no-prefill", nil
}
func (u *askQuestionsPromptUI) SelectValue(_ context.Context, _ string, _ []string, _ extension.ExtensionUIDialogOptions) (json.RawMessage, error) {
	u.selectValueCalled = true
	return json.RawMessage(`"v"`), nil
}
func (u *askQuestionsPromptUI) ConfirmValue(_ context.Context, _, _ string, _ extension.ExtensionUIDialogOptions) (json.RawMessage, error) {
	return json.RawMessage(`true`), nil
}
func (u *askQuestionsPromptUI) InputValue(_ context.Context, _ string, _ *string, _ extension.ExtensionUIDialogOptions) (json.RawMessage, error) {
	return json.RawMessage(`"in"`), nil
}
func (u *askQuestionsPromptUI) EditorValue(_ context.Context, _ string, _ *string) (json.RawMessage, error) {
	return json.RawMessage(`"ed"`), nil
}

// µPi: guards that Runner.SetUIContext preserves extension.AskQuestionsUIContext,
// emits ui_prompt_start before AskQuestions returns and ui_prompt_end on return or error,
// suppresses duplicate events for nested prompts, and preserves all optional UI interfaces.
func TestUIPrompt_AskQuestionsDelegatesAndReportsPromptScope(t *testing.T) {
	rec := newPromptRecorder()
	r := inproc.NewRunner([]extension.Extension{promptExtension("a", rec)}, ".")
	entered := make(chan struct{})
	release := make(chan struct{})
	var gotReq extension.AskQuestionsRequest
	var wrapped extension.UIContext

	ui := &askQuestionsPromptUI{
		promptUI: newPromptUI(),
		askFn: func(ctx context.Context, req extension.AskQuestionsRequest) (extension.AskQuestionsResponse, error) {
			gotReq = req
			close(entered)
			<-release
			// A nested prompt inside AskQuestions must not emit extra start/end events.
			_, _ = wrapped.Input(ctx, "Inner", "", extension.ExtensionUIDialogOptions{})
			return extension.AskQuestionsResponse{
				Answers: []extension.AskQuestionAnswer{{ID: "q1", Selected: []string{"Yes"}}},
			}, nil
		},
	}
	r.SetUIContext(ui, extension.ModeTUI)
	wrapped = runnerUI(t, r)
	if !r.HasUI() {
		t.Fatal("HasUI = false for AskQuestions-capable UI")
	}
	ask, ok := wrapped.(extension.AskQuestionsUIContext)
	if !ok {
		t.Fatalf("wrapped UI (%T) does not implement extension.AskQuestionsUIContext", wrapped)
	}

	wantReq := extension.AskQuestionsRequest{
		Title: "Design Choices",
		Questions: []extension.AskQuestionItem{{
			ID:       "q1",
			Question: "Proceed?",
			Options:  []extension.AskQuestionOption{{Label: "Yes"}, {Label: "No"}},
		}},
	}
	type askResult struct {
		resp extension.AskQuestionsResponse
		err  error
	}
	done := make(chan askResult, 1)
	go func() {
		resp, err := ask.AskQuestions(context.Background(), wantReq)
		done <- askResult{resp: resp, err: err}
	}()

	<-entered
	// ui_prompt_start must arrive BEFORE AskQuestions returns.
	startEvents := rec.wait(t, 1)
	if !slices.Equal(startEvents, []string{"a:ui_prompt_start:ui_prompt:select:Design Choices"}) {
		t.Fatalf("events during AskQuestions = %v, want ui_prompt_start", startEvents)
	}
	close(release)

	res := <-done
	if res.err != nil {
		t.Fatalf("AskQuestions error = %v", res.err)
	}
	if gotReq.Title != wantReq.Title || len(gotReq.Questions) != 1 || gotReq.Questions[0].ID != "q1" {
		t.Fatalf("forwarded req = %+v, want %+v", gotReq, wantReq)
	}
	if len(res.resp.Answers) != 1 || !slices.Equal(res.resp.Answers[0].Selected, []string{"Yes"}) {
		t.Fatalf("response = %+v", res.resp)
	}
	allEvents := rec.wait(t, 1)
	wantEvents := []string{
		"a:ui_prompt_start:ui_prompt:select:Design Choices",
		"a:ui_prompt_end:ui_prompt:select:Design Choices",
	}
	if !slices.Equal(allEvents, wantEvents) {
		t.Fatalf("events = %v, want %v", allEvents, wantEvents)
	}
	select {
	case <-rec.seen:
		t.Fatalf("nested prompt inside AskQuestions emitted extra events: %v", rec.snapshot())
	case <-time.After(50 * time.Millisecond):
	}

	// Error/cancellation from AskQuestions still emits ui_prompt_end.
	ui.askFn = func(ctx context.Context, _ extension.AskQuestionsRequest) (extension.AskQuestionsResponse, error) {
		return extension.AskQuestionsResponse{}, context.Canceled
	}
	if _, err := ask.AskQuestions(context.Background(), extension.AskQuestionsRequest{Title: "CancelMe"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled AskQuestions err = %v, want context.Canceled", err)
	}
	errEvents := rec.wait(t, 2)
	wantEvents = append(wantEvents,
		"a:ui_prompt_start:ui_prompt:select:CancelMe",
		"a:ui_prompt_end:ui_prompt:select:CancelMe",
	)
	if !slices.Equal(errEvents, wantEvents) {
		t.Fatalf("events after error = %v, want %v", errEvents, wantEvents)
	}

	// All optional UI interfaces remain preserved through *askQuestionsPromptContext.
	wrapped.(extension.WorkingMessageClearer).ClearWorkingMessage()
	wrapped.(extension.HiddenThinkingLabelClearer).ClearHiddenThinkingLabel()
	wrapped.(extension.StatusClearer).ClearStatus("k")
	if got, err := wrapped.(extension.PlaceholderOmitter).InputWithoutPlaceholder(context.Background(), "In", extension.ExtensionUIDialogOptions{}); err != nil || got != "no-ph" {
		t.Fatalf("InputWithoutPlaceholder = %q, %v", got, err)
	}
	if got, err := wrapped.(extension.PrefillOmitter).EditorWithoutPrefill(context.Background(), "Ed"); err != nil || got != "no-prefill" {
		t.Fatalf("EditorWithoutPrefill = %q, %v", got, err)
	}
	if got, err := wrapped.(extension.DialogValueUIContext).SelectValue(context.Background(), "Sel", nil, extension.ExtensionUIDialogOptions{}); err != nil || string(got) != `"v"` {
		t.Fatalf("SelectValue = %s, %v", got, err)
	}
	if !ui.clearedWorking || !ui.clearedHiddenThink || ui.clearedStatusKey != "k" || !ui.inputNoPlaceholder || !ui.editorNoPrefill || !ui.selectValueCalled {
		t.Fatalf("optional interface delegations missing: %+v", ui)
	}
}

// µPi: guards that non-implementing UIs and NoopUIContext do not falsely satisfy
// extension.AskQuestionsUIContext so workflows fall back to Select/Input cleanly.
func TestUIPrompt_NonAskQuestionsUIDoesNotSatisfyAskQuestionsUIContext(t *testing.T) {
	r := inproc.NewRunner(nil, ".")
	r.SetUIContext(newPromptUI(), extension.ModeRPC)
	if _, ok := runnerUI(t, r).(extension.AskQuestionsUIContext); ok {
		t.Fatal("plain UI unexpectedly satisfied AskQuestionsUIContext")
	}

	r.SetUIContext(nil, extension.ModePrint)
	if r.HasUI() {
		t.Fatal("nil UI context reported HasUI = true")
	}
	if _, ok := runnerUI(t, r).(extension.AskQuestionsUIContext); ok {
		t.Fatal("NoopUIContext unexpectedly satisfied AskQuestionsUIContext")
	}
}

type branchDiscussPromptUI struct {
	*askQuestionsPromptUI
	branchFn func(ctx context.Context, req extension.BranchDiscussRequest) (extension.BranchDiscussResponse, error)
}

func (u *branchDiscussPromptUI) BranchDiscuss(ctx context.Context, req extension.BranchDiscussRequest) (extension.BranchDiscussResponse, error) {
	return u.branchFn(ctx, req)
}

// µPi: guards that Runner.SetUIContext preserves both AskQuestionsUIContext and
// BranchDiscussUIContext and reports ui_prompt_start/end for BranchDiscuss.
func TestUIPrompt_BranchDiscussPreservedAlongsideAskQuestions(t *testing.T) {
	rec := newPromptRecorder()
	r := inproc.NewRunner([]extension.Extension{promptExtension("a", rec)}, ".")
	var gotReq extension.BranchDiscussRequest
	ui := &branchDiscussPromptUI{
		askQuestionsPromptUI: &askQuestionsPromptUI{
			promptUI: newPromptUI(),
			askFn: func(_ context.Context, _ extension.AskQuestionsRequest) (extension.AskQuestionsResponse, error) {
				return extension.AskQuestionsResponse{}, nil
			},
		},
		branchFn: func(_ context.Context, req extension.BranchDiscussRequest) (extension.BranchDiscussResponse, error) {
			gotReq = req
			return extension.BranchDiscussResponse{Turns: 2, Summary: "Agreed: return 403 for built-in drafts."}, nil
		},
	}
	r.SetUIContext(ui, extension.ModeTUI)
	wrapped := runnerUI(t, r)
	if _, ok := wrapped.(extension.AskQuestionsUIContext); !ok {
		t.Fatalf("wrapped UI (%T) lost AskQuestionsUIContext", wrapped)
	}
	branch, ok := wrapped.(extension.BranchDiscussUIContext)
	if !ok {
		t.Fatalf("wrapped UI (%T) does not implement BranchDiscussUIContext", wrapped)
	}

	resp, err := branch.BranchDiscuss(context.Background(), extension.BranchDiscussRequest{
		Title: "Discuss Built-In Immutability",
		Topic: "Should built-in drafts return 403?",
	})
	if err != nil {
		t.Fatalf("BranchDiscuss error = %v", err)
	}
	if gotReq.Topic != "Should built-in drafts return 403?" || resp.Turns != 2 || !strings.Contains(resp.Summary, "403") {
		t.Fatalf("unexpected forwarding/response: req=%+v resp=%+v", gotReq, resp)
	}
	events := rec.wait(t, 2)
	want := []string{
		"a:ui_prompt_start:ui_prompt:editor:Discuss Built-In Immutability",
		"a:ui_prompt_end:ui_prompt:editor:Discuss Built-In Immutability",
	}
	if !slices.Equal(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
}
