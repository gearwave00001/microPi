/-
  formal/ChatRecall.lean
  Formal specification and verified invariants for µPi Lossless Compaction /
  On-Demand Chat Recall (`chat_search` + `chat_read`).

  Vocabulary matches `GLOSSARY.md` and `docs/adr/0001-chat-recall.md`.
  Zero `sorry`, zero unproven `axiom`, zero `native_decide`.
-/

namespace ChatRecall

/-- Entry classification on a µPi session log. -/
inductive EntryKind where
  | user
  | assistant
  | toolResult
  | bashExecution
  | customDisplay
  | customHidden
  | thinking
  | selfRecall
  | metaEntry
  deriving DecidableEq, Repr

/-- Optional `role` filter for `chat_search`. -/
inductive RoleFilter where
  | all
  | user
  | assistant
  | tool
  deriving DecidableEq, Repr

/-- Whether an `EntryKind` is eligible for `chat_search` and `chat_read`.
Excludes `thinking`, `selfRecall` (`chat_search`/`chat_read` own outputs),
`customHidden`, and `metaEntry`. -/
def isRecallableKind : EntryKind → Bool
  | .user => true
  | .assistant => true
  | .toolResult => true
  | .bashExecution => true
  | .customDisplay => true
  | .customHidden => false
  | .thinking => false
  | .selfRecall => false
  | .metaEntry => false

/-- Role filter predicate matching `chat_search(role=...)`. -/
def matchesRoleFilter (f : RoleFilter) (k : EntryKind) : Bool :=
  match f with
  | .all => isRecallableKind k
  | .user => k == .user
  | .assistant => k == .assistant
  | .tool => k == .toolResult || k == .bashExecution

/-- Raw entry stored in the append-only Session Log. -/
structure RawEntry where
  id : Nat
  kind : EntryKind
  text : String
  deriving DecidableEq, Repr

/-- Context-edit override on the Active Branch. -/
inductive EditOverlay where
  | deleted
  | replaced (text : String)
  deriving DecidableEq, Repr

/-- Abstract state of one µPi Session Log viewed through `ReadonlySessionManager`.
- `activeBranch` is the ordered list of entries from root to current leaf (`GetBranch()`).
- `firstKeptEntryId` is the `firstKeptEntryID` of the latest `CompactionEntry` on the Active Branch, if any.
- `edits` maps target entry IDs to their effective `context_edit` overlay on the Active Branch. -/
structure State where
  activeBranch : List RawEntry
  firstKeptEntryId : Option Nat
  edits : List (Nat × EditOverlay)
  deriving DecidableEq, Repr

/-- A single entry in the derived Recall Record. -/
structure RecallEntry where
  id : Nat
  kind : EntryKind
  effectiveText : String
  isCompacted : Bool
  deriving DecidableEq, Repr

/-- Lookup the latest `context_edit` overlay for `id` (most recent edit wins). -/
def lookupEdit (edits : List (Nat × EditOverlay)) (id : Nat) : Option EditOverlay :=
  match edits with
  | [] => none
  | (k, v) :: rest => if k == id then some v else lookupEdit rest id

/-- Whether `id` is deleted on the Active Branch. -/
def isDeleted (edits : List (Nat × EditOverlay)) (id : Nat) : Bool :=
  match lookupEdit edits id with
  | some .deleted => true
  | _ => false

/-- Whether `id` appears on `activeBranch`. -/
def onActiveBranch (branch : List RawEntry) (id : Nat) : Bool :=
  branch.any (fun e => e.id == id)

/-- Effective text of an entry after applying any `context_edit` replacement. -/
def effectiveTextOf (edits : List (Nat × EditOverlay)) (e : RawEntry) : String :=
  match lookupEdit edits e.id with
  | some (.replaced t) => t
  | _ => e.text

