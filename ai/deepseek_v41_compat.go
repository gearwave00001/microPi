// SPDX-License-Identifier: MIT

package ai

import "strings"

// DeepSeek V4.1's official Jinja template maps "medium", "high", and "xhigh" all
// to Reasoning Effort 75/100 and only unlocks 100/100 on "max". Because
// model_utils.go strips both "xhigh" and "max" unless ThinkingLevelMap explicitly
// opts in, ensure every built-in DeepSeek V4.1 reasoning model that omits
// ThinkingLevelMap exposes "xhigh" and "max" (plus "off": "none").
func init() {
	applyDeepSeekV41ThinkingMap(GeneratedModels)
}

func isDeepSeekV41Model(id, displayName string) bool {
	lid := strings.ToLower(id)
	lname := strings.ToLower(displayName)
	return strings.Contains(lid, "deepseek-v4.1") ||
		strings.Contains(lid, "deepseek-v4p1") ||
		strings.Contains(lname, "deepseek v4.1")
}

func deepSeekV41ThinkingMap() map[ModelThinkingLevel]*string {
	off := "none"
	low := "low"
	med := "medium"
	high := "high"
	xhigh := "xhigh"
	maxLvl := "max"
	return map[ModelThinkingLevel]*string{
		ThinkingOff:     &off,
		ThinkingMinimal: nil,
		ThinkingLow:     &low,
		ThinkingMedium:  &med,
		ThinkingHigh:    &high,
		ThinkingXHigh:   &xhigh,
		ThinkingMax:     &maxLvl,
	}
}

func applyDeepSeekV41ThinkingMap(models []GeneratedModel) {
	for i := range models {
		m := &models[i]
		if !m.Reasoning || len(m.ThinkingLevelMap) > 0 {
			continue
		}
		if m.Compat != nil && m.Compat.SupportsReasoningEffort != nil && !*m.Compat.SupportsReasoningEffort {
			continue
		}
		if !isDeepSeekV41Model(m.ID, m.DisplayName) {
			continue
		}
		m.ThinkingLevelMap = deepSeekV41ThinkingMap()
	}
}
