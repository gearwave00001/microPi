/-
  formal/Vibecode.lean
  Formal specification and verified invariants for µPi's Vibecode Mode
  (autonomous workflow orchestration: `suggest` vs `auto`, hands-off allowlist,
  anti-nesting, bounded sequential chaining, and per-workflow model lease restore).

  Vocabulary matches `GLOSSARY.md` and `docs/adr/0002-vibecode-mode.md`.
  Lean 4 core only: zero `sorry`, zero unproven `axiom`, zero `native_decide`.
-/

namespace Vibecode

/-! ## Domain Types -/

/-- Tri-state Vibecode session mode. -/
inductive Mode where
  | off
  | suggest
  | auto
  deriving DecidableEq, Repr

/-- Every workflow in µPi, split into autonomous (hands-off) vs interactive. -/
inductive Workflow where
  | hydra
  | goal
  | teamwork
  | swarm
  | autoresearch
  | architect
  | grillMe
  | plan
  deriving DecidableEq, Repr

/-- Only non-interactive workflows are ever eligible for Vibecode dispatch. -/
def isAutonomousWorkflow : Workflow → Bool
  | .hydra => true
  | .goal => true
  | .teamwork => true
  | .swarm => true
  | .autoresearch => true
  | .architect => false
  | .grillMe => false
  | .plan => false

/-- Per-workflow allowlist and dispatch caps (from `/settings` -> 8: Vibecode). -/
structure Config where
  allowHydra        : Bool := true
  allowGoal         : Bool := true
  allowTeamwork     : Bool := true
  allowSwarm        : Bool := true
  allowAutoresearch : Bool := false
  maxPerTurn        : Nat  := 2     -- 0 = unlimited
  maxPerSession     : Nat  := 10    -- 0 = unlimited
  deriving DecidableEq, Repr

def Config.allows (cfg : Config) : Workflow → Bool
  | .hydra        => cfg.allowHydra
  | .goal         => cfg.allowGoal
  | .teamwork     => cfg.allowTeamwork
  | .swarm        => cfg.allowSwarm
  | .autoresearch => cfg.allowAutoresearch
  | .architect    => false
  | .grillMe      => false
  | .plan         => false

/-- Model identifier (abstracted as Nat; 0 means unset/inherit). -/
abbrev ModelID := Nat

/-- Temporary model lease recorded when Vibecode switches to a workflow/coordinator model. -/
structure ModelLease where
  savedModel    : ModelID
  switchedModel : ModelID
  deriving DecidableEq, Repr

/-- User decision in `suggest` mode's `ask_question` confirmation dialog. -/
inductive SuggestChoice where
  | runNow
  | runAndAuto
  | decline
  deriving DecidableEq, Repr

/-- Live Vibecode session state. -/
structure State where
  mode               : Mode
  isSubagent         : Bool
  hasUI              : Bool
  cfg                : Config
  activeWorkflow     : Option Workflow
  dispatchesThisTurn : Nat
  dispatchesSession  : Nat
  declinedThisTurn   : Bool
  currentModel       : ModelID
  workflowLease      : Option ModelLease
  coordLease         : Option ModelLease
  deriving DecidableEq, Repr

/-- Rejection reasons for `vibecode_dispatch` (fail-closed). -/
inductive DispatchError where
  | modeOff
  | subagentForbidden
  | interactiveWorkflowForbidden
  | workflowDisabled
  | workflowAlreadyActive
  | turnCooldown
  | turnCapReached
  | sessionCapReached
  | suggestRequiresUI
  | userDeclined
  deriving DecidableEq, Repr

/-- Whether `ask_question` tool calls are permitted in the current state.
Invariant: `auto` mode blocks `ask_question` fail-closed. -/
def allowAskQuestion (s : State) : Bool :=
  s.mode != .auto

/-- Whether `vibecode_dispatch` tool is exposed in the active tool loadout. -/
def dispatchToolActive (s : State) : Bool :=
  s.mode != .off && !s.isSubagent

/-- Check whether `dispatchesThisTurn` is below `maxPerTurn` (0 = unlimited). -/
def withinCap (count limit : Nat) : Bool :=
  limit == 0 || count < limit

/-- Initial state for a session starting with `startMode` and `startModel`. -/
def init (startMode : Mode) (isSubagent hasUI : Bool) (cfg : Config) (startModel : ModelID) : State :=
  { mode               := if isSubagent then .off else startMode
    isSubagent         := isSubagent
    hasUI              := hasUI
    cfg                := cfg
    activeWorkflow     := none
    dispatchesThisTurn := 0
    dispatchesSession  := 0
    declinedThisTurn   := false
    currentModel       := startModel
    workflowLease      := none
    coordLease         := none }

