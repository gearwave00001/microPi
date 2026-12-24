package chatrecallext

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

const (
	// ExtensionName is the built-in extension identifier (`builtin:chat-recall`).
	ExtensionName = "chat-recall"
	// SearchToolName is the tool name for searching the active chat record.
	SearchToolName = "chat_search"
	// ReadToolName is the tool name for reading a message and its neighbors.
	ReadToolName = "chat_read"
)

var (
	searchToolParamsSchema = json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","maxLength":512,"description":"Keywords or phrase to search for in THIS conversation's full history (including compacted turns). Do NOT use for workspace files (use grep instead)."},"role":{"type":"string","enum":["all","user","assistant","tool"],"description":"Optional role filter (default: all)."},"limit":{"type":"integer","minimum":1,"maximum":20,"description":"Maximum number of snippets to return (default: 8, max: 20)."}},"required":["query"],"additionalProperties":false}`)

	readToolParamsSchema = json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","maxLength":128,"description":"Exact entry id returned by chat_search."},"before":{"type":"integer","minimum":0,"maximum":5,"description":"Number of preceding visible messages to include (default: 1, max: 5)."},"after":{"type":"integer","minimum":0,"maximum":5,"description":"Number of following visible messages to include (default: 1, max: 5)."},"max_chars":{"type":"integer","minimum":500,"maximum":16000,"description":"Total character budget across the returned window (default: 6000, max: 16000). Target message always gets priority."}},"required":["id"],"additionalProperties":false}`)
)

type searchToolArgs struct {
	Query string `json:"query"`
	Role  string `json:"role,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

type readToolArgs struct {
	ID       string `json:"id"`
	Before   *int   `json:"before,omitempty"`
	After    *int   `json:"after,omitempty"`
	MaxChars int    `json:"max_chars,omitempty"`
}

// InlineExtension returns the named inline extension descriptor for micropiext.
func InlineExtension() extension.InlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Register,
		Replaceable: true,
		Builtin:     true,
	}
}

// Register registers the always-available, KV-cache-stable `chat_search` and
// `chat_read` tools plus a lightweight post-compaction prompt hint.
func Register(pi extension.API) error {
	pi.RegisterTool(extension.ToolDefinition{
		Name:          SearchToolName,
		Label:         "Chat search",
		Description:   "Search THIS conversation's full active branch (including turns trimmed by compaction) by keywords/phrase. Returns compact snippets with entry IDs; follow up with chat_read(id) for full context. Only searches the current chat — use grep/find/read for workspace files.",
		PromptSnippet: "Search this chat's full history (including compacted turns) and get entry IDs for chat_read.",
		Parameters:    searchToolParamsSchema,
		ExecutionMode: "parallel",
		Execute:       executeChatSearch,
	})

	pi.RegisterTool(extension.ToolDefinition{
		Name:          ReadToolName,
		Label:         "Chat read",
		Description:   "Read a specific message from THIS conversation's active branch by entry id (from chat_search), together with neighboring turns. Target message always receives priority within max_chars.",
		PromptSnippet: "Read a message from this chat by entry id with neighboring turns.",
		Parameters:    readToolParamsSchema,
		ExecutionMode: "parallel",
		Execute:       executeChatRead,
	})

	// Inject a concise hint only once the active branch actually contains a compaction boundary.
	pi.OnBeforeAgentStart(func(ctx context.Context, _ extension.BeforeAgentStartEvent) (extension.BeforeAgentStartEventResult, error) {
		sm := sessionManagerFromContext(ctx)
		if sm == nil {
			return extension.BeforeAgentStartEventResult{}, nil
		}
		_, hasCompaction := buildRecallRecord(sm.GetBranch())
		if !hasCompaction {
			return extension.BeforeAgentStartEventResult{}, nil
		}
		hint := "[Chat Recall] Earlier turns in this conversation were compacted. If you need an exact detail from before compaction (values, decisions, errors), call chat_search then chat_read (this chat only; use grep/read for workspace files)."
		return extension.BeforeAgentStartEventResult{
			Message: &extension.CustomMessageRef{
				CustomType: "micropi-chat-recall-hint",
				Content:    hint,
				Display:    false,
			},
		}, nil
	})

	return nil
}

func sessionManagerFromContext(ctx context.Context) extension.ReadonlySessionManager {
	if tc := extension.ToolContextFromContext(ctx); tc != nil {
		if sm, err := tc.SessionManager(); err == nil && sm != nil {
			return sm
		}
	}
	if ec := extension.FromContext(ctx); ec != nil {
		if sm, err := ec.SessionManager(); err == nil && sm != nil {
			return sm
		}
	}
	return nil
}

type chatRecallSettings struct {
	enabled         bool
	defaultMaxChars int
}

func loadChatRecallSettings() chatRecallSettings {
	res := chatRecallSettings{enabled: true, defaultMaxChars: 0}
	agentDir, err := codingagent.ResolveAgentDir()
	if err != nil || agentDir == "" {
		agentDir = codingagent.DefaultAgentDir()
	}
	raw, err := os.ReadFile(filepath.Join(agentDir, "settings.json"))
	if err != nil {
		return res
	}
	var cfg struct {
		ChatRecall struct {
			Enabled         *bool `json:"enabled"`
			DefaultMaxChars int   `json:"defaultMaxChars"`
		} `json:"chatRecall"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return res
	}
	if cfg.ChatRecall.Enabled != nil {
		res.enabled = *cfg.ChatRecall.Enabled
	}
	if cfg.ChatRecall.DefaultMaxChars > 0 {
		res.defaultMaxChars = cfg.ChatRecall.DefaultMaxChars
	}
	return res
}

func executeChatSearch(ctx context.Context, _ string, rawArgs json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
	if !loadChatRecallSettings().enabled {
		return extension.AgentToolResult{}, fmt.Errorf("chat_search is disabled in settings (chatRecall.enabled = false)")
	}
	sm := sessionManagerFromContext(ctx)
	if sm == nil {
		return extension.AgentToolResult{}, fmt.Errorf("chat_search unavailable: no active session manager")
	}
	var args searchToolArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid chat_search arguments: %w", err)
	}
	// Atomicity Assumption 1: single GetBranch() snapshot per tool invocation.
	record, _ := buildRecallRecord(sm.GetBranch())
	res, err := searchRecallRecord(record, args.Query, args.Role, args.Limit)
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	return extension.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: formatSearchResult(res)}},
	}, nil
}

func executeChatRead(ctx context.Context, _ string, rawArgs json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
	cfg := loadChatRecallSettings()
	if !cfg.enabled {
		return extension.AgentToolResult{}, fmt.Errorf("chat_read is disabled in settings (chatRecall.enabled = false)")
	}
	sm := sessionManagerFromContext(ctx)
	if sm == nil {
		return extension.AgentToolResult{}, fmt.Errorf("chat_read unavailable: no active session manager")
	}
	var args readToolArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid chat_read arguments: %w", err)
	}
	maxChars := args.MaxChars
	if maxChars <= 0 && cfg.defaultMaxChars > 0 {
		maxChars = cfg.defaultMaxChars
	}
	// Atomicity Assumption 1: single GetBranch() snapshot per tool invocation.
	record, _ := buildRecallRecord(sm.GetBranch())
	res, err := readRecallWindow(record, args.ID, args.Before, args.After, maxChars)
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	return extension.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: formatReadResult(res)}},
	}, nil
}
