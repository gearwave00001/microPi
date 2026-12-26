package codingagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
)

func settingsManagerOf(t *testing.T, text string) *SettingsManager {
	t.Helper()
	var settings Settings
	if err := json.Unmarshal([]byte(text), &settings); err != nil {
		t.Fatal(err)
	}
	return NewInMemorySettingsManager(settings)
}

// µPi (ade455a6): ports "reads its settings with defaults" of tool-result-pruning.test.ts.
func TestToolResultPruningSettingsWithDefaults(t *testing.T) {
	if got := settingsManagerOf(t, `{}`).GetToolResultPruningSettings(); got != (ToolResultPruningConfig{Enabled: true, TriggerTokens: 40000, KeepRecent: 8, MinChars: 2000}) {
		t.Fatalf("defaults = %+v", got)
	}
	got := settingsManagerOf(t, `{"toolResultPruning":{"enabled":false,"keepRecent":0,"minChars":500}}`).GetToolResultPruningSettings()
	if got != (ToolResultPruningConfig{Enabled: false, TriggerTokens: 40000, KeepRecent: 8, MinChars: 500}) {
		t.Fatalf("settings = %+v", got)
	}
	got = settingsManagerOf(t, `{"toolResultPruning":{"enabled":null,"triggerTokens":1.5,"keepRecent":3,"minChars":"9"}}`).GetToolResultPruningSettings()
	if got != (ToolResultPruningConfig{Enabled: true, TriggerTokens: 40000, KeepRecent: 3, MinChars: 2000}) {
		t.Fatalf("settings = %+v", got)
	}
}

// µPi: guards explicit triggerTokens/keepRecent detection even when values match defaults.
func TestToolResultPruningSettingsWithExplicit(t *testing.T) {
	_, trigExp, keepExp := settingsManagerOf(t, `{}`).GetToolResultPruningSettingsWithExplicit()
	if trigExp || keepExp {
		t.Fatalf("empty settings: triggerExplicit=%v keepRecentExplicit=%v, want false/false", trigExp, keepExp)
	}
	cfg, trigExp, keepExp := settingsManagerOf(t, `{"toolResultPruning":{"triggerTokens":40000,"keepRecent":8}}`).GetToolResultPruningSettingsWithExplicit()
	if !trigExp || !keepExp || cfg.TriggerTokens != 40000 || cfg.KeepRecent != 8 {
		t.Fatalf("explicit defaults: cfg=%+v triggerExplicit=%v keepRecentExplicit=%v", cfg, trigExp, keepExp)
	}
	cfg, trigExp, keepExp = settingsManagerOf(t, `{"toolResultPruning":{"triggerTokens":0,"keepRecent":0}}`).GetToolResultPruningSettingsWithExplicit()
	if !trigExp || keepExp || cfg.TriggerTokens != 0 || cfg.KeepRecent != 8 {
		t.Fatalf("zero values: cfg=%+v triggerExplicit=%v keepRecentExplicit=%v", cfg, trigExp, keepExp)
	}
}

