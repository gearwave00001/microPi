/-
Formal model and lifecycle invariants for µPi's opt-in token-budget hard stop.

Ground truth (read from repository source):
- `coding/session_meter.go`:
    * `sessionMeterState` (`warned80`, `warned90`, `budgetStopped`)
    * `SetMaxTokens` — resets `sessionMeterState{}` when the cap changes
    * `tokenBudgetStopped` — returns `false` when `maxTokens <= 0`, else `budgetStopped`
    * `tokenBudgetExceeded(total, cap)` — `cap > 0 && total >= cap`
    * `tokenBudgetWarnLevel(total, cap, warned80, warned90)` — overflow-free 80%/90% tiers
    * `onTurnEndMeter` — hard-stops only when `maxTokens > 0 && total >= maxTokens`
    * `maybeSteerTokenMeter` — emits one-shot 80%/90% soft warnings when not stopped
- `coding/session.go`:
    * `ReplaceInner` — clears `s.meter = sessionMeterState{}` (retaining `maxTokens`)
    * `prepareContentRun` — rejects prompts when `tokenBudgetStopped()`
    * `checkCompactionDecision`, `compactAhead` — block auto-compaction when `tokenBudgetStopped()`
- `coding/session_boundaries.go`:
    * FinishTurn hook & `runBeforeSettleBoundary` — end turn when `tokenBudgetStopped()`
- `coding/session_recovery.go`:
    * `runPostAgentRunsWith`, `handlePostAgentRun` — skip recovery when `tokenBudgetStopped()`
- `coding/session_run_state.go`:
    * `BeginRunStart` — rejects follow-up runs when `tokenBudgetStopped()`

Lean 4 core only: no mathlib, no `sorry`, no `native_decide`, no custom axioms.
-/

namespace TokenBudget

/-! ## Session meter state and predicates -/

/-- Token-budget subset of `coding.Session` and `sessionMeterState`.
`maxTokens = 0` means the opt-in budget is disabled (unlimited). -/
structure SessionState where
  maxTokens : Nat
  totalTokens : Nat
  budgetStopped : Bool
  warned80 : Bool
  warned90 : Bool
  deriving DecidableEq, Repr

/-- Mirrors `tokenBudgetExceeded(total, cap)`. -/
def tokenBudgetExceeded (total cap : Nat) : Bool :=
  cap > 0 && total >= cap

/-- Mirrors `tokenBudgetWarnLevel(total, cap, warned80, warned90)` using the exact
overflow-free quotient/remainder arithmetic from `coding/session_meter.go`.
Returns `2` for ≥90%, `1` for ≥80%, `0` otherwise. -/
def tokenBudgetWarnLevel (total cap : Nat) (warned80 warned90 : Bool) : Nat :=
  if cap == 0 then 0
  else
    let thresh90 := 9 * (cap / 10) + (9 * (cap % 10) + 9) / 10
    if !warned90 && total >= thresh90 then 2
    else
      let thresh80 := 4 * (cap / 5) + (4 * (cap % 5) + 4) / 5
      if !warned80 && !warned90 && total >= thresh80 then 1
      else 0

/-- Mirrors `Session.tokenBudgetStopped()` / `Session.TokenBudgetStopped()`. -/
def tokenBudgetStopped (s : SessionState) : Bool :=
  s.maxTokens > 0 && s.budgetStopped

/-- Result of `onTurnEndMeter`: next state, `shouldStop`, and `emitNotice`. -/
structure TurnEndMeterResult where
  state : SessionState
  shouldStop : Bool
  emitNotice : Bool
  deriving DecidableEq, Repr

/-- Mirrors `Session.onTurnEndMeter`. -/
def onTurnEndMeter (s : SessionState) : TurnEndMeterResult :=
  if s.maxTokens == 0 then
    { state := s, shouldStop := false, emitNotice := false }
  else if tokenBudgetExceeded s.totalTokens s.maxTokens then
    let emitNotice := !s.budgetStopped
    { state := { s with budgetStopped := true }
      shouldStop := true
      emitNotice := emitNotice }
  else
    { state := s, shouldStop := false, emitNotice := false }

