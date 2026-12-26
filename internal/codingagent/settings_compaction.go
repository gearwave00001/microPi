// SPDX-FileCopyrightText: Copyright (c) 2025 Mario Zechner
// SPDX-License-Identifier: MIT

package codingagent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/jsnumber"
)

// Ports packages/coding-agent/src/core/settings-manager.ts (getCompactionTokenSetting).
// Authored invalid values survive loading and merging so only the getter for the selected model rejects them.
func readCompactionNumber(fields map[string]json.RawMessage, key string) *float64 {
	raw, ok := fields[key]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	var value float64
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	delete(fields, key)
	return &value
}

func (s *CompactionSettingsJSON) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*s = CompactionSettingsJSON{extra: fields}
	s.ReserveTokens = readCompactionNumber(fields, "reserveTokens")
	s.KeepRecentTokens = readCompactionNumber(fields, "keepRecentTokens")
	s.MaxContextTokens = readCompactionNumber(fields, "maxContextTokens")
	s.MaxContextPercent = readCompactionNumber(fields, "maxContextPercent")
	if raw, ok := fields["enabled"]; ok {
		if err := json.Unmarshal(raw, &s.Enabled); err != nil {
			return err
		}
		delete(fields, "enabled")
	}
	// µPi: preserve authored null for disableMaxContextCap so project/patch layers can clear an inherited global cap removal.
	if raw, ok := fields["disableMaxContextCap"]; ok {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			s.disableMaxContextCapNull = true
		} else if err := json.Unmarshal(raw, &s.DisableMaxContextCap); err != nil {
			return err
		}
		delete(fields, "disableMaxContextCap")
	}
	if raw, ok := fields["modelOverrides"]; ok {
		if err := json.Unmarshal(raw, &s.ModelOverrides); err != nil {
			return err
		}
		delete(fields, "modelOverrides")
	}
	return nil
}
func compactionNumberFields(extra map[string]json.RawMessage, reserve, recent, maxContext, maxContextPercent *float64) (map[string]json.RawMessage, error) {
	fields := maps.Clone(extra)
	if fields == nil {
		fields = make(map[string]json.RawMessage)
	}
	for key, value := range map[string]*float64{
		"reserveTokens":     reserve,
		"keepRecentTokens":  recent,
		"maxContextTokens":  maxContext,
		"maxContextPercent": maxContextPercent,
	} {
		if value != nil {
			raw, err := json.Marshal(*value)
			if err != nil {
				return nil, err
			}
			fields[key] = raw
		}
	}
	return fields, nil
}
func (s CompactionSettingsJSON) MarshalJSON() ([]byte, error) {
	fields, err := compactionNumberFields(s.extra, s.ReserveTokens, s.KeepRecentTokens, s.MaxContextTokens, s.MaxContextPercent)
	if err != nil {
		return nil, err
	}
	if s.Enabled != nil {
		raw, e := json.Marshal(*s.Enabled)
		if e != nil {
			return nil, e
		}
		fields["enabled"] = raw
	}
	// µPi: emit json.RawMessage directly so CompactionSettingsJSON.MarshalJSON keeps its nested json.Marshal count unchanged.
	switch {
	case s.DisableMaxContextCap != nil:
		if *s.DisableMaxContextCap {
			fields["disableMaxContextCap"] = json.RawMessage("true")
		} else {
			fields["disableMaxContextCap"] = json.RawMessage("false")
		}
	case s.disableMaxContextCapNull:
		fields["disableMaxContextCap"] = json.RawMessage("null")
	}
	if s.ModelOverrides != nil {
		raw, e := json.Marshal(s.ModelOverrides)
		if e != nil {
			return nil, e
		}
		fields["modelOverrides"] = raw
	}
	return json.Marshal(fields)
}
func (s *CompactionModelOverride) UnmarshalJSON(data []byte) error {
	*s = CompactionModelOverride{}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		s.invalidEntry = bytes.Clone(data)
		return nil
	}
	if err := json.Unmarshal(data, &s.extra); err != nil {
		return err
	}
	s.ReserveTokens = readCompactionNumber(s.extra, "reserveTokens")
	s.KeepRecentTokens = readCompactionNumber(s.extra, "keepRecentTokens")
	return nil
}
func (s CompactionModelOverride) MarshalJSON() ([]byte, error) {
	if s.invalidEntry != nil {
		return s.invalidEntry, nil
	}
	fields, err := compactionNumberFields(s.extra, s.ReserveTokens, s.KeepRecentTokens, nil, nil)
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

func compactionJSONText(raw json.RawMessage) string {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "null"
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	return jsStringValue(value)
}

// compactionNumberText is String(value), as Pi interpolates a configured number into text.
func compactionNumberText(value float64) string { return jsnumber.String(value) }

func validateCompactionToken(field string, value *float64, invalid json.RawMessage) error {
	if invalid != nil {
		return fmt.Errorf("Invalid %s setting: %s. Expected a non-negative safe integer.", field, compactionJSONText(invalid))
	}
	// upstream: packages/coding-agent/src/core/settings-manager.ts:getCompactionTokenSetting
	if value != nil && (math.IsNaN(*value) || math.IsInf(*value, 0) || math.Trunc(*value) != *value || *value < 0 || *value > (1<<53-1)) {
		return fmt.Errorf("Invalid %s setting: %s. Expected a non-negative safe integer.", field, compactionNumberText(*value))
	}
	return nil
}
func getCompactionTokenSetting(settings *CompactionSettingsJSON, field, provider, id string) (int, error) {
	result := defaultCompactionConfig.ReserveTokens
	if field == "keepRecentTokens" {
		result = defaultCompactionConfig.KeepRecentTokens
	}
	if settings == nil {
		return result, nil
	}
	ordinary := settings.ReserveTokens
	if field == "keepRecentTokens" {
		ordinary = settings.KeepRecentTokens
	}
	if err := validateCompactionToken("compaction."+field, ordinary, settings.extra[field]); err != nil {
		return 0, err
	}
	if ordinary != nil {
		result = int(*ordinary)
	}
	if provider == "" && id == "" {
		return result, nil
	}
	entry, ok := settings.ModelOverrides[provider+"/"+id]
	if !ok {
		return result, nil
	}
	path := fmt.Sprintf("compaction.modelOverrides[%q]", provider+"/"+id)
	if entry.invalidEntry != nil {
		return 0, fmt.Errorf("Invalid %s setting: %s. Expected an object.", path, compactionJSONText(entry.invalidEntry))
	}
	override := entry.ReserveTokens
	if field == "keepRecentTokens" {
		override = entry.KeepRecentTokens
	}
	if err := validateCompactionToken(path+"."+field, override, entry.extra[field]); err != nil {
		return 0, err
	}
	if override != nil {
		result = int(*override)
	}
	return result, nil
}

// defaultMaxContextTokens is 0 (no fixed token ceiling by default; auto-compaction
// defaults to defaultMaxContextPercent = 70% of the active model's context window).
const defaultMaxContextTokens = 0

// defaultMaxContextPercent is the default auto-compaction threshold as a percentage
// of the active model's context window while neither maxContextTokens, maxContextPercent,
// reserveTokens, nor disableMaxContextCap is explicitly set.
const defaultMaxContextPercent = 70

// getCompactionMaxContextTokens resolves compaction.maxContextTokens for the model through
// its override, the ordinary setting, then the default (0 = no fixed token cap; percent
// default applies instead).
func getCompactionMaxContextTokens(settings *CompactionSettingsJSON, provider, id string) (int, error) {
	if settings == nil {
		return defaultMaxContextTokens, nil
	}
	explicit, err := explicitCompactionRangeSetting(settings, "maxContextTokens", settings.MaxContextTokens, provider, id)
	if err != nil {
		return 0, err
	}
	switch {
	case explicit != nil:
		return int(*explicit), nil
	case settings.DisableMaxContextCap != nil && *settings.DisableMaxContextCap:
		return 0, nil
	case explicitCompactionMaxContextPercent(settings, provider, id):
		return 0, nil
	case explicitCompactionReserve(settings, provider, id):
		return 0, nil
	}
	return defaultMaxContextTokens, nil
}

// getCompactionMaxContextPercent resolves compaction.maxContextPercent (1..100, or 0 when disabled).
// Defaults to 70% of the active model's context window unless maxContextTokens, reserveTokens,
// or disableMaxContextCap is explicitly configured.
func getCompactionMaxContextPercent(settings *CompactionSettingsJSON, provider, id string) (int, error) {
	if settings == nil {
		return defaultMaxContextPercent, nil
	}
	explicit, err := explicitCompactionRangeSetting(settings, "maxContextPercent", settings.MaxContextPercent, provider, id)
	if err != nil {
		return 0, err
	}
	if explicit != nil {
		if *explicit < 1 || *explicit > 100 {
			return 0, fmt.Errorf("Invalid compaction.maxContextPercent setting: %s. Expected an integer from 1 to 100.", compactionNumberText(*explicit))
		}
		return int(*explicit), nil
	}
	// If the user explicitly disabled the cap or configured an explicit token cap / reserveTokens,
	// do not apply the 70% default on top.
	if settings.DisableMaxContextCap != nil && *settings.DisableMaxContextCap {
		return 0, nil
	}
	if explicitTokens, err := explicitCompactionRangeSetting(settings, "maxContextTokens", settings.MaxContextTokens, provider, id); err == nil && explicitTokens != nil {
		return 0, nil
	}
	if explicitCompactionReserve(settings, provider, id) {
		return 0, nil
	}
	return defaultMaxContextPercent, nil
}

// explicitCompactionMaxContextPercent reports whether maxContextPercent is set for the model,
// in its override or the ordinary setting (ignoring JSON null).
func explicitCompactionMaxContextPercent(settings *CompactionSettingsJSON, provider, id string) bool {
	if settings.MaxContextPercent != nil {
		return true
	}
	if raw := settings.extra["maxContextPercent"]; len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true
	}
	if provider == "" && id == "" {
		return false
	}
	entry, ok := settings.ModelOverrides[provider+"/"+id]
	if !ok || entry.invalidEntry != nil {
		return false
	}
	raw := entry.extra["maxContextPercent"]
	return len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// explicitCompactionReserve reports whether reserveTokens is set for the model, in its override or the ordinary setting, valid or not.
func explicitCompactionReserve(settings *CompactionSettingsJSON, provider, id string) bool {
	if settings.ReserveTokens != nil || settings.extra["reserveTokens"] != nil {
		return true
	}
	if provider == "" && id == "" {
		return false
	}
	entry, ok := settings.ModelOverrides[provider+"/"+id]
	return ok && entry.invalidEntry == nil && (entry.ReserveTokens != nil || entry.extra["reserveTokens"] != nil)
}

// explicitCompactionRangeSetting is the integer from 1 to Number.MAX_SAFE_INTEGER the user set for field, from the model's override or the
// ordinary setting (ordinary when the settings hold it as a field, else read from their other members); nil when neither sets it. µPi
// (settings-manager.ts getExplicitCompactionSetting with COMPACTION_SETTING_RANGES maxContextTokens and summaryMaxTokens).
func explicitCompactionRangeSetting(settings *CompactionSettingsJSON, field string, ordinary *float64, provider, id string) (*float64, error) {
	valid := func(value float64) bool {
		return !math.IsNaN(value) && !math.IsInf(value, 0) && math.Trunc(value) == value && value >= 1 && value <= (1<<53-1)
	}
	check := func(path string, value *float64, invalid json.RawMessage) error {
		const expected = "Expected an integer from 1 to 9007199254740991."
		if invalid != nil {
			return fmt.Errorf("Invalid %s setting: %s. %s", path, compactionJSONText(invalid), expected)
		}
		if value != nil && !valid(*value) {
			return fmt.Errorf("Invalid %s setting: %s. %s", path, compactionNumberText(*value), expected)
		}
		return nil
	}
	// readMember reads field from the members a settings object keeps as written.
	readMember := func(path string, members map[string]json.RawMessage) (*float64, error) {
		raw, present := members[field]
		if !present || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, nil
		}
		var value float64
		if json.Unmarshal(raw, &value) != nil {
			return nil, check(path, nil, raw)
		}
		if err := check(path, &value, nil); err != nil {
			return nil, err
		}
		return &value, nil
	}
	explicit := ordinary
	if ordinary != nil || field == "maxContextTokens" {
		// µPi: treat JSON null maxContextTokens as unset (matching readMember) while keeping 0 and non-numbers invalid.
		invalid := settings.extra[field]
		if bytes.Equal(bytes.TrimSpace(invalid), []byte("null")) {
			invalid = nil
		}
		if err := check("compaction."+field, ordinary, invalid); err != nil {
			return nil, err
		}
	} else {
		value, err := readMember("compaction."+field, settings.extra)
		if err != nil {
			return nil, err
		}
		explicit = value
	}
	if provider != "" || id != "" {
		if entry, ok := settings.ModelOverrides[provider+"/"+id]; ok {
			path := fmt.Sprintf("compaction.modelOverrides[%q]", provider+"/"+id)
			if entry.invalidEntry != nil {
				return nil, fmt.Errorf("Invalid %s setting: %s. Expected an object.", path, compactionJSONText(entry.invalidEntry))
			}
			// An override keeps these settings in its members as written (CompactionModelOverride.extra).
			value, err := readMember(path+"."+field, entry.extra)
			if err != nil {
				return nil, err
			}
			if value != nil {
				explicit = value
			}
		}
	}
	return explicit, nil
}

