package subagents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// ExtensionName is the built-in extension identifier (`builtin:subagents`).
const ExtensionName = "subagents"

// Factory returns the in-process ExtensionFactory for `builtin:subagents`.
func Factory() extension.ExtensionFactory {
	return func(pi extension.API) error {
		pi.OnSessionShutdown(func(ctx context.Context, _ extension.SessionShutdownEvent) error {
			if sess := coding.SessionFromContext(ctx); sess != nil {
				ReleaseSession(sess)
			}
			return nil
		})

		pi.RegisterTool(rootInvokeTool())
		pi.RegisterTool(rootSendMessageTool())
		pi.RegisterTool(rootManageTool())
		pi.RegisterTool(rootDefineTool())
		return nil
	}
}

// InlineExtension returns the NamedInlineExtension descriptor for `builtin:subagents`.
func InlineExtension() extension.NamedInlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Factory(),
		Replaceable: true,
		Builtin:     true,
	}
}

func managerFromCtx(ctx context.Context) (*Manager, error) {
	sess := coding.SessionFromContext(ctx)
	if sess == nil {
		return nil, errors.New("subagents require an active coding.Session")
	}
	mgr := ForSession(sess)
	if mgr == nil {
		return nil, errors.New("subagent hub is unavailable")
	}
	return mgr, nil
}

func textToolResult(text string, details any) extension.AgentToolResult {
	return extension.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}},
		Details: details,
	}
}

func rootInvokeTool() extension.ToolDefinition {
	roles := BuiltinRoleList()
	return extension.ToolDefinition{
		Name:          "invoke_subagent",
		Label:         "invoke_subagent",
		Description:   fmt.Sprintf("Launch one or more subagents asynchronously on the session hub (built-in roles: %s, or any custom role from define_subagent/.micropi/agents/*.md). Subagents run in parallel, stay idle after finishing, and automatically wake the parent via the hub when they report back.", roles),
		PromptSnippet: fmt.Sprintf("Launch parallel subagents (%s) via the hub.", roles),
		// µPi: discourage polling loops after async subagent launches.
		PromptGuidelines: []string{
			"After launching subagents with invoke_subagent (without wait: true), do not poll manage_subagents in a loop; continue other work or finish your turn and wait for their automatic hub message.",
		},
		Parameters: json.RawMessage(fmt.Sprintf(`{
			"type": "object",
			"properties": {
				"subagents": {
					"type": "array",
					"minItems": 1,
					"description": "Subagents to launch concurrently.",
					"items": {
						"type": "object",
						"properties": {
							"type_name": { "type": "string", "description": "Built-in or custom role name (%s)." },
							"role": { "type": "string", "description": "Short 2-5 word role title shown in the hub." },
							"prompt": { "type": "string", "description": "Clear, actionable task prompt for the subagent." },
							"model": { "type": "string", "description": "Optional model override: inherit (default), tier (fast|balanced|strong), or provider/modelId." },
							"thinking_level": { "type": "string", "description": "Optional thinking level override (off|minimal|low|medium|high|xhigh|max|inherit)." },
							"workspace": { "type": "string", "enum": ["inherit", "worktree"], "description": "Workspace isolation: inherit (shared cwd, default) or worktree (isolated git worktree branch)." },
							"host": { "type": "string", "description": "Optional execution host: inherit (default), local, auto (pick host with most free slots), a configured host name from subagents.hosts, or an SSH target (user@host:/dir)." },
							"fork": { "type": "boolean", "description": "Optional: if true, fork the parent session's completed-turn prefix and system/tool prefix for warm KV-cache reuse (defaults type_name to 'self')." },
							"verdict": { "type": "boolean", "description": "Judge mode: the subagent gets the verdict tool and ends its turn by recording a pass/fail decision. On wait: true the result carries the structured verdict field; on async hub reports the message starts with [verdict: pass|fail|none]. A subagent that ends without calling verdict is asked again; one that records none has not passed." }
						},
						"required": ["role", "prompt"]
					}
				},
				"wait": {
					"type": "boolean",
					"description": "Optional: if true, wait for the launched subagent(s) to finish their first turn before returning."
				}
			},
			"required": ["subagents"]
		}`, roles)),
		ExecutionMode: "parallel",
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			mgr, err := managerFromCtx(ctx)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return mgr.executeInvoke(ctx, jobs.RootAgentID, 0, args)
		},
	}
}

func rootSendMessageTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "send_message",
		Label:         "send_message",
		Description:   "Send a message to a running or idle subagent (by hub ID, e.g. sub1) or back to the root parent ('root') through the unified hub mailbox. Running recipients in active model generation are interrupted immediately to process the steer; recipients mid-tool-call receive it right after the active tool completes; idle recipients wake up automatically.",
		PromptSnippet: "Send an asynchronous hub message to a subagent ID or 'root'.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"recipient": { "type": "string", "description": "Target subagent ID (e.g. sub1) or 'root'." },
				"message": { "type": "string", "description": "Message body to deliver." }
			},
			"required": ["recipient", "message"]
		}`),
		ExecutionMode: "parallel",
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			mgr, err := managerFromCtx(ctx)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return mgr.executeSendMessage(jobs.RootAgentID, args)
		},
	}
}

func rootManageTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "manage_subagents",
		Label:         "manage_subagents",
		Description:   "Inspect or manage subagents on the hub: 'list' active/ended subagents, 'hosts' to inspect available execution hosts and free slots, 'migrate' to compact an idle subagent and move it to another host/model in one action, 'transcript' to read a subagent's recent transcript, 'kill' specific subagent IDs (and descendants) or queued-N IDs to cancel a queued task, or 'kill_all'.",
		PromptSnippet: "List subagents, check free hosts, migrate a subagent to another host/model, inspect transcripts, or stop subagents.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"action": { "type": "string", "enum": ["list", "hosts", "migrate", "transcript", "kill", "kill_all"] },
				"ids": { "type": "array", "items": { "type": "string" }, "description": "Subagent IDs for 'kill' or 'transcript'." },
				"id": { "type": "string", "description": "Source subagent ID for 'migrate'." },
				"host": { "type": "string", "description": "Target host for 'migrate' (inherit, local, auto, pool name, or user@host:/dir)." },
				"model": { "type": "string", "description": "Target model override for 'migrate' (inherit, tier, or provider/modelId)." },
				"thinking_level": { "type": "string", "description": "Target thinking level override for 'migrate'." },
				"prompt": { "type": "string", "description": "Optional follow-up instruction for the migrated subagent." },
				"compact_instructions": { "type": "string", "description": "Optional custom compaction focus for 'migrate'." },
				"wait": { "type": "boolean", "description": "Optional: wait for the migrated subagent's first turn to settle." }
			},
			"required": ["action"]
		}`),
		ExecutionMode: "parallel",
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			mgr, err := managerFromCtx(ctx)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return mgr.executeManage(ctx, args)
		},
	}
}

func rootDefineTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "define_subagent",
		Label:         "define_subagent",
		Description:   "Define a reusable custom subagent role for this session, then launch it with invoke_subagent.",
		PromptSnippet: "Define a custom subagent role with its own system prompt and tool permissions.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name": { "type": "string", "description": "Unique role name." },
				"description": { "type": "string", "description": "What this role does." },
				"system_prompt": { "type": "string", "description": "System instructions for this subagent." },
				"enable_write_tools": { "type": "boolean", "description": "Allow edit/write/bash mutations." },
				"enable_subagent_tools": { "type": "boolean", "description": "Allow spawning child subagents." },
				"enable_mcp_tools": { "type": "boolean", "description": "Allow MCP tools." },
				"enable_web_search": { "type": "boolean", "description": "Grant web_search/web_fetch (builtin:websearch) even for non-fork children. Off by default." },
				"model": { "type": "string", "description": "Optional default model or tier (fast|balanced|strong|inherit)." },
				"thinking_level": { "type": "string", "description": "Optional default thinking level." }
			},
			"required": ["name", "description", "system_prompt"]
		}`),
		ExecutionMode: "parallel",
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			mgr, err := managerFromCtx(ctx)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return mgr.executeDefine(args)
		},
	}
}

// Child-bound variants of the 4 tools so nested subagents carry their own sender/parent ID and depth.

func (m *Manager) makeSendMessageTool(selfID, parentID string) extension.ToolDefinition {
	def := rootSendMessageTool()
	parent := parentRecipient(parentID)
	def.Description = fmt.Sprintf("Send a message to a running or idle subagent (by hub ID, e.g. sub1) or back to your parent ('%s') through the unified hub mailbox. Running recipients in active model generation are interrupted immediately to process the steer; recipients mid-tool-call receive it right after the active tool completes; idle recipients wake up automatically.", parent)
	def.PromptSnippet = fmt.Sprintf("Send an asynchronous hub message to a subagent ID or '%s'.", parent)
	def.Parameters = json.RawMessage(fmt.Sprintf(`{
			"type": "object",
			"properties": {
				"recipient": { "type": "string", "description": "Target subagent ID (e.g. sub1) or parent ('%s')." },
				"message": { "type": "string", "description": "Message body to deliver." }
			},
			"required": ["recipient", "message"]
		}`, parent))
	def.Execute = func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		return m.executeSendMessage(selfID, args)
	}
	return def
}

// makeForkSendMessageTool preserves rootSendMessageTool's exact metadata/schema so forked
// subagents retain a byte-identical system/tool prefix for provider KV-cache reuse.
func (m *Manager) makeForkSendMessageTool(selfID string) extension.ToolDefinition {
	def := rootSendMessageTool()
	def.Execute = func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		return m.executeSendMessage(selfID, args)
	}
	return def
}

func (m *Manager) makeInvokeTool(selfID string, selfDepth int) extension.ToolDefinition {
	def := rootInvokeTool()
	def.Execute = func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		return m.executeInvoke(ctx, selfID, selfDepth, args)
	}
	return def
}

func (m *Manager) makeManageTool(_ string) extension.ToolDefinition {
	def := rootManageTool()
	def.Execute = func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		return m.executeManage(ctx, args)
	}
	return def
}

func (m *Manager) makeDefineTool() extension.ToolDefinition {
	def := rootDefineTool()
	def.Execute = func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		return m.executeDefine(args)
	}
	return def
}

func (m *Manager) executeInvoke(ctx context.Context, parentID string, parentDepth int, args json.RawMessage) (extension.AgentToolResult, error) {
	var input struct {
		Subagents []InvokeSpec `json:"subagents"`
		Wait      bool         `json:"wait"`
		Wave      bool         `json:"wave,omitempty"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid invoke_subagent arguments: %w", err)
	}
	if len(input.Subagents) == 0 {
		return extension.AgentToolResult{}, errors.New("subagents list must not be empty")
	}
	if m.Config().CapacityGate.Enabled {
		// Fail closed: a configured shared ledger that cannot be opened
		// is an error, never a silent fallthrough to ungated launches.
		if err := m.ensureGateShared(m.Config()); err != nil {
			return extension.AgentToolResult{}, err
		}
		return m.executeInvokeGated(ctx, parentID, parentDepth, input.Subagents, input.Wait, input.Wave)
	}

	results := make([]InvokeResult, len(input.Subagents))
	if input.Wait {
		var wg sync.WaitGroup
		errs := make([]error, len(input.Subagents))
		for i, spec := range input.Subagents {
			if parentID != jobs.RootAgentID {
				spec.ParentID = parentID
			}
			spec.Depth = parentDepth + 1
			spec.SilentParent = true
			spec.InterruptOnWake = true
			wg.Add(1)
			go func(idx int, s InvokeSpec) {
				defer wg.Done()
				res, err := m.InvokeAndWait(ctx, s)
				results[idx] = res
				errs[idx] = err
			}(i, spec)
		}
		wg.Wait()
		var firstErr error
		var launched []InvokeResult
		var launchedIDs []string
		for i, err := range errs {
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			launched = append(launched, results[i])
			if results[i].ID != "" {
				launchedIDs = append(launchedIDs, results[i].ID)
			}
		}
		if firstErr != nil {
			if len(launched) > 0 {
				interrupted := 0
				for _, r := range launched {
					if r.Interrupted {
						interrupted++
					}
				}
				var errWithIDs error
				if interrupted > 0 {
					errWithIDs = fmt.Errorf("partially launched/completed %d subagent(s) [%s] (%d still running in background after wake interrupt) before error: %w",
						len(launched), strings.Join(launchedIDs, ", "), interrupted, firstErr)
				} else {
					errWithIDs = fmt.Errorf("partially completed %d subagent(s) [%s] before error: %w", len(launched), strings.Join(launchedIDs, ", "), firstErr)
				}
				return textToolResult(
					fmt.Sprintf("%s\n%s", errWithIDs.Error(), marshalToolJSON(launched)),
					map[string]any{"subagents": launched, "error": firstErr.Error()},
				), errWithIDs
			}
			return extension.AgentToolResult{}, firstErr
		}
	} else {
		launched := make([]InvokeResult, 0, len(input.Subagents))
		for _, spec := range input.Subagents {
			if parentID != jobs.RootAgentID {
				spec.ParentID = parentID
			}
			spec.Depth = parentDepth + 1
			res, err := m.Invoke(ctx, spec)
			if err != nil {
				if len(launched) > 0 {
					ids := make([]string, 0, len(launched))
					for _, r := range launched {
						if r.ID != "" {
							ids = append(ids, r.ID)
						}
					}
					errWithIDs := fmt.Errorf("partially launched %d subagent(s) [%s] before error: %w", len(launched), strings.Join(ids, ", "), err)
					return textToolResult(
						fmt.Sprintf("%s\n%s", errWithIDs.Error(), marshalToolJSON(launched)),
						map[string]any{"subagents": launched, "error": err.Error()},
					), errWithIDs
				}
				return extension.AgentToolResult{}, err
			}
			launched = append(launched, res)
		}
		results = launched
	}

	var msg string
	if input.Wait {
		interrupted := 0
		for _, r := range results {
			if r.Interrupted {
				interrupted++
			}
		}
		if interrupted > 0 {
			msg = fmt.Sprintf("Wait interrupted by an incoming message (%d subagent(s) still running in background — handle the message now; they will report back when done, or use wait / manage_subagents):\n%s",
				interrupted, marshalToolJSON(results))
		} else {
			msg = "Completed subagent(s):\n" + marshalToolJSON(results)
		}
	} else {
		msg = "Launched subagent(s) on the hub (no polling needed; reports arrive automatically or via wait):\n" + marshalToolJSON(results)
	}
	return textToolResult(msg, map[string]any{"subagents": results}), nil
}

