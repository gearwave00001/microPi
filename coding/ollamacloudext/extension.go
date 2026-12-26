// Package ollamacloudext implements µPi's native built-in Ollama Cloud provider
// extension (builtin:ollama-cloud). It connects directly to Ollama's hosted
// OpenAI-compatible Chat Completions endpoint (https://ollama.com/v1) using
// OLLAMA_API_KEY or a stored credential, and dynamically discovers tool-capable
// cloud models via /api/tags and /api/show.
package ollamacloudext

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

const (
	// ExtensionName is the built-in extension identifier for Ollama Cloud.
	ExtensionName = "ollama-cloud"
	// ProviderID is the model registry provider identifier.
	ProviderID = "ollama-cloud"
	// ProviderName is the human-readable provider display name.
	ProviderName = "Ollama Cloud"
	// DefaultBaseURL is Ollama Cloud's hosted OpenAI-compatible base URL.
	DefaultBaseURL = "https://ollama.com/v1"
	// APIKeyEnvVar is the environment variable holding the Ollama Cloud API key.
	APIKeyEnvVar = "OLLAMA_API_KEY"

	defaultContextWindow   = 131072
	defaultMaxOutputTokens = 32768
	maxShowConcurrency     = 6
	maxResponseBodyBytes   = 4 << 20 // 4 MiB
	defaultHTTPTimeout     = 15 * time.Second
)

// Options configures NewModelsProvider (primarily for tests).
type Options struct {
	BaseURL    string
	HTTPClient *http.Client
}

// InlineExtension returns the built-in inline extension entry for micropiext.
func InlineExtension() extension.InlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Register,
		Replaceable: true,
		Builtin:     true,
	}
}

// Register registers the native ollama-cloud provider with the extension API.
func Register(pi extension.API) error {
	pi.RegisterNativeProvider(NewModelsProvider(Options{}))
	return nil
}

// NewModelsProvider constructs the native *ai.ModelsProvider for Ollama Cloud.
func NewModelsProvider(opts Options) *ai.ModelsProvider {
	baseURL := strings.TrimSpace(opts.BaseURL)
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	name := ProviderName
	return ai.CreateProvider(ai.CreateProviderOptions{
		ID:      ProviderID,
		Name:    &name,
		BaseURL: baseURL,
		Auth: ai.ProviderAuth{
			APIKey: ai.EnvAPIKeyAuth("Ollama Cloud API key", APIKeyEnvVar),
		},
		Models: defaultModels(baseURL),
		FetchModels: func(refresh ai.RefreshModelsContext) ([]ai.AnyModel, error) {
			return fetchModels(refresh, baseURL, client)
		},
		API: &ai.ProviderStreams{
			Stream:       ai.StreamOpenAICompletions,
			StreamSimple: ai.StreamSimpleOpenAICompletions,
		},
	})
}

type baselineSpec struct {
	id            string
	contextWindow int
	reasoning     bool
	vision        bool
}

// defaultBaselineModels provides immediate offline/startup availability for
// flagship Ollama Cloud coding & reasoning models before RefreshModels runs.
var defaultBaselineModels = []baselineSpec{
	{id: "gemma4:31b", contextWindow: 262144, reasoning: true, vision: true},
	{id: "gpt-oss:120b", contextWindow: 131072, reasoning: true, vision: false},
	{id: "gpt-oss:20b", contextWindow: 131072, reasoning: true, vision: false},
	{id: "glm-5.4", contextWindow: 1048576, reasoning: true, vision: true},
	{id: "glm-5.3", contextWindow: 262144, reasoning: true, vision: true},
	{id: "glm-5.3-flash", contextWindow: 262144, reasoning: true, vision: true},
	{id: "kimi-k3", contextWindow: 1048576, reasoning: true, vision: true},
	{id: "kimi-k3.1-pro", contextWindow: 1048576, reasoning: true, vision: true},
	{id: "kimi-k2.7-code", contextWindow: 262144, reasoning: true, vision: false},
	{id: "deepseek-v4.1-flash", contextWindow: 1048576, reasoning: true, vision: true},
	{id: "mistral-large-4", contextWindow: 1048576, reasoning: true, vision: true},
	{id: "minimax-m3", contextWindow: 262144, reasoning: true, vision: false},
	{id: "nemotron-3-ultra", contextWindow: 262144, reasoning: true, vision: false},
	{id: "nemotron-3-super", contextWindow: 262144, reasoning: true, vision: false},
}