// GetCompactionSummaryMaxTokens resolves compaction.summaryMaxTokens for the optional model (0: unset, the cap is derived from
// reserveTokens), and whether that derived cap grows with the summarizer's context window: only while neither reserveTokens nor
// summaryMaxTokens is set. µPi (settings-manager.ts getCompactionSettings summaryMaxTokens, scaleSummaryWithContextWindow).
func (sm *SettingsManager) GetCompactionSummaryMaxTokens(model ...*ai.Model) (summaryMaxTokens int, scaleWithContextWindow bool, err error) {
	provider, id := compactionModelKey(model)
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	settings := sm.merged.Compaction
	if settings == nil {
		return 0, true, nil
	}
	explicit, err := explicitCompactionRangeSetting(settings, "summaryMaxTokens", nil, provider, id)
	if err != nil {
		return 0, false, err
	}
	if explicit != nil {
		return int(*explicit), false, nil
	}
	return 0, !explicitCompactionReserve(settings, provider, id), nil
}

func mergeCompactionNumber(current **float64, extra map[string]json.RawMessage, key string, incoming *float64, incomingExtra map[string]json.RawMessage) {
	if incoming != nil {
		*current = cloneFloatPtr(incoming)
		delete(extra, key)
	} else if raw, ok := incomingExtra[key]; ok {
		*current = nil
		extra[key] = bytes.Clone(raw)
	}
}

