// SPDX-License-Identifier: MIT

package ai

import (
	"slices"
	"testing"
)

func TestDeepSeekV41BuiltInModelsSupportMaxThinking(t *testing.T) {
	checked := 0
	for _, gm := range GeneratedModels {
		if !gm.Reasoning || !isDeepSeekV41Model(gm.ID, gm.DisplayName) {
			continue
		}
		if gm.Compat != nil && gm.Compat.SupportsReasoningEffort != nil && !*gm.Compat.SupportsReasoningEffort {
			continue
		}
		checked++
		m := mustGeneratedModel(t, gm.Provider, gm.ID)
		levels := GetSupportedThinkingLevels(m.ToModel())
		if !slices.Contains(levels, ThinkingMax) {
			t.Errorf("DeepSeek V4.1 model %s/%s missing ThinkingMax in supported levels %v", gm.Provider, gm.ID, levels)
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one built-in DeepSeek V4.1 reasoning model")
	}
}