// µPi (710e4993): ports the maxContextTokens cases of compaction-window-scaling.test.ts that PiG's settings model has (it has no
// thresholdPercent, summaryMaxTokens or window-scaled keepRecentTokens).
func TestCompactionMaxContextTokensSetting(t *testing.T) {
	model := &ai.Model{ID: "model-1000000", Provider: cycleTestProvider{id: "provider"}}
	cases := []struct {
		settings string
		want     int
	}{
		{`{}`, defaultMaxContextTokens},
		{`{"compaction":{"maxContextTokens":300000}}`, 300000},
		// An explicit reserveTokens asks for a threshold of its own: the default gives way, an explicit cap stays.
		{`{"compaction":{"reserveTokens":16384}}`, 0},
		{`{"compaction":{"reserveTokens":16384,"maxContextTokens":64000}}`, 64000},
		{`{"compaction":{"modelOverrides":{"provider/model-1000000":{"maxContextTokens":80000}}}}`, 80000},
		{`{"compaction":{"modelOverrides":{"provider/model-1000000":{"reserveTokens":1000}}}}`, 0},
		{`{"compaction":{"disableMaxContextCap":true}}`, 0},
		{`{"compaction":{"disableMaxContextCap":false}}`, defaultMaxContextTokens},
		{`{"compaction":{"maxContextTokens":null,"disableMaxContextCap":true}}`, 0},
		{`{"compaction":{"maxContextTokens":128000,"disableMaxContextCap":null}}`, 128000},
		{`{"compaction":{"maxContextTokens":200000,"disableMaxContextCap":true}}`, 200000},
		{`{"compaction":{"disableMaxContextCap":true,"modelOverrides":{"provider/model-1000000":{"maxContextTokens":80000}}}}`, 80000},
	}
	for _, tc := range cases {
		got, err := settingsManagerOf(t, tc.settings).GetCompactionMaxContextTokens(model)
		if err != nil {
			t.Fatalf("%s: %v", tc.settings, err)
		}
		if got != tc.want {
			t.Fatalf("%s: maxContextTokens = %d, want %d", tc.settings, got, tc.want)
		}
	}
	// Model override applies only to the matching model; without a model or for another model, disableMaxContextCap removes the cap.
	overrideSM := settingsManagerOf(t, `{"compaction":{"disableMaxContextCap":true,"modelOverrides":{"provider/model-1000000":{"maxContextTokens":80000}}}}`)
	if got, err := overrideSM.GetCompactionMaxContextTokens(); err != nil || got != 0 {
		t.Fatalf("disableMaxContextCap without model = %d, %v; want 0", got, err)
	}
	otherModel := &ai.Model{ID: "other-model", Provider: cycleTestProvider{id: "provider"}}
	if got, err := overrideSM.GetCompactionMaxContextTokens(otherModel); err != nil || got != 0 {
		t.Fatalf("disableMaxContextCap for other model = %d, %v; want 0", got, err)
	}
	// disableMaxContextCap must preserve scaleWithContextWindow == true.
	if summaryMax, scale, err := settingsManagerOf(t, `{"compaction":{"disableMaxContextCap":true}}`).GetCompactionSummaryMaxTokens(model); err != nil || summaryMax != 0 || !scale {
		t.Fatalf("disableMaxContextCap GetCompactionSummaryMaxTokens = (%d, %v, %v), want (0, true, nil)", summaryMax, scale, err)
	}
	for _, invalid := range []string{
		`{"compaction":{"maxContextTokens":0}}`,
		`{"compaction":{"maxContextTokens":"many"}}`,
		`{"compaction":{"modelOverrides":{"provider/model-1000000":{"maxContextTokens":1.5}}}}`,
	} {
		_, err := settingsManagerOf(t, invalid).GetCompactionMaxContextTokens(model)
		if err == nil || !strings.Contains(err.Error(), "maxContextTokens setting:") || !strings.HasSuffix(err.Error(), "Expected an integer from 1 to 9007199254740991.") {
			t.Fatalf("%s: error %v", invalid, err)
		}
	}
	// The setting survives a write of the settings.
	var settings Settings
	if err := json.Unmarshal([]byte(`{"compaction":{"maxContextTokens":90000}}`), &settings); err != nil {
		t.Fatal(err)
	}
	if raw, err := json.Marshal(settings); err != nil || !strings.Contains(string(raw), `"maxContextTokens":90000`) {
		t.Fatalf("written settings %s (%v)", raw, err)
	}
}

func readPersistedCompactionObject(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	comp, _ := root["compaction"].(map[string]any)
	return comp
}

