// Package workflows implements microPi's native built-in workflow extension (builtin:workflows):
// ask_question, /grill-me, /plan, /goal, /hydra, /swarm, /autoresearch, and /teamwork.
package workflows

import (
	"encoding/json"

	"github.com/MichaelKinsy/PiG/coding"
)

const (
	// DefaultGoalMaxRounds leaves /goal continuation rounds unbounded by default (0 = no cap; opt in via workflows.goal.maxRounds).
	DefaultGoalMaxRounds = 0
	// DefaultAutoresearchMaxNudges leaves /autoresearch continuation nudges unbounded by default (0 = no cap; opt in via workflows.autoresearch.maxNudges).
	DefaultAutoresearchMaxNudges = 0
	// DefaultTeamworkHeartbeatSec is the Sentinel watchdog check interval in seconds.
	// µPi: lowered from 45s to 15s so idle orchestrators are nudged promptly.
	DefaultTeamworkHeartbeatSec = 15
	// DefaultTeamworkStallSec is how long an orchestrator may stall without progress before restart.
	DefaultTeamworkStallSec = 300
	// DefaultTeamworkMaxWorkers caps parallel worker subagents suggested to the orchestrator.
	DefaultTeamworkMaxWorkers = 4
	// DefaultSwarmMaxConcurrent caps simultaneously running worker units in /swarm.
	DefaultSwarmMaxConcurrent = 8
	// DefaultSwarmMaxRetries caps automatic retries for failed /swarm work units.
	DefaultSwarmMaxRetries = 1
)

// GoalConfig configures /goal autonomous loop guardrails.
type GoalConfig struct {
	MaxRounds        int     `json:"maxRounds,omitempty"`
	MaxDurationMin   int     `json:"maxDurationMin,omitempty"`
	MaxCostUSD       float64 `json:"maxCostUSD,omitempty"`
	MaxTokens        int     `json:"maxTokens,omitempty"`
	RunVerifierAgent *bool   `json:"runVerifierAgent,omitempty"`
}

// VerifierEnabled reports whether the independent verifier subagent runs on goal_complete (default true).
func (g GoalConfig) VerifierEnabled() bool {
	if g.RunVerifierAgent == nil {
		return true
	}
	return *g.RunVerifierAgent
}

// TeamworkConfig configures /teamwork Sentinel watchdog and worktree policies.
type TeamworkConfig struct {
	HeartbeatSec    int   `json:"heartbeatSec,omitempty"`
	StallSec        int   `json:"stallSec,omitempty"`
	MaxWorkers      int   `json:"maxWorkers,omitempty"`
	AutoSquashMerge *bool `json:"autoSquashMerge,omitempty"`
}

// AutoMergeEnabled reports whether the orchestrator auto squash-merges verified worktrees (default true).
func (t TeamworkConfig) AutoMergeEnabled() bool {
	if t.AutoSquashMerge == nil {
		return true
	}
	return *t.AutoSquashMerge
}

// SwarmConfig configures /swarm flat fan-out/fan-in parallel worker pool limits.
// µPi: clean-room /swarm workflow configuration.
type SwarmConfig struct {
	MaxConcurrent   int   `json:"maxConcurrent,omitempty"`
	MaxRetries      *int  `json:"maxRetries,omitempty"`
	RunAuditorAgent *bool `json:"runAuditorAgent,omitempty"`
}

// EffectiveMaxRetries returns the configured retry count (default DefaultSwarmMaxRetries; explicit 0 disables retries).
func (s SwarmConfig) EffectiveMaxRetries() int {
	if s.MaxRetries == nil {
		return DefaultSwarmMaxRetries
	}
	if *s.MaxRetries < 0 {
		return 0
	}
	return *s.MaxRetries
}

// AuditorEnabled reports whether an independent adversarial auditor runs on swarm_collect synthesis (default true).
func (s SwarmConfig) AuditorEnabled() bool {
	if s.RunAuditorAgent == nil {
		return true
	}
	return *s.RunAuditorAgent
}

// AutoresearchConfig configures /autoresearch autonomous loop guardrails.
type AutoresearchConfig struct {
	MaxNudges int `json:"maxNudges,omitempty"`
}

