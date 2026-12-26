/-
  formal/Snapshots.lean
  Formal specification and verified invariants for µPi's Per-Turn Shadow-Git
  Workspace Snapshots and `/undo` (`internal/snapshots/`).

  Ground truth (read from repository source):
  - `internal/snapshots/bounds.go`:
      * `clampUndoStepsU32`, `undoStartIndexU32`, `capCheckpointRetentionStartU32`,
        `isLargeSnapshotFileU64`
  - `internal/snapshots/snapshots.go`:
      * `BeforeTurn` — finalizes any prior unclosed checkpoint before pushing
      * `AfterTurn` — drops no-op checkpoints (`changedFiles = []`), idempotent once finalized
      * `Undo` — conflict check against `userChanged`, exact partition of `touched` into
        `toDelete` (executed first) and `toRestore` (executed second), never touches
        unrelated files (`p ∉ touched`)

  Lean 4 core only: no mathlib, no `sorry`, no `native_decide`, no custom axioms.
-/

namespace Snapshots

/-! ## Bounds & Retention Arithmetic -/

/-- Mirrors `clampUndoStepsU32(requested, available)`. -/
def clampUndoSteps (requested available : Nat) : Nat :=
  if available == 0 then 0
  else if requested == 0 then 1
  else min requested available

/-- Mirrors `undoStartIndexU32(available, clampedSteps)`. -/
def undoStartIndex (available clampedSteps : Nat) : Nat :=
  if clampedSteps >= available then 0
  else available - clampedSteps

/-- Mirrors `capCheckpointRetentionStartU32(total, maxKeep)`. -/
def capRetentionStart (total maxKeep : Nat) : Nat :=
  if total > maxKeep then total - maxKeep else 0

theorem clampUndoSteps_zero_available (req : Nat) :
    clampUndoSteps req 0 = 0 := by
  simp [clampUndoSteps]

theorem clampUndoSteps_bounds (req avail : Nat) (h : avail > 0) :
    1 ≤ clampUndoSteps req avail ∧ clampUndoSteps req avail ≤ avail := by
  cases avail with
  | zero => omega
  | succ a =>
    cases req with
    | zero => simp [clampUndoSteps]
    | succ r =>
      simp only [clampUndoSteps, Nat.succ_ne_zero, beq_iff_eq, ↓reduceIte]
      omega

theorem undoStartIndex_plus_steps_eq_available (req avail : Nat) (h : avail > 0) :
    undoStartIndex avail (clampUndoSteps req avail) + clampUndoSteps req avail = avail := by
  have hb := clampUndoSteps_bounds req avail h
  unfold undoStartIndex
  split <;> omega

theorem retention_kept_le_max (total maxKeep : Nat) :
    total - capRetentionStart total maxKeep ≤ maxKeep := by
  unfold capRetentionStart
  split <;> omega

/-! ## Checkpoint Stack State Machine (`BeforeTurn` / `AfterTurn`) -/

/-- Abstract checkpoint mirroring `snapshots.Checkpoint`. -/
structure Checkpoint where
  beforeCommit : Nat
  afterCommit  : Option Nat
  changedFiles : List String
  deriving DecidableEq, Repr

/-- Models `BeforeTurn` finalizing a prior unclosed checkpoint (if any) before
pushing a new checkpoint at commit `sha`.
`prevDiff` is the diff between `prev.beforeCommit` and `sha`. -/
def beforeTurn (stack : List Checkpoint) (sha : Nat) (prevDiff : List String) : List Checkpoint :=
  let cleaned :=
    match stack.reverse with
    | [] => []
    | last :: restRev =>
      if last.afterCommit.isNone then
        if prevDiff.isEmpty then
          restRev.reverse
        else
          restRev.reverse ++ [{ last with afterCommit := some sha, changedFiles := prevDiff }]
      else
        stack
  cleaned ++ [{ beforeCommit := sha, afterCommit := none, changedFiles := [] }]

/-- Models `AfterTurn` finalizing the top checkpoint with commit `sha` and diff `changed`. -/
def afterTurn (stack : List Checkpoint) (sha : Nat) (changed : List String) : List Checkpoint :=
  match stack.reverse with
  | [] => []
  | last :: restRev =>
    if last.afterCommit.isSome then
      stack
    else if changed.isEmpty then
      restRev.reverse
    else
      restRev.reverse ++ [{ last with afterCommit := some sha, changedFiles := changed }]