func (m *Manager) executeSendMessage(fromID string, args json.RawMessage) (extension.AgentToolResult, error) {
	var input struct {
		Recipient string `json:"recipient"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid send_message arguments: %w", err)
	}
	msg, err := m.SendMessage(fromID, input.Recipient, input.Message)
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	if msg.ID == "" {
		return textToolResult("Message suppressed (subagent is shutting down silently).", msg), nil
	}
	return textToolResult(fmt.Sprintf("Delivered hub message %s (%s -> %s).", msg.ID, msg.From, msg.To), msg), nil
}

func (m *Manager) executeManage(ctx context.Context, args json.RawMessage) (extension.AgentToolResult, error) {
	var input struct {
		Action              string   `json:"action"`
		IDs                 []string `json:"ids"`
		ID                  string   `json:"id"`
		Host                string   `json:"host"`
		Model               string   `json:"model"`
		ThinkingLevel       string   `json:"thinking_level"`
		Prompt              string   `json:"prompt"`
		CompactInstructions string   `json:"compact_instructions"`
		Wait                bool     `json:"wait"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid manage_subagents arguments: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(input.Action)) {
	case "list":
		list := m.List()
		return textToolResult(marshalToolJSON(list), map[string]any{"subagents": list}), nil
	case "hosts":
		hosts := m.Hosts()
		return textToolResult(marshalToolJSON(hosts), map[string]any{"hosts": hosts}), nil
	case "migrate":
		targetID := strings.TrimSpace(input.ID)
		if targetID == "" && len(input.IDs) > 0 {
			targetID = strings.TrimSpace(input.IDs[0])
		}
		res, err := m.Migrate(ctx, MigrateSpec{
			ID:                  targetID,
			Host:                input.Host,
			Model:               input.Model,
			ThinkingLevel:       input.ThinkingLevel,
			Prompt:              input.Prompt,
			CompactInstructions: input.CompactInstructions,
			Wait:                input.Wait,
		})
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		if res.Interrupted {
			return textToolResult("Migrated subagent (wait interrupted by an incoming message — replacement is still running in background):\n"+marshalToolJSON(res), res), nil
		}
		return textToolResult("Migrated subagent:\n"+marshalToolJSON(res), res), nil
	case "transcript":
		if len(input.IDs) == 0 {
			return extension.AgentToolResult{}, errors.New("ids is required for transcript action")
		}
		out := make(map[string][]jobs.TranscriptEntry, len(input.IDs))
		for _, id := range input.IDs {
			out[id] = m.hub.Transcript(id)
		}
		return textToolResult(marshalToolJSON(out), out), nil
	case "kill":
		if len(input.IDs) == 0 {
			return extension.AgentToolResult{}, errors.New("ids is required for kill action")
		}
		killed := make([]string, 0, len(input.IDs))
		for _, id := range input.IDs {
			// Live instances go through Kill; queued (not yet launched)
			// tasks are cancelled out of the overflow queue instead.
			if m.Kill(id) || m.CancelQueued(id) {
				killed = append(killed, id)
			}
		}
		return textToolResult(fmt.Sprintf("Stopped subagents: %s", strings.Join(killed, ", ")), map[string]any{"killed": killed}), nil
	case "kill_all":
		m.KillAll()
		return textToolResult("Stopped all active subagents.", map[string]any{"killedAll": true}), nil
	default:
		return extension.AgentToolResult{}, fmt.Errorf("unknown manage_subagents action %q", input.Action)
	}
}

