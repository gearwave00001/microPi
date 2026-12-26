package ollamacloudext

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// µPi: guards ollama-cloud native provider identity, baseline models, and OLLAMA_API_KEY / stored-credential auth resolution.
func TestNewModelsProviderBaselineAndAuth(t *testing.T) {
	p := NewModelsProvider(Options{})
	if p.ID != ProviderID || p.Name != ProviderName || p.BaseURL != DefaultBaseURL {
		t.Fatalf("provider metadata = (%q, %q, %q)", p.ID, p.Name, p.BaseURL)
	}
	models, err := p.GetModels()
	if err != nil {
		t.Fatalf("GetModels: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("expected non-empty baseline models")
	}
	var gemma *ai.Model
	for _, m := range models {
		if m.ID == "gemma4:31b" {
			gemma = m
			break
		}
	}
	if gemma == nil {
		t.Fatal("baseline missing gemma4:31b")
	}
	if gemma.ProviderMeta.API != ai.APIOpenAICompletions || gemma.ProviderMeta.BaseURL != DefaultBaseURL {
		t.Fatalf("gemma meta = %+v", gemma.ProviderMeta)
	}
	if !gemma.Capabilities.SupportsImages || !gemma.Capabilities.SupportsToolUse || gemma.Capabilities.MaxThinking != ai.ThinkingLevelHigh {
		t.Fatalf("gemma capabilities = %+v", gemma.Capabilities)
	}
	if gemma.ProviderMeta.Compat == nil || *gemma.ProviderMeta.Compat.SupportsStore || gemma.ProviderMeta.Compat.MaxTokensField != "max_tokens" {
		t.Fatalf("gemma compat = %+v", gemma.ProviderMeta.Compat)
	}

	// Auth resolution: env fallback and stored credential precedence.
	resEnv, err := p.Auth.APIKey.Resolve(context.Background(), ai.APIKeyAuthInput{
		Ctx: ai.AuthContext{Env: func(k string) (string, bool) {
			if k == APIKeyEnvVar {
				return "env-ollama-key", true
			}
			return "", false
		}},
	})
	if err != nil || resEnv == nil || resEnv.Auth.APIKey != "env-ollama-key" || resEnv.Source != APIKeyEnvVar {
		t.Fatalf("env auth = %+v, err=%v", resEnv, err)
	}
	resStored, err := p.Auth.APIKey.Resolve(context.Background(), ai.APIKeyAuthInput{
		Credential: &ai.Credential{Type: ai.CredentialAPIKey, Key: "stored-ollama-key"},
		Ctx:        ai.AuthContext{Env: func(string) (string, bool) { return "env-ollama-key", true }},
	})
	if err != nil || resStored == nil || resStored.Auth.APIKey != "stored-ollama-key" {
		t.Fatalf("stored auth = %+v, err=%v", resStored, err)
	}
}

// µPi: guards dynamic /api/tags + /api/show discovery, tool-capability filtering, vision/thinking/context-length mapping, and bearer auth propagation.
func TestFetchModelsDiscoversCapabilitiesAndFiltersTools(t *testing.T) {
	var authMu sync.Mutex
	var seenAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authMu.Lock()
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		authMu.Unlock()
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"name": "super-coder:latest"},
					{"name": "embed-only:latest"},
					{"name": "flaky-show:latest"},
				},
			})
		case "/api/show":
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Model {
			case "super-coder:latest":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"capabilities": []string{"completion", "tools", "thinking", "vision"},
					"model_info":   map[string]any{"super.context_length": 524288},
				})
			case "embed-only:latest":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"capabilities": []string{"embedding"},
					"model_info":   map[string]any{"embed.context_length": 8192},
				})
			case "flaky-show:latest":
				http.Error(w, "temporary error", http.StatusServiceUnavailable)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	baseURL := srv.URL + "/v1"
	p := NewModelsProvider(Options{
		BaseURL:    baseURL,
		HTTPClient: srv.Client(),
	})

	store := ai.NewInMemoryModelsStore()
	creds := ai.NewInMemoryCredentialStore()
	if _, err := creds.Modify(context.Background(), ProviderID, func(*ai.Credential) (*ai.Credential, error) {
		return &ai.Credential{Type: ai.CredentialAPIKey, Key: "secret-key"}, nil
	}); err != nil {
		t.Fatalf("Modify credential: %v", err)
	}
	models := ai.CreateModels(ai.CreateModelsOptions{
		Credentials: creds,
		ModelsStore: store,
	})
	models.SetProvider(p)

	allowNet := true
	force := true
	res := models.Refresh(context.Background(), ai.ModelsRefreshOptions{
		AllowNetwork: &allowNet,
		Force:        &force,
		Providers:    []string{ProviderID},
	})
	if len(res.Errors) > 0 {
		t.Fatalf("Refresh errors: %v", res.Errors)
	}

	listed, err := p.GetModels()
	if err != nil {
		t.Fatalf("GetModels: %v", err)
	}
	byID := make(map[string]*ai.Model, len(listed))
	for _, m := range listed {
		byID[m.ID] = m
	}

	if _, ok := byID["embed-only:latest"]; ok {
		t.Fatal("non-tool embedding model should have been filtered out")
	}
	sc := byID["super-coder:latest"]
	if sc == nil {
		t.Fatal("expected super-coder:latest in refreshed catalog")
	}
	if sc.Capabilities.ContextWindow != 524288 || !sc.Capabilities.SupportsImages || sc.Capabilities.MaxThinking != ai.ThinkingLevelHigh {
		t.Fatalf("super-coder capabilities = %+v", sc.Capabilities)
	}
	if !slices.Contains(sc.Input, "image") || sc.ProviderMeta.BaseURL != baseURL {
		t.Fatalf("super-coder input=%v baseURL=%q", sc.Input, sc.ProviderMeta.BaseURL)
	}
	flaky := byID["flaky-show:latest"]
	if flaky == nil || flaky.Capabilities.ContextWindow != defaultContextWindow {
		t.Fatalf("flaky-show fallback = %+v", flaky)
	}
	for _, h := range seenAuth {
		if h != "Bearer secret-key" {
			t.Fatalf("expected Bearer auth header on all requests, got %q", h)
		}
	}
}

