package radianceext

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
)

func TestRadianceLiveRefreshAndThinkingLevels(t *testing.T) {
	var stage atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if stage.Load() == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":                          "qwen4-35b",
						"max_model_len":               131072,
						"supported_reasoning_efforts": []string{"low", "high", "xhigh"},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":            "nemochonk-120b",
					"max_model_len": 262144,
				},
			},
		})
	}))
	defer srv.Close()

	cred := ai.Credential{Type: ai.CredentialAPIKey, Key: "local", Env: map[string]string{envBaseURL: srv.URL}}
	ctrl := NewController()
	mp := ctrl.ModelsProvider()

	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("initial RefreshModels: %v", err)
	}
	models, _ := mp.GetModels()
	if len(models) != 1 || models[0].ID != "qwen4-35b" {
		t.Fatalf("unexpected initial models: %+v", models)
	}
	if got := ai.ClampThinkingLevel(models[0], ai.ThinkingMedium); got == ai.ThinkingMedium {
		t.Fatalf("expected medium to clamp on qwen4-35b, got %q", got)
	}

	// Simulate switching model in launcher and expiring cache TTL.
	stage.Store(1)
	ctrl.mu.Lock()
	ctrl.lastFetch = time.Now().Add(-modelRefreshTTL - time.Second)
	ctrl.mu.Unlock()

	// First call returns cached models immediately (non-blocking SWR) and kicks off async refresh.
	cached, _ := mp.GetModels()
	if len(cached) != 1 || cached[0].ID != "qwen4-35b" {
		t.Fatalf("expected immediate cached model qwen4-35b on SWR trigger, got %+v", cached)
	}

	// Wait for the async refresh to apply.
	deadline := time.Now().Add(2 * time.Second)
	var refreshed []*ai.Model
	for time.Now().Before(deadline) {
		refreshed, _ = mp.GetModels()
		if len(refreshed) == 1 && refreshed[0].ID == "nemochonk-120b" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(refreshed) != 1 || refreshed[0].ID != "nemochonk-120b" || refreshed[0].Capabilities.ContextWindow != 262144 {
		t.Fatalf("expected live refreshed model nemochonk-120b/262144, got %+v", refreshed)
	}
}

