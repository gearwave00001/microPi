package coding

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
)

func registerFallbackTestModels(t *testing.T, session *Session, provider ai.Provider, modelIDs ...string) {
	t.Helper()
	models := make([]ai.AnyModel, 0, len(modelIDs))
	for _, id := range modelIDs {
		models = append(models, &ai.Model{
			ID:           id,
			DisplayName:  id,
			Provider:     provider,
			Capabilities: ai.ModelCapabilities{ContextWindow: 128_000},
			ProviderMeta: ai.ProviderMetadata{ProviderID: "faux"},
		})
	}
	if err := session.services.ModelRuntime().RegisterProvider("faux", ProviderConfigInput{
		API:     ai.API("openai-completions"),
		BaseURL: "https://faux.local",
		APIKey:  "test-key",
		Models:  models,
	}); err != nil {
		t.Fatalf("RegisterProvider failed: %v", err)
	}
	session.Agent().SetStreamFunction(func(ctx context.Context, model *ai.Model, transcript ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		return provider.Stream(ctx, transcript, options)
	})
}

func TestModelFallback_PrimaryExhaustsRetriesAndFallsBack(t *testing.T) {
	harness := newRecoveryHarness(t, harnessOptions{
		settings:     `{"retry":{"enabled":true,"maxRetries":1,"baseDelayMs":1},"modelFallbacks":["faux/faux-2"]}`,
		compatStream: true,
	},
		fauxError("429 Too Many Requests"),
		fauxError("429 Too Many Requests"),
		fauxReply("recovered on fallback model", ai.StopReasonStop, 0),
	)
	registerFallbackTestModels(t, harness.session, harness.provider, "faux-1", "faux-2")

	// Start on faux/faux-1 so providerID is "faux".
	primary := harness.session.services.ModelRuntime().GetModel("faux", "faux-1")
	if primary == nil {
		t.Fatal("expected faux/faux-1 in model runtime")
	}
	if err := harness.session.SetModel(primary); err != nil {
		t.Fatalf("SetModel(primary) failed: %v", err)
	}

	msgs, err := harness.session.Send(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if got := harness.provider.callCount(); got != 3 {
		t.Fatalf("provider calls = %d, want 3 (initial + 1 retry + 1 fallback)", got)
	}
	if got := harness.session.Model().ID; got != "faux-2" {
		t.Fatalf("active model = %q, want faux-2", got)
	}
	if def := harness.session.SettingsManager().GetDefaultModel(); def == "faux-2" {
		t.Fatalf("fallback must not overwrite global default model, got %q", def)
	}

	starts, ends := collectRetryEvents(harness.settle(t))
	if len(starts) != 2 {
		t.Fatalf("auto_retry_start count = %d, want 2 (%#v)", len(starts), starts)
	}
	if !strings.Contains(starts[1].ErrorMessage, "falling back to faux/faux-2") {
		t.Fatalf("fallback notice = %q, want mention of faux/faux-2", starts[1].ErrorMessage)
	}
	if len(ends) != 1 || !ends[0].Success {
		t.Fatalf("auto_retry_end = %#v, want 1 success event", ends)
	}
	last := lastAssistantMessage(msgs)
	if last == nil || len(last.Content) == 0 {
		t.Fatalf("expected non-empty final assistant reply, got %#v", last)
	}
	harness.session.fallbackMu.Lock()
	triedCount := len(harness.session.fallbackTried)
	harness.session.fallbackMu.Unlock()
	if triedCount != 0 {
		t.Fatalf("fallbackTried should be reset after clean success, got %d entries", triedCount)
	}
}

func TestModelFallback_ChainsThroughMultipleFallbacksAndSkipsUnknown(t *testing.T) {
	harness := newRecoveryHarness(t, harnessOptions{
		settings:     `{"retry":{"enabled":false,"maxRetries":0,"baseDelayMs":1},"modelFallbacks":["missing/nope","faux/faux-2","faux/faux-3"]}`,
		compatStream: true,
	},
		fauxError("503 Service Unavailable"),
		fauxError("503 Service Unavailable"),
		fauxReply("recovered on third model", ai.StopReasonStop, 0),
	)
	registerFallbackTestModels(t, harness.session, harness.provider, "faux-1", "faux-2", "faux-3")
	primary := harness.session.services.ModelRuntime().GetModel("faux", "faux-1")
	if err := harness.session.SetModel(primary); err != nil {
		t.Fatalf("SetModel(primary) failed: %v", err)
	}

	if _, err := harness.session.Send(context.Background(), "hello"); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if got := harness.provider.callCount(); got != 3 {
		t.Fatalf("provider calls = %d, want 3 (faux-1 -> faux-2 -> faux-3)", got)
	}
	if got := harness.session.Model().ID; got != "faux-3" {
		t.Fatalf("active model = %q, want faux-3", got)
	}
	starts, ends := collectRetryEvents(harness.settle(t))
	if len(starts) != 2 {
		t.Fatalf("auto_retry_start count = %d, want 2 (%#v)", len(starts), starts)
	}
	if !strings.Contains(starts[0].ErrorMessage, "faux/faux-2") || !strings.Contains(starts[1].ErrorMessage, "faux/faux-3") {
		t.Fatalf("unexpected fallback notices: %#v", starts)
	}
	if len(ends) != 1 || !ends[0].Success {
		t.Fatalf("auto_retry_end = %#v, want 1 success event", ends)
	}
}

func TestModelFallback_DoesNotTriggerOnNonRetryableError(t *testing.T) {
	harness := newRecoveryHarness(t, harnessOptions{
		settings:     `{"retry":{"enabled":true,"maxRetries":1,"baseDelayMs":1},"modelFallbacks":["faux/faux-2"]}`,
		compatStream: true,
	},
		fauxError("invalid_request_error: malformed tool schema"),
		fauxReply("should never be called", ai.StopReasonStop, time.Millisecond),
	)
	registerFallbackTestModels(t, harness.session, harness.provider, "faux-1", "faux-2")
	primary := harness.session.services.ModelRuntime().GetModel("faux", "faux-1")
	if err := harness.session.SetModel(primary); err != nil {
		t.Fatalf("SetModel(primary) failed: %v", err)
	}

	if _, err := harness.session.Send(context.Background(), "hello"); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	if got := harness.provider.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (non-retryable error must not fall back)", got)
	}
	if got := harness.session.Model().ID; got != "faux-1" {
		t.Fatalf("active model = %q, want faux-1", got)
	}
}

