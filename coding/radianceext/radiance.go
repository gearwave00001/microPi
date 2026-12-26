// Package radianceext provides microPi's built-in Radiance local inference provider (`builtin:radiance`).
//
// µPi: unlike llama.cpp's router-mode extension, Radiance (and standard OpenAI-compatible single-model
// servers such as vLLM/SGLang/llama-server) exposes models via standard OpenAI GET /v1/models and
// POST /v1/chat/completions without router load/unload endpoints.
package radianceext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

const (
	// ExtensionName is the built-in extension identifier (`builtin:radiance`).
	ExtensionName = "radiance"
	// ProviderID is the model registry provider identifier (`/login radiance`).
	ProviderID = "radiance"
	// DefaultServerURL is the default Radiance server root URL.
	DefaultServerURL = "http://127.0.0.1:8000"

	envBaseURL      = "RADIANCE_BASE_URL"
	envAPIKey       = "RADIANCE_API_KEY"
	envAutoDiscover = "RADIANCE_AUTODISCOVER"

	defaultContextWindow = 131072
	defaultMaxOutput     = 32768
	maxCatalogBodyBytes  = 4 * 1024 * 1024
	autoDiscoverTimeout  = 400 * time.Millisecond
	autoDiscoverRetryTTL = 30 * time.Second
)

// InlineExtension returns the named inline extension descriptor for micropiext.
func InlineExtension() extension.InlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Factory(),
		Replaceable: true,
		Builtin:     true,
	}
}

// Factory returns the extension factory that registers the native `radiance` provider.
func Factory() extension.ExtensionFactory {
	return func(pi extension.API) error {
		ctrl := NewController()
		pi.RegisterNativeProvider(ctrl.ModelsProvider())
		return nil
	}
}

// NormalizeServerURL validates and normalizes a Radiance server URL, stripping any trailing slash or `/v1`.
func NormalizeServerURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("Radiance server URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid Radiance server URL %q: %w", trimmed, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("Radiance server URL must use http or https (got %q)", trimmed)
	}
	if u.Host == "" {
		return "", fmt.Errorf("Radiance server URL must include a host (got %q)", trimmed)
	}
	u.RawQuery = ""
	u.Fragment = ""
	path := strings.TrimRight(u.Path, "/")
	if strings.EqualFold(path, "/v1") {
		path = ""
	} else if len(path) > 3 && strings.EqualFold(path[len(path)-3:], "/v1") {
		path = path[:len(path)-3]
	}
	u.Path = path
	return strings.TrimRight(u.String(), "/"), nil
}

// InferenceURL returns the OpenAI-compatible `/v1` base URL for a normalized Radiance server URL.
func InferenceURL(serverURL string) (string, error) {
	norm, err := NormalizeServerURL(serverURL)
	if err != nil {
		return "", err
	}
	return norm + "/v1", nil
}

// Controller manages discovered models and auth for the `radiance` provider.
const modelRefreshTTL = 30 * time.Second

type Controller struct {
	mu               sync.RWMutex
	models           []*ai.Model
	serverURL        string
	apiKey           string
	lastFetch        time.Time
	lastProbe        time.Time
	allowLive        bool
	disableBgRefresh bool
	inFlight         bool
	offlinePublish   int
	autoDiscovered   bool
	autoServerRoot   string
	loggedOut        bool
	probeURL         string
	generation       uint64
	client           *http.Client
}

// NewController constructs a Radiance provider controller.
func NewController() *Controller {
	return &Controller{
		probeURL: DefaultServerURL,
		client:   &http.Client{Timeout: 15 * time.Second},
	}
}

// DisableBackgroundRefresh prevents GetModels/GetAllModels from spawning
// background auto-discovery or live SWR refresh probes. It returns c for chaining.
func (c *Controller) DisableBackgroundRefresh() *Controller {
	c.mu.Lock()
	c.disableBgRefresh = true
	c.allowLive = false
	c.mu.Unlock()
	return c
}

func offlineEnvEnabled() bool {
	for _, name := range []string{"PI_OFFLINE", "PIG_OFFLINE"} {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
		case "1", "true", "yes":
			return true
		}
	}
	return false
}

