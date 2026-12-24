package chatrecallext

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/internal/sessionentry"
)

func base(id, ts string) sessionentry.SessionEntryBase {
	return sessionentry.SessionEntryBase{ID: id, Timestamp: ts}
}

func userEntry(id, ts, text string) extension.SessionEntry {
	return sessionentry.MessageEntry{
		SessionEntryBase: base(id, ts),
		Message:          agent.AgentMessage{User: &agent.UserMessage{Content: ai.UserText(text)}},
	}
}

func assistantEntry(id, ts string, blocks ...ai.AssistantContentBlock) extension.SessionEntry {
	return sessionentry.MessageEntry{
		SessionEntryBase: base(id, ts),
		Message:          agent.AgentMessage{Assistant: &agent.AssistantMessage{Content: blocks}},
	}
}

func toolResultEntry(id, ts, toolName, text string, isErr bool) extension.SessionEntry {
	return sessionentry.MessageEntry{
		SessionEntryBase: base(id, ts),
		Message: agent.AgentMessage{ToolResult: &agent.ToolResultMessage{
			ToolName: toolName,
			Content:  []ai.ToolResultMessageContent{ai.TextContent{Text: text}},
			IsError:  isErr,
		}},
	}
}

func TestBoundsClampingAndBudgets(t *testing.T) {
	if got := clampSearchLimitU32(0); got != 8 {
		t.Fatalf("clampSearchLimitU32(0) = %d, want 8", got)
	}
	if got := clampSearchLimitU32(99); got != 20 {
		t.Fatalf("clampSearchLimitU32(99) = %d, want 20", got)
	}
	if got := clampNeighborCountU32(0); got != 0 {
		t.Fatalf("clampNeighborCountU32(0) = %d, want 0", got)
	}
	if got := clampNeighborCountU32(12); got != 5 {
		t.Fatalf("clampNeighborCountU32(12) = %d, want 5", got)
	}
	if got := clampReadMaxCharsU32(0); got != 6000 {
		t.Fatalf("clampReadMaxCharsU32(0) = %d, want 6000", got)
	}
	if got := clampReadMaxCharsU32(100); got != 500 {
		t.Fatalf("clampReadMaxCharsU32(100) = %d, want 500", got)
	}
	if got := clampReadMaxCharsU32(999999); got != 16000 {
		t.Fatalf("clampReadMaxCharsU32(999999) = %d, want 16000", got)
	}

	tAlloc := targetReadBudgetU32(2000, 1200)
	nAlloc := neighborReadBudgetU32(2000, tAlloc)
	if tAlloc != 1200 || nAlloc != 800 || tAlloc+nAlloc != 2000 {
		t.Fatalf("unexpected budgets: target=%d neighbor=%d", tAlloc, nAlloc)
	}
	// Target smaller than half still gets >= total/2 floor.
	if got := targetReadBudgetU32(2000, 100); got < 1000 {
		t.Fatalf("targetReadBudgetU32(2000, 100) = %d, want >= 1000", got)
	}
}

func TestRecallRecordHygieneCompactionAndRedaction(t *testing.T) {
	branch := []extension.SessionEntry{
		userEntry("e1", "2026-12-23T10:00:00Z", "Please set pane height to 14 rows."),
		assistantEntry("e2", "2026-12-23T10:00:05Z",
			ai.ThinkingContent{Thinking: "secret thinking about pane height 999"},
			ai.TextContent{Text: "Updated pane height to 14."},
			ai.ToolCall{Name: SearchToolName, Arguments: map[string]any{"query": "pane height"}},
		),
		toolResultEntry("e3", "2026-12-23T10:00:06Z", SearchToolName, "self recall snippet pane height", false),
		toolResultEntry("e4", "2026-12-23T10:00:07Z", ReadToolName, "self recall read pane height", false),
		userEntry("e5", "2026-12-23T10:01:00Z", "My secret key is sk-live-999"),
		sessionentry.ContextEditEntry{
			SessionEntryBase: base("e6", "2026-12-23T10:01:01Z"),
			TargetID:         "e5",
			Replacement:      nil, // deleted
		},
		// Non-resurrection: a later replacement on deleted e5 MUST NOT resurrect e5.
		sessionentry.ContextEditEntry{
			SessionEntryBase: base("e7", "2026-12-23T10:01:02Z"),
			TargetID:         "e5",
			Replacement:      &sessionentry.ContextEditReplacement{Content: json.RawMessage(`"resurrected?"`)},
		},
		userEntry("e8", "2026-12-23T10:02:00Z", "original draft text"),
		sessionentry.ContextEditEntry{
			SessionEntryBase: base("e9", "2026-12-23T10:02:01Z"),
			TargetID:         "e8",
			Replacement:      &sessionentry.ContextEditReplacement{Content: json.RawMessage(`"redacted replacement text"`)},
		},
		sessionentry.CustomMessageEntry{
			SessionEntryBase: base("e10", "2026-12-23T10:02:02Z"),
			CustomType:       "hidden-hint",
			Content:          "hidden internal note",
			Display:          false,
		},
		sessionentry.CompactionEntry{
			SessionEntryBase: base("e11", "2026-12-23T10:03:00Z"),
			Summary:          "Compacted earlier turns.",
			FirstKeptEntryID: "e12",
		},
		userEntry("e12", "2026-12-23T10:04:00Z", "What was that pane height we set earlier?"),
	}

	record, hasCompaction := buildRecallRecord(branch)
	if !hasCompaction {
		t.Fatalf("expected hasCompaction == true")
	}

	gotIDs := make([]string, len(record))
	for i, r := range record {
		gotIDs[i] = r.ID
	}
	wantIDs := []string{"e1", "e2", "e8", "e12"}
	if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("record IDs = %v, want %v", gotIDs, wantIDs)
	}

	// Verify compaction flags: e1, e2, e8 are compacted; e12 is in-context.
	if !record[0].IsCompacted || !record[1].IsCompacted || !record[2].IsCompacted || record[3].IsCompacted {
		t.Fatalf("unexpected IsCompacted flags: %+v", record)
	}

	// Thinking block and self-recall tool call MUST NOT appear in e2.
	if strings.Contains(record[1].Text, "999") || strings.Contains(record[1].Text, SearchToolName) {
		t.Fatalf("e2 leaked thinking or self-recall tool call: %q", record[1].Text)
	}

	// Replacement text applied to e8.
	if record[2].Text != "redacted replacement text" {
		t.Fatalf("e8 text = %q, want %q", record[2].Text, "redacted replacement text")
	}

	// Fail-closed read on deleted e5, self-recall e3, hidden e10, and off-branch e999.
	for _, badID := range []string{"e3", "e4", "e5", "e10", "e999"} {
		if _, err := readRecallWindow(record, badID, nil, nil, 0); err == nil {
			t.Fatalf("expected fail-closed error for chat_read(%q)", badID)
		}
	}

	// Reading e2 with default neighbors (1, 1) skips invisible e3..e7 and returns [e1, e2, e8].
	readRes, err := readRecallWindow(record, "e2", nil, nil, 0)
	if err != nil {
		t.Fatalf("readRecallWindow(e2) error: %v", err)
	}
	if len(readRes.Items) != 3 || readRes.Items[0].Entry.ID != "e1" || readRes.Items[1].Entry.ID != "e2" || readRes.Items[2].Entry.ID != "e8" {
		t.Fatalf("unexpected neighbor window for e2: %+v", readRes.Items)
	}
}