func TestRadianceThinkingWireStringsAndCapabilities(t *testing.T) {
	noneModel := (storedModel{
		ID:             "m-none",
		BaseURL:        "http://127.0.0.1:8000/v1",
		ThinkingLevels: []string{"none", "low", "xhigh"},
	}).toAIModel()
	if noneModel.ThinkingLevelMap[ai.ThinkingOff] == nil || *noneModel.ThinkingLevelMap[ai.ThinkingOff] != "none" {
		t.Fatalf("expected ThinkingOff wire string \"none\", got %v", noneModel.ThinkingLevelMap[ai.ThinkingOff])
	}
	if noneModel.Capabilities.MaxThinking != ai.ThinkingLevelXHigh {
		t.Fatalf("expected MaxThinking=xhigh, got %q", noneModel.Capabilities.MaxThinking)
	}
	if !noneModel.ProviderMeta.Reasoning {
		t.Fatalf("expected Reasoning=true when low/xhigh are advertised")
	}

	offModel := (storedModel{
		ID:             "m-off",
		BaseURL:        "http://127.0.0.1:8000/v1",
		ThinkingLevels: []string{"off", "max"},
	}).toAIModel()
	if offModel.ThinkingLevelMap[ai.ThinkingOff] == nil || *offModel.ThinkingLevelMap[ai.ThinkingOff] != "off" {
		t.Fatalf("expected ThinkingOff wire string \"off\", got %v", offModel.ThinkingLevelMap[ai.ThinkingOff])
	}
	if offModel.Capabilities.MaxThinking != ai.ThinkingLevelMax {
		t.Fatalf("expected MaxThinking=max, got %q", offModel.Capabilities.MaxThinking)
	}

	noReasonModel := (storedModel{
		ID:             "m-noreason",
		BaseURL:        "http://127.0.0.1:8000/v1",
		ThinkingLevels: []string{"none"},
	}).toAIModel()
	if noReasonModel.ProviderMeta.Reasoning {
		t.Fatalf("expected Reasoning=false when only [\"none\"] is advertised")
	}
	if noReasonModel.Capabilities.MaxThinking != "" {
		t.Fatalf("expected empty MaxThinking when only [\"none\"] is advertised, got %q", noReasonModel.Capabilities.MaxThinking)
	}

	restored := decodeStoredModels(&ai.ModelsStoreEntry{
		Models: []ai.AnyModel{
			&ai.Model{
				ID:    "stored-vision",
				Input: []string{"text", "image"},
			},
		},
	})
	if len(restored) != 1 || !restored[0].Capabilities.SupportsImages || !restored[0].Capabilities.SupportsToolUse || restored[0].InputLimits == nil || restored[0].InputLimits.Images == nil || restored[0].InputLimits.Images.Resize == nil {
		t.Fatalf("expected decodeStoredModels to normalize SupportsImages/SupportsToolUse/InputLimits, got %+v", restored)
	}

	plainModel := (storedModel{
		ID:      "m-plain",
		BaseURL: "http://127.0.0.1:8000/v1",
	}).toAIModel()
	if !plainModel.Capabilities.SupportsImages || len(plainModel.Input) != 2 || plainModel.Input[0] != "text" || plainModel.Input[1] != "image" || plainModel.InputLimits == nil {
		t.Fatalf("expected compatible vision default with InputLimits, got input=%v caps=%+v limits=%+v", plainModel.Input, plainModel.Capabilities, plainModel.InputLimits)
	}
	if !plainModel.ProviderMeta.Reasoning || plainModel.Capabilities.MaxThinking != ai.ThinkingLevelHigh || !*plainModel.ProviderMeta.Compat.SupportsReasoningEffort {
		t.Fatalf("expected compatible reasoning default when no thinking levels or reasoning flag advertised, got reasoning=%v maxThinking=%q compat=%+v", plainModel.ProviderMeta.Reasoning, plainModel.Capabilities.MaxThinking, plainModel.ProviderMeta.Compat)
	}

	reasoningFalse := false
	disabledReasonModel := (storedModel{
		ID:        "m-noreason-flag",
		BaseURL:   "http://127.0.0.1:8000/v1",
		Input:     []string{"text"},
		Reasoning: &reasoningFalse,
	}).toAIModel()
	if disabledReasonModel.Capabilities.SupportsImages || disabledReasonModel.InputLimits != nil {
		t.Fatalf("expected explicit text-only to disable images, got input=%v caps=%+v limits=%+v", disabledReasonModel.Input, disabledReasonModel.Capabilities, disabledReasonModel.InputLimits)
	}
	if disabledReasonModel.ProviderMeta.Reasoning || disabledReasonModel.Capabilities.MaxThinking != "" || *disabledReasonModel.ProviderMeta.Compat.SupportsReasoningEffort {
		t.Fatalf("expected explicit reasoning=false to disable reasoning, got reasoning=%v maxThinking=%q", disabledReasonModel.ProviderMeta.Reasoning, disabledReasonModel.Capabilities.MaxThinking)
	}

	emptyThinkingModel := (storedModel{
		ID:             "m-empty-thinking",
		BaseURL:        "http://127.0.0.1:8000/v1",
		ThinkingLevels: []string{},
	}).toAIModel()
	if emptyThinkingModel.ProviderMeta.Reasoning || emptyThinkingModel.Capabilities.MaxThinking != "" {
		t.Fatalf("expected explicit empty thinkingLevels to disable reasoning, got reasoning=%v maxThinking=%q", emptyThinkingModel.ProviderMeta.Reasoning, emptyThinkingModel.Capabilities.MaxThinking)
	}

	reasoningFlag := true
	flaggedModel := (storedModel{
		ID:        "m-flag",
		BaseURL:   "http://127.0.0.1:8000/v1",
		Reasoning: &reasoningFlag,
	}).toAIModel()
	if !flaggedModel.ProviderMeta.Reasoning || flaggedModel.Capabilities.MaxThinking != ai.ThinkingLevelHigh || !*flaggedModel.ProviderMeta.Compat.SupportsReasoningEffort {
		t.Fatalf("expected reasoning enabled when explicit flag advertised, got reasoning=%v maxThinking=%q", flaggedModel.ProviderMeta.Reasoning, flaggedModel.Capabilities.MaxThinking)
	}
}