/-! ## Model Lease Helpers -/

/-- Apply an optional target model override (`target = 0` or `available = false` -> fallback). -/
def acquireLease (cur : ModelID) (target : ModelID) (available : Bool) : ModelID × Option ModelLease :=
  if target != 0 && available && target != cur then
    (target, some { savedModel := cur, switchedModel := target })
  else
    (cur, none)

/-- Restore `savedModel` iff `cur == lease.switchedModel`; preserve manual user override otherwise. -/
def releaseLease (cur : ModelID) (lease : Option ModelLease) : ModelID × Option ModelLease :=
  match lease with
  | none => (cur, none)
  | some l =>
    if cur == l.switchedModel then
      (l.savedModel, none)
    else
      (cur, none)

/-! ## State Transitions -/

inductive Action where
  | startUserTurn
  | setMode (newMode : Mode) (coordModel : ModelID) (coordAvail : Bool)
  | manualSwitchModel (newModel : ModelID)
  | dispatch (wf : Workflow) (targetModel : ModelID) (targetAvail : Bool) (choice : SuggestChoice)
  | endWorkflow
  deriving DecidableEq, Repr

/-- Evaluate `vibecode_dispatch` with explicit fail-closed checks. -/
def tryDispatch (s : State) (wf : Workflow) (targetModel : ModelID) (targetAvail : Bool)
    (choice : SuggestChoice) : Except DispatchError State :=
  if s.mode == .off then
    .error .modeOff
  else if s.isSubagent then
    .error .subagentForbidden
  else if !isAutonomousWorkflow wf then
    .error .interactiveWorkflowForbidden
  else if !s.cfg.allows wf then
    .error .workflowDisabled
  else if s.activeWorkflow.isSome then
    .error .workflowAlreadyActive
  else if s.declinedThisTurn then
    .error .turnCooldown
  else if !withinCap s.dispatchesThisTurn s.cfg.maxPerTurn then
    .error .turnCapReached
  else if !withinCap s.dispatchesSession s.cfg.maxPerSession then
    .error .sessionCapReached
  else
    match s.mode with
    | .off => .error .modeOff
    | .suggest =>
      if !s.hasUI then
        .error .suggestRequiresUI
      else
        match choice with
        | .decline =>
          .error .userDeclined
        | .runNow =>
          let (m', lease) := acquireLease s.currentModel targetModel targetAvail
          .ok { s with
            activeWorkflow     := some wf
            dispatchesThisTurn := s.dispatchesThisTurn + 1
            dispatchesSession  := s.dispatchesSession + 1
            currentModel       := m'
            workflowLease      := lease }
        | .runAndAuto =>
          let (m', lease) := acquireLease s.currentModel targetModel targetAvail
          .ok { s with
            mode               := .auto
            activeWorkflow     := some wf
            dispatchesThisTurn := s.dispatchesThisTurn + 1
            dispatchesSession  := s.dispatchesSession + 1
            currentModel       := m'
            workflowLease      := lease }
    | .auto =>
      let (m', lease) := acquireLease s.currentModel targetModel targetAvail
      .ok { s with
        activeWorkflow     := some wf
        dispatchesThisTurn := s.dispatchesThisTurn + 1
        dispatchesSession  := s.dispatchesSession + 1
        currentModel       := m'
        workflowLease      := lease }

/-- Total step function (failed dispatches either latch `declinedThisTurn` or leave state unchanged). -/
def step (s : State) (a : Action) : State :=
  match a with
  | .startUserTurn =>
    { s with dispatchesThisTurn := 0, declinedThisTurn := false }
  | .setMode newMode coordModel coordAvail =>
    if s.isSubagent then s
    else if newMode == .off then
      if s.activeWorkflow.isNone then
        let (m1, wfL) := releaseLease s.currentModel s.workflowLease
        let (m2, cL) := releaseLease m1 s.coordLease
        { s with mode := .off, declinedThisTurn := false, currentModel := m2, workflowLease := wfL, coordLease := cL }
      else
        match s.coordLease, s.workflowLease with
        | some cl, some wl =>
          if wl.savedModel == cl.switchedModel then
            let folded : ModelLease := { savedModel := cl.savedModel, switchedModel := wl.switchedModel }
            { s with mode := .off, declinedThisTurn := false, workflowLease := some folded, coordLease := none }
          else
            let (m2, cL) := releaseLease s.currentModel (some cl)
            { s with mode := .off, declinedThisTurn := false, currentModel := m2, coordLease := cL }
        | some cl, none =>
          { s with mode := .off, declinedThisTurn := false, workflowLease := some cl, coordLease := none }
        | none, _ =>
          { s with mode := .off, declinedThisTurn := false }
    else
      let (m', cL) :=
        if s.mode == .off && s.activeWorkflow.isNone then
          acquireLease s.currentModel coordModel coordAvail
        else
          (s.currentModel, s.coordLease)
      { s with mode := newMode, declinedThisTurn := false, currentModel := m', coordLease := cL }
  | .manualSwitchModel newModel =>
    { s with currentModel := newModel }
  | .dispatch wf targetModel targetAvail choice =>
    match tryDispatch s wf targetModel targetAvail choice with
    | .ok s' => s'
    | .error .userDeclined => { s with declinedThisTurn := true }
    | .error .suggestRequiresUI => { s with declinedThisTurn := true }
    | .error _ => s
  | .endWorkflow =>
    let (m', lease') := releaseLease s.currentModel s.workflowLease
    { s with activeWorkflow := none, currentModel := m', workflowLease := lease' }

/-! ## Global State Invariant -/

/-- Core safety invariant preserved across every reachable state:
1. Subagents never enable Vibecode mode or dispatch workflows.
2. Any active Vibecode-dispatched workflow is strictly autonomous (never interactive).
3. A workflow model lease only exists while a workflow is active.
4. Dispatch counters never exceed configured non-zero caps. -/
def invariant (s : State) : Prop :=
  (s.isSubagent = true → s.mode = .off ∧ s.activeWorkflow = none) ∧
  (∀ wf, s.activeWorkflow = some wf → isAutonomousWorkflow wf = true) ∧
  (s.activeWorkflow = none → s.workflowLease = none) ∧
  (s.cfg.maxPerTurn > 0 → s.dispatchesThisTurn ≤ s.cfg.maxPerTurn) ∧
  (s.cfg.maxPerSession > 0 → s.dispatchesSession ≤ s.cfg.maxPerSession)

theorem releaseLease_snd (cur : ModelID) (lease : Option ModelLease) :
    (releaseLease cur lease).2 = none := by
  cases lease with
  | none => rfl
  | some l =>
    simp only [releaseLease]
    split <;> rfl

theorem init_invariant (startMode : Mode) (isSubagent hasUI : Bool) (cfg : Config) (startModel : ModelID) :
    invariant (init startMode isSubagent hasUI cfg startModel) := by
  refine ⟨?_, ?_, ?_, ?_, ?_⟩
  · intro hSub
    simp only [init] at hSub ⊢
    simp [hSub]
  · intro wf hWf
    simp [init] at hWf
  · intro _
    simp [init]
  · intro _
    simp [init]
  · intro _
    simp [init]

theorem withinCap_succ_le (count limit : Nat)
    (h : ¬((!withinCap count limit) = true)) (hPos : limit > 0) :
    count + 1 ≤ limit := by
  have hTrue : withinCap count limit = true := by
    cases hw : withinCap count limit <;> simp_all
  unfold withinCap at hTrue
  have hNeZero : (limit == 0) = false := by
    cases limit with
    | zero => omega
    | succ _ => rfl
  rw [hNeZero, Bool.false_or] at hTrue
  have hLt : count < limit := of_decide_eq_true hTrue
  omega

theorem tryDispatch_preserves_invariant (s s' : State) (wf : Workflow)
    (targetModel : ModelID) (targetAvail : Bool) (choice : SuggestChoice)
    (hInv : invariant s)
    (hOk : tryDispatch s wf targetModel targetAvail choice = .ok s') :
    invariant s' := by
  rcases hInv with ⟨hSub, hAuto, hLease, hTurnCap, hSessCap⟩
  unfold tryDispatch at hOk
  split at hOk
  · cases hOk
  split at hOk
  · cases hOk
  rename_i hNotSub
  have hSubF : s.isSubagent = false := by cases h : s.isSubagent <;> simp_all
  split at hOk
  · cases hOk
  rename_i hNotAuto
  have hAutoTrue : isAutonomousWorkflow wf = true := by cases h : isAutonomousWorkflow wf <;> simp_all
  split at hOk
  · cases hOk
  split at hOk
  · cases hOk
  split at hOk
  · cases hOk
  split at hOk
  · cases hOk
  rename_i hWithinTurn
  split at hOk
  · cases hOk
  rename_i hWithinSess
  have hTurnBound : s.cfg.maxPerTurn > 0 → s.dispatchesThisTurn + 1 ≤ s.cfg.maxPerTurn :=
    withinCap_succ_le s.dispatchesThisTurn s.cfg.maxPerTurn hWithinTurn
  have hSessBound : s.cfg.maxPerSession > 0 → s.dispatchesSession + 1 ≤ s.cfg.maxPerSession :=
    withinCap_succ_le s.dispatchesSession s.cfg.maxPerSession hWithinSess
  cases hm : s.mode with
  | off =>
    simp [hm] at hOk
  | suggest =>
    simp only [hm] at hOk
    split at hOk
    · cases hOk
    cases choice with
    | decline => cases hOk
    | runNow =>
      dsimp only at hOk
      injection hOk with hs
      subst hs
      refine ⟨?_, ?_, ?_, hTurnBound, hSessBound⟩
      · intro hc; rw [hSubF] at hc; cases hc
      · intro w hw; injection hw with hw; subst hw; exact hAutoTrue
      · intro hc; cases hc
    | runAndAuto =>
      dsimp only at hOk
      injection hOk with hs
      subst hs
      refine ⟨?_, ?_, ?_, hTurnBound, hSessBound⟩
      · intro hc; rw [hSubF] at hc; cases hc
      · intro w hw; injection hw with hw; subst hw; exact hAutoTrue
      · intro hc; cases hc
  | auto =>
    simp only [hm] at hOk
    injection hOk with hs
    subst hs
    refine ⟨?_, ?_, ?_, hTurnBound, hSessBound⟩
    · intro hc; rw [hSubF] at hc; cases hc
    · intro w hw; injection hw with hw; subst hw; exact hAutoTrue
    · intro hc; cases hc

theorem step_preserves_invariant (s : State) (a : Action) (hInv : invariant s) :
    invariant (step s a) := by
  rcases hInv with ⟨hSub, hAuto, hLease, hTurnCap, hSessCap⟩
  cases a with
  | startUserTurn =>
    refine ⟨hSub, hAuto, hLease, ?_, hSessCap⟩
    intro _; simp [step]
  | setMode newMode coordModel coordAvail =>
    simp only [step]
    split
    · exact ⟨hSub, hAuto, hLease, hTurnCap, hSessCap⟩
    · rename_i hNotSub
      have hSubF : s.isSubagent = false := by cases h : s.isSubagent <;> simp_all
      split
      · split
        · rename_i hNone
          refine ⟨?_, hAuto, ?_, hTurnCap, hSessCap⟩
          · intro hc; rw [hSubF] at hc; cases hc
          · intro _; exact releaseLease_snd s.currentModel s.workflowLease
        · rename_i hNotNone
          have hSome : s.activeWorkflow ≠ none := by
            cases h : s.activeWorkflow <;> simp_all
          cases hCL : s.coordLease with
          | none =>
            refine ⟨?_, hAuto, ?_, hTurnCap, hSessCap⟩
            · intro hc; rw [hSubF] at hc; cases hc
            · intro hc; exact absurd hc hSome
          | some cl =>
            cases hWL : s.workflowLease with
            | none =>
              refine ⟨?_, hAuto, ?_, hTurnCap, hSessCap⟩
              · intro hc; rw [hSubF] at hc; cases hc
              · intro hc; exact absurd hc hSome
            | some wl =>
              dsimp only
              split
              · refine ⟨?_, hAuto, ?_, hTurnCap, hSessCap⟩
                · intro hc; rw [hSubF] at hc; cases hc
                · intro hc; exact absurd hc hSome
              · refine ⟨?_, hAuto, ?_, hTurnCap, hSessCap⟩
                · intro hc; rw [hSubF] at hc; cases hc
                · intro hc; exact absurd hc hSome
      · refine ⟨?_, hAuto, hLease, hTurnCap, hSessCap⟩
        intro hc; rw [hSubF] at hc; cases hc
  | manualSwitchModel newModel =>
    exact ⟨hSub, hAuto, hLease, hTurnCap, hSessCap⟩
  | endWorkflow =>
    refine ⟨?_, ?_, ?_, hTurnCap, hSessCap⟩
    · intro hS; exact ⟨(hSub hS).1, rfl⟩
    · intro wf hWf; simp [step] at hWf
    · intro _; exact releaseLease_snd s.currentModel s.workflowLease
  | dispatch wf targetModel targetAvail choice =>
    simp only [step]
    cases h : tryDispatch s wf targetModel targetAvail choice with
    | ok s' =>
      exact tryDispatch_preserves_invariant s s' wf targetModel targetAvail choice
        ⟨hSub, hAuto, hLease, hTurnCap, hSessCap⟩ h
    | error e =>
      cases e <;> exact ⟨hSub, hAuto, hLease, hTurnCap, hSessCap⟩

/-! ## Dedicated Edge-Case Theorems -/

/-- Interactive workflows (`architect`, `grillMe`, `plan`) are never dispatched. -/
theorem interactive_workflows_never_dispatched (s : State) (wf : Workflow)
    (t : ModelID) (a : Bool) (c : SuggestChoice)
    (hInter : wf = .architect ∨ wf = .grillMe ∨ wf = .plan) :
    ∀ s', tryDispatch s wf t a c ≠ .ok s' := by
  intro s'
  have hFalse : isAutonomousWorkflow wf = false := by
    rcases hInter with rfl | rfl | rfl <;> rfl
  unfold tryDispatch
  simp [hFalse]
  split
  · simp
  split <;> simp

/-- `auto` mode blocks `ask_question` fail-closed. -/
theorem auto_mode_blocks_ask_question (s : State) (hAuto : s.mode = .auto) :
    allowAskQuestion s = false := by
  simp [allowAskQuestion, hAuto]

/-- Subagents can never dispatch workflows via Vibecode. -/
theorem subagent_cannot_dispatch (s : State) (wf : Workflow) (t : ModelID) (a : Bool) (c : SuggestChoice)
    (hSub : s.isSubagent = true) :
    ∀ s', tryDispatch s wf t a c ≠ .ok s' := by
  intro s'
  unfold tryDispatch
  simp [hSub]
  split <;> simp

/-- Nested dispatch is strictly blocked while any workflow is active. -/
theorem nested_dispatch_blocked (s : State) (active wf : Workflow) (t : ModelID) (a : Bool) (c : SuggestChoice)
    (hAct : s.activeWorkflow = some active) :
    ∀ s', tryDispatch s wf t a c ≠ .ok s' := by
  intro s'
  unfold tryDispatch
  simp only [hAct, Option.isSome_some, ↓reduceIte]
  split
  · simp
  split
  · simp
  split
  · simp
  split
  · simp
  simp

/-- Headless `suggest` mode fails closed (never auto-runs without UI). -/
theorem suggest_headless_fail_closed (s : State) (wf : Workflow) (t : ModelID) (a : Bool) (c : SuggestChoice)
    (hSuggest : s.mode = .suggest) (hNoUI : s.hasUI = false) :
    ∀ s', tryDispatch s wf t a c ≠ .ok s' := by
  intro s'
  unfold tryDispatch
  simp only [hSuggest, hNoUI, Bool.not_false, ↓reduceIte]
  split
  · simp
  split
  · simp
  split
  · simp
  split
  · simp
  split
  · simp
  split
  · simp
  split
  · simp
  split
  · simp
  simp

/-- Declining a `suggest` proposal latches `declinedThisTurn = true`, blocking further proposals in the same turn. -/
theorem suggest_decline_latches_cooldown (s : State) (wf : Workflow) (t : ModelID) (a : Bool)
    (hSuggest : s.mode = .suggest) (hUI : s.hasUI = true) (hNotSub : s.isSubagent = false)
    (hAuto : isAutonomousWorkflow wf = true) (hAllow : s.cfg.allows wf = true)
    (hIdle : s.activeWorkflow = none) (hNotDecl : s.declinedThisTurn = false)
    (hTurn : withinCap s.dispatchesThisTurn s.cfg.maxPerTurn = true)
    (hSess : withinCap s.dispatchesSession s.cfg.maxPerSession = true) :
    (step s (.dispatch wf t a .decline)).declinedThisTurn = true := by
  simp [step, tryDispatch, hSuggest, hUI, hNotSub, hAuto, hAllow, hIdle, hNotDecl, hTurn, hSess]

/-- Ending a workflow restores `savedModel` when the user did not manually switch models. -/
theorem model_restore_on_workflow_end (s : State) (saved switched : ModelID)
    (hLease : s.workflowLease = some { savedModel := saved, switchedModel := switched })
    (hCur : s.currentModel = switched) :
    (step s .endWorkflow).currentModel = saved ∧ (step s .endWorkflow).workflowLease = none := by
  simp [step, releaseLease, hLease, hCur]

/-- Manual user model override during an active workflow is preserved when the workflow ends. -/
theorem user_manual_override_preserved (s : State) (saved switched userModel : ModelID)
    (hLease : s.workflowLease = some { savedModel := saved, switchedModel := switched })
    (hCur : s.currentModel = userModel)
    (hDiff : userModel ≠ switched) :
    (step s .endWorkflow).currentModel = userModel ∧ (step s .endWorkflow).workflowLease = none := by
  have hNe : (userModel == switched) = false := by
    cases h : (userModel == switched)
    · rfl
    · exact absurd (beq_iff_eq.mp h) hDiff
  simp [step, releaseLease, hLease, hCur, hNe]

/-- Unavailable target model falls back to current model without creating a lease. -/
theorem unavailable_model_fallback_no_lease (cur target : ModelID) :
    acquireLease cur target false = (cur, none) := by
  simp [acquireLease]

/-- Turning Vibecode off while a chained workflow (`base -> coord -> wf`) is active folds
`coordLease` into `workflowLease` so `endWorkflow` restores the original `base` model. -/
theorem vibe_off_during_workflow_restores_base_model (s : State) (wf : Workflow)
    (base coord wfModel : ModelID)
    (hNotSub : s.isSubagent = false)
    (hAct : s.activeWorkflow = some wf)
    (hCoord : s.coordLease = some { savedModel := base, switchedModel := coord })
    (hWf : s.workflowLease = some { savedModel := coord, switchedModel := wfModel })
    (hCur : s.currentModel = wfModel) :
    let s1 := step s (.setMode .off 0 false)
    let s2 := step s1 .endWorkflow
    s1.coordLease = none ∧ s2.currentModel = base ∧ s2.workflowLease = none := by
  simp [step, releaseLease, hNotSub, hAct, hCoord, hWf, hCur]

/-! ## Non-Vacuity Witnesses (Concrete Reachable Traces) -/

/-- Happy path 1: `suggest` -> user accepts `hydra` (model switches 1 -> 2) -> ends -> model restored to 1. -/
example :
    let s0 := init .suggest false true {} 1
    let s1 := step s0 (.dispatch .hydra 2 true .runNow)
    let s2 := step s1 .endWorkflow
    s1.activeWorkflow = some .hydra ∧
    s1.currentModel = 2 ∧
    s2.activeWorkflow = none ∧
    s2.currentModel = 1 ∧
    s2.dispatchesThisTurn = 1 :=
  ⟨rfl, rfl, rfl, rfl, rfl⟩

/-- Happy path 2: `auto` chains `hydra` -> ends -> `swarm`, then 3rd dispatch in same turn is blocked by cap=2. -/
example :
    let s0 := init .auto false true {} 1
    let s1 := step s0 (.dispatch .hydra 2 true .runNow)
    let s2 := step s1 .endWorkflow
    let s3 := step s2 (.dispatch .swarm 3 true .runNow)
    let s4 := step s3 .endWorkflow
    let r5 := tryDispatch s4 .goal 4 true .runNow
    s4.dispatchesThisTurn = 2 ∧
    s4.currentModel = 1 ∧
    r5 = .error .turnCapReached :=
  ⟨rfl, rfl, rfl⟩

/-- Happy path 3: manual model override (user switches 2 -> 9 during `hydra`) is preserved on `endWorkflow`. -/
example :
    let s0 := init .auto false true {} 1
    let s1 := step s0 (.dispatch .hydra 2 true .runNow)
    let s2 := step s1 (.manualSwitchModel 9)
    let s3 := step s2 .endWorkflow
    s3.currentModel = 9 ∧ s3.workflowLease = none :=
  ⟨rfl, rfl⟩

end Vibecode

#print axioms Vibecode.init_invariant
#print axioms Vibecode.step_preserves_invariant
#print axioms Vibecode.interactive_workflows_never_dispatched
#print axioms Vibecode.auto_mode_blocks_ask_question
#print axioms Vibecode.subagent_cannot_dispatch
#print axioms Vibecode.nested_dispatch_blocked
#print axioms Vibecode.suggest_headless_fail_closed
#print axioms Vibecode.suggest_decline_latches_cooldown
#print axioms Vibecode.model_restore_on_workflow_end
#print axioms Vibecode.user_manual_override_preserved
#print axioms Vibecode.unavailable_model_fallback_no_lease
#print axioms Vibecode.vibe_off_during_workflow_restores_base_model