/-- Mirrors the warning-flag transition in `Session.maybeSteerTokenMeter`. -/
def maybeSteerTokenMeter (s : SessionState) : SessionState :=
  if tokenBudgetStopped s || s.maxTokens == 0 then s
  else
    match tokenBudgetWarnLevel s.totalTokens s.maxTokens s.warned80 s.warned90 with
    | 2 => { s with warned80 := true, warned90 := true }
    | 1 => { s with warned80 := true }
    | _ => s

/-! ## Post-turn and follow-up admission guards -/

/-- Mirrors `handlePostAgentRun` / `runPostAgentRunsWith` / `runBeforeSettleBoundary`. -/
def canRunPostTurnRecovery (s : SessionState) : Bool :=
  !tokenBudgetStopped s

/-- Mirrors `checkCompactionDecision` / `compactAhead`. -/
def canRunCompaction (s : SessionState) : Bool :=
  !tokenBudgetStopped s

/-- Mirrors `prepareContentRun` / `BeginRunStart`. -/
def canRunFollowUp (s : SessionState) : Bool :=
  !tokenBudgetStopped s

/-! ## Reset operations -/

/-- Mirrors `Session.SetMaxTokens(limit)` (for non-negative `limit : Nat`).
Changing the cap clears `budgetStopped`, `warned80`, and `warned90`. -/
def setMaxTokens (s : SessionState) (limit : Nat) : SessionState :=
  if s.maxTokens != limit then
    { s with
      maxTokens := limit
      budgetStopped := false
      warned80 := false
      warned90 := false }
  else
    s

/-- Mirrors `Session.ReplaceInner(sess)`: clears `sessionMeterState{}` while
retaining the configured `maxTokens`. -/
def replaceInner (s : SessionState) : SessionState :=
  { s with
    budgetStopped := false
    warned80 := false
    warned90 := false }

/-! ## (a) Opt-in disabled (`maxTokens = 0`): hard-stop never fires -/

theorem tokenBudgetStopped_disabled (s : SessionState) (h : s.maxTokens = 0) :
    tokenBudgetStopped s = false := by
  simp [tokenBudgetStopped, h]

theorem onTurnEndMeter_disabled (s : SessionState) (h : s.maxTokens = 0) :
    (onTurnEndMeter s).state = s ∧
    (onTurnEndMeter s).shouldStop = false ∧
    (onTurnEndMeter s).emitNotice = false := by
  simp [onTurnEndMeter, h]

theorem onTurnEndMeter_disabled_stays_false (s : SessionState)
    (hcap : s.maxTokens = 0) (hstop : s.budgetStopped = false) :
    (onTurnEndMeter s).state.budgetStopped = false ∧
    (onTurnEndMeter s).shouldStop = false := by
  simp [onTurnEndMeter, hcap, hstop]

theorem warnLevel_disabled (total : Nat) (w80 w90 : Bool) :
    tokenBudgetWarnLevel total 0 w80 w90 = 0 := by
  simp [tokenBudgetWarnLevel]

theorem maybeSteerTokenMeter_disabled (s : SessionState) (h : s.maxTokens = 0) :
    maybeSteerTokenMeter s = s := by
  simp [maybeSteerTokenMeter, h]

theorem disabled_permits_all (s : SessionState) (h : s.maxTokens = 0) :
    canRunPostTurnRecovery s = true ∧
    canRunCompaction s = true ∧
    canRunFollowUp s = true := by
  simp [canRunPostTurnRecovery, canRunCompaction, canRunFollowUp, tokenBudgetStopped, h]

/-! ## (b) Hard-stop firing and blocking of recovery, compaction, and follow-ups -/

