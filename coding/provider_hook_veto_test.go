package coding

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
)

type metaProbeProvider struct {
	mu       sync.Mutex
	model    *ai.Model
	headers  []ai.ProviderHeaders
	payloads []any
}

func (p *metaProbeProvider) ID() string   { return "faux" }
func (p *metaProbeProvider) Close() error { return nil }
func (p *metaProbeProvider) Stream(ctx context.Context, _ ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	var payload any = map[string]any{"model": p.model.ID, "max_tokens": float64(10)}
	if options.OnPayload != nil {
		replaced, err := options.OnPayload(payload, p.model)
		if err != nil {
			return nil, err
		}
		if replaced != nil {
			payload = replaced
		}
	}
	p.mu.Lock()
	p.headers = append(p.headers, options.Headers)
	p.payloads = append(p.payloads, payload)
	p.mu.Unlock()
	message := fauxReply("summary text", ai.StopReasonStop, 0)(nil)
	return newSessionTestStream(ai.StartEvent{Partial: message}, ai.DoneEvent{Reason: ai.StopReasonStop, Message: message}), nil
}

func newMetaProbeSession(t *testing.T, handlers map[string][]extension.HandlerFn) (*Session, *metaProbeProvider) {
	t.Helper()
	probe := &metaProbeProvider{}
	provider := newRequestOptionsProvider(probe, "opencode", nil)
	runner := inproc.NewRunner([]extension.Extension{{Path: "/ext/guard", Handlers: handlers}}, t.TempDir())
	model := &ai.Model{
		ID:          "faux-model-42",
		DisplayName: "faux-model-42",
		Provider:    provider,
		ProviderMeta: ai.ProviderMetadata{
			API: ai.APIAnthropicMessages,
		},
		Capabilities: ai.ModelCapabilities{ContextWindow: 128_000},
	}
	probe.model = model
	sess, err := NewSession(newTestServicesSmallKeep(t), SessionOptions{Model: model, SkipBuiltinTools: true, Runner: runner, SkipDocsearchWarm: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	drainSessionEvents(t, sess)
	return sess, probe
}

func lastProviderTestAssistant(msgs []agent.AgentMessage) *ai.AssistantMessage {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Assistant != nil {
			a := msgs[i].Assistant
			return &ai.AssistantMessage{StopReason: a.StopReason, ErrorMessage: a.ErrorMessage}
		}
	}
	return nil
}

func TestBeforeProviderHooksForwardModelAndCWD(t *testing.T) {
	var (
		mu      sync.Mutex
		reqEv   extension.BeforeProviderRequestEvent
		hdrEv   extension.BeforeProviderHeadersEvent
		reqSeen bool
		hdrSeen bool
	)
	sess, probe := newMetaProbeSession(t, map[string][]extension.HandlerFn{
		"before_provider_request": {func(args ...any) (any, error) {
			mu.Lock()
			reqEv = args[0].(extension.BeforeProviderRequestEvent)
			reqSeen = true
			mu.Unlock()
			return nil, nil
		}},
		"before_provider_headers": {func(args ...any) (any, error) {
			mu.Lock()
			hdrEv = args[0].(extension.BeforeProviderHeadersEvent)
			hdrSeen = true
			mu.Unlock()
			return nil, nil
		}},
	})
	if _, err := sess.Send(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reqSeen || !hdrSeen {
		t.Fatalf("reqSeen=%v hdrSeen=%v", reqSeen, hdrSeen)
	}
	if reqEv.Provider != "faux" || reqEv.API != string(ai.APIAnthropicMessages) || reqEv.Model != "faux-model-42" || reqEv.CWD != sess.CWD() {
		t.Fatalf("request event meta = %+v, want provider=faux api=%q model=faux-model-42 cwd=%q", reqEv, ai.APIAnthropicMessages, sess.CWD())
	}
	if hdrEv.Provider != "faux" || hdrEv.API != string(ai.APIAnthropicMessages) || hdrEv.Model != "faux-model-42" || hdrEv.CWD != sess.CWD() {
		t.Fatalf("headers event meta = %+v, want provider=faux api=%q model=faux-model-42 cwd=%q", hdrEv, ai.APIAnthropicMessages, sess.CWD())
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if len(probe.payloads) != 1 {
		t.Fatalf("payloads = %d, want 1", len(probe.payloads))
	}
}

func TestBeforeProviderRequestAndHeadersVetoShortCircuit(t *testing.T) {
	t.Run("before_provider_request veto stops dispatch", func(t *testing.T) {
		sess, probe := newMetaProbeSession(t, map[string][]extension.HandlerFn{
			"before_provider_request": {func(...any) (any, error) {
				return extension.BeforeProviderRequestResult{Block: true, Reason: "request policy denied"}, nil
			}},
		})
		res, err := sess.Send(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Send returned err = %v", err)
		}
		last := lastProviderTestAssistant(res)
		if last == nil || last.StopReason != ai.StopReasonError || !strings.Contains(last.ErrorMessage, "request policy denied") {
			t.Fatalf("unexpected reply = %+v", res)
		}
		probe.mu.Lock()
		defer probe.mu.Unlock()
		if len(probe.headers) != 0 || len(probe.payloads) != 0 {
			t.Fatalf("provider received request despite veto: headers=%d payloads=%d", len(probe.headers), len(probe.payloads))
		}
	})

	t.Run("before_provider_headers veto stops dispatch", func(t *testing.T) {
		sess, probe := newMetaProbeSession(t, map[string][]extension.HandlerFn{
			"before_provider_headers": {func(...any) (any, error) {
				return extension.BeforeProviderHeadersResult{Block: true, Reason: "header policy denied 429 timeout"}, nil
			}},
		})
		res, err := sess.Send(context.Background(), "hello")
		if err != nil {
			t.Fatalf("Send returned err = %v", err)
		}
		last := lastProviderTestAssistant(res)
		if last == nil || last.StopReason != ai.StopReasonError || !strings.Contains(last.ErrorMessage, "header policy denied") {
			t.Fatalf("unexpected reply = %+v", res)
		}
		probe.mu.Lock()
		defer probe.mu.Unlock()
		if len(probe.headers) != 0 || len(probe.payloads) != 0 {
			t.Fatalf("provider received request despite header veto: headers=%d payloads=%d", len(probe.headers), len(probe.payloads))
		}
	})

	t.Run("before_provider_headers veto stops compaction without fallback", func(t *testing.T) {
		var mu sync.Mutex
		block := false
		headerCalls := 0
		sess, probe := newMetaProbeSession(t, map[string][]extension.HandlerFn{
			"before_provider_headers": {func(...any) (any, error) {
				mu.Lock()
				shouldBlock := block
				if shouldBlock {
					headerCalls++
				}
				mu.Unlock()
				if shouldBlock {
					return extension.BeforeProviderHeadersResult{Block: true, Reason: "bad request 400 compaction denied"}, nil
				}
				return nil, nil
			}},
		})
		seedProviderHookSession(t, sess)
		probe.mu.Lock()
		before := len(probe.payloads)
		probe.mu.Unlock()
		mu.Lock()
		block = true
		mu.Unlock()
		_, err := sess.Compact(context.Background(), "")
		if err == nil || !strings.Contains(err.Error(), "compaction denied") {
			t.Fatalf("Compact err = %v, want veto error", err)
		}
		mu.Lock()
		calls := headerCalls
		mu.Unlock()
		if calls != 1 {
			t.Fatalf("before_provider_headers called %d times during vetoed compaction, want 1 (no fallback)", calls)
		}
		probe.mu.Lock()
		sent := len(probe.payloads) - before
		probe.mu.Unlock()
		if sent != 0 {
			t.Fatalf("compaction sent %d requests to provider despite header veto", sent)
		}
	})
}

func TestProviderRequestOrdinaryErrorIsNonFatal(t *testing.T) {
	sess, probe := newMetaProbeSession(t, map[string][]extension.HandlerFn{
		"before_provider_request": {func(...any) (any, error) {
			return nil, errors.New("non-fatal request hook boom")
		}},
		"before_provider_headers": {func(...any) (any, error) {
			return nil, errors.New("non-fatal headers hook boom")
		}},
	})
	res, err := sess.Send(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Send returned err = %v", err)
	}
	last := lastProviderTestAssistant(res)
	if last == nil || last.StopReason != ai.StopReasonStop {
		t.Fatalf("expected successful reply despite ordinary hook errors, got %+v", res)
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if len(probe.payloads) != 1 {
		t.Fatalf("expected provider to be called once, got %d", len(probe.payloads))
	}
}