func (m *Manager) executeDefine(args json.RawMessage) (extension.AgentToolResult, error) {
	var input struct {
		Name            string `json:"name"`
		Description     string `json:"description"`
		SystemPrompt    string `json:"system_prompt"`
		EnableWrite     bool   `json:"enable_write_tools"`
		EnableSubagents bool   `json:"enable_subagent_tools"`
		EnableMCP       bool   `json:"enable_mcp_tools"`
		EnableWebSearch bool   `json:"enable_web_search"`
		Model           string `json:"model"`
		ThinkingLevel   string `json:"thinking_level"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid define_subagent arguments: %w", err)
	}
	spec := RoleSpec{
		Name:            input.Name,
		Description:     input.Description,
		SystemPrompt:    input.SystemPrompt,
		EnableWrite:     input.EnableWrite,
		EnableSubagents: input.EnableSubagents,
		EnableMCP:       input.EnableMCP,
		EnableWebSearch: input.EnableWebSearch,
		ReadOnlyBash:    !input.EnableWrite,
		Model:           input.Model,
		ThinkingLevel:   input.ThinkingLevel,
	}
	if err := m.DefineRole(spec); err != nil {
		return extension.AgentToolResult{}, err
	}
	return textToolResult(fmt.Sprintf("Defined custom subagent role %q.", spec.Name), spec), nil
}