theorem onTurnEndMeter_triggers_hard_stop (s : SessionState)
    (hcap : s.maxTokens > 0) (htotal : s.totalTokens ≥ s.maxTokens) :
    (onTurnEndMeter s).state.budgetStopped = true ∧
    (onTurnEndMeter s).shouldStop = true ∧
    tokenBudgetStopped (onTurnEndMeter s).state = true := by
  have hne : (s.maxTokens == 0) = false := by
    cases hm : s.maxTokens with
    | zero => omega
    | succ _ => rfl
  have hex : tokenBudgetExceeded s.totalTokens s.maxTokens = true := by
    simp [tokenBudgetExceeded, hcap, htotal]
  simp [onTurnEndMeter, hne, hex, tokenBudgetStopped, hcap]

theorem onTurnEndMeter_notice_emitted_once (s : SessionState)
    (hcap : s.maxTokens > 0) (htotal : s.totalTokens ≥ s.maxTokens) :
    (onTurnEndMeter (onTurnEndMeter s).state).emitNotice = false := by
  have hne : (s.maxTokens == 0) = false := by
    cases hm : s.maxTokens with
    | zero => omega
    | succ _ => rfl
  have hex : tokenBudgetExceeded s.totalTokens s.maxTokens = true := by
    simp [tokenBudgetExceeded, hcap, htotal]
  simp [onTurnEndMeter, hne, hex]

theorem hard_stop_blocks_all (s : SessionState)
    (hcap : s.maxTokens > 0) (hstop : s.budgetStopped = true) :
    canRunPostTurnRecovery s = false ∧
    canRunCompaction s = false ∧
    canRunFollowUp s = false := by
  simp [canRunPostTurnRecovery, canRunCompaction, canRunFollowUp,
    tokenBudgetStopped, hcap, hstop]

theorem onTurnEndMeter_exceeded_blocks_all (s : SessionState)
    (hcap : s.maxTokens > 0) (htotal : s.totalTokens ≥ s.maxTokens) :
    let s' := (onTurnEndMeter s).state
    canRunPostTurnRecovery s' = false ∧
    canRunCompaction s' = false ∧
    canRunFollowUp s' = false := by
  have ⟨hb, _, _⟩ := onTurnEndMeter_triggers_hard_stop s hcap htotal
  have hm : (onTurnEndMeter s).state.maxTokens = s.maxTokens := by
    have hne : (s.maxTokens == 0) = false := by
      cases h : s.maxTokens with
      | zero => omega
      | succ _ => rfl
    have hex : tokenBudgetExceeded s.totalTokens s.maxTokens = true := by
      simp [tokenBudgetExceeded, hcap, htotal]
    simp [onTurnEndMeter, hne, hex]
  exact hard_stop_blocks_all (onTurnEndMeter s).state (hm ▸ hcap) hb

theorem maybeSteerTokenMeter_stopped_noop (s : SessionState)
    (hcap : s.maxTokens > 0) (hstop : s.budgetStopped = true) :
    maybeSteerTokenMeter s = s := by
  simp [maybeSteerTokenMeter, tokenBudgetStopped, hcap, hstop]

/-! ## (c) Reset semantics: `setMaxTokens` and `replaceInner` -/

theorem setMaxTokens_changed_resets (s : SessionState) (limit : Nat)
    (hne : limit ≠ s.maxTokens) :
    let s' := setMaxTokens s limit
    s'.maxTokens = limit ∧
    s'.budgetStopped = false ∧
    s'.warned80 = false ∧
    s'.warned90 = false := by
  have hbn : (s.maxTokens != limit) = true := by
    simp only [bne_iff_ne, ne_eq]
    exact Ne.symm hne
  simp [setMaxTokens, hbn]

theorem setMaxTokens_changed_clears_stopped (s : SessionState) (limit : Nat)
    (hne : limit ≠ s.maxTokens) :
    tokenBudgetStopped (setMaxTokens s limit) = false := by
  have ⟨_, hb, _, _⟩ := setMaxTokens_changed_resets s limit hne
  simp [tokenBudgetStopped, hb]