/-- Build the Recall Record along `activeBranch`, tracking whether we have
reached `firstKeptEntryId` yet. Entries strictly before `firstKeptEntryId`
are tagged `isCompacted = true`. -/
def buildRecallRecordAux
    (edits : List (Nat × EditOverlay))
    (firstKept : Option Nat)
    (seenKept : Bool)
    (branch : List RawEntry) : List RecallEntry :=
  match branch with
  | [] => []
  | e :: rest =>
      let nowKept :=
        match firstKept with
        | none => true
        | some keptId => seenKept || (e.id == keptId)
      let tail := buildRecallRecordAux edits firstKept nowKept rest
      if isRecallableKind e.kind && !isDeleted edits e.id then
        { id := e.id
          kind := e.kind
          effectiveText := effectiveTextOf edits e
          isCompacted := !nowKept } :: tail
      else
        tail

/-- Derived Recall Record for `s`. -/
def buildRecallRecord (s : State) : List RecallEntry :=
  buildRecallRecordAux s.edits s.firstKeptEntryId false s.activeBranch

-- =========================================================================
-- State Machine & Structural Invariant
-- =========================================================================

/-- State transitions affecting the Session Log view. -/
inductive Action where
  | append (e : RawEntry)
  | compact (firstKeptId : Nat)
  | deleteEntry (targetId : Nat)
  | replaceEntry (targetId : Nat) (newText : String)
  | switchBranch (newBranch : List RawEntry) (newFirstKept : Option Nat) (newEdits : List (Nat × EditOverlay))
  deriving DecidableEq, Repr

def init : State :=
  { activeBranch := [], firstKeptEntryId := none, edits := [] }

/-- Unique IDs along a branch list. -/
def uniqueIds (branch : List RawEntry) : Prop :=
  branch.map (·.id) |>.Nodup

/-- Structural invariant: every entry on the Active Branch has a unique ID,
and `firstKeptEntryId`, when present, refers to an entry on the Active Branch. -/
def invariant (s : State) : Prop :=
  uniqueIds s.activeBranch ∧
  ∀ keptId, s.firstKeptEntryId = some keptId → onActiveBranch s.activeBranch keptId = true

/-- Guarded transition function: invalid transitions (duplicate ID on append,
non-existent `firstKeptId` on compact, or non-unique branch on switch) are
rejected as no-ops (fail-closed). -/
def step (s : State) (a : Action) : State :=
  match a with
  | .append e =>
      if onActiveBranch s.activeBranch e.id then s
      else { s with activeBranch := s.activeBranch ++ [e] }
  | .compact keptId =>
      if onActiveBranch s.activeBranch keptId then
        { s with firstKeptEntryId := some keptId }
      else s
  | .deleteEntry targetId =>
      if onActiveBranch s.activeBranch targetId then
        { s with edits := (targetId, .deleted) :: s.edits }
      else s
  | .replaceEntry targetId newText =>
      if onActiveBranch s.activeBranch targetId && !isDeleted s.edits targetId then
        { s with edits := (targetId, .replaced newText) :: s.edits }
      else s
  | .switchBranch newBranch newFirstKept newEdits =>
      if (newBranch.map (·.id)).Nodup ∧
         (match newFirstKept with
          | none => true
          | some k => onActiveBranch newBranch k) = true then
        { activeBranch := newBranch, firstKeptEntryId := newFirstKept, edits := newEdits }
      else s

-- Helper lemmas for `uniqueIds` and `onActiveBranch`

private theorem onActiveBranch_iff_mem (branch : List RawEntry) (id : Nat) :
    onActiveBranch branch id = true ↔ ∃ e ∈ branch, e.id = id := by
  unfold onActiveBranch
  simp [List.any_eq_true]

private theorem not_onActiveBranch_not_mem_map (branch : List RawEntry) (id : Nat)
    (h : onActiveBranch branch id = false) :
    id ∉ branch.map (·.id) := by
  intro hmem
  rw [List.mem_map] at hmem
  rcases hmem with ⟨e, he, hid⟩
  have htrue : onActiveBranch branch id = true :=
    (onActiveBranch_iff_mem branch id).2 ⟨e, he, hid⟩
  rw [h] at htrue
  cases htrue

private theorem nodup_append_singleton {α : Type} {l : List α} {x : α}
    (hnd : l.Nodup) (hx : x ∉ l) :
    (l ++ [x]).Nodup := by
  induction l with
  | nil => simp
  | cons a t ih =>
      simp only [List.cons_append, List.nodup_cons] at hnd ⊢
      constructor
      · intro hmem
        rw [List.mem_append, List.mem_singleton] at hmem
        cases hmem with
        | inl ht => exact hnd.1 ht
        | inr hax => exact hx (by simp [hax])
      · exact ih hnd.2 (fun ht => hx (List.mem_cons_of_mem a ht))

