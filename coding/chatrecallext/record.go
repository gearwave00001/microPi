package chatrecallext

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/sessionentry"
)

// RecallRole classifies a Recallable Entry for role filtering.
type RecallRole string

const (
	RoleUser      RecallRole = "user"
	RoleAssistant RecallRole = "assistant"
	RoleTool      RecallRole = "tool"
	RoleCustom    RecallRole = "custom"
)

// RecallEntry is one visible, recallable entry derived from a single
// Active Branch snapshot (`ReadonlySessionManager.GetBranch()`).
type RecallEntry struct {
	ID          string
	Turn        int
	Role        RecallRole
	Timestamp   string
	Text        string
	IsCompacted bool
}

type editOverlay struct {
	deleted     bool
	replaced    bool
	replacement string
}

// isSelfRecallToolName identifies chat_search / chat_read tool calls and results
// so recall never indexes its own outputs (anti-recursion invariant).
func isSelfRecallToolName(name string) bool {
	return name == SearchToolName || name == ReadToolName
}

// buildRecallRecord derives the ordered Recall Record from a single GetBranch()
// snapshot, honoring the latest CompactionEntry.FirstKeptEntryID and all
// ContextEditEntry overlays (non-resurrection on delete).
func buildRecallRecord(branch []extension.SessionEntry) (record []RecallEntry, hasCompaction bool) {
	if len(branch) == 0 {
		return nil, false
	}

	// Pass 1: find latest compaction boundary and effective context_edit overlays.
	firstKeptID := ""
	overlays := make(map[string]editOverlay)
	for _, entry := range branch {
		switch e := entry.(type) {
		case sessionentry.CompactionEntry:
			hasCompaction = true
			if e.FirstKeptEntryID != "" {
				firstKeptID = e.FirstKeptEntryID
			}
		case *sessionentry.CompactionEntry:
			if e != nil {
				hasCompaction = true
				if e.FirstKeptEntryID != "" {
					firstKeptID = e.FirstKeptEntryID
				}
			}
		case sessionentry.ContextEditEntry:
			applyContextEditOverlay(overlays, e.TargetID, e.Replacement)
		case *sessionentry.ContextEditEntry:
			if e != nil {
				applyContextEditOverlay(overlays, e.TargetID, e.Replacement)
			}
		}
	}

	// Verify firstKeptID actually exists on this branch; if not, treat as no boundary
	// so we never falsely tag everything as compacted.
	if firstKeptID != "" {
		found := false
		for _, entry := range branch {
			if entry.Base().ID == firstKeptID {
				found = true
				break
			}
		}
		if !found {
			firstKeptID = ""
		}
	}

	// Pass 2: build ordered Recallable Entries along the Active Branch.
	seenKept := firstKeptID == ""
	record = make([]RecallEntry, 0, len(branch))
	for _, entry := range branch {
		base := entry.Base()
		if !seenKept && base.ID == firstKeptID {
			seenKept = true
		}
		if ov, ok := overlays[base.ID]; ok && ov.deleted {
			continue
		}

		role, text, ok := classifyEntry(entry)
		if !ok {
			continue
		}
		if ov, exists := overlays[base.ID]; exists && ov.replaced {
			text = ov.replacement
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}

		record = append(record, RecallEntry{
			ID:          base.ID,
			Turn:        len(record) + 1,
			Role:        role,
			Timestamp:   base.Timestamp,
			Text:        text,
			IsCompacted: !seenKept,
		})
	}
	return record, hasCompaction
}

// applyContextEditOverlay applies one ContextEditEntry. Once a targetID is deleted,
// subsequent replacements cannot resurrect it (ChatRecall.delete_then_replace_stays_deleted).
func applyContextEditOverlay(overlays map[string]editOverlay, targetID string, rep *sessionentry.ContextEditReplacement) {
	if targetID == "" {
		return
	}
	if prev, ok := overlays[targetID]; ok && prev.deleted {
		return
	}
	if rep == nil {
		overlays[targetID] = editOverlay{deleted: true}
		return
	}
	overlays[targetID] = editOverlay{
		replaced:    true,
		replacement: extractReplacementText(rep.Content),
	}
}

