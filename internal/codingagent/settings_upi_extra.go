package codingagent

import (
	"encoding/json"
	"fmt"
	"strings"
)

// GetExtraPath reads a nested value from the effective merged settings (global + project)
// along the given JSON key path (e.g. "subagents", "maxConcurrent").
func (sm *SettingsManager) GetExtraPath(path ...string) (any, bool) {
	if sm == nil || len(path) == 0 {
		return nil, false
	}
	cur := any(map[string]any(sm.ExtensionSettings()))
	for _, key := range path {
		m, ok := cur.(map[string]any)
		if !ok || m == nil {
			return nil, false
		}
		next, exists := m[key]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// SetExtraPath writes (or deletes when value == nil) a nested JSON key inside
// the top-level Settings.extra map of global settings.json, preserving all sibling keys.
func (sm *SettingsManager) SetExtraPath(value any, path ...string) error {
	if sm == nil || len(path) == 0 {
		return fmt.Errorf("invalid settings path")
	}
	rootKey := path[0]
	return sm.UpdateGlobal(func(s *Settings) {
		if s.extra == nil {
			s.extra = map[string]json.RawMessage{}
		}
		if len(path) == 1 {
			if value == nil {
				delete(s.extra, rootKey)
				return
			}
			if encoded, err := json.Marshal(value); err == nil {
				s.extra[rootKey] = encoded
			}
			return
		}
		rootObj := map[string]any{}
		if raw, ok := s.extra[rootKey]; ok && len(raw) > 0 {
			_ = json.Unmarshal(raw, &rootObj)
		}
		setNestedMapValue(rootObj, path[1:], value)
		if len(rootObj) == 0 {
			delete(s.extra, rootKey)
			return
		}
		if encoded, err := json.Marshal(rootObj); err == nil {
			s.extra[rootKey] = encoded
		}
	})
}

func setNestedMapValue(obj map[string]any, keys []string, value any) {
	if len(keys) == 0 {
		return
	}
	k := keys[0]
	if len(keys) == 1 {
		if value == nil {
			delete(obj, k)
		} else {
			obj[k] = value
		}
		return
	}
	child, ok := obj[k].(map[string]any)
	if !ok || child == nil {
		if value == nil {
			return
		}
		child = map[string]any{}
		obj[k] = child
	}
	setNestedMapValue(child, keys[1:], value)
	if len(child) == 0 {
		delete(obj, k)
	}
}

// GetExtraBool returns a boolean at path, or fallback if unset/wrong type.
func (sm *SettingsManager) GetExtraBool(fallback bool, path ...string) bool {
	v, ok := sm.GetExtraPath(path...)
	if !ok {
		return fallback
	}
	b, ok := v.(bool)
	if !ok {
		return fallback
	}
	return b
}

// GetExtraInt returns an integer at path, or fallback if unset/wrong type.
func (sm *SettingsManager) GetExtraInt(fallback int, path ...string) int {
	v, ok := sm.GetExtraPath(path...)
	if !ok {
		return fallback
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return fallback
	}
}

// GetExtraString returns a trimmed string at path, or fallback if unset/empty.
func (sm *SettingsManager) GetExtraString(fallback string, path ...string) string {
	v, ok := sm.GetExtraPath(path...)
	if !ok {
		return fallback
	}
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return fallback
	}
	return strings.TrimSpace(s)
}

// GetLiveActivityExpanded reports whether µPi's Live Activity drawer starts expanded (default true).
func (sm *SettingsManager) GetLiveActivityExpanded() bool {
	return sm.GetExtraBool(true, "upi", "liveActivityExpanded")
}

// GetHubDefaultView reports whether µPi's Fullscreen Hub opens in "grid" or "list" view (default "grid").
func (sm *SettingsManager) GetHubDefaultView() string {
	v := strings.ToLower(sm.GetExtraString("grid", "upi", "hubDefaultView"))
	if v == "list" {
		return "list"
	}
	return "grid"
}

// GetDefaultMaxTokens reports the optional default session token budget (0 = off).
func (sm *SettingsManager) GetDefaultMaxTokens() int {
	v := sm.GetExtraInt(0, "upi", "maxTokens")
	if v < 0 {
		return 0
	}
	return v
}

// GetTokenMeterInterval reports how often µPi appends the 1-line resource meter
// to the model context on continuing tool turns: 1 = every turn (default),
// N > 1 = every N turns, 0 = disabled.
func (sm *SettingsManager) GetTokenMeterInterval() int {
	v := sm.GetExtraInt(1, "upi", "tokenMeterInterval")
	if v < 0 {
		return 0
	}
	return v
}

// GetTurnSnapshotsEnabled reports whether per-turn shadow-git snapshots for /undo
// are enabled (default true).
func (sm *SettingsManager) GetTurnSnapshotsEnabled() bool {
	return sm.GetExtraBool(true, "upi", "turnSnapshots")
}