func TestRadianceModalitiesAndOfflineFallbackPreservation(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "omitted-defaults", "max_model_len": 32768},
				{"id": "explicit-text-only", "input_modalities": []string{"text"}, "reasoning": false},
				{"id": "explicit-vision-false", "vision": false, "supports_reasoning": false},
				{"id": "explicit-supports-images-false", "supports_images": false, "supported_reasoning_efforts": []string{}},
				{"id": "via-input-modalities", "input_modalities": []string{"text", "image"}},
				{"id": "via-arch-modalities-text", "architecture": map[string]any{"input_modalities": []string{"text"}}},
				{"id": "via-arch-modalities-vision", "architecture": map[string]any{"input_modalities": []string{"text", "image"}}},
				{"id": "via-modalities-list", "modalities": []string{"text", "image"}},
				{"id": "via-modalities-obj", "modalities": map[string]any{"input": []string{"text", "image"}}},
				{"id": "via-vision-bool", "vision": true},
				{"id": "via-supports-images", "supports_images": true},
				{"id": "via-supports-vision", "supports_vision": true},
				{"id": "via-caps-obj", "capabilities": map[string]any{"vision": true, "reasoning": true}},
				{"id": "via-caps-list", "capabilities": []string{"completion", "vision", "thinking"}},
			},
		})
	}))
	defer srv.Close()

	ctrl := NewController()
	mp := ctrl.ModelsProvider()
	cred := ai.Credential{Type: ai.CredentialAPIKey, Key: "local", Env: map[string]string{envBaseURL: srv.URL}}
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("RefreshModels: %v", err)
	}
	listed, _ := mp.GetModels()
	byID := make(map[string]*ai.Model, len(listed))
	for _, m := range listed {
		byID[m.ID] = m
	}
	omitted := byID["omitted-defaults"]
	if omitted == nil || !omitted.Capabilities.SupportsImages || omitted.InputLimits == nil || !omitted.ProviderMeta.Reasoning || omitted.Capabilities.MaxThinking != ai.ThinkingLevelHigh {
		t.Fatalf("omitted-defaults model should keep vision+reasoning defaults: %+v", omitted)
	}
	for _, id := range []string{"explicit-text-only", "explicit-vision-false", "explicit-supports-images-false"} {
		m := byID[id]
		if m == nil || m.Capabilities.SupportsImages || m.InputLimits != nil || m.ProviderMeta.Reasoning || m.Capabilities.MaxThinking != "" {
			t.Fatalf("explicitly disabled model %q mismatch: %+v", id, m)
		}
	}
	if archText := byID["via-arch-modalities-text"]; archText == nil || archText.Capabilities.SupportsImages || archText.InputLimits != nil {
		t.Fatalf("via-arch-modalities-text mismatch: %+v", archText)
	}
	for _, id := range []string{"via-input-modalities", "via-arch-modalities-vision", "via-modalities-list", "via-modalities-obj", "via-vision-bool", "via-supports-images", "via-supports-vision", "via-caps-obj", "via-caps-list"} {
		m := byID[id]
		if m == nil || !m.Capabilities.SupportsImages || m.InputLimits == nil || m.InputLimits.Images == nil || m.InputLimits.Images.Resize == nil {
			t.Fatalf("vision model %q mismatch: %+v", id, m)
		}
		if r := m.InputLimits.Images.Resize; r.MaxWidth != 2000 || r.MaxHeight != 2000 || r.MaxBytes != 4718592 || r.JPEGQuality != 80 {
			t.Fatalf("vision model %q resize mismatch: %+v", id, r)
		}
	}
	for _, id := range []string{"via-caps-obj", "via-caps-list"} {
		if m := byID[id]; !m.ProviderMeta.Reasoning || m.Capabilities.MaxThinking != ai.ThinkingLevelHigh {
			t.Fatalf("reasoning model %q mismatch: %+v", id, m)
		}
	}

	// Startup with AllowNetwork=true and stored cache must publish restored models with PersistSet=false on fetch failure.
	fail.Store(true)
	cold := NewController()
	coldMP := cold.ModelsProvider()
	stored := &ai.ModelsStoreEntry{
		Models: []ai.AnyModel{
			&ai.Model{ID: "cached-model", Input: []string{"text", "image"}, ProviderMeta: ai.ProviderMetadata{BaseURL: srv.URL + "/v1"}},
		},
	}
	var restorePublished bool
	var restorePersistSet bool
	if err := coldMP.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		Stored:       stored,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			restorePublished = true
			restorePersistSet = pub.PersistSet
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err == nil {
		t.Fatal("expected RefreshModels error on HTTP 500")
	}
	if !restorePublished || restorePersistSet {
		t.Fatalf("expected Publish with PersistSet=false on cold-start restore fallback, got published=%v persistSet=%v", restorePublished, restorePersistSet)
	}
	cachedModels, _ := coldMP.GetModels()
	if len(cachedModels) != 1 || cachedModels[0].ID != "cached-model" || !cachedModels[0].Capabilities.SupportsImages || cachedModels[0].InputLimits == nil {
		t.Fatalf("expected stored cache preserved on transient startup error, got %+v", cachedModels)
	}

	// When c.models is already populated, fetch failure still routes updateState
	// through Publish with PersistSet=false and preserves the already loaded models.
	var errPublished bool
	var errPersistSet bool
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		Stored:       stored,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			errPublished = true
			errPersistSet = pub.PersistSet
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err == nil {
		t.Fatal("expected RefreshModels error on HTTP 500")
	}
	if !errPublished || errPersistSet {
		t.Fatalf("expected Publish with PersistSet=false on fetch error, got published=%v persistSet=%v", errPublished, errPersistSet)
	}
	afterErrModels, _ := mp.GetModels()
	if len(afterErrModels) != len(listed) {
		t.Fatalf("expected existing %d models preserved on fetch error, got %d", len(listed), len(afterErrModels))
	}
	for _, m := range afterErrModels {
		if m.ID == "cached-model" {
			t.Fatal("expected existing models preserved rather than replaced by stored cache on fetch error")
		}
	}

	// When ctx is already canceled on fetch error, return err without calling Publish or mutating state.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	ctrl.mu.RLock()
	genBeforeCancel := ctrl.generation
	lastFetchBeforeCancel := ctrl.lastFetch
	ctrl.mu.RUnlock()
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       canceledCtx,
		Credential:   &cred,
		Stored:       stored,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			t.Fatal("Publish should not be called on fetch error when ctx is canceled")
			return false, nil
		},
	}); err == nil {
		t.Fatal("expected RefreshModels error when ctx is canceled")
	}
	ctrl.mu.RLock()
	if ctrl.generation != genBeforeCancel || !ctrl.lastFetch.Equal(lastFetchBeforeCancel) {
		ctrl.mu.RUnlock()
		t.Fatalf("state mutated on canceled fetch error: gen %d->%d lastFetch %v->%v", genBeforeCancel, ctrl.generation, lastFetchBeforeCancel, ctrl.lastFetch)
	}
	ctrl.mu.RUnlock()
}