func TestModelRole_VisionRoutesImageTurnsAndSidecall(t *testing.T) {
	harness := newRecoveryHarness(t, harnessOptions{
		settings: `{"modelRoles":{"vision":"faux/faux-vision"}}`,
	},
		fauxReply("text turn reply", ai.StopReasonStop, 0),
		fauxReply("vision turn reply", ai.StopReasonStop, 0),
		fauxReply("sidecall vision reply", ai.StopReasonStop, 0),
	)
	models := []ai.AnyModel{
		&ai.Model{
			ID:           "faux-text",
			DisplayName:  "faux-text",
			Provider:     harness.provider,
			Input:        []string{"text"},
			Capabilities: ai.ModelCapabilities{ContextWindow: 128_000, SupportsImages: false},
			ProviderMeta: ai.ProviderMetadata{ProviderID: "faux"},
		},
		&ai.Model{
			ID:           "faux-vision",
			DisplayName:  "faux-vision",
			Provider:     harness.provider,
			Input:        []string{"text", "image"},
			Capabilities: ai.ModelCapabilities{ContextWindow: 128_000, SupportsImages: true},
			ProviderMeta: ai.ProviderMetadata{ProviderID: "faux"},
		},
	}
	if err := harness.session.services.ModelRuntime().RegisterProvider("faux", ProviderConfigInput{
		API:     ai.API("openai-completions"),
		BaseURL: "https://faux.local",
		APIKey:  "test-key",
		Models:  models,
	}); err != nil {
		t.Fatalf("RegisterProvider failed: %v", err)
	}
	var seenModels []string
	// Wrap the session's visionRoleStreamFn over our recording mock provider.
	harness.session.Agent().SetStreamFunction(visionRoleStreamFn(func(ctx context.Context, model *ai.Model, transcript ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		seenModels = append(seenModels, model.ID)
		return harness.provider.Stream(ctx, transcript, options)
	}, func() *Session { return harness.session }))

	textModel := harness.session.services.ModelRuntime().GetModel("faux", "faux-text")
	if err := harness.session.SetModel(textModel); err != nil {
		t.Fatalf("SetModel(faux-text) failed: %v", err)
	}

	// 1. Pure text turn stays on faux-text.
	if _, err := harness.session.Send(context.Background(), "plain text question"); err != nil {
		t.Fatalf("text Send failed: %v", err)
	}
	// 2. Image-bearing turn automatically routes to faux-vision.
	img := sessionImageFixture(t)
	if _, err := harness.session.SendContent(context.Background(), BuildUserContent("describe this", []ai.ImageContent{img})); err != nil {
		t.Fatalf("image SendContent failed: %v", err)
	}
	// 3. inspectImageSidecall routes to faux-vision even while active model is text-only faux-text.
	out, err := harness.session.inspectImageSidecall(context.Background(), "", img, "what is shown?")
	if err != nil {
		t.Fatalf("inspectImageSidecall failed: %v", err)
	}
	if !strings.Contains(out, "sidecall vision reply") {
		t.Fatalf("unexpected sidecall output: %q", out)
	}
	want := []string{"faux-text", "faux-vision", "faux-vision"}
	if len(seenModels) != len(want) || seenModels[0] != want[0] || seenModels[1] != want[1] || seenModels[2] != want[2] {
		t.Fatalf("routed models = %v, want %v", seenModels, want)
	}
}