func autoDiscoverEnabled() bool {
	if offlineEnvEnabled() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(envAutoDiscover))) {
	case "0", "false", "off", "no":
		return false
	}
	agentDir, err := codingagent.ResolveAgentDir()
	if err != nil || agentDir == "" {
		agentDir = codingagent.DefaultAgentDir()
	}
	if raw, err := os.ReadFile(filepath.Join(agentDir, "settings.json")); err == nil {
		var cfg struct {
			Radiance struct {
				AutoDiscover *bool `json:"autoDiscover"`
			} `json:"radiance"`
		}
		if json.Unmarshal(raw, &cfg) == nil && cfg.Radiance.AutoDiscover != nil && !*cfg.Radiance.AutoDiscover {
			return false
		}
	}
	return true
}

type storedModel struct {
	ID             string   `json:"id"`
	Name           string   `json:"name,omitempty"`
	BaseURL        string   `json:"baseUrl"`
	ContextWindow  int      `json:"contextWindow"`
	MaxTokens      int      `json:"maxTokens"`
	Input          []string `json:"input,omitempty"`
	ThinkingLevels []string `json:"thinkingLevels,omitempty"`
	Reasoning      *bool    `json:"reasoning,omitempty"`
}

func imageInputLimits(supportsImages bool) *ai.ModelInputLimits {
	if !supportsImages {
		return nil
	}
	return &ai.ModelInputLimits{
		Images: &ai.ModelImageInputLimits{
			Resize: &ai.ModelImageResizeOptions{
				MaxWidth:    2000,
				MaxHeight:   2000,
				MaxBytes:    4718592,
				JPEGQuality: 80,
			},
		},
	}
}

func (s storedModel) toAIModel() *ai.Model {
	name := s.Name
	if name == "" {
		name = s.ID
	}
	ctxWin := s.ContextWindow
	if ctxWin <= 0 {
		ctxWin = defaultContextWindow
	}
	maxOut := s.MaxTokens
	if maxOut <= 0 {
		maxOut = defaultMaxOutput
	}
	if maxOut > ctxWin {
		maxOut = ctxWin
	}
	input := s.Input
	if len(input) == 0 {
		input = []string{"text", "image"}
	}
	supportsImages := slices.Contains(input, "image")
	var thinkingMap map[ai.ModelThinkingLevel]*string
	if len(s.ThinkingLevels) > 0 {
		allowed := make(map[ai.ModelThinkingLevel]string, len(s.ThinkingLevels))
		for _, raw := range s.ThinkingLevels {
			wire := strings.ToLower(strings.TrimSpace(raw))
			switch wire {
			case "none", "off":
				if _, exists := allowed[ai.ThinkingOff]; !exists {
					allowed[ai.ThinkingOff] = wire
				}
			case "minimal":
				allowed[ai.ThinkingMinimal] = wire
			case "low":
				allowed[ai.ThinkingLow] = wire
			case "medium":
				allowed[ai.ThinkingMedium] = wire
			case "high":
				allowed[ai.ThinkingHigh] = wire
			case "xhigh":
				allowed[ai.ThinkingXHigh] = wire
			case "max":
				allowed[ai.ThinkingMax] = wire
			}
		}
		if len(allowed) > 0 {
			thinkingMap = make(map[ai.ModelThinkingLevel]*string, 7)
			for _, lvl := range []ai.ModelThinkingLevel{
				ai.ThinkingOff, ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium,
				ai.ThinkingHigh, ai.ThinkingXHigh, ai.ThinkingMax,
			} {
				if wire, ok := allowed[lvl]; ok {
					v := wire
					thinkingMap[lvl] = &v
				} else {
					thinkingMap[lvl] = nil
				}
			}
		}
	}
	reasoning := false
	maxThinking := ai.ThinkingLevel("")
	if len(thinkingMap) > 0 {
		highest := ai.ModelThinkingLevel("")
		for _, lvl := range []ai.ModelThinkingLevel{
			ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium,
			ai.ThinkingHigh, ai.ThinkingXHigh, ai.ThinkingMax,
		} {
			if thinkingMap[lvl] != nil {
				highest = lvl
			}
		}
		if highest != "" {
			reasoning = true
			maxThinking = ai.ThinkingLevel(highest)
		}
	} else if s.Reasoning != nil {
		if *s.Reasoning {
			reasoning = true
			maxThinking = ai.ThinkingLevelHigh
		}
	} else if s.ThinkingLevels == nil {
		reasoning = true
		maxThinking = ai.ThinkingLevelHigh
	}
	if reasoning && len(thinkingMap) == 0 && isDeepSeekV41ID(s.ID) {
		thinkingMap = deepSeekV41ThinkingMap()
		maxThinking = ai.ThinkingLevelMax
	}
	compat := &ai.ModelCompat{
		SupportsDeveloperRole:    new(false),
		SupportsReasoningEffort:  new(reasoning),
		SupportsUsageInStreaming: new(true),
		MaxTokensField:           "max_tokens",
	}
	if reasoning && isDeepSeekV4ID(s.ID) {
		compat.RequiresReasoningContentOnAssistantMessages = new(true)
	}
	return &ai.Model{
		ID:               s.ID,
		DisplayName:      name,
		ThinkingLevelMap: thinkingMap,
		InputLimits:      imageInputLimits(supportsImages),
		Capabilities: ai.ModelCapabilities{
			MaxThinking:     maxThinking,
			SupportsImages:  supportsImages,
			SupportsToolUse: true,
			ContextWindow:   ctxWin,
			MaxOutputTokens: maxOut,
		},
		Input: slices.Clone(input),
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: ProviderID,
			API:        ai.APIOpenAICompletions,
			BaseURL:    s.BaseURL,
			Compat:     compat,
			Reasoning:  reasoning,
		},
	}
}