func TestRadianceLogoutAndColdStartBehavior(t *testing.T) {
	t.Setenv(envBaseURL, "")
	var hitCount atomic.Int32
	blockCh := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hitCount.Add(1)
		if n == 2 {
			<-blockCh
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "live-model", "max_model_len": 65536},
			},
		})
	}))
	defer srv.Close()

	ctrl := NewController()
	mp := ctrl.ModelsProvider()
	cred := ai.Credential{Type: ai.CredentialAPIKey, Key: "k", Env: map[string]string{envBaseURL: srv.URL}}

	// AllowNetwork: false still records serverURL and apiKey while keeping allowLive false.
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		AllowNetwork: false,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("offline refresh: %v", err)
	}
	ctrl.mu.RLock()
	gotURL, gotKey, gotAllow := ctrl.serverURL, ctrl.apiKey, ctrl.allowLive
	ctrl.mu.RUnlock()
	if gotURL != srv.URL+"/v1" || gotKey != "k" || !gotAllow {
		t.Fatalf("unexpected startup cached state: url=%q key=%q allow=%v", gotURL, gotKey, gotAllow)
	}

	// Online refresh populates state.
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("online refresh: %v", err)
	}

	// Trigger a slow async refresh (request #2 blocks on blockCh), confirm GetModels returns immediately.
	ctrl.mu.Lock()
	ctrl.lastFetch = time.Now().Add(-modelRefreshTTL - time.Second)
	ctrl.mu.Unlock()

	start := time.Now()
	_, _ = mp.GetModels()
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		close(blockCh)
		t.Fatalf("GetModels blocked synchronously for %v", elapsed)
	}

	// Logout while request #2 is in flight must clear all state and publish PersistSet: true, Persist: nil.
	var sawPersistSet bool
	var sawPersist *ai.ModelsStoreEntry
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   nil,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			sawPersistSet = pub.PersistSet
			sawPersist = pub.Persist
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		close(blockCh)
		t.Fatalf("logout refresh: %v", err)
	}
	if !sawPersistSet || sawPersist != nil {
		close(blockCh)
		t.Fatalf("expected PersistSet=true and Persist=nil on logout, got (%v, %+v)", sawPersistSet, sawPersist)
	}
	// Release the stale in-flight request; it must NOT repopulate models.
	close(blockCh)
	time.Sleep(50 * time.Millisecond)

	models, _ := mp.GetModels()
	ctrl.mu.RLock()
	afterURL, afterKey, afterAllow, afterLast := ctrl.serverURL, ctrl.apiKey, ctrl.allowLive, ctrl.lastFetch
	ctrl.mu.RUnlock()
	if len(models) != 0 || afterURL != "" || afterKey != "" || afterAllow || !afterLast.IsZero() {
		t.Fatalf("stale refresh repopulated or logout incomplete: models=%d url=%q key=%q allow=%v last=%v",
			len(models), afterURL, afterKey, afterAllow, afterLast)
	}
}