func defaultModels(baseURL string) []ai.AnyModel {
	out := make([]ai.AnyModel, 0, len(defaultBaselineModels))
	for _, spec := range defaultBaselineModels {
		out = append(out, buildChatModel(spec.id, baseURL, spec.contextWindow, spec.reasoning, spec.vision))
	}
	return out
}

func buildChatModel(id, baseURL string, contextWindow int, reasoning, vision bool) *ai.Model {
	if contextWindow <= 0 {
		contextWindow = defaultContextWindow
	}
	maxOutput := min(defaultMaxOutputTokens, contextWindow/2)
	if maxOutput <= 0 {
		maxOutput = 4096
	}
	input := []ai.ModelInputModality{"text"}
	if vision {
		input = append(input, "image")
	}
	var maxThinking ai.ThinkingLevel
	var thinkingMap ai.ThinkingLevelMap
	if reasoning {
		maxThinking = ai.ThinkingLevelHigh
		if isDeepSeekV41ID(id) {
			maxThinking = ai.ThinkingLevelMax
			thinkingMap = deepSeekV41ThinkingMap()
		}
	}
	return &ai.Model{
		Type:             ai.ModelTypeChat,
		ID:               id,
		DisplayName:      id,
		ThinkingLevelMap: thinkingMap,
		Input:            input,
		Capabilities: ai.ModelCapabilities{
			MaxThinking:     maxThinking,
			SupportsImages:  vision,
			SupportsToolUse: true,
			ContextWindow:   contextWindow,
			MaxOutputTokens: maxOutput,
		},
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: ProviderID,
			API:        ai.APIOpenAICompletions,
			BaseURL:    baseURL,
			Compat:     ollamaCloudCompat(id, reasoning),
			Reasoning:  reasoning,
		},
	}
}

func isDeepSeekV4ID(id string) bool {
	lower := strings.ToLower(id)
	return strings.Contains(lower, "deepseek-v4") || strings.Contains(lower, "deepseek-v4p")
}

func isDeepSeekV41ID(id string) bool {
	lower := strings.ToLower(id)
	return strings.Contains(lower, "deepseek-v4.1") || strings.Contains(lower, "deepseek-v4p1")
}

func deepSeekV41ThinkingMap() ai.ThinkingLevelMap {
	off := "none"
	low := "low"
	med := "medium"
	high := "high"
	xhigh := "xhigh"
	maxLvl := "max"
	return ai.ThinkingLevelMap{
		ai.ThinkingOff:     &off,
		ai.ThinkingMinimal: nil,
		ai.ThinkingLow:     &low,
		ai.ThinkingMedium:  &med,
		ai.ThinkingHigh:    &high,
		ai.ThinkingXHigh:   &xhigh,
		ai.ThinkingMax:     &maxLvl,
	}
}

// ollamaCloudCompat returns the OpenAI Chat Completions compatibility flags
// matching Ollama Cloud's /v1/chat/completions surface (no store, no developer
// role, no strict structured-output schema, max_tokens, reasoning_effort for
// thinking models).
func ollamaCloudCompat(id string, reasoning bool) *ai.ModelCompat {
	compat := &ai.ModelCompat{
		SupportsStore:            new(false),
		SupportsDeveloperRole:    new(false),
		SupportsReasoningEffort:  new(reasoning),
		SupportsUsageInStreaming: new(true),
		SupportsFinishReason:     new(true),
		SupportsStrictMode:       new(false),
		MaxTokensField:           "max_tokens",
	}
	if reasoning && isDeepSeekV4ID(id) {
		compat.RequiresReasoningContentOnAssistantMessages = new(true)
	}
	return compat
}

func apiRootFromBaseURL(baseURL string) string {
	root := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	root = strings.TrimSuffix(root, "/v1")
	root = strings.TrimRight(root, "/")
	if root == "" {
		return "https://ollama.com"
	}
	return root
}

type tagsResponse struct {
	Models []struct {
		Name  string `json:"name"`
		Model string `json:"model"`
	} `json:"models"`
}

type showResponse struct {
	Capabilities []string       `json:"capabilities"`
	ModelInfo    map[string]any `json:"model_info"`
}