// ModelsProvider returns the *ai.ModelsProvider registered with PiG's model runtime.
func (c *Controller) ModelsProvider() *ai.ModelsProvider {
	defaultBase, _ := InferenceURL(DefaultServerURL)
	return &ai.ModelsProvider{
		ID:      ProviderID,
		Name:    "Radiance",
		BaseURL: defaultBase,
		Auth: ai.ProviderAuth{APIKey: &ai.APIKeyAuth{
			Name:    "Radiance server",
			Login:   c.login,
			Check:   c.check,
			Resolve: c.resolve,
		}},
		GetModels:     c.getModels,
		GetAllModels:  c.getAllModels,
		RefreshModels: c.refreshModels,
		Stream:        ai.StreamOpenAICompletions,
		StreamSimple:  ai.StreamSimpleOpenAICompletions,
	}
}

func (c *Controller) publishOfflineSafe(allowNetwork bool, publish func(ai.ModelsPublication) (bool, error), pub ai.ModelsPublication) (bool, error) {
	if allowNetwork {
		return publish(pub)
	}
	c.mu.Lock()
	c.offlinePublish++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.offlinePublish--
		c.mu.Unlock()
	}()
	return publish(pub)
}

// probeCooldownActive reports whether a negative probe cooldown window is active
// without underflowing or overflowing uint64 timestamps.
func probeCooldownActive(nowMs, lastFailMs, cooldownMs uint64) bool {
	if lastFailMs == 0 || nowMs < lastFailMs {
		return false
	}
	return nowMs-lastFailMs < cooldownMs
}

func cooldownActive(last time.Time, ttl time.Duration) bool {
	if last.IsZero() || ttl <= 0 {
		return false
	}
	now := time.Now().UnixMilli()
	prev := last.UnixMilli()
	if now <= 0 || prev <= 0 {
		return false
	}
	return probeCooldownActive(uint64(now), uint64(prev), uint64(ttl.Milliseconds()))
}

func (c *Controller) maybeRefreshLive() {
	c.mu.Lock()
	if c.disableBgRefresh || c.inFlight || c.offlinePublish > 0 {
		c.mu.Unlock()
		return
	}
	if c.allowLive && c.serverURL != "" && !offlineEnvEnabled() {
		if !c.lastFetch.IsZero() && time.Since(c.lastFetch) < modelRefreshTTL {
			c.mu.Unlock()
			return
		}
		c.inFlight = true
		infURL := c.serverURL
		apiKey := c.apiKey
		gen := c.generation
		c.mu.Unlock()
		go c.runLiveRefresh(infURL, apiKey, gen)
		return
	}
	if c.serverURL == "" && !c.loggedOut && autoDiscoverEnabled() && strings.TrimSpace(os.Getenv(envBaseURL)) == "" {
		probeRoot := strings.TrimSpace(c.probeURL)
		if probeRoot == "" {
			probeRoot = DefaultServerURL
		}
		if cooldownActive(c.lastProbe, autoDiscoverRetryTTL) {
			c.mu.Unlock()
			return
		}
		c.inFlight = true
		c.lastProbe = time.Now()
		gen := c.generation
		c.mu.Unlock()
		go c.runAutoDiscover(probeRoot, gen)
		return
	}
	c.mu.Unlock()
}