// µPi: guards SettingsManager compaction token setters and the /settings "compaction-limit" row,
// including 0 ("model window" = no cap via disableMaxContextCap without writing reserveTokens), custom values, and persistence across reloads.
func TestSetCompactionTokenSettersAndSettingsRow(t *testing.T) {
	dir := t.TempDir()
	sm := NewSettingsManager(dir, dir)
	settingsPath := filepath.Join(dir, "settings.json")

	if err := sm.SetCompactionMaxContextTokens(250_000); err != nil {
		t.Fatalf("SetCompactionMaxContextTokens(250000): %v", err)
	}
	if got, err := sm.GetCompactionMaxContextTokens(); err != nil || got != 250_000 {
		t.Fatalf("GetCompactionMaxContextTokens() = %d, %v; want 250000", got, err)
	}
	// Custom value stays in the /settings cycle list and formats cleanly.
	rows, _ := settingsRowsFor(t, sm)
	row, ok := rows["compaction-limit"]
	if !ok {
		t.Fatal("missing compaction-limit row in /settings")
	}
	if row.CurrentValue != "250k" {
		t.Fatalf("compaction-limit CurrentValue = %q, want 250k", row.CurrentValue)
	}

	// Setting 0 removes the cap ("model window") via disableMaxContextCap: true without writing invalid maxContextTokens: 0 or synthetic reserveTokens.
	if err := sm.SetCompactionMaxContextTokens(0); err != nil {
		t.Fatalf("SetCompactionMaxContextTokens(0): %v", err)
	}
	compJSON := readPersistedCompactionObject(t, settingsPath)
	if compJSON["disableMaxContextCap"] != true {
		t.Fatalf("persisted compaction after 0 = %+v, want disableMaxContextCap=true", compJSON)
	}
	if _, hasMax := compJSON["maxContextTokens"]; hasMax {
		t.Fatalf("persisted compaction after 0 unexpectedly contains maxContextTokens: %+v", compJSON)
	}
	if _, hasReserve := compJSON["reserveTokens"]; hasReserve {
		t.Fatalf("persisted compaction after 0 unexpectedly wrote synthetic reserveTokens: %+v", compJSON)
	}

	reloaded := NewSettingsManager(dir, dir)
	if got, err := reloaded.GetCompactionMaxContextTokens(); err != nil || got != 0 {
		t.Fatalf("reloaded GetCompactionMaxContextTokens() = %d, %v; want 0", got, err)
	}
	if summaryMax, scale, err := reloaded.GetCompactionSummaryMaxTokens(); err != nil || summaryMax != 0 || !scale {
		t.Fatalf("reloaded GetCompactionSummaryMaxTokens() = (%d, %v, %v), want (0, true, nil)", summaryMax, scale, err)
	}
	rows, _ = settingsRowsFor(t, reloaded)
	if got := rows["compaction-limit"].CurrentValue; got != "model window" {
		t.Fatalf("reloaded compaction-limit CurrentValue = %q, want %q", got, "model window")
	}

	// Setting a positive limit again restores the cap, clears disableMaxContextCap, and keeps summary window scaling enabled.
	if err := reloaded.SetCompactionMaxContextTokens(96_000); err != nil {
		t.Fatalf("SetCompactionMaxContextTokens(96000): %v", err)
	}
	compJSON = readPersistedCompactionObject(t, settingsPath)
	if compJSON["maxContextTokens"] != float64(96_000) {
		t.Fatalf("persisted compaction after 96000 = %+v, want maxContextTokens=96000", compJSON)
	}
	if _, hasDisable := compJSON["disableMaxContextCap"]; hasDisable {
		t.Fatalf("persisted compaction after 96000 still contains disableMaxContextCap: %+v", compJSON)
	}
	if summaryMax, scale, err := reloaded.GetCompactionSummaryMaxTokens(); err != nil || summaryMax != 0 || !scale {
		t.Fatalf("GetCompactionSummaryMaxTokens after 96000 = (%d, %v, %v), want (0, true, nil)", summaryMax, scale, err)
	}

	if err := reloaded.SetCompactionReserveTokens(12_000); err != nil {
		t.Fatalf("SetCompactionReserveTokens(12000): %v", err)
	}
	if err := reloaded.SetCompactionKeepRecentTokens(15_000); err != nil {
		t.Fatalf("SetCompactionKeepRecentTokens(15000): %v", err)
	}
	final := NewSettingsManager(dir, dir)
	if got, err := final.GetCompactionMaxContextTokens(); err != nil || got != 96_000 {
		t.Fatalf("final maxContextTokens = %d, %v; want 96000", got, err)
	}
	cfg, err := final.GetCompactionSettings()
	if err != nil {
		t.Fatalf("final GetCompactionSettings: %v", err)
	}
	if cfg.ReserveTokens != 12_000 || cfg.KeepRecentTokens != 15_000 {
		t.Fatalf("final compaction settings = %+v, want reserve=12000 keepRecent=15000", cfg)
	}

	if err := final.SetCompactionMaxContextTokens(-1); err == nil {
		t.Fatal("expected error for negative maxContextTokens")
	}
	if err := final.SetCompactionReserveTokens(-1); err == nil {
		t.Fatal("expected error for negative reserveTokens")
	}
	if err := final.SetCompactionKeepRecentTokens(-1); err == nil {
		t.Fatal("expected error for negative keepRecentTokens")
	}
}