func TestRadianceAutoDiscoveryZeroConfigAndStartupSWR(t *testing.T) {
	t.Setenv("PIG_OFFLINE", "")
	t.Setenv(envBaseURL, "")
	t.Setenv(envAutoDiscover, "")

	var stage atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id := "auto-qwen-v1"
		if stage.Load() == 1 {
			id = "auto-qwen-v2"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": id, "max_model_len": 131072},
			},
		})
	}))
	defer srv.Close()

	// 1. Zero-config auto-discovery without /login radiance or RADIANCE_BASE_URL.
	ctrl := NewController()
	ctrl.probeURL = srv.URL
	mp := ctrl.ModelsProvider()

	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("auto-discover RefreshModels: %v", err)
	}
	models, _ := mp.GetModels()
	if len(models) != 1 || models[0].ID != "auto-qwen-v1" {
		t.Fatalf("expected auto-discovered model auto-qwen-v1, got %+v", models)
	}
	checkRes, err := mp.Auth.APIKey.Check(context.Background(), ai.APIKeyAuthInput{})
	if err != nil || checkRes == nil || checkRes.Source != "auto-discovered" {
		t.Fatalf("expected auto-discovered auth check, got (%+v, %v)", checkRes, err)
	}
	resolved, err := mp.Auth.APIKey.Resolve(context.Background(), ai.APIKeyAuthInput{})
	if err != nil || resolved == nil || resolved.Source != "auto-discovered" || resolved.Auth.BaseURL != srv.URL+"/v1" {
		t.Fatalf("expected auto-discovered auth resolve, got (%+v, %v)", resolved, err)
	}

	// 2. Startup with AllowNetwork=false restores cached models AND enables background SWR refresh.
	stage.Store(1)
	ctrl2 := NewController()
	mp2 := ctrl2.ModelsProvider()
	cred := ai.Credential{Type: ai.CredentialAPIKey, Key: "local", Env: map[string]string{envBaseURL: srv.URL}}
	stored := &ai.ModelsStoreEntry{
		Models: []ai.AnyModel{
			&ai.Model{ID: "cached-old", Input: []string{"text", "image"}},
		},
	}
	if err := mp2.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		Stored:       stored,
		AllowNetwork: false,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("startup cached RefreshModels: %v", err)
	}
	// First GetModels returns cached immediately and triggers async SWR refresh.
	first, _ := mp2.GetModels()
	if len(first) != 1 || first[0].ID != "cached-old" {
		t.Fatalf("expected immediate cached-old on startup SWR, got %+v", first)
	}
	deadline := time.Now().Add(2 * time.Second)
	var updated []*ai.Model
	for time.Now().Before(deadline) {
		updated, _ = mp2.GetModels()
		if len(updated) == 1 && updated[0].ID == "auto-qwen-v2" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(updated) != 1 || updated[0].ID != "auto-qwen-v2" {
		t.Fatalf("expected startup SWR to discover auto-qwen-v2, got %+v", updated)
	}
}