theorem init_invariant : invariant init := by
  constructor
  · simp [init, uniqueIds]
  · intro keptId h
    simp [init] at h

theorem step_preserves_invariant (s : State) (a : Action) (hinv : invariant s) :
    invariant (step s a) := by
  rcases hinv with ⟨huniq, hkept⟩
  cases a with
  | append e =>
      unfold step
      by_cases hon : onActiveBranch s.activeBranch e.id = true
      · simp [hon]
        exact ⟨huniq, hkept⟩
      · have hfalse : onActiveBranch s.activeBranch e.id = false := by
          cases hval : onActiveBranch s.activeBranch e.id <;> simp_all
        simp [hfalse]
        constructor
        · unfold uniqueIds
          rw [List.map_append, List.map_singleton]
          exact nodup_append_singleton huniq (not_onActiveBranch_not_mem_map s.activeBranch e.id hfalse)
        · intro keptId hk
          have hprev := hkept keptId hk
          rw [onActiveBranch_iff_mem] at hprev ⊢
          rcases hprev with ⟨e0, he0, hid0⟩
          exact ⟨e0, List.mem_append_left [e] he0, hid0⟩
  | compact keptId =>
      unfold step
      by_cases hon : onActiveBranch s.activeBranch keptId = true
      · simp [hon]
        constructor
        · exact huniq
        · intro k hk
          cases hk
          exact hon
      · have hfalse : onActiveBranch s.activeBranch keptId = false := by
          cases hval : onActiveBranch s.activeBranch keptId <;> simp_all
        simp [hfalse]
        exact ⟨huniq, hkept⟩
  | deleteEntry targetId =>
      unfold step
      dsimp only
      split <;> exact ⟨huniq, hkept⟩
  | replaceEntry targetId newText =>
      unfold step
      dsimp only
      split <;> exact ⟨huniq, hkept⟩
  | switchBranch newBranch newFirstKept newEdits =>
      unfold step
      dsimp only
      by_cases hcond : (newBranch.map (·.id)).Nodup ∧
          (match newFirstKept with
           | none => true
           | some k => onActiveBranch newBranch k) = true
      · simp only [hcond, and_self, ↓reduceIte]
        rcases hcond with ⟨hnd, hfk⟩
        constructor
        · exact hnd
        · intro k hk
          dsimp only at hk ⊢
          rw [hk] at hfk
          exact hfk
      · simp only [hcond, ↓reduceIte]
        exact ⟨huniq, hkept⟩

-- =========================================================================
-- Core Recall Record Invariants (Active Branch, Redaction, Hygiene)
-- =========================================================================

