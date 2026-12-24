package subagents

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

func writeAgentSettings(t *testing.T, body string) *codingagent.SettingsManager {
	t.Helper()
	cwd := t.TempDir()
	agentDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return codingagent.NewSettingsManager(cwd, agentDir)
}

func TestLoadConfigParsesCapacityGateRoutes(t *testing.T) {
	sm := writeAgentSettings(t, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"sharedLedgerPath": "/tmp/shared-ledger.db",
				"leadRoute": "ws227",
				"leadSubagentMax": 2,
				"routes": [
					{"name": "ws222", "provider": "ws222", "model": "mistral5[1m]", "target": "local", "maxConcurrent": 4, "capacityMode": "hard"},
					{"name": "claude-frontier", "provider": "anthropic", "model": "claude-opus-4-8", "target": "api", "capacityMode": "none"}
				]
			}
		}
	}`)
	cfg := LoadConfig(sm)
	if !cfg.CapacityGate.Enabled {
		t.Fatal("capacityGate.enabled not parsed")
	}
	if cfg.CapacityGate.LeadRoute != "ws227" {
		t.Fatalf("leadRoute = %q, want ws227", cfg.CapacityGate.LeadRoute)
	}
	if got := cfg.CapacityGate.LeadSubagentMaxOrDefault(); got != 2 {
		t.Fatalf("LeadSubagentMaxOrDefault = %d, want 2", got)
	}
	if len(cfg.CapacityGate.Routes) != 2 {
		t.Fatalf("routes = %d, want 2", len(cfg.CapacityGate.Routes))
	}
	ws222 := cfg.CapacityGate.Routes[0]
	if ws222.MaxConcurrent != 4 || !ws222.IsHard() {
		t.Fatalf("ws222 route = %+v, want hard cap 4", ws222)
	}
	cloud := cfg.CapacityGate.Routes[1]
	if cloud.IsHard() {
		t.Fatalf("cloud route = %+v, want capacityMode none", cloud)
	}
}

func TestNormalizeCapacityGateDefaults(t *testing.T) {
	g := normalizeCapacityGate(CapacityGateConfig{
		Routes: []RouteSpec{{Name: " ws224 ", MaxConcurrent: 6}},
	})
	if len(g.Routes) != 1 {
		t.Fatalf("routes = %d, want 1", len(g.Routes))
	}
	r := g.Routes[0]
	if r.Name != "ws224" || r.Provider != "ws224" || r.Target != "ws224" {
		t.Fatalf("defaults not applied: %+v", r)
	}
	if r.CapacityMode != CapacityHard {
		t.Fatalf("CapacityMode = %q, want hard", r.CapacityMode)
	}
	// Uncapped routes keep MaxConcurrent 0 instead of the host default.
	g2 := normalizeCapacityGate(CapacityGateConfig{
		Routes: []RouteSpec{{Name: "cloud", CapacityMode: "none"}},
	})
	if g2.Routes[0].MaxConcurrent != 0 {
		t.Fatalf("none route MaxConcurrent = %d, want 0", g2.Routes[0].MaxConcurrent)
	}
	// Hard routes with no cap get the host default.
	g3 := normalizeCapacityGate(CapacityGateConfig{
		Routes: []RouteSpec{{Name: "local1"}},
	})
	if g3.Routes[0].MaxConcurrent != DefaultHostMaxConcurrent {
		t.Fatalf("hard route MaxConcurrent = %d, want %d", g3.Routes[0].MaxConcurrent, DefaultHostMaxConcurrent)
	}
}

func TestEffectiveRoutesDerivesFromHosts(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Hosts = []HostSpec{
		{Name: "ws222", Target: "local", MaxConcurrent: 4},
		{Name: "ws224", Target: "local", MaxConcurrent: 6},
	}
	routes := cfg.EffectiveRoutes()
	if len(routes) != 2 {
		t.Fatalf("derived routes = %d, want 2", len(routes))
	}
	if routes[0].Name != "ws222" || routes[0].MaxConcurrent != 4 || !routes[0].IsHard() {
		t.Fatalf("derived route = %+v, want ws222 hard cap 4", routes[0])
	}
	// Explicit routes win over derivation.
	cfg.CapacityGate.Routes = []RouteSpec{{Name: "explicit", CapacityMode: CapacityNone}}
	if got := cfg.EffectiveRoutes(); len(got) != 1 || got[0].Name != "explicit" {
		t.Fatalf("explicit routes not preferred: %+v", got)
	}
}

func TestLeadSubagentMaxOrDefault(t *testing.T) {
	if got := (CapacityGateConfig{}).LeadSubagentMaxOrDefault(); got != 1 {
		t.Fatalf("unset LeadSubagentMaxOrDefault = %d, want 1", got)
	}
	if got := (CapacityGateConfig{LeadSubagentMax: 2}).LeadSubagentMaxOrDefault(); got != 2 {
		t.Fatalf("LeadSubagentMaxOrDefault = %d, want 2", got)
	}
}

func TestLoadConfigGateOffByDefault(t *testing.T) {
	sm := writeAgentSettings(t, `{"subagents": {"maxConcurrent": 20}}`)
	cfg := LoadConfig(sm)
	if cfg.CapacityGate.Enabled {
		t.Fatal("gate enabled without capacityGate config")
	}
	if cfg.MaxConcurrent != 20 {
		t.Fatalf("MaxConcurrent = %d, want 20", cfg.MaxConcurrent)
	}
}