func TestRadianceOfflinePublishNoNetworkAndAutoDiscoverGuards(t *testing.T) {
	t.Setenv("PIG_OFFLINE", "")
	t.Setenv(envBaseURL, "")
	t.Setenv(envAutoDiscover, "")
	t.Setenv(envAPIKey, "secret-should-not-leak")

	var hits atomic.Int32
	var sawAuth atomic.Bool
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" {
			sawAuth.Store(true)
		}
		if fail.Load() {
			http.Error(w, "nope", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "auto-model", "max_model_len": 65536},
			},
		})
	}))
	defer srv.Close()

	// 1. Offline Publish synchronously invoking GetModels must trigger zero HTTP traffic (unconfigured)
	//    and must NOT set PersistSet=true when !hadExplicit && Stored == nil.
	ctrl := NewController()
	ctrl.probeURL = srv.URL
	mp := ctrl.ModelsProvider()
	var persistSetUnconfigured bool
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: false,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			persistSetUnconfigured = pub.PersistSet
			if pub.Update != nil {
				pub.Update()
			}
			_, _ = mp.GetModels()
			return true, nil
		},
	}); err != nil {
		t.Fatalf("offline unconfigured refresh: %v", err)
	}
	if persistSetUnconfigured {
		t.Fatal("expected PersistSet=false on unconfigured startup with Stored=nil")
	}
	time.Sleep(50 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("expected 0 HTTP hits during offline unconfigured Publish, got %d", n)
	}

	// Stored != nil with serverURL == "" sets PersistSet=true.
	var persistSetWithStored bool
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: false,
		Stored:       &ai.ModelsStoreEntry{Models: []ai.AnyModel{&ai.Model{ID: "stale"}}},
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			persistSetWithStored = pub.PersistSet
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("offline unconfigured refresh with stored: %v", err)
	}
	if !persistSetWithStored {
		t.Fatal("expected PersistSet=true when serverURL is empty and Stored != nil")
	}

	// 2. Offline Publish with explicit credential synchronously invoking GetModels triggers zero HTTP hits during Publish.
	cred := ai.Credential{Type: ai.CredentialAPIKey, Key: "k", Env: map[string]string{envBaseURL: srv.URL}}
	ctrlExp := NewController()
	mpExp := ctrlExp.ModelsProvider()
	if err := mpExp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		AllowNetwork: false,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			_, _ = mpExp.GetModels()
			return true, nil
		},
	}); err != nil {
		t.Fatalf("offline explicit refresh: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("expected 0 HTTP hits during offline explicit Publish, got %d", n)
	}

	// 3. Inline auto-discover failure sets lastProbe so maybeRefreshLive does not double-probe,
	//    and sends no Authorization header even when RADIANCE_API_KEY is set.
	fail.Store(true)
	ctrlFail := NewController()
	ctrlFail.probeURL = srv.URL
	mpFail := ctrlFail.ModelsProvider()
	if err := mpFail.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("failed auto-discover refresh: %v", err)
	}
	hitsAfterFail := hits.Load()
	if hitsAfterFail != 1 {
		t.Fatalf("expected 1 inline auto-discover probe, got %d", hitsAfterFail)
	}
	_, _ = mpFail.GetModels()
	time.Sleep(50 * time.Millisecond)
	if got := hits.Load(); got != hitsAfterFail {
		t.Fatalf("expected maybeRefreshLive not to double-probe after failed inline probe: %d -> %d", hitsAfterFail, got)
	}
	if sawAuth.Load() {
		t.Fatal("expected no Authorization header on auto-discover probe")
	}

	// 4. Online auto-discover succeeds with no Authorization header, and subsequent AllowNetwork=false
	//    with serverURL == "" preserves the already auto-discovered state.
	fail.Store(false)
	ctrlAuto := NewController()
	ctrlAuto.probeURL = srv.URL
	mpAuto := ctrlAuto.ModelsProvider()
	if err := mpAuto.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("online auto-discover: %v", err)
	}
	if sawAuth.Load() {
		t.Fatal("expected no Authorization header on successful auto-discover probe")
	}
	if err := mpAuto.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: false,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			t.Fatal("offline refresh must not wipe auto-discovered state")
			return false, nil
		},
	}); err != nil {
		t.Fatalf("offline refresh after auto-discover: %v", err)
	}
	models, _ := mpAuto.GetModels()
	if len(models) != 1 || models[0].ID != "auto-model" || ctrlAuto.autoDiscoveredServer() != srv.URL {
		t.Fatalf("expected auto-discovered state preserved, got models=%+v server=%q", models, ctrlAuto.autoDiscoveredServer())
	}

	// 5. Async runAutoDiscover also sends no Authorization header.
	ctrlAsync := NewController()
	ctrlAsync.probeURL = srv.URL
	hitsBeforeAsync := hits.Load()
	_, _ = ctrlAsync.getModels()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hits.Load() > hitsBeforeAsync && ctrlAsync.autoDiscoveredServer() == srv.URL {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ctrlAsync.autoDiscoveredServer() != srv.URL {
		t.Fatalf("expected async auto-discover to succeed, got %q", ctrlAsync.autoDiscoveredServer())
	}
	if sawAuth.Load() {
		t.Fatal("expected no Authorization header on async runAutoDiscover probe")
	}
}

