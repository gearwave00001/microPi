// Package chatrecallext implements µPi's Lossless Compaction / On-Demand Chat
// Recall extension (`builtin:chat-recall`), providing `chat_search` and
// `chat_read` strictly scoped to the caller's active session branch.
//
// Formal specification: formal/ChatRecall.lean
// Correspondence map:   formal/Correspondence.md
package chatrecallext

const (
	defaultNeighborsU32 uint32 = 1
	snippetMaxRunes            = 240
)

// clampSearchLimitU32 enforces chat_search limit bounds: 0 -> 8, >20 -> 20.
// Proved via gpi.json and formal/ChatRecall.lean (clampSearchLimit_bounds).
func clampSearchLimitU32(requested uint32) uint32 {
	if requested == 0 {
		return 8
	}
	if requested > 20 {
		return 20
	}
	return requested
}

// clampNeighborCountU32 enforces chat_read before/after neighbor bounds: >5 -> 5.
// Proved via gpi.json and formal/ChatRecall.lean (clampNeighborCount_bounds).
func clampNeighborCountU32(requested uint32) uint32 {
	if requested > 5 {
		return 5
	}
	return requested
}

// clampReadMaxCharsU32 enforces chat_read total char budget: 0 -> 6000, <500 -> 500, >16000 -> 16000.
// Proved via gpi.json and formal/ChatRecall.lean (clampReadMaxChars_bounds).
func clampReadMaxCharsU32(requested uint32) uint32 {
	if requested == 0 {
		return 6000
	}
	if requested < 500 {
		return 500
	}
	if requested > 16000 {
		return 16000
	}
	return requested
}

// targetReadBudgetU32 computes the priority character budget for the target entry in chat_read.
// Caller passes clampedTotal = clampReadMaxCharsU32(requested).
// Guarantees target receives at least clampedTotal/2 and at most clampedTotal.
// Proved via gpi.json and formal/ChatRecall.lean (allocateReadBudgets_target_priority).
func targetReadBudgetU32(clampedTotal, targetLen uint32) uint32 {
	floor := clampedTotal / 2
	if targetLen <= clampedTotal {
		if targetLen > floor {
			return targetLen
		}
		return floor
	}
	return clampedTotal
}

// neighborReadBudgetU32 computes the remaining character budget shared by neighbor entries.
// Caller passes clampedTotal = clampReadMaxCharsU32(requested).
// Guarantees targetAlloc + neighborAlloc == clampedTotal when targetAlloc <= clampedTotal.
// Proved via gpi.json and formal/ChatRecall.lean (allocateReadBudgets_le_total).
func neighborReadBudgetU32(clampedTotal, targetAlloc uint32) uint32 {
	if targetAlloc >= clampedTotal {
		return 0
	}
	return clampedTotal - targetAlloc
}

func clampIntToUint32(v int) uint32 {
	if v <= 0 {
		return 0
	}
	if uint64(v) > uint64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(v)
}