func TestModelRole_CompactionUsesDedicatedModel(t *testing.T) {
	harness := newRecoveryHarness(t, harnessOptions{
		settings: `{"modelRoles":{"compaction":"faux/faux-compact"}}`,
	},
		fauxReply("turn 1 reply", ai.StopReasonStop, 0),
		fauxReply("compacted summary", ai.StopReasonStop, 0),
	)
	registerFallbackTestModels(t, harness.session, harness.provider, "faux-main", "faux-compact")
	var seenModels []string
	harness.session.Agent().SetStreamFunction(func(ctx context.Context, model *ai.Model, transcript ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		seenModels = append(seenModels, model.ID)
		return harness.provider.Stream(ctx, transcript, options)
	})
	mainModel := harness.session.services.ModelRuntime().GetModel("faux", "faux-main")
	if err := harness.session.SetModel(mainModel); err != nil {
		t.Fatalf("SetModel(faux-main) failed: %v", err)
	}
	if _, err := harness.session.Send(context.Background(), "hello"); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	// Resolve compaction role model directly via resolveRoleModel to confirm routing target.
	cm := harness.session.resolveRoleModel(context.Background(), "compaction")
	if cm == nil || cm.ID != "faux-compact" {
		t.Fatalf("resolveRoleModel(compaction) = %v, want faux-compact", cm)
	}
	if len(seenModels) != 1 || seenModels[0] != "faux-main" {
		t.Fatalf("normal turn used %v, want [faux-main]", seenModels)
	}
}