func (c *Controller) runAutoDiscover(probeRoot string, gen uint64) {
	infURL, err := InferenceURL(probeRoot)
	if err != nil {
		c.mu.Lock()
		if c.generation == gen {
			c.inFlight = false
		}
		c.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), autoDiscoverTimeout)
	defer cancel()
	discovered, err := c.fetchModels(ctx, infURL, "")
	var aiModels []*ai.Model
	if err == nil && len(discovered) > 0 {
		aiModels = make([]*ai.Model, 0, len(discovered))
		for _, sm := range discovered {
			aiModels = append(aiModels, sm.toAIModel())
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation != gen {
		return
	}
	c.inFlight = false
	if c.loggedOut || c.serverURL != "" {
		return
	}
	if len(aiModels) > 0 {
		c.models = aiModels
		c.serverURL = infURL
		c.autoServerRoot = probeRoot
		c.apiKey = ""
		c.autoDiscovered = true
		c.allowLive = true
		c.lastFetch = time.Now()
	}
}

func (c *Controller) autoDiscoveredServer() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.autoDiscovered && c.autoServerRoot != "" {
		return c.autoServerRoot
	}
	return ""
}

func (c *Controller) runLiveRefresh(infURL, apiKey string, gen uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	discovered, err := c.fetchModels(ctx, infURL, apiKey)
	var aiModels []*ai.Model
	if err == nil {
		aiModels = make([]*ai.Model, 0, len(discovered))
		for _, sm := range discovered {
			aiModels = append(aiModels, sm.toAIModel())
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation != gen {
		return
	}
	c.inFlight = false
	if !c.allowLive {
		return
	}
	c.lastFetch = time.Now()
	if err == nil {
		c.models = aiModels
	}
}

func (c *Controller) getModels() ([]*ai.Model, error) {
	c.maybeRefreshLive()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.models), nil
}

func (c *Controller) getAllModels() ([]ai.AnyModel, error) {
	c.maybeRefreshLive()
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]ai.AnyModel, len(c.models))
	for i, m := range c.models {
		out[i] = m
	}
	return out, nil
}

