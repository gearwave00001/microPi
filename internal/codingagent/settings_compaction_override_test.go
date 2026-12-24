package codingagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
)

func TestModelOverrideMaxContextPercentLifts128kDefault(t *testing.T) {
	agentDir := t.TempDir()
	cwd := t.TempDir()
	settingsPath := filepath.Join(agentDir, "settings.json")
	raw := `{
  "compaction": {
    "modelOverrides": {
      "openai/gpt-5": {
        "maxContextPercent": 80
      },
      "openai/gpt-null": {
        "maxContextPercent": null
      }
    }
  }
}`
	if err := os.WriteFile(settingsPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}

	sm := NewSettingsManager(cwd, agentDir)
	modOverride := (&ai.GeneratedModel{Provider: "openai", ID: "gpt-5"}).ToModel()
	modNull := (&ai.GeneratedModel{Provider: "openai", ID: "gpt-null"}).ToModel()
	modOther := (&ai.GeneratedModel{Provider: "anthropic", ID: "claude-4"}).ToModel()

	// Model with maxContextPercent override must lift the 128,000 default cap to 0.
	capTokens, err := sm.GetCompactionMaxContextTokens(modOverride)
	if err != nil {
		t.Fatalf("GetCompactionMaxContextTokens(gpt-5) error: %v", err)
	}
	if capTokens != 0 {
		t.Fatalf("GetCompactionMaxContextTokens(gpt-5) = %d, want 0 (lifted by modelOverrides.maxContextPercent)", capTokens)
	}
	pct, err := sm.GetCompactionMaxContextPercent(modOverride)
	if err != nil || pct != 80 {
		t.Fatalf("GetCompactionMaxContextPercent(gpt-5) = (%d, %v), want (80, nil)", pct, err)
	}

	// Model with explicit null maxContextPercent keeps the 128,000 default.
	capNull, err := sm.GetCompactionMaxContextTokens(modNull)
	if err != nil || capNull != defaultMaxContextTokens {
		t.Fatalf("GetCompactionMaxContextTokens(gpt-null) = (%d, %v), want (%d, nil)", capNull, err, defaultMaxContextTokens)
	}

	// Unrelated model without override still keeps the 128,000 default.
	capOther, err := sm.GetCompactionMaxContextTokens(modOther)
	if err != nil || capOther != defaultMaxContextTokens {
		t.Fatalf("GetCompactionMaxContextTokens(claude-4) = (%d, %v), want (%d, nil)", capOther, err, defaultMaxContextTokens)
	}
}

func TestRuntimeMaxContextTokensOverrideIsNonPersistent(t *testing.T) {
	agentDir := t.TempDir()
	cwd := t.TempDir()
	settingsPath := filepath.Join(agentDir, "settings.json")
	initial := `{"compaction":{"modelOverrides":{"openai/gpt-5":{"maxContextPercent":80}}}}`
	if err := os.WriteFile(settingsPath, []byte(initial), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}

	sm := NewSettingsManager(cwd, agentDir)
	mod := (&ai.GeneratedModel{Provider: "openai", ID: "gpt-5"}).ToModel()

	// Runtime override --max-context-tokens 64000 beats modelOverrides.maxContextPercent.
	sm.SetRuntimeMaxContextTokens(64000)
	capTokens, err := sm.GetCompactionMaxContextTokens(mod)
	if err != nil || capTokens != 64000 {
		t.Fatalf("GetCompactionMaxContextTokens = (%d, %v), want (64000, nil)", capTokens, err)
	}
	pct, err := sm.GetCompactionMaxContextPercent(mod)
	if err != nil || pct != 0 {
		t.Fatalf("GetCompactionMaxContextPercent = (%d, %v), want (0, nil)", pct, err)
	}

	// Runtime override --max-context-tokens 0 disables the cap completely.
	sm.SetRuntimeMaxContextTokens(0)
	capTokens, err = sm.GetCompactionMaxContextTokens(mod)
	if err != nil || capTokens != 0 {
		t.Fatalf("GetCompactionMaxContextTokens(0) = (%d, %v), want (0, nil)", capTokens, err)
	}

	// Verify settings.json was NOT modified on disk.
	after, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var gotJSON, wantJSON any
	_ = json.Unmarshal(after, &gotJSON)
	_ = json.Unmarshal([]byte(initial), &wantJSON)
	if string(after) != initial {
		t.Fatalf("settings.json was mutated by runtime override:\ngot:  %s\nwant: %s", string(after), initial)
	}
}