func TestSearchAndPriorityOrFallbackAndRoleFilter(t *testing.T) {
	branch := []extension.SessionEntry{
		userEntry("u1", "2026-12-23T10:00:00Z", "Set pane height to 14 rows"),
		assistantEntry("a1", "2026-12-23T10:00:01Z", ai.TextContent{Text: "Only mentions pane width 80"}),
		toolResultEntry("t1", "2026-12-23T10:00:02Z", "bash", "height=14 confirmed in tests", false),
	}
	record, _ := buildRecallRecord(branch)

	// AND-priority: "pane height" matches u1 (both terms); a1/t1 (single term) MUST NOT pollute results.
	res, err := searchRecallRecord(record, "pane height", "all", 8)
	if err != nil {
		t.Fatalf("searchRecallRecord error: %v", err)
	}
	if res.UsedFallback || len(res.Hits) != 1 || res.Hits[0].Entry.ID != "u1" {
		t.Fatalf("expected AND-only hit [u1], got fallback=%v hits=%+v", res.UsedFallback, res.Hits)
	}

	// OR-fallback: "pane nonexistent" has 0 AND hits -> falls back to OR hits containing "pane".
	res, err = searchRecallRecord(record, "pane nonexistent", "all", 8)
	if err != nil {
		t.Fatalf("searchRecallRecord fallback error: %v", err)
	}
	if !res.UsedFallback || len(res.Hits) != 2 {
		t.Fatalf("expected OR-fallback with 2 hits, got fallback=%v hits=%d", res.UsedFallback, len(res.Hits))
	}

	// Role filter: tool only.
	res, err = searchRecallRecord(record, "height", "tool", 8)
	if err != nil {
		t.Fatalf("searchRecallRecord role=tool error: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Entry.ID != "t1" {
		t.Fatalf("expected tool-only hit [t1], got %+v", res.Hits)
	}

	// Invalid role fails closed.
	if _, err := searchRecallRecord(record, "height", "system", 8); err == nil {
		t.Fatalf("expected error on invalid role filter")
	}
}

func TestReadTargetPriorityBudgetPreventsNeighborStarvation(t *testing.T) {
	giantNeighbor := strings.Repeat("X", 20000)
	targetText := strings.Repeat("T", 450)
	branch := []extension.SessionEntry{
		toolResultEntry("t1", "2026-12-23T10:00:00Z", "bash", giantNeighbor, false),
		userEntry("u2", "2026-12-23T10:00:01Z", targetText),
		toolResultEntry("t3", "2026-12-23T10:00:02Z", "bash", giantNeighbor, false),
	}
	record, _ := buildRecallRecord(branch)

	res, err := readRecallWindow(record, "u2", nil, nil, 600)
	if err != nil {
		t.Fatalf("readRecallWindow error: %v", err)
	}
	if len(res.Items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(res.Items))
	}
	if res.Items[1].Truncated || res.Items[1].Text != targetText {
		t.Fatalf("target entry was starved/truncated despite priority budget: truncated=%v len=%d", res.Items[1].Truncated, len(res.Items[1].Text))
	}
	if !res.Items[0].Truncated || !res.Items[2].Truncated {
		t.Fatalf("expected giant neighbors to be truncated within remaining budget")
	}
}

func TestExtensionRegistration(t *testing.T) {
	pi := extensiontest.NewFake()
	if err := Register(pi); err != nil {
		t.Fatalf("Register returned error: %v", err)
	}
	seen := map[string]bool{}
	for _, call := range pi.RegisterToolCalls {
		seen[call.Name] = true
	}
	if !seen[SearchToolName] || !seen[ReadToolName] {
		t.Fatalf("expected %s and %s registered, got %v", SearchToolName, ReadToolName, seen)
	}
}
