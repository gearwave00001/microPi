// SPDX-License-Identifier: MIT

package snapshots

// clampUndoStepsU32 clamps a requested undo step count against the number of
// available checkpoints: 0 if none are available, 1 if requested == 0, else
// min(requested, available). Verified by gpi.json.
func clampUndoStepsU32(requested, available uint32) uint32 {
	if available == 0 {
		return 0
	}
	if requested == 0 {
		return 1
	}
	if requested > available {
		return available
	}
	return requested
}

// undoStartIndexU32 returns the slice index of the oldest checkpoint included in
// an undo of clampedSteps turns out of available checkpoints. Verified by gpi.json.
func undoStartIndexU32(available, clampedSteps uint32) uint32 {
	if clampedSteps >= available {
		return 0
	}
	return available - clampedSteps
}

// capCheckpointRetentionStartU32 returns the starting slice index that retains at
// most maxKeep most-recent checkpoints out of total. Verified by gpi.json.
func capCheckpointRetentionStartU32(total, maxKeep uint32) uint32 {
	if total > maxKeep {
		return total - maxKeep
	}
	return 0
}

// isLargeSnapshotFileU64 reports whether a file of sizeBytes exceeds the maxBytes
// snapshot inclusion threshold. Verified by gpi.json.
func isLargeSnapshotFileU64(sizeBytes, maxBytes uint64) bool {
	return sizeBytes > maxBytes
}