/-- Theorem: `BeforeTurn` never leaves a prior unclosed checkpoint behind when it had changes;
the prior turn is finalized with `afterCommit = some sha` and `changedFiles = prevDiff`. -/
theorem beforeTurn_finalizes_prev_aborted
    (rest : List Checkpoint) (prev : Checkpoint) (sha : Nat) (prevDiff : List String)
    (hOpen : prev.afterCommit = none) (hNonEmpty : prevDiff ≠ []) :
    beforeTurn (rest ++ [prev]) sha prevDiff =
      rest ++ [{ prev with afterCommit := some sha, changedFiles := prevDiff },
               { beforeCommit := sha, afterCommit := none, changedFiles := [] }] := by
  have hEmp : prevDiff.isEmpty = false := by
    cases prevDiff with
    | nil => contradiction
    | cons _ _ => rfl
  simp [beforeTurn, List.reverse_append, hOpen, hEmp, List.append_assoc]

/-- Theorem: `BeforeTurn` drops a prior unclosed checkpoint that made zero file changes. -/
theorem beforeTurn_drops_prev_noop_aborted
    (rest : List Checkpoint) (prev : Checkpoint) (sha : Nat)
    (hOpen : prev.afterCommit = none) :
    beforeTurn (rest ++ [prev]) sha [] =
      rest ++ [{ beforeCommit := sha, afterCommit := none, changedFiles := [] }] := by
  simp [beforeTurn, List.reverse_append, hOpen]

/-- Theorem: `AfterTurn` drops a no-op turn (`changed = []`) so `/undo` continues
to target the most recent turn that actually edited files. -/
theorem afterTurn_drops_noop
    (rest : List Checkpoint) (last : Checkpoint) (sha : Nat)
    (hOpen : last.afterCommit = none) :
    afterTurn (rest ++ [last]) sha [] = rest := by
  simp [afterTurn, List.reverse_append, hOpen]

/-- Theorem: `AfterTurn` is idempotent once the top checkpoint is already finalized. -/
theorem afterTurn_idempotent
    (rest : List Checkpoint) (last : Checkpoint) (sha prevSha : Nat) (changed : List String)
    (hClosed : last.afterCommit = some prevSha) :
    afterTurn (rest ++ [last]) sha changed = rest ++ [last] := by
  simp [afterTurn, List.reverse_append, hClosed]

/-! ## Conflict Detection & Undo File Partitioning Safety -/

/-- Action emitted by `Undo` in execution order. -/
inductive UndoAction where
  | deleteFile  (path : String)
  | restoreFile (path : String)
  deriving DecidableEq, Repr

/-- Outcome of `Undo` planning before any disk mutation occurs. -/
inductive UndoPlan where
  | nothingToUndo
  | conflict (paths : List String)
  | apply (actions : List UndoAction)
  deriving DecidableEq, Repr

/-- Conflict set: paths touched by the undone turn(s) that were also modified by
the user after the turn ended. -/
def conflictPaths (touched userChanged : List String) : List String :=
  userChanged.filter (fun p => touched.contains p)

/-- Files in `touched` that existed in `target.beforeCommit` (restored via `git checkout`). -/
def filesToRestore (touched beforePaths : List String) : List String :=
  touched.filter (fun p => beforePaths.contains p)

/-- Files in `touched` that did NOT exist in `target.beforeCommit` (deleted via `safeRemoveWorktreeFile`). -/
def filesToDelete (touched beforePaths : List String) : List String :=
  touched.filter (fun p => !beforePaths.contains p)

/-- Complete `Undo` planner mirroring `Store.Undo`:
1. If `available == 0`, return `nothingToUndo`.
2. If `!force` and `conflictPaths touched userChanged` is non-empty, return `conflict` (zero disk writes).
3. Otherwise emit all `deleteFile` actions strictly BEFORE all `restoreFile` actions. -/
def planUndo (available : Nat) (touched userChanged beforePaths : List String) (force : Bool) : UndoPlan :=
  if available == 0 then
    .nothingToUndo
  else
    let conflicts := conflictPaths touched userChanged
    if !force && !conflicts.isEmpty then
      .conflict conflicts
    else
      let dels := (filesToDelete touched beforePaths).map UndoAction.deleteFile
      let rests := (filesToRestore touched beforePaths).map UndoAction.restoreFile
      .apply (dels ++ rests)