func lookupEnv(env func(string) (string, bool), name string) string {
	if env != nil {
		if v, ok := env(name); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return strings.TrimSpace(os.Getenv(name))
}

func resolveServerURL(env func(string) (string, bool), cred *ai.Credential) (string, string, error) {
	if cred != nil {
		if raw := strings.TrimSpace(cred.Env[envBaseURL]); raw != "" {
			norm, err := NormalizeServerURL(raw)
			return norm, "stored credential", err
		}
	}
	if raw := lookupEnv(env, envBaseURL); raw != "" {
		norm, err := NormalizeServerURL(raw)
		return norm, envBaseURL, err
	}
	return "", "", nil
}

func resolveAPIKey(env func(string) (string, bool), cred *ai.Credential) string {
	if cred != nil && strings.TrimSpace(cred.Key) != "" {
		return strings.TrimSpace(cred.Key)
	}
	if v := lookupEnv(env, envAPIKey); v != "" {
		return v
	}
	return "local"
}

func (c *Controller) login(ctx context.Context, interaction ai.AuthInteraction) (ai.Credential, error) {
	if interaction.Prompt == nil {
		return ai.Credential{}, errors.New("login needs an interactive prompt")
	}
	placeholder := DefaultServerURL
	if envURL := strings.TrimSpace(os.Getenv(envBaseURL)); envURL != "" {
		placeholder = envURL
	}
	enteredURL, err := interaction.Prompt(ctx, ai.AuthTextPrompt{
		Message:     "Radiance server URL",
		Placeholder: placeholder,
	})
	if err != nil {
		return ai.Credential{}, err
	}
	candidate := strings.TrimSpace(enteredURL)
	if candidate == "" {
		candidate = placeholder
	}
	serverURL, err := NormalizeServerURL(candidate)
	if err != nil {
		return ai.Credential{}, err
	}
	enteredKey, err := interaction.Prompt(ctx, ai.AuthSecretPrompt{
		Message: "API key (optional)",
	})
	if err != nil {
		return ai.Credential{}, err
	}
	apiKey := strings.TrimSpace(enteredKey)
	infURL, err := InferenceURL(serverURL)
	if err != nil {
		return ai.Credential{}, err
	}
	if _, err := c.fetchModels(ctx, infURL, apiKey); err != nil {
		return ai.Credential{}, err
	}
	return ai.Credential{
		Type: ai.CredentialAPIKey,
		Key:  apiKey,
		Env:  map[string]string{envBaseURL: serverURL},
	}, nil
}

func (c *Controller) check(_ context.Context, input ai.APIKeyAuthInput) (*ai.AuthCheck, error) {
	serverURL, source, err := resolveServerURL(input.Ctx.Env, input.Credential)
	if err != nil {
		return nil, err
	}
	if serverURL == "" {
		if auto := c.autoDiscoveredServer(); auto != "" {
			return &ai.AuthCheck{Type: ai.CredentialAPIKey, Source: "auto-discovered"}, nil
		}
		return nil, nil
	}
	return &ai.AuthCheck{Type: ai.CredentialAPIKey, Source: source}, nil
}

func (c *Controller) resolve(_ context.Context, input ai.APIKeyAuthInput) (*ai.AuthResult, error) {
	serverURL, source, err := resolveServerURL(input.Ctx.Env, input.Credential)
	if err != nil {
		return nil, err
	}
	if serverURL == "" {
		if auto := c.autoDiscoveredServer(); auto != "" {
			serverURL = auto
			source = "auto-discovered"
		} else {
			return nil, nil
		}
	}
	infURL, err := InferenceURL(serverURL)
	if err != nil {
		return nil, err
	}
	apiKey := "local"
	if source != "auto-discovered" {
		apiKey = resolveAPIKey(input.Ctx.Env, input.Credential)
	}
	return &ai.AuthResult{
		Auth: ai.ModelAuth{
			APIKey:  apiKey,
			BaseURL: infURL,
		},
		Env:    map[string]string{envBaseURL: serverURL},
		Source: source,
	}, nil
}

func (c *Controller) refreshModels(refresh ai.RefreshModelsContext) error {
	ctx := refresh.Signal
	if ctx == nil {
		ctx = context.Background()
	}
	serverURL, _, err := resolveServerURL(nil, refresh.Credential)
	if err != nil {
		return err
	}
	if serverURL == "" {
		c.mu.RLock()
		hadExplicit := c.serverURL != "" && !c.autoDiscovered
		isAutoDiscovered := c.autoDiscovered
		loggedOut := c.loggedOut
		probeRoot := strings.TrimSpace(c.probeURL)
		c.mu.RUnlock()
		if !refresh.AllowNetwork && isAutoDiscovered {
			return nil
		}
		if probeRoot == "" {
			probeRoot = DefaultServerURL
		}
		if !hadExplicit && !loggedOut && refresh.AllowNetwork && autoDiscoverEnabled() {
			if infURL, infErr := InferenceURL(probeRoot); infErr == nil {
				probeCtx, cancel := context.WithTimeout(ctx, autoDiscoverTimeout)
				discovered, fetchErr := c.fetchModels(probeCtx, infURL, "")
				cancel()
				if fetchErr == nil && len(discovered) > 0 {
					aiModels := make([]*ai.Model, 0, len(discovered))
					for _, sm := range discovered {
						aiModels = append(aiModels, sm.toAIModel())
					}
					_, pubErr := refresh.Publish(ai.ModelsPublication{
						PersistSet: false,
						Update: func() {
							c.mu.Lock()
							c.models = aiModels
							c.serverURL = infURL
							c.autoServerRoot = probeRoot
							c.apiKey = ""
							c.autoDiscovered = true
							c.allowLive = true
							c.lastFetch = time.Now()
							c.lastProbe = time.Now()
							c.inFlight = false
							c.generation++
							c.mu.Unlock()
						},
					})
					return pubErr
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				c.mu.Lock()
				c.lastProbe = time.Now()
				stillAuto := c.autoDiscovered
				c.mu.Unlock()
				if stillAuto && fetchErr != nil {
					return fetchErr
				}
			}
		}
		_, err = c.publishOfflineSafe(refresh.AllowNetwork, refresh.Publish, ai.ModelsPublication{
			Persist:    nil,
			PersistSet: hadExplicit || refresh.Stored != nil,
			Update: func() {
				c.mu.Lock()
				if !refresh.AllowNetwork && c.autoDiscovered {
					c.mu.Unlock()
					return
				}
				c.models = nil
				c.serverURL = ""
				c.autoServerRoot = ""
				c.apiKey = ""
				c.autoDiscovered = false
				c.allowLive = false
				if hadExplicit {
					c.loggedOut = true
				}
				c.lastFetch = time.Time{}
				c.inFlight = false
				c.generation++
				c.mu.Unlock()
			},
		})
		return err
	}
	infURL, err := InferenceURL(serverURL)
	if err != nil {
		return err
	}
	apiKey := resolveAPIKey(nil, refresh.Credential)
	filterModelsForBaseURL := func(models []*ai.Model, baseURL string) []*ai.Model {
		var out []*ai.Model
		for _, m := range models {
			if m != nil && (m.ProviderMeta.BaseURL == "" || m.ProviderMeta.BaseURL == baseURL) {
				out = append(out, m)
			}
		}
		return out
	}
	if !refresh.AllowNetwork {
		restored := filterModelsForBaseURL(decodeStoredModels(refresh.Stored), infURL)
		_, err = c.publishOfflineSafe(false, refresh.Publish, ai.ModelsPublication{
			Update: func() {
				c.mu.Lock()
				allowLive := !c.disableBgRefresh && !offlineEnvEnabled()
				c.models = restored
				c.serverURL = infURL
				c.autoServerRoot = ""
				c.apiKey = apiKey
				c.autoDiscovered = false
				c.loggedOut = false
				c.allowLive = allowLive
				c.lastFetch = time.Time{}
				c.inFlight = false
				c.generation++
				c.mu.Unlock()
			},
		})
		return err
	}
	restored := filterModelsForBaseURL(decodeStoredModels(refresh.Stored), infURL)
	discovered, err := c.fetchModels(ctx, infURL, apiKey)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		updateState := func() {
			c.mu.Lock()
			if c.serverURL != infURL || len(c.models) == 0 {
				c.models = restored
			}
			c.serverURL = infURL
			c.autoServerRoot = ""
			c.apiKey = apiKey
			c.autoDiscovered = false
			c.loggedOut = false
			c.allowLive = true
			c.lastFetch = time.Time{}
			c.inFlight = false
			c.generation++
			c.mu.Unlock()
		}
		if refresh.Publish != nil {
			_, _ = refresh.Publish(ai.ModelsPublication{
				PersistSet: false,
				Update:     updateState,
			})
		} else {
			updateState()
		}
		return err
	}
	aiModels := make([]*ai.Model, 0, len(discovered))
	anyModels := make([]ai.AnyModel, 0, len(discovered))
	for _, sm := range discovered {
		m := sm.toAIModel()
		aiModels = append(aiModels, m)
		anyModels = append(anyModels, m)
	}
	_, err = refresh.Publish(ai.ModelsPublication{
		Persist:    &ai.ModelsStoreEntry{Models: anyModels},
		PersistSet: true,
		Update: func() {
			c.mu.Lock()
			c.models = aiModels
			c.serverURL = infURL
			c.autoServerRoot = ""
			c.apiKey = apiKey
			c.autoDiscovered = false
			c.loggedOut = false
			c.lastFetch = time.Now()
			c.allowLive = true
			c.inFlight = false
			c.generation++
			c.mu.Unlock()
		},
	})
	return err
}

func decodeStoredModels(entry *ai.ModelsStoreEntry) []*ai.Model {
	if entry == nil || len(entry.Models) == 0 {
		return nil
	}
	out := make([]*ai.Model, 0, len(entry.Models))
	for _, anyModel := range entry.Models {
		m, ok := anyModel.(*ai.Model)
		if !ok || m == nil || m.ID == "" {
			continue
		}
		cp := *m
		if len(m.Input) > 0 {
			cp.Input = slices.Clone(m.Input)
		}
		if m.ThinkingLevelMap != nil {
			cp.ThinkingLevelMap = make(ai.ThinkingLevelMap, len(m.ThinkingLevelMap))
			for k, v := range m.ThinkingLevelMap {
				if v != nil {
					s := *v
					cp.ThinkingLevelMap[k] = &s
				} else {
					cp.ThinkingLevelMap[k] = nil
				}
			}
		}
		if slices.Contains(cp.Input, "image") {
			cp.Capabilities.SupportsImages = true
			if cp.InputLimits == nil {
				cp.InputLimits = imageInputLimits(true)
			}
		}
		cp.Capabilities.SupportsToolUse = true
		out = append(out, &cp)
	}
	return out
}

type openAIModelsResponse struct {
	Data []struct {
		ID                        string          `json:"id"`
		Name                      string          `json:"name,omitempty"`
		OwnedBy                   string          `json:"owned_by,omitempty"`
		MaxModelLen               int             `json:"max_model_len,omitempty"`
		ContextLength             int             `json:"context_length,omitempty"`
		NCtx                      int             `json:"n_ctx,omitempty"`
		MaxOutputTokens           int             `json:"max_output_tokens,omitempty"`
		MaxTokens                 int             `json:"max_tokens,omitempty"`
		SupportedReasoningEfforts []string        `json:"supported_reasoning_efforts,omitempty"`
		ReasoningEfforts          []string        `json:"reasoning_efforts,omitempty"`
		ThinkingLevels            []string        `json:"thinking_levels,omitempty"`
		InputModalities           []string        `json:"input_modalities,omitempty"`
		Modalities                json.RawMessage `json:"modalities,omitempty"`
		Vision                    *bool           `json:"vision,omitempty"`
		SupportsImages            *bool           `json:"supports_images,omitempty"`
		SupportsVision            *bool           `json:"supports_vision,omitempty"`
		Reasoning                 *bool           `json:"reasoning,omitempty"`
		SupportsReasoning         *bool           `json:"supports_reasoning,omitempty"`
		Capabilities              json.RawMessage `json:"capabilities,omitempty"`
		Architecture              *struct {
			InputModalities []string `json:"input_modalities,omitempty"`
		} `json:"architecture,omitempty"`
		Meta *struct {
			NCtxTrain int `json:"n_ctx_train,omitempty"`
		} `json:"meta,omitempty"`
	} `json:"data"`
}

func parseModalities(inputModalities, archInputModalities []string, modalitiesRaw json.RawMessage, visionFlag, supportsImages, supportsVision *bool, capabilitiesRaw json.RawMessage) []string {
	sawModalityList := false
	sawVisionTrue := false
	sawVisionFalse := false
	hasImage := false
	var out []string
	addModality := func(raw string) {
		m := strings.ToLower(strings.TrimSpace(raw))
		if m == "" {
			return
		}
		if m == "image" || m == "vision" {
			hasImage = true
			return
		}
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	if len(inputModalities) > 0 {
		sawModalityList = true
		for _, m := range inputModalities {
			addModality(m)
		}
	}
	if len(archInputModalities) > 0 {
		sawModalityList = true
		for _, m := range archInputModalities {
			addModality(m)
		}
	}
	if len(modalitiesRaw) > 0 {
		var list []string
		if json.Unmarshal(modalitiesRaw, &list) == nil {
			if len(list) > 0 {
				sawModalityList = true
				for _, m := range list {
					addModality(m)
				}
			}
		} else {
			var obj struct {
				Input []string `json:"input"`
			}
			if json.Unmarshal(modalitiesRaw, &obj) == nil && len(obj.Input) > 0 {
				sawModalityList = true
				for _, m := range obj.Input {
					addModality(m)
				}
			}
		}
	}
	recordVisionFlag := func(flag *bool) {
		if flag == nil {
			return
		}
		if *flag {
			sawVisionTrue = true
		} else {
			sawVisionFalse = true
		}
	}
	recordVisionFlag(visionFlag)
	recordVisionFlag(supportsImages)
	recordVisionFlag(supportsVision)
	if len(capabilitiesRaw) > 0 {
		var capsObj struct {
			Vision         *bool `json:"vision"`
			SupportsImages *bool `json:"supports_images"`
			SupportsVision *bool `json:"supports_vision"`
		}
		if json.Unmarshal(capabilitiesRaw, &capsObj) == nil {
			recordVisionFlag(capsObj.Vision)
			recordVisionFlag(capsObj.SupportsImages)
			recordVisionFlag(capsObj.SupportsVision)
		} else {
			var capsList []string
			if json.Unmarshal(capabilitiesRaw, &capsList) == nil {
				for _, c := range capsList {
					if lc := strings.ToLower(strings.TrimSpace(c)); lc == "vision" || lc == "image" {
						sawVisionTrue = true
					}
				}
			}
		}
	}
	if sawVisionTrue {
		hasImage = true
	} else if sawVisionFalse {
		hasImage = false
	} else if !sawModalityList {
		hasImage = true
	}
	if !slices.Contains(out, "text") {
		out = append([]string{"text"}, out...)
	}
	if hasImage && !slices.Contains(out, "image") {
		out = append(out, "image")
	}
	return out
}

func parseReasoningFlag(reasoning, supportsReasoning *bool, capabilitiesRaw json.RawMessage) *bool {
	if reasoning != nil {
		return reasoning
	}
	if supportsReasoning != nil {
		return supportsReasoning
	}
	if len(capabilitiesRaw) > 0 {
		var capsObj struct {
			Reasoning *bool `json:"reasoning"`
			Thinking  *bool `json:"thinking"`
		}
		if json.Unmarshal(capabilitiesRaw, &capsObj) == nil {
			if capsObj.Reasoning != nil {
				return capsObj.Reasoning
			}
			if capsObj.Thinking != nil {
				return capsObj.Thinking
			}
		} else {
			var capsList []string
			if json.Unmarshal(capabilitiesRaw, &capsList) == nil {
				for _, c := range capsList {
					if lc := strings.ToLower(strings.TrimSpace(c)); lc == "thinking" || lc == "reasoning" {
						return new(true)
					}
				}
			}
		}
	}
	return nil
}

func (c *Controller) fetchModels(ctx context.Context, inferenceURL, apiKey string) ([]storedModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, inferenceURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" && apiKey != "local" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach Radiance server at %s: %w", inferenceURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("reading Radiance /models response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Radiance server returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload openAIModelsResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("Radiance server returned invalid /models JSON: %w", err)
	}
	if payload.Data == nil {
		return nil, errors.New("Radiance server /models response missing data array")
	}
	out := make([]storedModel, 0, len(payload.Data))
	seen := make(map[string]struct{}, len(payload.Data))
	for _, entry := range payload.Data {
		if strings.EqualFold(strings.TrimSpace(entry.OwnedBy), "local-alias") {
			continue
		}
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ctxWin := entry.MaxModelLen
		if ctxWin <= 0 {
			ctxWin = entry.ContextLength
		}
		if ctxWin <= 0 {
			ctxWin = entry.NCtx
		}
		if ctxWin <= 0 && entry.Meta != nil {
			ctxWin = entry.Meta.NCtxTrain
		}
		if ctxWin <= 0 {
			ctxWin = defaultContextWindow
		}
		maxOut := entry.MaxOutputTokens
		if maxOut <= 0 {
			maxOut = entry.MaxTokens
		}
		if maxOut <= 0 {
			maxOut = min(defaultMaxOutput, ctxWin)
		}
		var thinkingLvls []string
		hasExplicitEmptyThinking := false
		for _, candidate := range [][]string{
			entry.SupportedReasoningEfforts,
			entry.ReasoningEfforts,
			entry.ThinkingLevels,
		} {
			if len(candidate) > 0 {
				thinkingLvls = candidate
				break
			}
			if candidate != nil {
				hasExplicitEmptyThinking = true
			}
		}
		if len(thinkingLvls) == 0 && hasExplicitEmptyThinking {
			thinkingLvls = []string{}
		}
		var archModalities []string
		if entry.Architecture != nil {
			archModalities = entry.Architecture.InputModalities
		}
		out = append(out, storedModel{
			ID:             id,
			Name:           strings.TrimSpace(entry.Name),
			BaseURL:        inferenceURL,
			ContextWindow:  ctxWin,
			MaxTokens:      maxOut,
			Input:          parseModalities(entry.InputModalities, archModalities, entry.Modalities, entry.Vision, entry.SupportsImages, entry.SupportsVision, entry.Capabilities),
			ThinkingLevels: thinkingLvls,
			Reasoning:      parseReasoningFlag(entry.Reasoning, entry.SupportsReasoning, entry.Capabilities),
		})
	}
	return out, nil
}

func isDeepSeekV4ID(id string) bool {
	lower := strings.ToLower(id)
	return strings.Contains(lower, "deepseek-v4") || strings.Contains(lower, "deepseek-v4p")
}

func isDeepSeekV41ID(id string) bool {
	lower := strings.ToLower(id)
	return strings.Contains(lower, "deepseek-v4.1") || strings.Contains(lower, "deepseek-v4p1")
}

func deepSeekV41ThinkingMap() map[ai.ModelThinkingLevel]*string {
	off := "none"
	low := "low"
	med := "medium"
	high := "high"
	xhigh := "xhigh"
	maxLvl := "max"
	return map[ai.ModelThinkingLevel]*string{
		ai.ThinkingOff:     &off,
		ai.ThinkingMinimal: nil,
		ai.ThinkingLow:     &low,
		ai.ThinkingMedium:  &med,
		ai.ThinkingHigh:    &high,
		ai.ThinkingXHigh:   &xhigh,
		ai.ThinkingMax:     &maxLvl,
	}
}