// µPi: guards end-to-end extension loading and native provider registration via coding.CreateAgentSessionServices.
func TestExtensionRegistersNativeProviderWithSession(t *testing.T) {
	t.Setenv(APIKeyEnvVar, "test-ollama-cloud-key")
	dir := t.TempDir()
	services, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      dir,
		AgentDir: dir,
		ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
			ExtensionFactories:       []extension.InlineExtension{InlineExtension()},
			AdditionalExtensionPaths: []string{"builtin:" + ExtensionName},
		},
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionServices: %v", err)
	}
	defer services.Close()

	if services.Registry().GetRegisteredNativeProvider(ProviderID) == nil {
		t.Fatalf("expected %q native provider to be registered", ProviderID)
	}
	auth, err := services.Registry().GetProviderAuth(context.Background(), ProviderID)
	if err != nil {
		t.Fatalf("GetProviderAuth: %v", err)
	}
	if auth == nil || auth.Auth.APIKey != "test-ollama-cloud-key" {
		t.Fatalf("auth = %+v", auth)
	}
	model := services.Registry().Find(ProviderID, "gemma4:31b")
	if model == nil || !strings.HasPrefix(model.ProviderMeta.BaseURL, "https://ollama.com") {
		t.Fatalf("model = %+v", model)
	}
}

func TestFetchModelsPreservesBaselineAndStoredOnShowError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"name": "gemma4:31b"},
					{"name": "cached-coder:latest"},
				},
			})
		case "/api/show":
			http.Error(w, "temporary error", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	baseURL := srv.URL + "/v1"
	degradedBaseline := buildChatModel("gemma4:31b", baseURL, 4096, false, false)
	cached := buildChatModel("cached-coder:latest", "https://stale.example/v1", 524288, true, true)
	listed, err := fetchModels(ai.RefreshModelsContext{
		Signal:  context.Background(),
		BaseURL: baseURL,
		Stored:  &ai.ModelsStoreEntry{Models: []ai.AnyModel{degradedBaseline, cached}},
	}, baseURL, srv.Client())
	if err != nil {
		t.Fatalf("fetchModels: %v", err)
	}
	byID := make(map[string]*ai.Model, len(listed))
	for _, am := range listed {
		m := am.(*ai.Model)
		byID[m.ID] = m
	}
	if gemma := byID["gemma4:31b"]; gemma == nil || !gemma.ProviderMeta.Reasoning || !gemma.Capabilities.SupportsImages || gemma.Capabilities.ContextWindow != 262144 {
		t.Fatalf("baseline metadata degraded on /api/show error: %+v", gemma)
	}
	if cc := byID["cached-coder:latest"]; cc == nil || !cc.ProviderMeta.Reasoning || !cc.Capabilities.SupportsImages || cc.Capabilities.ContextWindow != 524288 || cc.ProviderMeta.BaseURL != baseURL {
		t.Fatalf("cached metadata degraded or kept stale BaseURL on /api/show error: %+v", cc)
	}

	gotCtx := extractContextLength(map[string]any{
		"z.context_length": float64(65536),
		"a.context_length": float64(262144),
		"context_length":   float64(131072),
	})
	if gotCtx != 131072 {
		t.Fatalf("extractContextLength = %d, want 131072 (exact context_length first)", gotCtx)
	}
	gotSorted := extractContextLength(map[string]any{
		"z.context_length": float64(65536),
		"a.context_length": float64(262144),
	})
	if gotSorted != 262144 {
		t.Fatalf("extractContextLength = %d, want 262144 (first sorted *.context_length)", gotSorted)
	}
}

func TestOllamaCloudDeepSeekV41SupportsMaxAndReasoningContent(t *testing.T) {
	m := buildChatModel("deepseek-v4.1-flash", DefaultBaseURL, 1048576, true, true)
	levels := ai.GetSupportedThinkingLevels(m)
	if !slices.Contains(levels, ai.ThinkingXHigh) || !slices.Contains(levels, ai.ThinkingMax) {
		t.Fatalf("expected xhigh and max in supported levels, got %v", levels)
	}
	if m.Capabilities.MaxThinking != ai.ThinkingLevelMax {
		t.Fatalf("MaxThinking = %q, want %q", m.Capabilities.MaxThinking, ai.ThinkingLevelMax)
	}
	if m.ProviderMeta.Compat == nil || m.ProviderMeta.Compat.RequiresReasoningContentOnAssistantMessages == nil || !*m.ProviderMeta.Compat.RequiresReasoningContentOnAssistantMessages {
		t.Fatalf("expected RequiresReasoningContentOnAssistantMessages=true for deepseek-v4.1-flash, got %+v", m.ProviderMeta.Compat)
	}
}