// HydraConfig configures /hydra multi-agent research defaults.
type HydraConfig struct {
	DefaultPeers int `json:"defaultPeers,omitempty"`
	// PeerRoutes, when non-empty, makes /architect Phase 1 fan out one
	// discovery peer per listed capacity-gate route, each with the
	// identical brief and an explicit host pin. Peers queue on a full
	// route instead of rebalancing — capacity is deliberately ignored so
	// every configured model gets the same question and a different
	// opinion. Empty (default) keeps the peer-count behaviour.
	PeerRoutes []string `json:"peerRoutes,omitempty"`
}

// Config holds user/project settings under the top-level "workflows" key in settings.json.
type Config struct {
	Goal         GoalConfig         `json:"goal,omitempty"`
	Autoresearch AutoresearchConfig `json:"autoresearch,omitempty"`
	Teamwork     TeamworkConfig     `json:"teamwork,omitempty"`
	Swarm        SwarmConfig        `json:"swarm,omitempty"`
	Hydra        HydraConfig        `json:"hydra,omitempty"`
}

// DefaultConfig returns the default workflow settings.
func DefaultConfig() Config {
	defaultRetries := DefaultSwarmMaxRetries
	return Config{
		Goal: GoalConfig{
			MaxRounds: DefaultGoalMaxRounds,
		},
		Teamwork: TeamworkConfig{
			HeartbeatSec: DefaultTeamworkHeartbeatSec,
			StallSec:     DefaultTeamworkStallSec,
			MaxWorkers:   DefaultTeamworkMaxWorkers,
		},
		Swarm: SwarmConfig{
			MaxConcurrent: DefaultSwarmMaxConcurrent,
			MaxRetries:    &defaultRetries,
		},
	}
}

// LoadConfig reads the "workflows" block from SettingsManager, falling back to DefaultConfig.
func LoadConfig(sm *coding.SettingsManager) Config {
	cfg := DefaultConfig()
	if sm == nil {
		return cfg
	}
	extSettings := sm.ExtensionSettings()
	raw, ok := extSettings["workflows"]
	if !ok || raw == nil {
		return cfg
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return cfg
	}
	var parsed Config
	if err := json.Unmarshal(data, &parsed); err != nil {
		return cfg
	}
	if parsed.Goal.MaxRounds > 0 {
		cfg.Goal.MaxRounds = parsed.Goal.MaxRounds
	}
	if parsed.Goal.MaxDurationMin > 0 {
		cfg.Goal.MaxDurationMin = parsed.Goal.MaxDurationMin
	}
	if parsed.Goal.MaxCostUSD > 0 {
		cfg.Goal.MaxCostUSD = parsed.Goal.MaxCostUSD
	}
	if parsed.Goal.MaxTokens > 0 {
		cfg.Goal.MaxTokens = parsed.Goal.MaxTokens
	}
	if parsed.Goal.RunVerifierAgent != nil {
		cfg.Goal.RunVerifierAgent = parsed.Goal.RunVerifierAgent
	}
	if parsed.Autoresearch.MaxNudges > 0 {
		cfg.Autoresearch.MaxNudges = parsed.Autoresearch.MaxNudges
	}
	if parsed.Teamwork.HeartbeatSec > 0 {
		cfg.Teamwork.HeartbeatSec = parsed.Teamwork.HeartbeatSec
	}
	if parsed.Teamwork.StallSec > 0 {
		cfg.Teamwork.StallSec = parsed.Teamwork.StallSec
	}
	if parsed.Teamwork.MaxWorkers > 0 {
		cfg.Teamwork.MaxWorkers = parsed.Teamwork.MaxWorkers
	}
	if parsed.Teamwork.AutoSquashMerge != nil {
		cfg.Teamwork.AutoSquashMerge = parsed.Teamwork.AutoSquashMerge
	}
	if parsed.Swarm.MaxConcurrent > 0 {
		cfg.Swarm.MaxConcurrent = parsed.Swarm.MaxConcurrent
	}
	if parsed.Swarm.MaxRetries != nil && *parsed.Swarm.MaxRetries >= 0 {
		v := *parsed.Swarm.MaxRetries
		cfg.Swarm.MaxRetries = &v
	}
	if parsed.Swarm.RunAuditorAgent != nil {
		cfg.Swarm.RunAuditorAgent = parsed.Swarm.RunAuditorAgent
	}
	if parsed.Hydra.DefaultPeers >= 2 && parsed.Hydra.DefaultPeers <= 8 {
		cfg.Hydra.DefaultPeers = parsed.Hydra.DefaultPeers
	}
	if len(parsed.Hydra.PeerRoutes) > 0 {
		cfg.Hydra.PeerRoutes = parsed.Hydra.PeerRoutes
	}
	return cfg
}