func extractReplacementText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return asString
	}
	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var parts []string
		for _, blk := range blocks {
			typ, _ := blk["type"].(string)
			// Never surface thinking blocks even inside a context_edit replacement.
			if typ == "thinking" {
				continue
			}
			if typ == "text" {
				if txt, ok := blk["text"].(string); ok && strings.TrimSpace(txt) != "" {
					parts = append(parts, txt)
				}
			} else if typ == "image" {
				parts = append(parts, "[image]")
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func classifyEntry(entry extension.SessionEntry) (RecallRole, string, bool) {
	switch e := entry.(type) {
	case sessionentry.MessageEntry:
		return classifyAgentMessage(e.Message)
	case *sessionentry.MessageEntry:
		if e == nil {
			return "", "", false
		}
		return classifyAgentMessage(e.Message)
	case sessionentry.CustomMessageEntry:
		if !e.Display {
			return "", "", false
		}
		return RoleCustom, extractCustomContent(e.CustomType, e.Content), true
	case *sessionentry.CustomMessageEntry:
		if e == nil || !e.Display {
			return "", "", false
		}
		return RoleCustom, extractCustomContent(e.CustomType, e.Content), true
	default:
		return "", "", false
	}
}

func classifyAgentMessage(msg agent.AgentMessage) (RecallRole, string, bool) {
	if msg.User != nil {
		return RoleUser, extractUserContent(msg.User.Content), true
	}
	if msg.Assistant != nil {
		text := extractAssistantContent(msg.Assistant.Content)
		if text == "" {
			return "", "", false
		}
		return RoleAssistant, text, true
	}
	if msg.ToolResult != nil {
		if isSelfRecallToolName(msg.ToolResult.ToolName) {
			return "", "", false
		}
		return RoleTool, formatToolResult(msg.ToolResult.ToolName, msg.ToolResult.Content, msg.ToolResult.IsError), true
	}
	if len(msg.Custom) > 0 {
		role, _ := msg.Custom["role"].(string)
		if role == "bashExecution" {
			cmd, _ := msg.Custom["command"].(string)
			out, _ := msg.Custom["output"].(string)
			var exitCode *int
			if ec, ok := msg.Custom["exitCode"].(float64); ok {
				v := int(ec)
				exitCode = &v
			}
			return RoleTool, formatBashEntry(cmd, out, exitCode), true
		}
	}
	return "", "", false
}

func extractUserContent(content ai.UserContent) string {
	switch c := content.(type) {
	case ai.UserText:
		return string(c)
	case ai.UserContentBlocks:
		var parts []string
		for _, blk := range c {
			switch b := blk.(type) {
			case ai.TextContent:
				if strings.TrimSpace(b.Text) != "" {
					parts = append(parts, b.Text)
				}
			case *ai.TextContent:
				if b != nil && strings.TrimSpace(b.Text) != "" {
					parts = append(parts, b.Text)
				}
			case ai.ImageContent, *ai.ImageContent:
				parts = append(parts, "[image]")
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// extractAssistantContent extracts visible text and compact tool-call signatures,
// strictly excluding thinking blocks and self-recall (chat_search/chat_read) tool calls.
func extractAssistantContent(blocks []ai.AssistantContentBlock) string {
	var parts []string
	for _, blk := range blocks {
		switch b := blk.(type) {
		case ai.TextContent:
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case *ai.TextContent:
			if b != nil && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case ai.ToolCall:
			if isSelfRecallToolName(b.Name) {
				continue
			}
			parts = append(parts, formatToolCallSummary(b.Name, b.Arguments))
		case *ai.ToolCall:
			if b == nil || isSelfRecallToolName(b.Name) {
				continue
			}
			parts = append(parts, formatToolCallSummary(b.Name, b.Arguments))
		case ai.ThinkingContent, *ai.ThinkingContent:
			// Explicitly excluded per ChatRecall.recallRecord_excludes_thinking.
			continue
		}
	}
	return strings.Join(parts, "\n")
}

func formatToolCallSummary(name string, args map[string]any) string {
	if len(args) == 0 {
		return fmt.Sprintf("[tool_call: %s]", name)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return fmt.Sprintf("[tool_call: %s]", name)
	}
	s := string(raw)
	if len([]rune(s)) > 160 {
		s = string([]rune(s)[:160]) + "…"
	}
	return fmt.Sprintf("[tool_call: %s %s]", name, s)
}

func formatToolResult(toolName string, blocks []ai.ToolResultMessageContent, isError bool) string {
	var parts []string
	for _, blk := range blocks {
		switch b := blk.(type) {
		case ai.TextContent:
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case *ai.TextContent:
			if b != nil && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case ai.ImageContent, *ai.ImageContent:
			parts = append(parts, "[image]")
		}
	}
	prefix := fmt.Sprintf("[toolResult: %s]", toolName)
	if isError {
		prefix = fmt.Sprintf("[toolResult: %s (error)]", toolName)
	}
	body := strings.TrimSpace(strings.Join(parts, "\n"))
	if body == "" {
		return prefix
	}
	return prefix + "\n" + body
}

func formatBashEntry(cmd, output string, exitCode *int) string {
	var b strings.Builder
	b.WriteString("[bash] $ ")
	b.WriteString(strings.TrimSpace(cmd))
	if exitCode != nil {
		fmt.Fprintf(&b, " (exit %d)", *exitCode)
	}
	if out := strings.TrimSpace(output); out != "" {
		b.WriteByte('\n')
		b.WriteString(out)
	}
	return b.String()
}

func extractCustomContent(customType string, content any) string {
	var body string
	switch v := content.(type) {
	case string:
		body = v
	default:
		if raw, err := json.Marshal(v); err == nil {
			body = extractReplacementText(raw)
		}
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	if customType != "" {
		return fmt.Sprintf("[%s]\n%s", customType, body)
	}
	return body
}