// µPi: guards global+project layer merging, deep-clone isolation, and persistence cleanup for compaction.disableMaxContextCap.
func TestCompactionDisableMaxContextCapLayerMergeAndClone(t *testing.T) {
	mergeCases := []struct {
		name      string
		global    string
		project   string
		wantCap   int
		wantScale bool
	}{
		{
			name:      "global cap overridden by project disableMaxContextCap true",
			global:    `{"compaction":{"maxContextTokens":256000}}`,
			project:   `{"compaction":{"disableMaxContextCap":true}}`,
			wantCap:   0,
			wantScale: true,
		},
		{
			name:      "global cap overridden by project maxContextTokens null plus disableMaxContextCap true",
			global:    `{"compaction":{"maxContextTokens":256000}}`,
			project:   `{"compaction":{"maxContextTokens":null,"disableMaxContextCap":true}}`,
			wantCap:   0,
			wantScale: true,
		},
		{
			name:      "global cap cleared back to default by project maxContextTokens null",
			global:    `{"compaction":{"maxContextTokens":256000}}`,
			project:   `{"compaction":{"maxContextTokens":null}}`,
			wantCap:   defaultMaxContextTokens,
			wantScale: true,
		},
		{
			name:      "global disableMaxContextCap overridden by project maxContextTokens",
			global:    `{"compaction":{"disableMaxContextCap":true}}`,
			project:   `{"compaction":{"maxContextTokens":200000}}`,
			wantCap:   200000,
			wantScale: true,
		},
		{
			name:      "global disableMaxContextCap overridden by project maxContextTokens plus disableMaxContextCap null",
			global:    `{"compaction":{"disableMaxContextCap":true}}`,
			project:   `{"compaction":{"maxContextTokens":200000,"disableMaxContextCap":null}}`,
			wantCap:   200000,
			wantScale: true,
		},
		{
			name:      "global disableMaxContextCap overridden by project disableMaxContextCap false",
			global:    `{"compaction":{"disableMaxContextCap":true}}`,
			project:   `{"compaction":{"disableMaxContextCap":false}}`,
			wantCap:   defaultMaxContextTokens,
			wantScale: true,
		},
		{
			name:      "global disableMaxContextCap cleared by project disableMaxContextCap null",
			global:    `{"compaction":{"disableMaxContextCap":true}}`,
			project:   `{"compaction":{"disableMaxContextCap":null}}`,
			wantCap:   defaultMaxContextTokens,
			wantScale: true,
		},
		{
			name:      "global disableMaxContextCap preserved when project sets unrelated compaction key",
			global:    `{"compaction":{"disableMaxContextCap":true}}`,
			project:   `{"compaction":{"enabled":false}}`,
			wantCap:   0,
			wantScale: true,
		},
		{
			name:      "same-layer project explicit maxContextTokens beats disableMaxContextCap true",
			global:    `{"compaction":{"maxContextTokens":256000}}`,
			project:   `{"compaction":{"maxContextTokens":200000,"disableMaxContextCap":true}}`,
			wantCap:   200000,
			wantScale: true,
		},
		// µPi: project disableMaxContextCap: true uniformly clears inherited global invalid maxContextTokens (numeric or non-numeric).
		{
			name:      "global invalid string maxContextTokens overridden by project disableMaxContextCap true",
			global:    `{"compaction":{"maxContextTokens":"many"}}`,
			project:   `{"compaction":{"disableMaxContextCap":true}}`,
			wantCap:   0,
			wantScale: true,
		},
		{
			name:      "global invalid zero maxContextTokens overridden by project disableMaxContextCap true",
			global:    `{"compaction":{"maxContextTokens":0}}`,
			project:   `{"compaction":{"disableMaxContextCap":true}}`,
			wantCap:   0,
			wantScale: true,
		},
		{
			name:      "global invalid string maxContextTokens overridden by project maxContextTokens null plus disableMaxContextCap true",
			global:    `{"compaction":{"maxContextTokens":"many"}}`,
			project:   `{"compaction":{"maxContextTokens":null,"disableMaxContextCap":true}}`,
			wantCap:   0,
			wantScale: true,
		},
	}

	for _, tc := range mergeCases {
		t.Run(tc.name, func(t *testing.T) {
			sm := writeSettingsLayers(t, tc.global, tc.project)
			gotCap, err := sm.GetCompactionMaxContextTokens()
			if err != nil {
				t.Fatalf("GetCompactionMaxContextTokens error: %v", err)
			}
			if gotCap != tc.wantCap {
				t.Fatalf("GetCompactionMaxContextTokens = %d, want %d", gotCap, tc.wantCap)
			}
			_, scale, err := sm.GetCompactionSummaryMaxTokens()
			if err != nil {
				t.Fatalf("GetCompactionSummaryMaxTokens error: %v", err)
			}
			if scale != tc.wantScale {
				t.Fatalf("GetCompactionSummaryMaxTokens scale = %v, want %v", scale, tc.wantScale)
			}
		})
	}

	// µPi: same-layer project invalid maxContextTokens must still fail validation even when disableMaxContextCap is true.
	invalidProjectCases := []struct {
		name    string
		global  string
		project string
	}{
		{
			name:    "same-layer project invalid string maxContextTokens with disableMaxContextCap true",
			global:  `{"compaction":{"maxContextTokens":256000}}`,
			project: `{"compaction":{"maxContextTokens":"many","disableMaxContextCap":true}}`,
		},
		{
			name:    "same-layer project invalid zero maxContextTokens with disableMaxContextCap true",
			global:  `{"compaction":{"maxContextTokens":256000}}`,
			project: `{"compaction":{"maxContextTokens":0,"disableMaxContextCap":true}}`,
		},
	}
	for _, tc := range invalidProjectCases {
		t.Run(tc.name, func(t *testing.T) {
			sm := writeSettingsLayers(t, tc.global, tc.project)
			_, err := sm.GetCompactionMaxContextTokens()
			if err == nil || !strings.Contains(err.Error(), "maxContextTokens setting:") || !strings.HasSuffix(err.Error(), "Expected an integer from 1 to 9007199254740991.") {
				t.Fatalf("GetCompactionMaxContextTokens error = %v, want maxContextTokens validation error", err)
			}
		})
	}

	t.Run("deep clone isolation for DisableMaxContextCap", func(t *testing.T) {
		sm := settingsManagerOf(t, `{"compaction":{"disableMaxContextCap":true}}`)
		snap := sm.Get()
		if snap.Compaction == nil || snap.Compaction.DisableMaxContextCap == nil || !*snap.Compaction.DisableMaxContextCap {
			t.Fatalf("unexpected cloned compaction settings: %+v", snap.Compaction)
		}
		*snap.Compaction.DisableMaxContextCap = false
		if got, err := sm.GetCompactionMaxContextTokens(); err != nil || got != 0 {
			t.Fatalf("mutating Get() clone altered manager state: got %d, %v; want 0", got, err)
		}
	})

	for _, tc := range []struct {
		name    string
		initial string
	}{
		{name: "maxContextTokens null plus disableMaxContextCap true", initial: `{"compaction":{"maxContextTokens":null,"disableMaxContextCap":true}}`},
		{name: "disableMaxContextCap null", initial: `{"compaction":{"disableMaxContextCap":null}}`},
	} {
		t.Run("persistence cleanup from "+tc.name, func(t *testing.T) {
			agentDir, cwd := t.TempDir(), t.TempDir()
			settingsPath := filepath.Join(agentDir, "settings.json")
			if err := os.WriteFile(settingsPath, []byte(tc.initial), 0o644); err != nil {
				t.Fatal(err)
			}
			sm := NewSettingsManager(cwd, agentDir)
			if err := sm.SetCompactionMaxContextTokens(256_000); err != nil {
				t.Fatalf("SetCompactionMaxContextTokens(256000): %v", err)
			}
			compJSON := readPersistedCompactionObject(t, settingsPath)
			if compJSON["maxContextTokens"] != float64(256_000) {
				t.Fatalf("persisted compaction = %+v, want maxContextTokens=256000", compJSON)
			}
			if _, hasDisable := compJSON["disableMaxContextCap"]; hasDisable {
				t.Fatalf("persisted compaction still has disableMaxContextCap: %+v", compJSON)
			}
		})
	}
}

// µPi: guards compaction.maxContextPercent (1..100) parsing, range validation, and clearing the implicit 128k cap.
func TestCompactionMaxContextPercentSetting(t *testing.T) {
	sm := settingsManagerOf(t, `{"compaction":{"maxContextPercent":80}}`)
	if gotPct, err := sm.GetCompactionMaxContextPercent(); err != nil || gotPct != 80 {
		t.Fatalf("GetCompactionMaxContextPercent() = %d, %v; want 80", gotPct, err)
	}
	if gotCap, err := sm.GetCompactionMaxContextTokens(); err != nil || gotCap != 0 {
		t.Fatalf("GetCompactionMaxContextTokens() = %d, %v; want 0 when maxContextPercent is set", gotCap, err)
	}
	for _, invalid := range []string{`{"compaction":{"maxContextPercent":0}}`, `{"compaction":{"maxContextPercent":101}}`, `{"compaction":{"maxContextPercent":50.5}}`} {
		if _, err := settingsManagerOf(t, invalid).GetCompactionMaxContextPercent(); err == nil {
			t.Fatalf("expected validation error for %s", invalid)
		}
	}
}