func TestModelRole_VisionClearsPrimaryAPIKeyAcrossProviders(t *testing.T) {
	harness := newRecoveryHarness(t, harnessOptions{
		settings: `{"modelRoles":{"vision":"visionprov/vis-1"},"modelThinkingLevels":{"visionprov/vis-1":"low"}}`,
	},
		fauxReply("vision ok", ai.StopReasonStop, 0),
	)
	if err := harness.session.services.ModelRuntime().RegisterProvider("primaryprov", ProviderConfigInput{
		API:     ai.API("openai-completions"),
		BaseURL: "https://primary.local",
		APIKey:  "primary-secret-key",
		Models: []ai.AnyModel{&ai.Model{
			ID:           "text-1",
			DisplayName:  "text-1",
			Provider:     harness.provider,
			Input:        []string{"text"},
			Capabilities: ai.ModelCapabilities{ContextWindow: 128_000, MaxThinking: "high"},
			ProviderMeta: ai.ProviderMetadata{ProviderID: "primaryprov", Reasoning: true},
		}},
	}); err != nil {
		t.Fatalf("RegisterProvider primaryprov: %v", err)
	}
	if err := harness.session.services.ModelRuntime().RegisterProvider("visionprov", ProviderConfigInput{
		API:     ai.API("openai-completions"),
		BaseURL: "https://vision.local",
		APIKey:  "vision-secret-key",
		Models: []ai.AnyModel{&ai.Model{
			ID:           "vis-1",
			DisplayName:  "vis-1",
			Provider:     harness.provider,
			Input:        []string{"text", "image"},
			Capabilities: ai.ModelCapabilities{ContextWindow: 128_000, SupportsImages: true, MaxThinking: "high"},
			ProviderMeta: ai.ProviderMetadata{ProviderID: "visionprov", Reasoning: true},
		}},
	}); err != nil {
		t.Fatalf("RegisterProvider visionprov: %v", err)
	}

	var gotModelID, gotAPIKey string
	var gotThinking ai.ThinkingLevel
	harness.session.Agent().SetStreamFunction(visionRoleStreamFn(func(ctx context.Context, model *ai.Model, transcript ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		gotModelID = model.ID
		gotAPIKey = options.APIKey
		gotThinking = options.Thinking
		return harness.provider.Stream(ctx, transcript, options)
	}, func() *Session { return harness.session }))

	primary := harness.session.services.ModelRuntime().GetModel("primaryprov", "text-1")
	if err := harness.session.SetModel(primary); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if _, err := harness.session.SendContent(context.Background(), BuildUserContent("look", []ai.ImageContent{sessionImageFixture(t)})); err != nil {
		t.Fatalf("SendContent: %v", err)
	}
	if gotModelID != "vis-1" {
		t.Fatalf("routed model = %q, want vis-1", gotModelID)
	}
	if gotAPIKey != "" {
		t.Fatalf("cross-provider vision call leaked primary APIKey %q", gotAPIKey)
	}
	if gotThinking != "low" {
		t.Fatalf("vision thinking = %q, want low from modelThinkingLevels", gotThinking)
	}
}

func TestModelFallback_AllFailEmitsBalancedEndAndNoNilMapPanic(t *testing.T) {
	harness := newRecoveryHarness(t, harnessOptions{
		settings:     `{"retry":{"enabled":true,"maxRetries":2,"baseDelayMs":1},"modelFallbacks":["faux/faux-2"]}`,
		compatStream: true,
	},
		fauxError("429 Too Many Requests"),
		fauxError("429 Too Many Requests"),
		fauxError("429 Too Many Requests"),
		fauxError("503 Service Unavailable"),
		fauxError("503 Service Unavailable"),
		fauxError("503 Service Unavailable"),
	)
	registerFallbackTestModels(t, harness.session, harness.provider, "faux-1", "faux-2")
	primary := harness.session.services.ModelRuntime().GetModel("faux", "faux-1")
	if err := harness.session.SetModel(primary); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	if _, err := harness.session.Send(context.Background(), "hello"); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	// Primary: 1 initial + 2 retries = 3; Fallback faux-2: 1 initial + 2 retries = 3 -> total 6.
	if got := harness.provider.callCount(); got != 6 {
		t.Fatalf("provider calls = %d, want 6 (fresh retry budget on fallback)", got)
	}
	_, ends := collectRetryEvents(harness.settle(t))
	if len(ends) != 1 || ends[0].Success {
		t.Fatalf("expected 1 failed AutoRetryEndEvent, got %#v", ends)
	}
	// Calling resetFallbackTried must keep map non-nil safe on repeated resets.
	harness.session.resetFallbackTried()
	harness.session.resetFallbackTried()
}

func TestReplaceRunnerPreservesHostSessionForWorkflows(t *testing.T) {
	harness := newRecoveryHarness(t, harnessOptions{})
	var gotSess *Session
	reloaded := inproc.NewRunner([]extension.Extension{{
		Name: "wf-probe",
		Commands: map[string]extension.RegisteredCommand{
			"probe-wf": {
				Name: "probe-wf",
				Handler: func(ctx context.Context, _ string) error {
					gotSess = SessionFromContext(ctx)
					return nil
				},
			},
		},
	}}, harness.session.CWD())
	harness.session.ReplaceRunner(reloaded)
	if !reloaded.ExecuteCommand(context.Background(), "probe-wf", "") {
		t.Fatal("expected probe-wf command to execute")
	}
	if gotSess != harness.session {
		t.Fatalf("SessionFromContext after ReplaceRunner = %v, want %v", gotSess, harness.session)
	}
}