func fetchModels(refresh ai.RefreshModelsContext, defaultBaseURL string, client *http.Client) ([]ai.AnyModel, error) {
	ctx := refresh.Signal
	if ctx == nil {
		ctx = context.Background()
	}
	baseURL := strings.TrimSpace(refresh.BaseURL)
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	apiRoot := apiRootFromBaseURL(baseURL)
	apiKey := ""
	if refresh.Credential != nil {
		apiKey = strings.TrimSpace(refresh.Credential.Key)
	}

	names, err := fetchTagNames(ctx, client, apiRoot, apiKey)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, nil
	}

	fallbacks := make(map[string]*ai.Model, len(defaultBaselineModels))
	for _, spec := range defaultBaselineModels {
		fallbacks[spec.id] = buildChatModel(spec.id, baseURL, spec.contextWindow, spec.reasoning, spec.vision)
	}
	if refresh.Stored != nil {
		for _, anyModel := range refresh.Stored.Models {
			if m, ok := anyModel.(*ai.Model); ok && m != nil && m.ID != "" {
				if _, exists := fallbacks[m.ID]; exists {
					continue
				}
				cp := *m
				cp.Input = slices.Clone(m.Input)
				cp.ProviderMeta.BaseURL = baseURL
				fallbacks[m.ID] = &cp
			}
		}
	}

	type showResult struct {
		model *ai.Model
		keep  bool
	}
	results := make([]showResult, len(names))
	sem := make(chan struct{}, maxShowConcurrency)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(idx int, modelName string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			info, err := fetchShowInfo(ctx, client, apiRoot, apiKey, modelName)
			if err != nil {
				// Preserve cached/baseline capability metadata on transient per-model
				// /api/show errors so a single hiccup does not degrade capabilities.
				if fb, ok := fallbacks[modelName]; ok {
					cp := *fb
					cp.Input = slices.Clone(fb.Input)
					results[idx] = showResult{model: &cp, keep: true}
					return
				}
				results[idx] = showResult{
					model: buildChatModel(modelName, baseURL, defaultContextWindow, false, false),
					keep:  true,
				}
				return
			}
			if len(info.Capabilities) > 0 && !slices.Contains(info.Capabilities, "tools") {
				return
			}
			ctxLen := extractContextLength(info.ModelInfo)
			reasoning := slices.Contains(info.Capabilities, "thinking")
			vision := slices.Contains(info.Capabilities, "vision")
			results[idx] = showResult{
				model: buildChatModel(modelName, baseURL, ctxLen, reasoning, vision),
				keep:  true,
			}
		}(i, name)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	out := make([]ai.AnyModel, 0, len(results))
	for _, r := range results {
		if r.keep && r.model != nil {
			out = append(out, r.model)
		}
	}
	return out, nil
}

func fetchTagNames(ctx context.Context, client *http.Client, apiRoot, apiKey string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiRoot+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama cloud /api/tags: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return nil, err
	}
	var decoded tagsResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("ollama cloud /api/tags: %w", err)
	}
	seen := make(map[string]struct{}, len(decoded.Models))
	names := make([]string, 0, len(decoded.Models))
	for _, m := range decoded.Models {
		id := strings.TrimSpace(m.Name)
		if id == "" {
			id = strings.TrimSpace(m.Model)
		}
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		names = append(names, id)
	}
	return names, nil
}

func fetchShowInfo(ctx context.Context, client *http.Client, apiRoot, apiKey, modelName string) (showResponse, error) {
	payload, err := json.Marshal(struct {
		Model string `json:"model"`
	}{Model: modelName})
	if err != nil {
		return showResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiRoot+"/api/show", bytes.NewReader(payload))
	if err != nil {
		return showResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return showResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return showResponse{}, fmt.Errorf("ollama cloud /api/show %q: HTTP %d", modelName, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return showResponse{}, err
	}
	var decoded showResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return showResponse{}, err
	}
	return decoded, nil
}

func extractContextLength(modelInfo map[string]any) int {
	parsePositive := func(v any) (int, bool) {
		switch n := v.(type) {
		case float64:
			if n >= 1 && !math.IsInf(n, 0) && !math.IsNaN(n) && n <= float64(math.MaxInt32) {
				return int(n), true
			}
		case int:
			if n > 0 {
				return n, true
			}
		}
		return 0, false
	}
	if v, ok := modelInfo["context_length"]; ok {
		if n, valid := parsePositive(v); valid {
			return n
		}
	}
	keys := make([]string, 0, len(modelInfo))
	for k := range modelInfo {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !strings.HasSuffix(k, ".context_length") {
			continue
		}
		if n, valid := parsePositive(modelInfo[k]); valid {
			return n
		}
	}
	return defaultContextWindow
}