/-- Theorem: Without `force`, any overlapping user edit causes `planUndo` to refuse
with `.conflict` (preserving user edits with zero disk mutations). -/
theorem undo_refuses_on_conflict_without_force
    (avail : Nat) (touched userChanged beforePaths : List String) (p : String)
    (hAvail : avail > 0)
    (hInUser : p ∈ userChanged)
    (hInTouched : p ∈ touched) :
    ∃ cs, cs ≠ [] ∧ planUndo avail touched userChanged beforePaths false = .conflict cs := by
  have hAvailZero : (avail == 0) = false := by
    cases avail with
    | zero => omega
    | succ _ => rfl
  have hMem : p ∈ conflictPaths touched userChanged := by
    simp [conflictPaths, List.mem_filter, hInUser, hInTouched]
  have hNonEmpty : conflictPaths touched userChanged ≠ [] := by
    intro hNil
    rw [hNil] at hMem
    cases hMem
  have hIsEmptyFalse : (conflictPaths touched userChanged).isEmpty = false := by
    cases h : conflictPaths touched userChanged with
    | nil => exact absurd h hNonEmpty
    | cons _ _ => rfl
  refine ⟨conflictPaths touched userChanged, hNonEmpty, ?_⟩
  simp [planUndo, hAvailZero, hIsEmptyFalse]

/-- Theorem: When `force = true` and at least one checkpoint exists, `planUndo`
always produces `.apply` (never `.conflict`). -/
theorem undo_force_overrides_conflict
    (avail : Nat) (touched userChanged beforePaths : List String)
    (hAvail : avail > 0) :
    planUndo avail touched userChanged beforePaths true =
      .apply ((filesToDelete touched beforePaths).map UndoAction.deleteFile ++
              (filesToRestore touched beforePaths).map UndoAction.restoreFile) := by
  have hAvailZero : (avail == 0) = false := by
    cases avail with
    | zero => omega
    | succ _ => rfl
  simp [planUndo, hAvailZero]

/-- Theorem: Untouched files (`p ∉ touched`) are NEVER restored or deleted by `Undo`. -/
theorem undo_never_touches_unrelated_files
    (touched beforePaths : List String) (p : String) (hNotTouched : p ∉ touched) :
    p ∉ filesToRestore touched beforePaths ∧ p ∉ filesToDelete touched beforePaths := by
  constructor <;> simp [filesToRestore, filesToDelete, List.mem_filter, hNotTouched]

/-- Theorem: `filesToRestore` and `filesToDelete` form an exact disjoint partition of `touched`. -/
theorem undo_partition_disjoint
    (touched beforePaths : List String) (p : String) :
    ¬ (p ∈ filesToRestore touched beforePaths ∧ p ∈ filesToDelete touched beforePaths) := by
  intro ⟨hR, hD⟩
  simp [filesToRestore, filesToDelete, List.mem_filter] at hR hD
  exact hD.2 hR.2

theorem undo_partition_complete
    (touched beforePaths : List String) (p : String) (h : p ∈ touched) :
    p ∈ filesToRestore touched beforePaths ∨ p ∈ filesToDelete touched beforePaths := by
  by_cases hb : p ∈ beforePaths
  · left
    simp [filesToRestore, List.mem_filter, h, hb]
  · right
    simp [filesToDelete, List.mem_filter, h, hb]

/-- Helper predicate: every `deleteFile` action precedes every `restoreFile` action. -/
def deletesBeforeRestores : List UndoAction → Bool
  | [] => true
  | .deleteFile _ :: rest => deletesBeforeRestores rest
  | .restoreFile _ :: rest => rest.all (fun a => match a with | .restoreFile _ => true | .deleteFile _ => false)

/-- Theorem: `planUndo` always schedules all deletions strictly before all restorations,
preventing file ↔ directory replacement collisions during `git checkout`. -/
theorem undo_delete_precedes_restore_order
    (dels rests : List String) :
    deletesBeforeRestores (dels.map UndoAction.deleteFile ++ rests.map UndoAction.restoreFile) = true := by
  induction dels with
  | nil =>
    cases rests with
    | nil => rfl
    | cons r rs =>
      simp [deletesBeforeRestores]
  | cons d ds ih =>
    simpa [deletesBeforeRestores] using ih

end Snapshots

#print axioms Snapshots.clampUndoSteps_zero_available
#print axioms Snapshots.clampUndoSteps_bounds
#print axioms Snapshots.undoStartIndex_plus_steps_eq_available
#print axioms Snapshots.retention_kept_le_max
#print axioms Snapshots.beforeTurn_finalizes_prev_aborted
#print axioms Snapshots.beforeTurn_drops_prev_noop_aborted
#print axioms Snapshots.afterTurn_drops_noop
#print axioms Snapshots.afterTurn_idempotent
#print axioms Snapshots.undo_refuses_on_conflict_without_force
#print axioms Snapshots.undo_force_overrides_conflict
#print axioms Snapshots.undo_never_touches_unrelated_files
#print axioms Snapshots.undo_partition_disjoint
#print axioms Snapshots.undo_partition_complete
#print axioms Snapshots.undo_delete_precedes_restore_order