func TestRadianceAutoDiscoveredResolveKeyAndTransientRefreshPreservation(t *testing.T) {
	t.Setenv("PIG_OFFLINE", "")
	t.Setenv(envBaseURL, "")
	t.Setenv(envAutoDiscover, "")
	t.Setenv(envAPIKey, "secret-should-not-leak")

	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "transient error", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "auto-preserved-model", "max_model_len": 65536},
			},
		})
	}))
	defer srv.Close()

	ctrl := NewController()
	ctrl.probeURL = srv.URL
	mp := ctrl.ModelsProvider()

	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("initial auto-discover failed: %v", err)
	}

	// Finding 1: auto-discovered resolve() must return APIKey "local", never RADIANCE_API_KEY.
	resolved, err := mp.Auth.APIKey.Resolve(context.Background(), ai.APIKeyAuthInput{})
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if resolved == nil || resolved.Source != "auto-discovered" || resolved.Auth.APIKey != "local" || resolved.Auth.BaseURL != srv.URL+"/v1" {
		t.Fatalf("expected auto-discovered Resolve with APIKey=\"local\", got %+v", resolved)
	}

	// Finding 2: transient refresh failure while already auto-discovered must preserve state.
	fail.Store(true)
	err = mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			t.Fatal("Publish must not be called to wipe auto-discovered state on transient failure")
			return false, nil
		},
	})
	if err == nil {
		t.Fatal("expected error on transient auto-discover refresh failure")
	}
	models, _ := mp.GetModels()
	ctrl.mu.RLock()
	gotURL, gotRoot, gotAuto := ctrl.serverURL, ctrl.autoServerRoot, ctrl.autoDiscovered
	ctrl.mu.RUnlock()
	if len(models) != 1 || models[0].ID != "auto-preserved-model" || !gotAuto || gotURL != srv.URL+"/v1" || gotRoot != srv.URL {
		t.Fatalf("auto-discovered state was wiped on transient failure: models=%+v url=%q root=%q auto=%v",
			models, gotURL, gotRoot, gotAuto)
	}
}

