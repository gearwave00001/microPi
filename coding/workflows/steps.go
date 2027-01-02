package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

const maxLiveSteps = 12

type stepInputItem struct {
	Title   string `json:"title"`
	Content string `json:"content,omitempty"`
	Task    string `json:"task,omitempty"`
	Status  string `json:"status"`
}

type updateStepsParams struct {
	Action string          `json:"action,omitempty"` // "write" (default) or "read"
	Steps  []stepInputItem `json:"steps"`
	Todos  []stepInputItem `json:"todos,omitempty"` // alias for Vibe/todo-trained models
}

func normalizeStepStatus(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pending", "todo", "open":
		return "pending", true
	case "in_progress", "in-progress", "active", "running", "doing":
		return "in_progress", true
	case "done", "completed", "complete":
		return "done", true
	case "skipped", "cancelled", "canceled":
		return "skipped", true
	case "failed", "error":
		return "failed", true
	default:
		return "", false
	}
}

func formatStepsChecklist(steps []coding.StepSnapshot) string {
	if len(steps) == 0 {
		return "No steps recorded yet."
	}
	done := 0
	for _, st := range steps {
		if st.Status == "done" || st.Status == "skipped" {
			done++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Steps (%d/%d complete):", done, len(steps))
	for i, st := range steps {
		mark := "[ ]"
		switch st.Status {
		case "done":
			mark = "[x]"
		case "in_progress":
			mark = "[>]"
		case "skipped":
			mark = "[-]"
		case "failed":
			mark = "[!]"
		}
		fmt.Fprintf(&b, "\n- %s %d. %s", mark, i+1, st.Title)
	}
	return b.String()
}

func prepareUpdateStepsArgs(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw, nil
	}
	changed := false
	if _, hasSteps := obj["steps"]; !hasSteps {
		if todos, hasTodos := obj["todos"]; hasTodos {
			obj["steps"] = todos
			delete(obj, "todos")
			changed = true
		}
	}
	if list, ok := obj["steps"].([]any); ok {
		for _, elem := range list {
			item, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := item["title"].(string); strings.TrimSpace(t) == "" {
				if c, _ := item["content"].(string); strings.TrimSpace(c) != "" {
					item["title"] = c
					delete(item, "content")
					changed = true
				} else if tk, _ := item["task"].(string); strings.TrimSpace(tk) != "" {
					item["title"] = tk
					delete(item, "task")
					changed = true
				}
			}
			if st, ok := item["status"].(string); ok {
				if norm, valid := normalizeStepStatus(st); valid && norm != st {
					item["status"] = norm
					changed = true
				}
			}
		}
	}
	if !changed {
		return raw, nil
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return raw, nil
	}
	return encoded, nil
}

func updateStepsTool(pi extension.API) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:  "update_steps",
		Label: "Update Steps",
		Description: "Manage a live todo/step checklist (1-12 items) shown in the TUI status bar and Desktop UI for multi-step tasks. " +
			"Call with `steps` to publish or replace the full ordered list (keep only one item `in_progress` at a time and mark completed ones `done`), " +
			"or with `action: \"read\"` to inspect the current checklist.",
		PromptSnippet: "Track multi-step todo/step progress live (write full list or action:\"read\").",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": ["write", "read"],
      "description": "Defaults to \"write\". Use \"read\" to inspect the current checklist without modifying it."
    },
    "steps": {
      "type": "array",
      "minItems": 1,
      "maxItems": 12,
      "items": {
        "type": "object",
        "required": ["title", "status"],
        "properties": {
          "title": {"type": "string", "description": "Short imperative step title"},
          "status": {"type": "string", "enum": ["pending", "in_progress", "done", "skipped", "failed"]}
        }
      }
    }
  }
}`),
		ExecutionMode:    "sequential",
		DefaultActive:    new(true),
		PrepareArguments: prepareUpdateStepsArgs,
		Execute: func(ctx context.Context, _ string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var p updateStepsParams
			if err := json.Unmarshal(params, &p); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid params: %w", err)
			}
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			action := strings.ToLower(strings.TrimSpace(p.Action))
			if action == "read" {
				ctrl.mu.Lock()
				if ctrl.disposed {
					ctrl.mu.Unlock()
					return extension.AgentToolResult{}, errors.New("workflow controller disposed")
				}
				cur := append([]coding.StepSnapshot(nil), ctrl.steps...)
				ctrl.mu.Unlock()
				return extension.AgentToolResult{
					Content: []ai.ToolResultMessageContent{
						ai.TextContent{Text: formatStepsChecklist(cur)},
					},
				}, nil
			}
			if action != "" && action != "write" {
				return extension.AgentToolResult{}, fmt.Errorf("invalid action %q: must be \"write\" or \"read\"", p.Action)
			}
			rawSteps := p.Steps
			if len(rawSteps) == 0 && len(p.Todos) > 0 {
				rawSteps = p.Todos
			}
			if len(rawSteps) == 0 || len(rawSteps) > maxLiveSteps {
				return extension.AgentToolResult{}, fmt.Errorf("steps must contain between 1 and %d items", maxLiveSteps)
			}
			cleaned := make([]coding.StepSnapshot, len(rawSteps))
			for i, st := range rawSteps {
				title := strings.TrimSpace(st.Title)
				if title == "" {
					title = strings.TrimSpace(st.Content)
				}
				if title == "" {
					title = strings.TrimSpace(st.Task)
				}
				if title == "" {
					return extension.AgentToolResult{}, fmt.Errorf("steps[%d].title must not be empty", i)
				}
				status, ok := normalizeStepStatus(st.Status)
				if !ok {
					return extension.AgentToolResult{}, fmt.Errorf("steps[%d].status %q must be one of: pending, in_progress, done, skipped, failed", i, st.Status)
				}
				cleaned[i] = coding.StepSnapshot{Title: title, Status: status}
			}
			ctrl.mu.Lock()
			if ctrl.disposed {
				ctrl.mu.Unlock()
				return extension.AgentToolResult{}, errors.New("workflow controller disposed")
			}
			ctrl.steps = cleaned
			ctrl.mu.Unlock()
			ctrl.notify()

			return extension.AgentToolResult{
				Content: []ai.ToolResultMessageContent{
					ai.TextContent{Text: "Updated " + formatStepsChecklist(cleaned)},
				},
			}, nil
		},
	}
}