theorem setMaxTokens_unchanged_noop (s : SessionState) (limit : Nat)
    (heq : limit = s.maxTokens) :
    setMaxTokens s limit = s := by
  simp [setMaxTokens, heq]

theorem replaceInner_resets (s : SessionState) :
    let s' := replaceInner s
    s'.maxTokens = s.maxTokens ∧
    s'.budgetStopped = false ∧
    s'.warned80 = false ∧
    s'.warned90 = false := by
  simp [replaceInner]

theorem replaceInner_clears_stopped (s : SessionState) :
    tokenBudgetStopped (replaceInner s) = false := by
  simp [tokenBudgetStopped, replaceInner]

/-! ## Exactness of overflow-free 80% and 90% warning thresholds -/

theorem thresh90_exact (total cap : Nat) :
    total ≥ 9 * (cap / 10) + (9 * (cap % 10) + 9) / 10 ↔ 10 * total ≥ 9 * cap := by
  omega

theorem thresh80_exact (total cap : Nat) :
    total ≥ 4 * (cap / 5) + (4 * (cap % 5) + 4) / 5 ↔ 5 * total ≥ 4 * cap := by
  omega

/-! ## Per-turn resource meter emission invariants (`shouldEmitTokenMeter`) -/

/-- Mirrors `shouldEmitTokenMeter(assistantMessages, interval, cap, warnedThisTurn)`
in `coding/session_meter.go`. -/
def shouldEmitTokenMeter (assistantMessages interval cap : Nat) (warnedThisTurn : Bool) : Bool :=
  !warnedThisTurn && interval > 0 && assistantMessages > 0 &&
    (assistantMessages % interval == 0 || (cap > 0 && assistantMessages == 3))

theorem meter_never_duplicates_warning (msgs interval cap : Nat) :
    shouldEmitTokenMeter msgs interval cap true = false := by
  simp [shouldEmitTokenMeter]

theorem meter_disabled_when_interval_zero (msgs cap : Nat) (warned : Bool) :
    shouldEmitTokenMeter msgs 0 cap warned = false := by
  simp [shouldEmitTokenMeter]

theorem meter_never_emits_before_first_call (interval cap : Nat) (warned : Bool) :
    shouldEmitTokenMeter 0 interval cap warned = false := by
  simp [shouldEmitTokenMeter]

theorem meter_every_turn_when_interval_one (msgs cap : Nat) (h : msgs > 0) :
    shouldEmitTokenMeter msgs 1 cap false = true := by
  simp [shouldEmitTokenMeter, h, Nat.mod_one]

theorem meter_early_at_three_with_budget (interval cap : Nat) (hi : interval > 0) (hc : cap > 0) :
    shouldEmitTokenMeter 3 interval cap false = true := by
  simp [shouldEmitTokenMeter, hi, hc]

end TokenBudget

#print axioms TokenBudget.tokenBudgetStopped_disabled
#print axioms TokenBudget.onTurnEndMeter_disabled
#print axioms TokenBudget.onTurnEndMeter_disabled_stays_false
#print axioms TokenBudget.onTurnEndMeter_triggers_hard_stop
#print axioms TokenBudget.onTurnEndMeter_notice_emitted_once
#print axioms TokenBudget.hard_stop_blocks_all
#print axioms TokenBudget.onTurnEndMeter_exceeded_blocks_all
#print axioms TokenBudget.setMaxTokens_changed_resets
#print axioms TokenBudget.setMaxTokens_changed_clears_stopped
#print axioms TokenBudget.replaceInner_resets
#print axioms TokenBudget.replaceInner_clears_stopped
#print axioms TokenBudget.thresh90_exact
#print axioms TokenBudget.thresh80_exact
#print axioms TokenBudget.meter_never_duplicates_warning
#print axioms TokenBudget.meter_disabled_when_interval_zero
#print axioms TokenBudget.meter_never_emits_before_first_call
#print axioms TokenBudget.meter_every_turn_when_interval_one
#print axioms TokenBudget.meter_early_at_three_with_budget