private theorem mem_buildRecallRecordAux_props
    (edits : List (Nat × EditOverlay)) (firstKept : Option Nat) (seenKept : Bool)
    (branch : List RawEntry) (r : RecallEntry)
    (hmem : r ∈ buildRecallRecordAux edits firstKept seenKept branch) :
    (∃ e ∈ branch, e.id = r.id ∧ e.kind = r.kind) ∧
    isRecallableKind r.kind = true ∧
    isDeleted edits r.id = false := by
  induction branch generalizing seenKept with
  | nil =>
      simp [buildRecallRecordAux] at hmem
  | cons e rest ih =>
      unfold buildRecallRecordAux at hmem
      dsimp only at hmem
      split at hmem
      · rename_i hok
        simp only [Bool.and_eq_true, Bool.not_eq_true'] at hok
        rw [List.mem_cons] at hmem
        cases hmem with
        | inl heq =>
            subst heq
            exact ⟨⟨e, List.mem_cons_self, rfl, rfl⟩, hok.1, hok.2⟩
        | inr htail =>
            rcases ih _ htail with ⟨⟨e0, he0, hid, hkind⟩, hrec, hdel⟩
            exact ⟨⟨e0, List.mem_cons_of_mem e he0, hid, hkind⟩, hrec, hdel⟩
      · rcases ih _ hmem with ⟨⟨e0, he0, hid, hkind⟩, hrec, hdel⟩
        exact ⟨⟨e0, List.mem_cons_of_mem e he0, hid, hkind⟩, hrec, hdel⟩

/-- Every entry in the Recall Record originates from the Active Branch. -/
theorem recallRecord_only_activeBranch (s : State) (r : RecallEntry)
    (hmem : r ∈ buildRecallRecord s) :
    onActiveBranch s.activeBranch r.id = true := by
  rcases mem_buildRecallRecordAux_props s.edits s.firstKeptEntryId false s.activeBranch r hmem with
    ⟨⟨e, he, hid, _⟩, _, _⟩
  exact (onActiveBranch_iff_mem s.activeBranch r.id).2 ⟨e, he, hid⟩

/-- Redaction non-resurrection: a deleted entry never appears in the Recall Record. -/
theorem recallRecord_excludes_deleted (s : State) (r : RecallEntry)
    (hmem : r ∈ buildRecallRecord s) :
    isDeleted s.edits r.id = false := by
  exact (mem_buildRecallRecordAux_props s.edits s.firstKeptEntryId false s.activeBranch r hmem).2.2

/-- Anti-recursion: `chat_search`/`chat_read` own outputs (`selfRecall`) never appear in the Recall Record. -/
theorem recallRecord_excludes_selfRecall (s : State) (r : RecallEntry)
    (hmem : r ∈ buildRecallRecord s) :
    r.kind ≠ .selfRecall := by
  have hrec := (mem_buildRecallRecordAux_props s.edits s.firstKeptEntryId false s.activeBranch r hmem).2.1
  intro heq
  rw [heq] at hrec
  cases hrec

/-- Thinking exclusion: `thinking` blocks never appear in the Recall Record. -/
theorem recallRecord_excludes_thinking (s : State) (r : RecallEntry)
    (hmem : r ∈ buildRecallRecord s) :
    r.kind ≠ .thinking := by
  have hrec := (mem_buildRecallRecordAux_props s.edits s.firstKeptEntryId false s.activeBranch r hmem).2.1
  intro heq
  rw [heq] at hrec
  cases hrec

/-- Deleting an entry makes `isDeleted` true, and a subsequent `replaceEntry`
cannot resurrect it (fail-closed non-resurrection across transitions). -/
theorem delete_then_replace_stays_deleted (s : State) (targetId : Nat) (newText : String)
    (hdel : isDeleted s.edits targetId = true) :
    isDeleted (step s (.replaceEntry targetId newText)).edits targetId = true := by
  unfold step
  simp [hdel]

-- =========================================================================
-- Clamping & Budget Contracts (mirroring `gpi` bounds)
-- =========================================================================

def defaultSearchLimit : Nat := 8
def maxSearchLimit : Nat := 20

def clampSearchLimit (requested : Nat) : Nat :=
  if requested == 0 then defaultSearchLimit
  else if requested > maxSearchLimit then maxSearchLimit
  else requested

def defaultNeighbors : Nat := 1
def maxNeighbors : Nat := 5

def clampNeighborCount (requested : Nat) : Nat :=
  if requested > maxNeighbors then maxNeighbors else requested

def defaultReadMaxChars : Nat := 6000
def minReadMaxChars : Nat := 500
def maxReadMaxChars : Nat := 16000

def clampReadMaxChars (requested : Nat) : Nat :=
  if requested == 0 then defaultReadMaxChars
  else if requested < minReadMaxChars then minReadMaxChars
  else if requested > maxReadMaxChars then maxReadMaxChars
  else requested

theorem clampSearchLimit_bounds (requested : Nat) :
    1 ≤ clampSearchLimit requested ∧ clampSearchLimit requested ≤ maxSearchLimit := by
  unfold clampSearchLimit defaultSearchLimit maxSearchLimit
  by_cases h0 : requested = 0
  · simp [h0]
  · have hbeq : (requested == 0) = false := by simp [h0]
    simp only [hbeq, Bool.false_eq_true, ↓reduceIte]
    split <;> omega

theorem clampNeighborCount_bounds (requested : Nat) :
    clampNeighborCount requested ≤ maxNeighbors := by
  unfold clampNeighborCount maxNeighbors
  split <;> omega

theorem clampReadMaxChars_bounds (requested : Nat) :
    minReadMaxChars ≤ clampReadMaxChars requested ∧
    clampReadMaxChars requested ≤ maxReadMaxChars := by
  unfold clampReadMaxChars defaultReadMaxChars minReadMaxChars maxReadMaxChars
  split
  · omega
  · split
    · omega
    · split <;> omega

/-- Target-priority budget allocation: target receives at least 50% of `totalBudget`
(and at most `totalBudget`), while neighbors share only the remaining budget. -/
def allocateReadBudgets (totalBudget targetLen : Nat) : Nat × Nat :=
  let clampedTotal := clampReadMaxChars totalBudget
  let targetFloor := clampedTotal / 2
  let targetAlloc :=
    if targetLen ≤ clampedTotal then max targetLen targetFloor
    else clampedTotal
  (targetAlloc, clampedTotal - targetAlloc)

theorem allocateReadBudgets_le_total (totalBudget targetLen : Nat) :
    let (tAlloc, nAlloc) := allocateReadBudgets totalBudget targetLen
    tAlloc + nAlloc = clampReadMaxChars totalBudget := by
  unfold allocateReadBudgets
  have hb := clampReadMaxChars_bounds totalBudget
  dsimp only
  split <;> omega

theorem allocateReadBudgets_target_priority (totalBudget targetLen : Nat) :
    (allocateReadBudgets totalBudget targetLen).1 ≥ clampReadMaxChars totalBudget / 2 := by
  unfold allocateReadBudgets
  dsimp only
  split <;> omega

-- =========================================================================
-- Search Semantics (AND-priority with OR-fallback only when zero AND hits)
-- =========================================================================

/-- Abstract search over `RecallRecord` given caller-supplied `matchesAll` (AND)
and `matchesAny` (OR) predicates. -/
def searchHits
    (s : State)
    (role : RoleFilter)
    (matchesAll matchesAny : RecallEntry → Bool)
    (requestedLimit : Nat) : List RecallEntry :=
  let lim := clampSearchLimit requestedLimit
  let eligible := (buildRecallRecord s).filter (fun r => matchesRoleFilter role r.kind)
  let andHits := eligible.filter matchesAll
  if andHits.isEmpty then
    (eligible.filter matchesAny).take lim
  else
    andHits.take lim

theorem searchHits_length_le_cap
    (s : State) (role : RoleFilter)
    (matchesAll matchesAny : RecallEntry → Bool)
    (requestedLimit : Nat) :
    (searchHits s role matchesAll matchesAny requestedLimit).length ≤ maxSearchLimit := by
  unfold searchHits
  dsimp only
  have hlim := (clampSearchLimit_bounds requestedLimit).2
  split
  · have ht := List.length_take_le (clampSearchLimit requestedLimit)
      (((buildRecallRecord s).filter (fun r => matchesRoleFilter role r.kind)).filter matchesAny)
    omega
  · have ht := List.length_take_le (clampSearchLimit requestedLimit)
      (((buildRecallRecord s).filter (fun r => matchesRoleFilter role r.kind)).filter matchesAll)
    omega

/-- AND-priority invariant: whenever at least one eligible AND match exists,
every returned search hit satisfies `matchesAll` (no OR fallback pollution). -/
theorem searchHits_and_priority
    (s : State) (role : RoleFilter)
    (matchesAll matchesAny : RecallEntry → Bool)
    (requestedLimit : Nat)
    (r0 : RecallEntry)
    (hmem0 : r0 ∈ (buildRecallRecord s).filter (fun r => matchesRoleFilter role r.kind))
    (hand0 : matchesAll r0 = true) :
    ∀ r ∈ searchHits s role matchesAll matchesAny requestedLimit, matchesAll r = true := by
  unfold searchHits
  dsimp only
  have hne : (((buildRecallRecord s).filter (fun r => matchesRoleFilter role r.kind)).filter matchesAll).isEmpty = false := by
    have hin : r0 ∈ ((buildRecallRecord s).filter (fun r => matchesRoleFilter role r.kind)).filter matchesAll :=
      List.mem_filter.2 ⟨hmem0, hand0⟩
    cases handEq : ((buildRecallRecord s).filter (fun r => matchesRoleFilter role r.kind)).filter matchesAll with
    | nil => rw [handEq] at hin; cases hin
    | cons _ _ => rfl
  simp only [hne, Bool.false_eq_true, ↓reduceIte]
  intro r hr
  have hrIn : r ∈ ((buildRecallRecord s).filter (fun r => matchesRoleFilter role r.kind)).filter matchesAll :=
    List.mem_of_mem_take hr
  exact (List.mem_filter.1 hrIn).2

-- =========================================================================
-- Read Window Semantics (Fail-Closed & Bounded)
-- =========================================================================

/-- Find the 0-based index of `targetId` in `record`. -/
def findIndexById (record : List RecallEntry) (targetId : Nat) : Option Nat :=
  let rec go (idx : Nat) : List RecallEntry → Option Nat
    | [] => none
    | r :: rest => if r.id == targetId then some idx else go (idx + 1) rest
  go 0 record

private theorem findIndexById_go_none_iff (record : List RecallEntry) (targetId idx : Nat) :
    findIndexById.go targetId idx record = none ↔ ∀ r ∈ record, r.id ≠ targetId := by
  induction record generalizing idx with
  | nil => simp [findIndexById.go]
  | cons r rest ih =>
      unfold findIndexById.go
      by_cases heq : (r.id == targetId) = true
      · have hrid : r.id = targetId := by simpa using heq
        simp [hrid]
      · have hne : r.id ≠ targetId := by
          intro h; apply heq; simp [h]
        have hfalse : (r.id == targetId) = false := by
          cases hval : (r.id == targetId) <;> simp_all
        simp [hfalse, ih (idx + 1), hne]

private theorem findIndexById_go_some_props (record : List RecallEntry) (targetId base idx : Nat)
    (h : findIndexById.go targetId base record = some idx) :
    base ≤ idx ∧ idx < base + record.length ∧
    ∃ r ∈ record, r.id = targetId := by
  induction record generalizing base with
  | nil => simp [findIndexById.go] at h
  | cons r rest ih =>
      unfold findIndexById.go at h
      split at h
      · rename_i heq
        cases h
        refine ⟨Nat.le_refl _, by simp, r, List.mem_cons_self, by simpa using heq⟩
      · rcases ih (base + 1) h with ⟨hle, hlt, r0, hr0, hid0⟩
        refine ⟨by omega, by simp; omega, r0, List.mem_cons_of_mem r hr0, hid0⟩

/-- Read target entry plus up to `before` preceding and `after` following
Recallable Entries on the Active Branch. Returns `none` (fail-closed) when
`targetId` is absent from the Recall Record. -/
def readWindow (s : State) (targetId before after : Nat) : Option (List RecallEntry) :=
  let record := buildRecallRecord s
  match findIndexById record targetId with
  | none => none
  | some idx =>
      let b := clampNeighborCount before
      let a := clampNeighborCount after
      let start := idx - b
      let count := (idx - start) + 1 + a
      some ((record.drop start).take count)

/-- Fail-closed off-branch invariant: `chat_read` on any ID not on the Active Branch
always returns `none`. -/
theorem readWindow_off_branch_none (s : State) (targetId before after : Nat)
    (hoff : onActiveBranch s.activeBranch targetId = false) :
    readWindow s targetId before after = none := by
  unfold readWindow findIndexById
  have hnone : findIndexById.go targetId 0 (buildRecallRecord s) = none := by
    rw [findIndexById_go_none_iff]
    intro r hr heq
    have hon := recallRecord_only_activeBranch s r hr
    rw [heq, hoff] at hon
    cases hon
  simp [hnone]

/-- Fail-closed redaction invariant: `chat_read` on any deleted entry always returns `none`. -/
theorem readWindow_deleted_none (s : State) (targetId before after : Nat)
    (hdel : isDeleted s.edits targetId = true) :
    readWindow s targetId before after = none := by
  unfold readWindow findIndexById
  have hnone : findIndexById.go targetId 0 (buildRecallRecord s) = none := by
    rw [findIndexById_go_none_iff]
    intro r hr heq
    have hndel := recallRecord_excludes_deleted s r hr
    rw [heq, hdel] at hndel
    cases hndel
  simp [hnone]

/-- Window size bound: `chat_read` never returns more than `maxNeighbors + 1 + maxNeighbors = 11` entries. -/
theorem readWindow_size_le_11 (s : State) (targetId before after : Nat)
    (win : List RecallEntry)
    (h : readWindow s targetId before after = some win) :
    win.length ≤ maxNeighbors + 1 + maxNeighbors := by
  unfold readWindow at h
  dsimp only at h
  split at h
  · cases h
  · rename_i idx _
    cases h
    have hb := clampNeighborCount_bounds before
    have ha := clampNeighborCount_bounds after
    have htake := List.length_take_le
      (idx - (idx - clampNeighborCount before) + 1 + clampNeighborCount after)
      ((buildRecallRecord s).drop (idx - clampNeighborCount before))
    omega

-- =========================================================================
-- Non-Vacuity Witnesses (Concrete Reachable Traces)
-- =========================================================================

private def sampleState : State :=
  let s0 := init
  let s1 := step s0 (.append { id := 1, kind := .user, text := "set pane height to 14" })
  let s2 := step s1 (.append { id := 2, kind := .thinking, text := "internal pane height thought" })
  let s3 := step s2 (.append { id := 3, kind := .assistant, text := "Pane height updated to 14." })
  let s4 := step s3 (.append { id := 4, kind := .selfRecall, text := "chat_search pane height" })
  let s5 := step s4 (.append { id := 5, kind := .user, text := "secret api key 12345" })
  let s6 := step s5 (.deleteEntry 5)
  let s7 := step s6 (.append { id := 6, kind := .user, text := "new topic after compaction" })
  step s7 (.compact 6)

/-- Happy-path witness: entry 1 and 3 are recallable & marked `isCompacted = true`,
entry 6 is `isCompacted = false`, while thinking (2), selfRecall (4), and deleted (5) are excluded. -/
example : (buildRecallRecord sampleState).map (fun r => (r.id, r.isCompacted)) =
    [(1, true), (3, true), (6, false)] := by
  rfl

/-- Fail-closed witness: reading deleted entry 5 or off-branch entry 99 returns `none`. -/
example : readWindow sampleState 5 1 1 = none ∧ readWindow sampleState 99 1 1 = none := by
  decide

/-- Happy-path read witness: reading entry 3 with `before=1, after=1` skips invisible entries 2, 4, 5
and returns exact visible neighbors `[1, 3, 6]`. -/
example : (readWindow sampleState 3 1 1).map (fun l => l.map (·.id)) = some [1, 3, 6] := by
  rfl

/-- AND-priority witness: when entry 1 matches both terms and entry 3 matches only one,
`searchHits` returns ONLY entry 1 (no OR fallback pollution). -/
example :
    (searchHits sampleState .all
      (fun r => r.id == 1)
      (fun r => r.id == 1 || r.id == 3)
      8).map (·.id) = [1] := by
  rfl

/-- OR-fallback witness: when 0 entries satisfy AND, `searchHits` falls back to OR matches. -/
example :
    (searchHits sampleState .all
      (fun _ => false)
      (fun r => r.id == 3)
      8).map (·.id) = [3] := by
  rfl

end ChatRecall

#print axioms ChatRecall.init_invariant
#print axioms ChatRecall.step_preserves_invariant
#print axioms ChatRecall.recallRecord_only_activeBranch
#print axioms ChatRecall.recallRecord_excludes_deleted
#print axioms ChatRecall.recallRecord_excludes_selfRecall
#print axioms ChatRecall.recallRecord_excludes_thinking
#print axioms ChatRecall.delete_then_replace_stays_deleted
#print axioms ChatRecall.clampSearchLimit_bounds
#print axioms ChatRecall.clampNeighborCount_bounds
#print axioms ChatRecall.clampReadMaxChars_bounds
#print axioms ChatRecall.allocateReadBudgets_le_total
#print axioms ChatRecall.allocateReadBudgets_target_priority
#print axioms ChatRecall.searchHits_length_le_cap
#print axioms ChatRecall.searchHits_and_priority
#print axioms ChatRecall.readWindow_off_branch_none
#print axioms ChatRecall.readWindow_deleted_none
#print axioms ChatRecall.readWindow_size_le_11