func TestRadianceOfflineControllerNoBackgroundRefresh(t *testing.T) {
	t.Setenv("PIG_OFFLINE", "")
	t.Setenv(envBaseURL, "")
	t.Setenv(envAutoDiscover, "")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "should-not-probe", "max_model_len": 65536},
			},
		})
	}))
	defer srv.Close()

	ctrl := NewController().DisableBackgroundRefresh()
	ctrl.probeURL = srv.URL
	mp := ctrl.ModelsProvider()

	// Unconfigured GetModels must not trigger runAutoDiscover.
	if _, err := mp.GetModels(); err != nil {
		t.Fatalf("GetModels unconfigured: %v", err)
	}
	if _, err := mp.GetAllModels(); err != nil {
		t.Fatalf("GetAllModels unconfigured: %v", err)
	}

	// Offline RefreshModels with an explicit credential must leave allowLive false
	// and subsequent GetModels/GetAllModels must not trigger runLiveRefresh.
	cred := ai.Credential{Type: ai.CredentialAPIKey, Key: "k", Env: map[string]string{envBaseURL: srv.URL}}
	stored := &ai.ModelsStoreEntry{
		Models: []ai.AnyModel{
			&ai.Model{ID: "cached-offline", Input: []string{"text"}},
		},
	}
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		Stored:       stored,
		AllowNetwork: false,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("offline RefreshModels: %v", err)
	}
	ctrl.mu.RLock()
	allowLive := ctrl.allowLive
	ctrl.mu.RUnlock()
	if allowLive {
		t.Fatal("expected allowLive=false on offline controller after AllowNetwork=false RefreshModels")
	}

	models, err := mp.GetModels()
	if err != nil {
		t.Fatalf("GetModels configured offline: %v", err)
	}
	if len(models) != 1 || models[0].ID != "cached-offline" {
		t.Fatalf("expected cached-offline model, got %+v", models)
	}
	if _, err := mp.GetAllModels(); err != nil {
		t.Fatalf("GetAllModels configured offline: %v", err)
	}

	// Also confirm direct offline RefreshModels with nil credential makes 0 requests.
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		AllowNetwork: false,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("offline unconfigured RefreshModels: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("expected 0 HTTP hits on offline controller, got %d", n)
	}
}

func TestRadianceSkipsLocalAliasAndEnablesDeepSeekV41MaxThinking(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "local-current", "owned_by": "local-alias", "context_length": 131072},
				{"id": "deepseek-v4.1-flash", "owned_by": "radiance", "context_length": 262144},
			},
		})
	}))
	defer srv.Close()

	ctrl := &Controller{client: srv.Client()}
	models, err := ctrl.fetchModels(context.Background(), srv.URL+"/v1", "")
	if err != nil {
		t.Fatalf("fetchModels: %v", err)
	}
	if len(models) != 1 || models[0].ID != "deepseek-v4.1-flash" {
		t.Fatalf("expected only deepseek-v4.1-flash (local-alias skipped), got %+v", models)
	}
	m := models[0].toAIModel()
	levels := ai.GetSupportedThinkingLevels(m)
	if !slices.Contains(levels, ai.ThinkingXHigh) || !slices.Contains(levels, ai.ThinkingMax) {
		t.Fatalf("expected xhigh and max for radiance deepseek-v4.1-flash, got %v", levels)
	}
	if m.Capabilities.MaxThinking != ai.ThinkingLevelMax {
		t.Fatalf("MaxThinking = %q, want %q", m.Capabilities.MaxThinking, ai.ThinkingLevelMax)
	}
	if m.ProviderMeta.Compat == nil || m.ProviderMeta.Compat.RequiresReasoningContentOnAssistantMessages == nil || !*m.ProviderMeta.Compat.RequiresReasoningContentOnAssistantMessages {
		t.Fatalf("expected RequiresReasoningContentOnAssistantMessages=true, got %+v", m.ProviderMeta.Compat)
	}
}