// µPi: preset choices for the /settings "Compaction limit" row (compaction.maxContextTokens).
// 0 means no cap (compact at model contextWindow - reserveTokens).
const compactionLimitModelWindowLabel = "model window"

var compactionLimitPresets = []int{32_000, 64_000, 96_000, 128_000, 200_000, 256_000, 400_000, 512_000, 1_000_000}

func formatCompactionLimit(tokens int) string {
	if tokens <= 0 {
		return compactionLimitModelWindowLabel
	}
	if tokens%1_000_000 == 0 {
		return strconv.Itoa(tokens/1_000_000) + "M"
	}
	if tokens%1_000 == 0 {
		return strconv.Itoa(tokens/1_000) + "k"
	}
	return strconv.Itoa(tokens)
}

func compactionLimitValues(current int) []string {
	counts := slices.Clone(compactionLimitPresets)
	if current > 0 && !slices.Contains(counts, current) {
		counts = append(counts, current)
		slices.Sort(counts)
	}
	values := make([]string, 0, len(counts)+1)
	for _, n := range counts {
		values = append(values, formatCompactionLimit(n))
	}
	return append(values, compactionLimitModelWindowLabel)
}

func parseCompactionLimit(value string) (int, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == compactionLimitModelWindowLabel {
		return 0, true
	}
	mult := 1
	if strings.HasSuffix(trimmed, "M") || strings.HasSuffix(trimmed, "m") {
		mult = 1_000_000
		trimmed = strings.TrimSpace(trimmed[:len(trimmed)-1])
	} else if strings.HasSuffix(trimmed, "k") || strings.HasSuffix(trimmed, "K") {
		mult = 1_000
		trimmed = strings.TrimSpace(trimmed[:len(trimmed)-1])
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n * mult, true
}
