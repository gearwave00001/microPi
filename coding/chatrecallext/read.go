package chatrecallext

import (
	"fmt"
	"strings"
)

// ReadItem is one rendered entry inside a chat_read window.
type ReadItem struct {
	Entry     RecallEntry
	IsTarget  bool
	Text      string
	Truncated bool
}

// ReadResult holds the target entry and its visible neighbors within budget.
type ReadResult struct {
	TargetID string
	MaxChars int
	Items    []ReadItem
}

// readRecallWindow retrieves targetID and its visible neighboring entries from
// the derived Recall Record. Fails closed if targetID is not in record.
// Guarantees target-priority budget allocation per formal/ChatRecall.lean.
func readRecallWindow(record []RecallEntry, targetID string, beforePtr, afterPtr *int, requestedMaxChars int) (ReadResult, error) {
	id := strings.TrimSpace(targetID)
	if id == "" {
		return ReadResult{}, fmt.Errorf("id must not be empty")
	}

	targetIdx := -1
	for i := range record {
		if record[i].ID == id {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return ReadResult{}, fmt.Errorf("entry %q not found on active branch", id)
	}

	reqBefore := defaultNeighborsU32
	if beforePtr != nil {
		reqBefore = clampIntToUint32(*beforePtr)
	}
	reqAfter := defaultNeighborsU32
	if afterPtr != nil {
		reqAfter = clampIntToUint32(*afterPtr)
	}
	b := int(clampNeighborCountU32(reqBefore))
	a := int(clampNeighborCountU32(reqAfter))

	start := targetIdx - b
	if start < 0 {
		start = 0
	}
	end := targetIdx + a + 1
	if end > len(record) {
		end = len(record)
	}

	window := record[start:end]
	clampedMax := clampReadMaxCharsU32(clampIntToUint32(requestedMaxChars))
	targetRunes := len([]rune(record[targetIdx].Text))
	targetAlloc := targetReadBudgetU32(clampedMax, clampIntToUint32(targetRunes))
	neighborTotalAlloc := neighborReadBudgetU32(clampedMax, targetAlloc)

	neighborCount := len(window) - 1
	perNeighborAlloc := 0
	if neighborCount > 0 {
		perNeighborAlloc = int(neighborTotalAlloc) / neighborCount
	}

	items := make([]ReadItem, 0, len(window))
	for i, entry := range window {
		isTarget := (start + i) == targetIdx
		alloc := perNeighborAlloc
		if isTarget {
			alloc = int(targetAlloc)
		}
		text, truncated := clipRunesWithNotice(entry.Text, alloc)
		items = append(items, ReadItem{
			Entry:     entry,
			IsTarget:  isTarget,
			Text:      text,
			Truncated: truncated,
		})
	}

	return ReadResult{
		TargetID: id,
		MaxChars: int(clampedMax),
		Items:    items,
	}, nil
}

func clipRunesWithNotice(s string, maxRunes int) (string, bool) {
	if maxRunes <= 0 {
		return "[omitted to fit max_chars budget]", true
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s, false
	}
	return string(runes[:maxRunes]) + "\n… [truncated]", true
}

func formatReadResult(res ReadResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Chat recall around id=%s (%d message(s), budget=%d chars):\n",
		res.TargetID, len(res.Items), res.MaxChars)
	for _, item := range res.Items {
		marker := "  "
		if item.IsTarget {
			marker = ">>"
		}
		badge := ""
		if item.Entry.IsCompacted {
			badge = " [compacted]"
		}
		ts := shortTimestamp(item.Entry.Timestamp)
		if ts != "" {
			ts = " " + ts
		}
		fmt.Fprintf(&b, "\n%s id=%s turn=#%d role=%s%s%s\n%s\n",
			marker, item.Entry.ID, item.Entry.Turn, item.Entry.Role, badge, ts, item.Text)
	}
	return strings.TrimRight(b.String(), "\n")
}
