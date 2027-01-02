# Correspondence Matrix — Lean Model ↔ Go Implementation ↔ Tests

Final integration artifact (T6). Every claim below was verified against the
real source at the cited lines during the T6 anchor sweep (§8); fixed anchors
are marked ✎ with the correction recorded there. Go file line numbers refer
to the tree after the 0.4.16 upstream merge (merge c6d08fdb7 on PiG:
teamwork.go shifted +2/+6, state.go +2; all anchors refreshed and re-verified
against the merged tree, §8).

How to reproduce the machine-checked parts:

```sh
cd formal
lake build                       # exit 0, zero warnings, zero sorry
lake env lean Explore.lean       # BOTH explorations (Teamwork + Swarm), exit 0
```

---

## 0. Acceptance checklist (Sentinel's list, item by item)

1. **Every Go function named in a Lean doc comment maps to a Go test or is
   flagged GAP** — §3 table; GAP rows are explicitly flagged.
2. **Every theorem has a Go counterpart** — §1/§2 matrices map every top-level
   theorem to its Go mechanism; where no Go *test* exists the row carries a
   GAP flag (theorem↔Go-mechanism correspondence holds by construction of the
   model headers; theorem↔Go-test coverage is the stricter item-1 question).
3. **Every BugLedger entry has a Lean witness** — §6 cross-reference; entries
   (a)–(d) are process/harness deviations with no Lean witness, marked N/A.
4. **Every claimed correspondence holds at its cited line** — §8 anchor sweep
   log (every `L\d+` anchor in `formal/**/*.lean`, `BugLedger.md`, and this
   file checked; verdict per anchor).
5. **Every requirement has ≥1 invariant, Go function, test, or explicit GAP
   entry** — the 9 teamwork invariants + `sentinel_blocked_no_step` (§1), the
   6 swarm targets + `SwarmInv` (§2), and the T4 bridges (§4) each carry a Go
   mechanism and either a test or a GAP flag.
6. **Every spec hardening is labeled** — §5 (HARDENING register).
7. **Every deviation is labeled** — §6 register (teamwork + swarm 1–8);
   autoresearch deviations, Compose doc-drift and bounded-search limits:
   §10.2–§10.4 (slice A7); researcher-clause (Karpathy hardening) deviations:
   §10.6 (slice G6).
8. **All line anchors verified** — §8.
9. **Zero sorry; build + explore exit 0** — §9.

---

## 1. Teamwork: invariants ↔ Lean ↔ Go ↔ tests

Invariants as defined in `formal/Teamwork/Invariants.lean`; preservation
theorems in `formal/Teamwork/Proofs.lean`. "Coverage class" states whether the
property is (T) Lean proof + Go unit test, (P) Lean proof + code reading only
(**GAP**: no Go test — bounded exploration is the only executable evidence
beyond the proof), or (H) spec hardening (see §5).

| Invariant | Lean theorem(s) | Go mechanism (anchor) | Go test | Coverage |
|---|---|---|---|---|
| NoOrphans (relativized) | `noOrphans_preservation`; witness `orphansIntroducedBetween` (Invariants.lean:56) | `manager.go` runLoop TTL guard L1460 (`HasActiveDescendants` L314-343), Kill cascade L1050-1058/L1019, hub message discard | `TestIdleParentWaitsForActiveDescendants` (guard side); `TestAuditTier2_SubagentsErrorPropagationEmptyTierOneShotKillTreeAndDirtyMerge` (kill tree) | T for the guard; **GAP** for the race/kill/stop orphan paths (BugLedger (f)/(h)/(i)/(j)) — Lean proof + `lake env lean Explore.lean` only |
| UniqueOrchestrator | `uniqueOrchestrator_preservation` | `watchdogTick` (teamwork.go L303) and `teamwork.go startTeamwork` L129-205 (slot assignment) | `TestTeamworkSentinelAndOrchestratorBoard` (workflows_test.go:601) | T |
| NoEarlyIdle | `noEarlyIdle_preservation`, `noEarlyIdle_holds` | `manager.go` runLoop L1454-1489 (idle-TTL branch starts L1457; TTL exit gated by descendants) | `TestIdleParentWaitsForActiveDescendants` | T |
| SentinelIsReadOnly | `sentinelIsReadOnly_preservation` | `teamwork.go checkTeamworkSentinelToolCall` L87-108, blocked set L92-105, `IsSafeReadOnlyBash` L99 | `TestCheckTeamworkSentinelToolCallBlocksWriteStdinAndTTY`; `TestAuditTier2_ReadOnlyGuardBypassVectors` | T |
| sentinel_blocked_no_step (T3) | `sentinel_blocked_no_step` (Proofs.lean:734) | same as SentinelIsReadOnly (blocked tool calls produce no `step`) | same as SentinelIsReadOnly | T |
| ModeExclusivity | `modeExclusivity_preservation` | `state.go deactivateOtherModes` L337-356; `teamwork.go startTeamwork` L137 | — | **GAP** (P): Lean proof + code reading; no direct Go test of mode teardown |
| GateUnanimity | `gateUnanimity_preservation` (Proofs.lean:818) | `teamwork_gates.go` L246-250 (CLEAN⇒auditor well-formedness only) | `TestTeamworkGateLedgerUnanimousThreeRoleGate` | **H** (§5) + T for the well-formedness part only |
| RequirementsCovered | `requirementsCovered_preservation` | none at code level (auditor-LLM prompt only) | — | **H** (§5) + **GAP** |
| DependencySafeDone | `dependencySafeDone_preservation` | (teamwork.go L619 `team_task_update` done-path; dependency guard ~L655-670) | `TestTeamworkOpenTasksVictoryGuardAndIdleNudge` §4 (clean_room_teamwork_swarm_test.go:724-735) | T |
| WatchdogRestartsBounded | `watchdogRestartsBounded_preservation` | `teamwork.go watchdogTick` L303, cap `teamwork.go` L419-438 (`restarts >= maxTeamworkRestarts` L420) | — | **GAP** (P): no Go test of the restart-cap path (the nudge and victory-gating paths of `watchdogTick` ARE directly tested — see §3); and BugLedger (e)/(g-2b) documents that the Go cap is bypassable by repeated Invoke failure (the model proves the *modeled* counter is bounded, not Go's attempt loop) |

## 2. Swarm: targets ↔ Lean ↔ Go ↔ tests

Six targets + `SwarmInv` (`formal/Swarm/Invariants.lean`, preservation in
`formal/Swarm/Proofs.lean`; `SwarmInv_preserved`/`SwarmInv_initial`/
`SwarmInv_reachable`).

| Property | Lean theorem(s) | Go mechanism (anchor) | Go test | Coverage |
|---|---|---|---|---|
| SwarmInv (conjunction) | `SwarmInv_preserved`, `SwarmInv_initial`, `SwarmInv_reachable` | `swarm.go` status enum L44, cap L510, dedup L710-733, finalize gates L854-864 | lifecycle tests below | T via conjuncts |
| SwarmBoundedConcurrency | `SwarmBoundedConcurrency` | `runningCount >= maxConcurrent` guard at `swarm.go` L510 dispatch cap, default `config.go` L22 | `TestSwarmLifecycleBoardAndSynthesis` | T |
| SwarmNoOrphanedUnits | `SwarmNoOrphanedUnits` | `swarm.go` vanished-worker path L451-458, at L535 `SilentParent: true`, stop kill L283-315 | — | **GAP** (P) |
| SwarmFailedUnitsBlockCollect | `SwarmFailedUnitsBlockCollect` | `swarm.go` µPi hardening L861-863 | `TestSwarmCollectHardeningFailedUnitsAndAuditorGate` | T |
| SwarmRetryNoDuplicate | `SwarmRetryNoDuplicate` | `swarm.go` in-place requeue L1064-1077 (same unit id, `Retries = 0`, WorkerID/Error cleared L1071-1072), dup-id rejection L710-733 | `TestSwarmErrorRetryBackoffAndSecondWave` | T |
| SwarmAuditorBeforeSynthesis | `SwarmAuditorBeforeSynthesis` | swarm.go L896-931 auditor (`AuditorEnabled` L896, `InvokeAndWait` L915, REJECTED on `!ares.Verdict.Passed()` L926-929), verdict recorded through the verdict tool (`subagents.Verdict`, coding/subagents/verdict.go) | `TestSwarmCollectHardeningFailedUnitsAndAuditorGate`; `TestBuiltinAuditorRolePermissions`; `TestGoalCompleteRejectsOnVerifierFailAndPromptsAdversarially` | T; **H** caveat: `AuditorEnabled` flag not modeled (deviation 7, §6) |
| SwarmModeExclusivity | `SwarmModeExclusivity` | `swarm.go startSwarm` calls `deactivateOtherModes("swarm")` L228 (teardown, not refusal) | — | **H** (deviation 4 hardens to a blocking guard) + **GAP** (P) |

## 3. Go functions named in Lean doc comments → Go tests (checklist item 1)

| Go function (anchor) | Named in | Go test / GAP |
|---|---|---|
| `checkTeamworkSentinelToolCall` (teamwork.go L87-108) | State/Transition/Explore headers | `TestCheckTeamworkSentinelToolCallBlocksWriteStdinAndTTY` |
| `IsSafeReadOnlyBash` (teamwork.go L99) | Invariants.lean | `TestIsSafeReadOnlyBash` |
| `startTeamwork` (teamwork.go L129-205) | Transition.lean | `TestTeamworkSentinelAndOrchestratorBoard` |
| `nudgeTeamworkOrchestrator` (teamwork.go L234-267) | Transition.lean | `TestTeamworkOpenTasksVictoryGuardAndIdleNudge` |
| `stopTeamwork` (teamwork.go L499-524) | Transition.lean | **GAP** — no direct test |
| `watchdogTick` (teamwork.go L303) | State/Transition headers | direct: `TestTeamworkOpenTasksVictoryGuardAndIdleNudge` (clean_room_teamwork_swarm_test.go:701 nudge path, :749 victory gating); **GAP** (scoped): restart-cap/race paths untested (model-only; BugLedger (e)/(g)) |
| `team_task_create` (teamwork.go L553) hardcodes `pending` at L601 | State.lean | seed path exercised via `TestTeamworkSentinelAndOrchestratorBoard` |
| `team_task_update` (teamwork.go L619; dependency guard ~L655-670) / `updateTaskStatus` L846-867 | State/Transition headers | `TestTeamworkOpenTasksVictoryGuardAndIdleNudge` §4 |
| `team_merge_worktree` (teamwork.go L722; guard `SkipVerify` at teamwork.go L762) | Transition.lean | merge mechanics: `TestWorktreeCreateSquashMergeAndConflict`; tool-level `skip_verify` bypass: e2e `audit_tier2_test.go` executes `skip_verify:true` merges (:1298/:1318/:1774/:2111) but never asserts the bypass property — **GAP** (P) for the bypass itself (BugLedger Note-for-T6) |
| `team_victory_audit` (teamwork_gates.go L333+) | Transition.lean | `TestTeamVictoryAuditOneShotAndReport` |
| `team_victory_audit` verdict: `res.Verdict.Passed()` (teamwork_gates.go L447; no text parsing) | Transition.lean | `TestTeamVictoryAuditOneShotAndReport`; `TestTeamVictoryAuditRejectsTextVerdict` |
| `EvaluateMilestoneGate` / gate-ledger guards (teamwork_gates.go L56-111, L246-250) | State/Invariants | `TestTeamworkGateLedgerUnanimousThreeRoleGate` |
| team_auditor role permissions | Invariants.lean | `TestBuiltinAuditorRolePermissions` |
| `HasActiveDescendants` (manager.go L314-343) | State/Transition headers | `TestIdleParentWaitsForActiveDescendants` |
| `HasRunningDescendants` (manager.go L286-312) | Transition.lean | **GAP** — no direct test |
| `Invoke` (manager.go L379) | Transition.lean | `TestSubagentLifecycleMailboxPersistenceAndLimits` |
| `Kill` / `collectDescendants` (manager.go L1050-1058 / L1019) | BugLedger, Transition.lean | `TestAuditTier2_SubagentsErrorPropagationEmptyTierOneShotKillTreeAndDirtyMerge` |
| runLoop idle-TTL region (manager.go L1454-1489; TTL branch L1457-1462) | Transition.lean races | basic TTL: `TestIdleParentWaitsForActiveDescendants`; race windows: **GAP** (BugLedger (f)/(h)) |
| `SendMessage` terminal refusal (hub.go L110; L188-191 `IsTerminal` refusal branch) | Transition.lean Finding 3 | `TestSubagentHubMailboxAndIdleWakeup` (hub_subagents_test.go:125-127): SendMessage to a killed (terminal) subagent must error — the hub.go L188 `IsTerminal` guard's refusal path |
| `GitRepoRoot` (worktree.go L79) / `CreateWorktreeIn` (worktree.go L95) | BugLedger (d) | `TestWorktreeCreateSquashMergeAndConflict`; silent ErrNotGitRepo fallthrough (manager.go:587-590): **GAP** (BugLedger (d)) |
| `deactivateOtherModes` (state.go L337-356) | Swarm/Teamwork headers | no direct teardown assertion — `TestReenterPlanPreservesExternalDiskEdits` calls it incidentally (clean_room_teamwork_swarm_test.go:396, plan-mode setup, no teardown assertion); **GAP** (P) for the mode-teardown property |
| `Verdict` / `Verdict.Passed` (coding/subagents/verdict.go; replaced `verdictPassed`), verdict nudge | Swarm headers | `TestVerdictToolRecordsDecisionAndEndsTurn`, `TestVerdictToolRejectsInvalidCallsAndIsJudgeOnly`, `TestVerdictToolNudgesJudgeWithoutVerdict`, `TestVerdictToolForkedJudgeGetsInstructionsInUserPrompt` (coding/subagents); `TestGoalCompleteRejectsOnVerifierFailAndPromptsAdversarially`, `TestTeamVictoryAuditRejectsTextVerdict` |
| `countSwarmUnits` (swarm.go L160) | Swarm headers | `TestSwarmSnapshotAndUIActions` |
| `onSwarmBeforeSettle` (swarm.go L84-128) | Swarm headers | `TestSwarmBeforeSettleContinuationGuard` |
| `startSwarm` (swarm.go L227-258) | Swarm headers | `TestSwarmLifecycleBoardAndSynthesis` |
| `stopSwarm` (swarm.go L283-315) | Swarm headers | **GAP** — no direct test |
| `ensureSwarmSchedulerRunning` (swarm.go L317-377) | Swarm headers | indirect via `TestSwarmLifecycleBoardAndSynthesis` |
| `swarmTick` (swarm.go L384-612) | Swarm headers | `TestSwarmLifecycleBoardAndSynthesis` |
| `failOrRetryUnit` (swarm.go L425-446) | Swarm headers | `TestSwarmErrorRetryBackoffAndSecondWave` |
| `retrySwarmUnits` (swarm.go L1030-1100) | Swarm headers | `TestSwarmErrorRetryBackoffAndSecondWave` (second wave) |
| `swarmDispatchTool` (swarm.go L641-780) | Swarm headers | `TestSwarmLifecycleBoardAndSynthesis`; intra-batch dup rejection: **GAP** |
| `swarmCollectTool` (swarm.go L810-970) | Swarm headers | `TestSwarmCollectHardeningFailedUnitsAndAuditorGate` |
| `registerSwarmCommand` (swarm.go L973-1026) | Swarm headers | **GAP** — command routing untested |
| `EffectiveMaxRetries` (config.go L67-68) / constants `DefaultSwarmMaxConcurrent` (config.go L22), `DefaultSwarmMaxRetries` (config.go L24), `AuditorEnabled` (config.go L78-84) | Swarm headers | `TestSwarmConfigMaxRetries` |
| swarm board tools | Swarm headers | `TestSharedAgentBoardTeamworkAndSwarm` |

## 4. T4/T5 bridges

| Item | Location | Go counterpart |
|---|---|---|
| `orphansIntroducedBetween` (transition-agnostic orphan witness) | Teamwork/Invariants.lean:56 | Catalogued by `Explore.lean` on every proved edge; EVIDENCE only — never a completeness claim (BugLedger header, N18/N20) |
| `successors_sound` (Teamwork) | Teamwork/Explore.lean:415 | Model-soundness bridge: the BFS walks only edges `decide`-proved to be genuine `step` transitions; no Go runtime counterpart (it constrains the explorer, not Go) |
| `successors_sound` (Swarm) | Swarm/Explore.lean:183 | same pattern as the Teamwork bridge |

## 5. Spec hardening register (NOT Go code-level guarantees — N11)

| Hardening | Where | Reality in Go |
|---|---|---|
| `GateUnanimity` (unanimous 3-role CLEAN gate) | Transition.lean guard; Invariants.lean:162 | Prompt-level rule; code enforces only CLEAN⇒auditor well-formedness (teamwork_gates.go L246-250) and ledger shape |
| `RequirementsCovered` (victory ⇒ all requirements covered) | Transition.lean victoryGuard; Invariants.lean:136 | Auditor-LLM prompt instructions only; no code-level coverage check; `victoryConfirmed` follows the verdict the auditor LLM records with the verdict tool |
| `mergeGuard` unanimity conjunct | Transition.lean:230 | `skip_verify: true` (teamwork.go L734-762) bypasses the verifier gate — BugLedger Note-for-T6 paragraph (entry (c) is the separate, anchor-free checkout-placement deviation) |
| Swarm auditor before synthesis | Swarm/Invariants.lean | `AuditorEnabled` config flag (swarm.go L896) not modeled; when disabled Go skips the auditor entirely (deviation 7) |
| `startSwarmGuard` blocking mode check | Swarm/Model.lean | Go *tears down* the other mode (swarm.go L228) instead of refusing (deviation 4) |

## 6. Deviation register

### Teamwork model deviations (per Model headers)

1. The three documented GO races (Spawn-vs-TTL, Kill-then-Invoke,
   message-at-boundary drain) are modeled as explicit interleaving events
   (`SpawnVsTtlRace`, `WatchdogTick .Restart` — `WatchdogOutcome` {Nudge,
   Restart, Stop} at Transition.lean:57-61/108, with the Kill-then-Invoke
   outcome witnesses `restartSuccess`/`restartFailure`/`restartDeactivated` —
   `DrainBoundaryMessage`); each is `decide`-proved a genuine `step` — they
   are not extra behavior.
2. `swarmActive` is an inert field in the teamwork-only model (kept for T5;
   never set true in any teamwork trace — State.lean note).
3. Nonexistent-dependency quirk: `taskUpdateGuard` ignores references to tasks
   that do not exist (mirrors Go's loop over existing tasks).
4. The explorer is an under-approximation A1–A4 (finite ground instance,
   bounded depth/cap, reduced event surface, no worktree registration — A3
   makes `mergeGuard` vacuous); soundness is carried by `successors_sound`.

Post-0.4.16 note (bash_chain, merged upstream after T6): the `bash_chain` tool
joins the sentinel-guarded and child-worker tool surfaces. The sentinel guard
blocks it via `checkBashChainReadOnly` (bash_chain.go), which gates every step
command and `on_fail` command through the same `IsSafeReadOnlyBash` predicate;
`/teamwork` and `/swarm` child workers register it alongside the board tools.
`SentinelIsReadOnly` / `sentinel_blocked_no_step` are unaffected: the model's
`ToolCall` enum is a reduced surface and the `.MutatingBash` variant covers
bash_chain with mutating steps (a blocked bash_chain admits no `step`, as for
every blocked call). The new background Lean checker
(`internal/codingagent/checks/lean_checker.go`) and the TUI pig widget
(`coding/workflows/pig_widget.go`) have no protocol impact.

### Swarm deviations 1–8 (Swarm/Model.lean header, verbatim register)

1. STATUS SET — `Retired` from the task design not modeled (dead constructor).
2. RETRY — in-place requeue of the SAME unit id, Go-faithful (swarm.go L1064-1077).
3. AUDITOR VERDICT is run-level, cleared on every unit mutation (N29).
4. MODE EXCLUSIVITY — model hardens Go's teardown to a blocking guard (**H**).
5. ELIDED temporal/plumbing fields (ticker, backoff map, transcripts, ids
   sanitization, B3 dispatch race).
6. Teamwork delegation — workers live in the inherited `Teamwork.Model.State`.
7. AUDITOR ENABLED flag not modeled (**H** caveat on SwarmAuditorBeforeSynthesis).
8. DISPATCH INVOKE FAILURE — dispatch-time `mgr.Invoke` failure branch omitted
   (under-approximation; the model's relation is strictly smaller than Go's;
   `UnitFinish .WorkerError` models only post-start failures — wording made
   precise in T6 per N41).

## 7. BugLedger cross-reference (checklist item 3)

| Entry | Lean witness |
|---|---|
| (a) harness worktree gap | N/A — process deviation, no model content |
| (b) false completion claim | N/A — process deviation; motivates the victory-audit gate modeled by GateUnanimity |
| (c) checkout-placement deviation | N/A — process deviation |
| (d) CreateWorktreeIn CWD root cause | N/A for Lean (workspace creation not modeled); Go anchors verified in §8 |
| (e) watchdog cap bypass | `race2S4`/`race2S5`/`race2S6` (Transition.lean) + `watchdogRestartsBounded_preservation` (bounded *counter*, Go attempt-loop unbounded) |
| (f) Race 1 Spawn-vs-TTL orphan | `race1S0..race1S2` + `noOrphans_preservation` + `orphansIntroducedBetween` |
| (g) Race 2 kill-then-Invoke (3 outcomes) | `race2S4`/`race2S5`/`race2S6` |
| (h) Race 3 message-at-boundary drain | `race3S0..race3S2` + `orphanedMessages` |
| (i) kill-with-pending-inbox orphan | `killOrphanS0..killOrphanS3` |
| (j) stop-with-pending-inbox orphan | `stopOrphanS0..stopOrphanS3` |
| (k) OMP double-pending race (autoresearch D1) | `AR_ONE_PENDING` (Proofs.lean:186) + `atMostOnePending_of_step` (Invariants.lean:616) + demo traces dpS0..dpS5 (Model.lean) |
| (l) OMP cross-branch clear (autoresearch D2) | `AR_BRANCH_SCOPED_CLEAR` (Proofs.lean:619) + `clear_preserves_other_sessions` (Invariants.lean:1223) + demo traces xbS0..xbS7 (Model.lean) |
| (m) OMP unverified keep status (autoresearch D3) | `AR_KEEP_CLEAN` (Proofs.lean:362) + `AR_LOG_ONCE` (:208) + `logExperimentGuard_keep_clean` (Invariants.lean:501) + demo traces keepS0..keepS9 (Model.lean) |
| (n) Cram incident class: unsurveyed escalation + blocking question (Karpathy researcher clause) | `AR_ESCALATION_SURVEYED` (Proofs.lean:887) guards the unsurveyed-escalation half model-side; the ask_question block is Go/tool-layer only (prompt/tool surface elided, Model.lean note 15) — no Lean witness by design (§10.5) |

Severity note: (e) medium vs (g-2b) high for the same cap-bypass mechanism is
reconciled inside BugLedger entry (e) (transient window vs unbounded-loop
facet; (g-2b) high governs) per N44.

## 8. Anchor sweep log (checklist items 4/8)

Verdicts: ✔ verified as cited · ✎ fixed (old → new) · ⚑ historical note.
All Go anchors re-verified line-by-line against source in the T6 worktree.
0.4.16 merge refresh (merge c6d08fdb7): teamwork.go shifted +2 (old L47-99) /
+6 (old L≥100), state.go +2; every teamwork.go/state.go anchor in this file
and the Lean doc comments was updated and re-verified against the merged tree
(historical old values recorded below stay as cited).

### coding/workflows/teamwork.go
- L17-23 (sentinel prompt), L25 (maxTeamworkRestarts), L87-108
  (checkTeamworkSentinelToolCall), L92-105 (blocked set), L137-203 (startTeamwork
  success), L303 (watchdogTick), L313-316 (stop branch), L352-361 (victory
  stop), L419-438 (cap), L420, L443 (Kill), L446-453 (Invoke), L456-459
  (stillActive/Restarts++), L459, L466-468 (!stillActive), L499-523/524
  (stopTeamwork), L516 (mgr.Kill(orchID)), L601 (Status: "pending"), L627
  (status enum), L655-670 (dependency guard), L722 (makeTeamMergeWorktreeTool),
  L762 (`if !input.SkipVerify {`) — ✔ (L762 KEPT per N45/N46 — mislabel fix
  per N50: the anchor lives in BugLedger's Note-for-T6 paragraph, not entry (c),
  which is the anchor-free checkout-placement deviation; N40's L728 was the
  JSON-schema line only)
- ✎ State.lean: "L86-90" → L81-85 (isTeamworkActive); "startTeamwork L139" → L137
  (deactivateOtherModes call)
- ✎ State.lean: "team_task_update enum, L560" → L627 (status enum; L560 is the
  create-schema title)
- ✎ State.lean:256 + Transition.lean:205: "L583-597" → ~L655-670 (N30/N33)
- ✎ Transition.lean:220: "L640+" → L722 (N30/N33)
- ✎ Transition.lean:226 + Invariants.lean: "L728" → L762 (effective bypass guard)
- ✎ Transition.lean:237: "L330+" → L338+ (makeTeamVictoryAuditTool)
- ✎ Transition.lean:368: "L704-724" → ~L846-867 (updateTaskStatus; N30/N33)
- ✎ Transition.lean:378: "L420-433" → ~L464-475 (victoryConfirmed at L469)
- ✎ Transition.lean:384: "L263-296" → L234-267 (nudgeTeamworkOrchestrator)
- ✎ Transition.lean:442: "L~470-500" → L499-524 (stopTeamwork)
- ✎ BugLedger (g-2a) + anchor list: "L439-445" → L446-453 (Invoke call; N44 M5)

### coding/workflows/teamwork_gates.go
- L23-33, L23-43 (verdict/evaluation types), L56-111 (EvaluateMilestoneGate;
  ✎ was cited L52-105, N50 — def L56, ends L111 incl. the Passed computation),
  L246-250 (CLEAN⇒auditor), L339 — ✔
- ⚑ L420-433 was cited for "victory confirmed"; actual confirmation block is
  ~L464-475 — fixed in Transition.lean:378 (above)

### coding/subagents/manager.go
- L286 (HasRunningDescendants def; ✎ was cited L285, N50 — L285 is its doc
  comment), L314-343/L316 (HasActiveDescendants), L379
  (Invoke), L585 (CreateWorktreeIn w/ session CWD), L587-590 (silent
  ErrNotGitRepo), L1019/L1054 (collectDescendants), L1050-1058 (Kill),
  L1071-1112 (Preserve/ClearWorktree), L1313 (runLoop), L1354 (instance
  removal), L1457-1462 (idle-TTL branch; ✎ was cited L1455-1462, N50 — L1455
  is `case <-ctx.Done():`), L1460, L1455-1475, L1476-1488 (inbox wake) — ✔
- ✎ Transition.lean (×3) + State.lean: "L1352" → L1354 (removal line)
- ✎ Transition.lean (×6) + BugLedger (h): "L1464-1473" → L1464-1474; BugLedger
  (h) "default: return at L1473" → "`default:` at L1473, `return` at L1474"
  (N44 M5 off-by-one)

### coding/subagents/worktree.go, internal/codingagent/jobs/hub.go
- worktree.go L82, L96-99, L104-120 (BugLedger (d) body anchors) — ✔; defs are
  GitRepoRoot L79 / CreateWorktreeIn L95 (§3 pairing fixed per N50)
- hub.go L176-192 (SendMessage guard region) — ✔
- ✎ Transition.lean:755: "L190-191" → L188-191 (terminal check at L188, refusal
  return at L191)

### coding/workflows/state.go, goal.go, config.go, desktop_facade.go
- state.go L337-356 (deactivateOtherModes) — ✎ (was L335-353; function ends
  L356, N50)
- goal.go L687, L687-693 (verdictPassed) — ✎ (was L687-694; function ends L693,
  N50)
- config.go L22 (DefaultSwarmMaxConcurrent=6), L24 (DefaultSwarmMaxRetries=1),
  L78-84 (AuditorEnabled default true) — ✔
- desktop_facade.go L200-204 (PlanStepSnapshot has no DependsOn field) — ✔

### coding/workflows/swarm.go
- L33 (backoff), L44 (status enum), L50 (Retries), L60-61 (MaxConcurrent/
  MaxRetries), L79 (maxSwarmSettleNudges), L84-128 (onSwarmBeforeSettle), L95,
  L160, L227-258 (startSwarm; L228 deactivate, L232-233 default cap, L239
  activeMode, L239-246 board init), L283-315 (stopSwarm; L293 Active=false,
  L297 activeMode=""), L317-377 (scheduler), L384-612 (swarmTick; L402-405,
  L408, L425-446 failOrRetryUnit; L426/L429/L432/L438, L447-504 reconcile;
  L451-458 vanished; L462-475 error-StateDetail; L481 done; L493 Kill;
  L496-502 failed→failOrRetry; L506-560 dispatch; L510 cap; L514 pending-only;
  L537-540 Invoke-error; L543-548 stillActive; L550-551 status/WorkerID;
  L556 Error clear; L563-597 merge; L591 allDrained), L641-780
  (swarmDispatchTool; L696 active-session, L710-733 dedup, L712-719/L719-727
  validation, L762-764 append), L810-970 (swarmCollectTool; L854-864 gates,
  L856/L859/L861-863, L895-896 auditor, L915, L926-929, L932-951 finalize,
  L944/L948), L1030-1100 (retrySwarmUnits; L1036/L1040 failed-only, L1045-1052
  needDeactivate, L1064-1077 requeue incl. L1071-1072 clears, L1079-1083
  reactivate) — ✔
- ✎ Swarm/Model.lean:263: register-route "L1015" → L1019-1020 (default →
  startSwarm); :293 "L1023-1026" → L1010-1011 (retry-failed); :316 "L1017-1019"
  → L986-987 (stop)
- ✎ Swarm/Model.lean:169-170: WorkerID "L457/L550-551" → L551 (single
  assignment site); manual-retry clear "L1072" → L1071; "RETAINED on
  done/failed" → retained on done only (hard-fail clears at L438)
- ✎ Swarm/Model.lean:93/:461: "SilentParent, L556" → L535
- ✎ Swarm/Explore.lean:40: "mgr.Invoke L550-556" → L528-536
- ✎ Swarm/Model.lean deviation 8: "L536-539" → L537-540 (error branch) and
  precision rewrite (N41)

### formal/*.lean internal anchors
- Teamwork/Explore.lean:747 "depth 4" ✎ → "depth 6 / 20000 states" (main
  search `maxDepth := 6`, `maxStates := 20000`; N44)
- Invariants.lean:150 PASS-then-REJECT BFS check ✎ → honest GAP note (not
  implemented by T4 explorer; vacuous under A3; open follow-up; N44 minor)
- Swarm/Explore.lean:6/:281 run command ✎ → `cd formal && lake env lean
  Swarm/Explore.lean` (N39 — the old command double-prefixed `formal/`)
- Swarm/Explore.lean bfsReachable docstring ✎ → now states both bounds and the
  truncation contract (N41)
- All remaining `L\d+` anchors in formal/**/*.lean, BugLedger.md, and this file:
  swept; none left unverified.

### M6 iter-2 corrections (N50 challenger findings, N53 addendum)
- ✎ §1 GateUnanimity row: the phantom preservation-theorem name it cited (existed
  only in this file, nowhere in formal/) removed; the real theorem
  `gateUnanimity_preservation` (Proofs.lean:818) is cited (N50 M1).
- ✎ §6 teamwork deviation 1: three phantom Kill-then-Invoke event constructor
  names replaced by the real model surface — `WatchdogTick` with
  `WatchdogOutcome` {Nudge, Restart, Stop} (Transition.lean:57-61/108) and the
  restart outcome witnesses (N50 M2).
- ✎ §1 sentinel row: `sentinel_blocked_no_step` anchor Proofs.lean:110 → 734
  (N50 M3).
- ✎ §3 watchdogTick row: false GAP reclassified — direct tests exist at
  clean_room_teamwork_swarm_test.go:701/:749; GAP now scoped to the
  restart-cap/race paths (§1 WatchdogRestartsBounded row scoped likewise)
  (N50 M4).
- ✎ §3 SendMessage row: false GAP reclassified —
  hub_subagents_test.go:125-127 asserts the terminal-refusal error
  (N50 M5).
- ✎ §3/§5/§8/§9: BugLedger (c) mislabel fixed — teamwork.go L762 lives in the Note-for-T6
  paragraph; entry (c) is the anchor-free checkout-placement deviation
  (N50 minor).
- ✎ §3 worktree.go pairing: GitRepoRoot L79 / CreateWorktreeIn L95 (N50 minor).
- ✎ manager.go idle-TTL branch anchors: L1455-1462 → L1457-1462 in §1/§3/§8 and BugLedger
  (f) (N50 minor).
- ✎ teamwork_gates.go EvaluateMilestoneGate: L52-105 → L56-111 (§3/§8, N50 minor).
- ✎ incidental coverage acknowledged: deactivateOtherModes
  (clean_room_teamwork_swarm_test.go:396) and e2e skip_verify:true merges
  (audit_tier2_test.go:1298 et al.) — GAPs kept but scoped to the unasserted
  properties (N50 minor).
- ✎ off-by-one ranges: verdictPassed goal.go L687-693, HasRunningDescendants
  manager.go L286-312, deactivateOtherModes state.go L335-354 → L337-356 (N50 minor; 0.4.16 refresh) — same stale values also fixed in
  the Lean doc comments that cite them (comment-only): Swarm/Model.lean:44/46/
  164/193/735, Swarm/Proofs.lean:24/525, Teamwork/Model/State.lean:235/267.
- ✎ N53: formal/Teamwork/Proofs.lean and Invariants.lean doc comments no longer
  claim "Go can never create an already-Done task" — reworded per N35
  (team_task_create hardcodes pending at teamwork.go L601; only the /teamwork
  seed path L144-155 can carry Done, and seeded tasks are dep-free:
  PlanStepSnapshot has no DependsOn, desktop_facade.go:200-204). Comment-only;
  no theorem statement touched.

## 9. Verification (checklist item 9)

- `grep -rn sorry formal --include=*.lean` → empty.
- `cd formal && rm -rf .lake && lake build` → exit 0, zero warnings.
- `cd formal && timeout 280 lake exe explore` → exit 0 (Teamwork exploration:
  bounded BFS + trace-verification pass; Swarm exploration: `Swarm run` line in
  the root driver; both print PASS and exit 0).
- BugLedger.md: every Go anchor line-by-line verified (§8); the Note-for-T6
  paragraph keeps teamwork.go L762 (N45/N46; N50 mislabel fix — entry (c) is the
  anchor-free checkout-placement deviation). No absolute "Go can never create
  an already-Done task" claim remains anywhere in formal/ (N53: the
  Proofs.lean/Invariants.lean doc comments were reworded per N35 —
  team_task_create hardcodes `pending` at teamwork.go L601; only the /teamwork
  seed path L144-155 can carry Done, and seeded tasks are dep-free since
  PlanStepSnapshot has no DependsOn field, desktop_facade.go:200-204).
- All M6 iter-2 corrected anchors (§8 iter-2 block) re-verified against source
  before commit.

## 10. Autoresearch: targets ↔ Lean ↔ Go ↔ tests (slice A7)

Status: Phase 1 (Lean) — `formal/Autoresearch/{Model,Invariants,Proofs,Explore,Compose}.lean`,
`lake build` green, zero `sorry`, bounded explorer exit 0. The Go column names the
functions of plan slices B1–B4 (the OMP contract of
record is the A0 anchor table, source `can1357/oh-my-pi`
`packages/coding-agent/src/autoresearch/`). B1 (state + commands,
`coding/workflows/autoresearch.go`) and B2 (experiment tools,
`coding/workflows/autoresearch_tools.go`) have landed and their rows cite the
real Go files and tests; the B3/B4 rows remain planned paths and **GAP**.
`AR-SWARM-COMPOSE` (plan slice A5, `formal/Autoresearch/Compose.lean`) is merged
to main; its theorems are covered in §10.4 (model-level; Go wiring deferred).

Reproduce:

```sh
cd formal
lake build                                # exit 0, zero sorry
lake env lean Autoresearch/Explore.lean   # bounded search, exit 0
```

### 10.1 Targets ↔ Lean ↔ Go ↔ tests

Coverage classes per §1: (T) proof + Go test, (P) proof + code reading,
(GAP) no Go test yet. Go mechanism anchors are the merged files
`coding/workflows/autoresearch.go` (guards/effects, B1) and
`coding/workflows/autoresearch_tools.go` (tools, B2); B3/B4 rows keep their
planned paths. The A0 anchor table records the OMP contract of record.

| Property (spec id) | Lean theorem(s) | Go mechanism (B1–B4) | Go test | Coverage |
|---|---|---|---|---|
| At most one Pending run (AR-ONE-PENDING; D1 hardening, BugLedger (k)) | `AR_ONE_PENDING` (Proofs.lean:186; reachability via `onePending_reachable` :180; single-step `atMostOnePending_of_step` Invariants.lean:616) | B2 `runExperimentExecute` refuses a second start while a run is Pending (`autoresearch_tools.go`; guard `runExperimentGuard`, `autoresearch.go`); B4 guard map — planned | `TestAutoresearchGuardFixtures/double-pending block (AR-ONE-PENDING, dpS*)`; `TestAutoresearchRunExperimentTool/double-pending block (D1)` | **T** (guard + tool level) |
| Run-id uniqueness (iter-2 hardening) | `noDupRunIds_of_step` (Invariants.lean:735); faithfulness: OMP ids are DB autoincrement PKs (storage.ts), never reused | B2 auto id allocation + duplicate rejection in `runExperimentExecute` (`autoresearch_tools.go`); guard `runExperimentGuard` (`autoresearch.go`) | `TestAutoresearchGuardFixtures/duplicate run-id (iter-2 hardening, dupS*)`; `TestAutoresearchRunExperimentTool/duplicate run id blocked` + `/auto ids advance past completed runs` | **T**; faithful to OMP except the caller-settable `run_id` param (§10.2-2, §10.2-20) — no legitimate sequence blocked |
| METRIC parse (no AR id; feeds AR-KEEP-CLEAN/AR-BEST-METRIC; note 1, §10.2-8) | no AR-* invariant of its own: the model records parsedMetric presence/value only (Model.lean note 1) | B2 `parseAutoresearchMetrics`/`autoresearchMetricInt` (`autoresearch_tools.go`) | `TestAutoresearchMetricParser` (grammar, Int proxy, denied keys, repeat last-wins, missing-line → keep-gate block) | **T** |
| Logged is terminal (AR-LOG-ONCE) | `AR_LOG_ONCE` (Proofs.lean:208; single-step `logged_stage_of_step` Invariants.lean:846) | B2 `logExperimentExecute` finalizes once; stage conjunct in `autoresearchLogBlockReason` (`autoresearch_tools.go`) | `TestAutoresearchEffectTraces/happy path` (Logged stage asserted); terminal re-log itself untested | **P** + scoped **GAP** (re-log of a Logged run has no direct test) |
| keep requires a clean run (AR-KEEP-CLEAN; D3 hardening, BugLedger (m)) | `AR_KEEP_CLEAN` (Proofs.lean:362; `keepRunsClean` :228; extraction `logExperimentGuard_keep_clean` Invariants.lean:501) | B2 keep-gate in `logExperimentExecute`/`autoresearchLogBlockReason` (`autoresearch_tools.go`); guard `logExperimentGuard` (`autoresearch.go`) | `TestAutoresearchGuardFixtures/keep-gate (AR-KEEP-CLEAN, keepS*)`; `TestAutoresearchLogExperimentTool` (dirty keep blocked; exitCode conjunct isolated (M2); no-metric keep blocked) | **T** |
| Iteration cap — LOG-GATE FORM ONLY (AR-CAP-BOUNDED) | `AR_CAP_BOUNDED` (Proofs.lean:417), `AR_CAP_BOUNDED_INITIAL` (:423); `logGateHolds` (:392); extraction `logExperimentGuard_cap` (Invariants.lean:533); guard `logExperimentGuard` (Model.lean:445, segment-scoped) | B2 log-gate in `logExperimentGuard` + `autoresearchLogBlockReason` (`autoresearch.go`, `autoresearch_tools.go`); B3 settle-hook cap check — planned | `TestAutoresearchGuardFixtures/cap block (AR-CAP-BOUNDED, capS*)`; `TestAutoresearchLogExperimentTool/cap block auto-offs the mode and clears activeMode (M8)` + `/cap block before logging (autoresearch-cap-block)` | **T** for the log-gate form; §10.2-1 wording carries (per-segment bound unprovable via cap re-supply; predicate is guard-local) |
| Resume only when armed (AR-RESUME-ARMED) | `AR_RESUME_ARMED` (Proofs.lean:452; single-step `armedResume_of_step` Invariants.lean:1356) | B3 arming flags in `onAutoresearchBeforeSettle` (`autoresearch.go`) — planned | — | **GAP** |
| Nudge budget (AR-NUDGE-BOUNDED; µPi addition) | `AR_NUDGE_BOUNDED` (Proofs.lean:505; single-step `nudgeCount_le_of_step` Invariants.lean:1266) | B3 nudge counter (`autoresearch.go`) — planned; mirrors `maxSwarmSettleNudges` (swarm.go L79, value 3) | — | **GAP**; OMP has no nudge budget (§10.2-15) |
| Baseline single writer (AR-BASELINE-STABLE) | `AR_BASELINE_STABLE` (Proofs.lean:533; single-step `baseline_of_step` Invariants.lean:1410) | B2 segment bump in `initExperimentTool`/`newSegmentEffect` (`autoresearch_tools.go`) | `TestAutoresearchEffectTraces/new segment is the only baseline writer`; `TestAutoresearchInitExperimentTool/new_segment without an open session does not bump` | **T** |
| Mode exclusivity, start direction (AR-MODE-EXCLUSIVITY) | `AR_MODE_EXCLUSIVITY_START` (Proofs.lean:571), `AR_MODE_EXCLUSIVITY` (:581); `startAutoresearchGuard_facts` (Invariants.lean:1444), `noOtherMode_of_step` (:1472) | B1 start guard refuses while teamwork/swarm active (`autoresearch.go`) — planned; HARDENING vs `deactivateOtherModes` teardown (§10.2-11) | — | **GAP** + **H**; one-way only (§10.2-12) |
| Branch-scoped clear (AR-BRANCH-SCOPED-CLEAR; D2 hardening, BugLedger (l)) | `AR_BRANCH_SCOPED_CLEAR` (Proofs.lean:619, over `ClearScopedTo` :611; single-step `clear_preserves_other_sessions` Invariants.lean:1223, `hasOpenSessionOn_clear_ne` :1202) | B1 `clearAutoresearch` resolves by current branch (`autoresearch.go`) — planned | — | **GAP** |
| Best metric = direction-aware fold over kept runs (AR-BEST-METRIC) | `AR_BEST_METRIC` (Proofs.lean:848; derived best, no state field) | B2 best/baseline computation (`autoresearch_metrics.go`) — planned | — | **GAP** |
| Notes update (update_notes tool; no AR id — prompt content elided, §10.2-18) | no AR-* invariant (notes carry no state-invariant content): `updateNotesGuard` (Model.lean:457), `updateNotesEffect` (:537); demo happyS6→happyS7; incidentally covered by the single-step families (`segmentLoggedCount_of_step_ne_log`, Invariants.lean:1862) | B2 `updateNotesTool`/`updateNotesExecute` + `appendAutoresearchIdea` (`autoresearch_tools.go`) | `TestAutoresearchUpdateNotesTool` (body replace, append_idea, param error, mode-off guard); `TestAutoresearchAppendIdea` | **T** |
| Explicit off `/autoresearch off` (Stop 3; no AR id) | no AR-* invariant: `stopAutoresearchGuard` (Model.lean:465), `stopAutoresearchEffect` (:547) — session record + run ledger survive for re-entry; the disarm is covered by `armedResume_of_step` (Invariants.lean:1356) | B1 `/autoresearch off` command route (`autoresearch.go`) — planned | — | **GAP** |
| Resume pause on pending user input (Stop 1, index.ts:254-257; no AR id) | `continueLoopGuard` requires `!pendingInput` (Model.lean:461-463); pendingInput is environment-set (note 7, §10.2-10); the pause blocks resume without leaving the mode (note 9) | B3 resume gate in `onAutoresearchBeforeSettle` (`autoresearch.go`) — planned | — | **GAP** |
| Budget exhaustion (BudgetExhausted; µPi addition, note 12) | no AR-* invariant: `budgetExhaustedGuard` (Model.lean:472), `budgetExhaustedEffect` (:564) record the flag permanently; `continueLoopGuard` requires `!budgetExhausted` (:461-463); one-way stop (§10.2-13) | B3/B4 budget stop (`autoresearch.go`, `autoresearch_guards.go`) — planned; opaque external stop, no OMP counterpart | — | **GAP**; µPi addition — mapped like the nudge row (§10.2-15) |
| Bounded explorer soundness (AR-SUCC-SOUND) | `successors_sound` (Explore.lean:192) — the plan table's AR-SUCC-SOUND maps to Explore.lean, NOT Proofs.lean | none (constrains the explorer, not Go) | — | witness (Swarm pattern, §4) |

Model surface anchors (formal/Autoresearch/Model.lean, 853 lines): `MetricDirection` :169,
`LogStatus` :182, `RunStage` :200, `Run` :218, `Session` :232, `State` :246,
`maxAutoresearchNudges` :264, `segmentLoggedCount` :308, `Event` :335, guards :412-472,
effects :480-564, `stepCase` :571, `step` :602. Trace relation `StepStar`
(Invariants.lean:71). Bounded search entry `run` (Explore.lean:261) — limits in
§10.3.

### 10.2 Autoresearch deviations register (slice A7)

Cross-checked against Model.lean notes 1–15 (Model.lean:57-162); the note number
is given for each item. Iter-2 hardenings (A1 recovery) are 2–4; the D1/D2/D3
hardenings (notes 3/4/6) are 5–7, completing the notes 1–15 coverage; item 19 is
the Compose.lean header doc-drift (A5-owned; fixed in A6); items 20–21 are B2
tool-surface divergences registered at the M-B2 iter-2 gate.

1. CAP BOUND IS LOG-GATE FORM ONLY (note 5). The unconditional claim "logged runs
   per segment <= maxIterations" is UNPROVABLE: the cap re-supply rule (OMP keeps
   it, init-experiment.ts:52-56,105-112 — InitExperiment rewrites maxIterations on
   every call) lets a re-entry re-cap at a smaller value while the logged count
   survives. The re-cap-at-1 counter-step is the example at
   Invariants.lean:2069-2074: capS0..capS7 (Model.lean) build cap 2 with two
   logged runs (capS7: count 2 — that is all capS7 shows); InitExperiment
   re-caps capS7 at 1 while the count survives — 2 > 1. AR-CAP-BOUNDED therefore ships in
   log-gate form only (`logExperimentGuard_cap` / `AR_CAP_BOUNDED`). Additionally
   (A3 challenger N30): `logGateHolds` is guard-local — `logGateHolds_of_state`
   (Proofs.lean) proves it at EVERY state, so the StepStar implication carries no
   trace content; the real content is the single-step guard extraction
   `logExperimentGuard_cap` (Invariants.lean:533). Registered wording: "log-gate
   form only; per-segment bound unprovable via cap re-supply; predicate is
   guard-local". Do NOT read AR_CAP_BOUNDED as a state-invariant bound.
2. RUN-ID UNIQUENESS (iter-2 hardening). `runExperimentGuard` requires
   `findRun s runId = none` (Model.lean:427): `setRun` rewrites ALL rows with a
   matching id, so duplicate ids would falsify the cap/keep theorems. Faithful to
   OMP: run ids are DB autoincrement PKs (storage.ts) and never reused, so the
   guard blocks no legitimate OMP sequence.
3. SEGMENT-SCOPED LOG GUARD (iter-2 hardening). `logExperimentGuard` requires
   `r.segment == s.segment` (Model.lean:445): the cap counts logged runs of the
   CURRENT segment, so logging an old-segment run would bypass that segment's cap.
4. OLD-SEGMENT COMPLETED RUNS ARE UN-LOGGABLE (hardening BEYOND OMP). Consequence
   of 3: after NewSegment, a completed-but-unlogged run from an earlier segment can
   never be logged (witness dupS4, Model.lean). OMP permits old-segment logging —
   `getPendingRun` has no segment filter (storage.ts:519-525). Deliberate µPi
   divergence; the model's relation is strictly smaller than OMP's here.
5. D1 DOUBLE-PENDING RACE IS HARDENED (note 3, BugLedger (k)). OMP's
   abandonPendingRuns and insertRun are separate statements with no constraint
   or transaction (run-experiment.ts:76-82 + storage.ts:425-441,505-522; doc
   "Tables": "not enforced by a constraint or a transaction"): two overlapping
   run_experiment calls can leave two pending rows. The model HARDENS:
   `runExperimentGuard` requires no Pending run (Model.lean:427-428).
   AR-ONE-PENDING (Proofs.lean:186); demo traces dpS0..dpS5 (Model.lean).
6. D3 UNVERIFIED KEEP IS GATED (note 4, BugLedger (m)). OMP records the
   agent-chosen status and only WARNS on a dirty keep (log-experiment.ts:96,
   :154-158; doc: "records, not gates"). The model HARDENS:
   `logExperimentGuard` rejects `keep` unless the run Completed with exit 0 AND
   a parsed primary metric (Model.lean:445-455). AR-KEEP-CLEAN
   (Proofs.lean:362); demo traces keepS0..keepS9 (Model.lean).
7. D2 CROSS-BRANCH CLEAR IS SCOPED (note 6, BugLedger (l)). OMP's handleClear
   resolves the session without a branch filter (index.ts:401-402 +
   storage.ts:287-293; doc "Clearing": "that looks like a defect"). The model
   HARDENS: `ClearAutoresearch` carries the branch, touches only sessions with
   that branch tag, and stops the mode only when the cleared branch is the
   active one. AR-BRANCH-SCOPED-CLEAR (Proofs.lean:619); demo traces
   xbS0..xbS7 (Model.lean).
8. METRIC VALUES ARE INT PROXIES (note 1). `parsedMetric : Option Int`; parsing
   collapses to parsed-or-not; `Int` gives a decidable linear order for
   AR-KEEP-CLEAN / AR-BEST-METRIC. Float precision, repeat-name last-wins and the
   name grammar are elided (note 15).
9. RUN LIFECYCLE REFINES OMP'S ROW MODEL (note 2). Pending → Completed → Logged,
   Logged terminal; a completed-but-unlogged run stays resumable. OMP instead
   abandons every not-yet-logged row when a new run starts; the remaining abandon
   path is InitExperiment (note 15).
10. ACTIVE BRANCH AND PENDING INPUT ARE ENVIRONMENT-SET (note 7). No modeled event
   writes `activeBranch`/`pendingInput` (branch switches and user typing happen
   outside the tool/hook surface); AR-BRANCH-SCOPED-CLEAR's "other branches
   untouched" conjunct is structural, and multi-branch demo states are built by
   direct construction.
11. MODE EXCLUSIVITY IS A BLOCKING GUARD (note 11; Swarm deviation-4 class).
   Go would tear the other modes down (`deactivateOtherModes`, state.go
   L337-356); the model refuses the start while another mode is active.
   HARDENING.
12. MODE EXCLUSIVITY IS ONE-WAY (note 14). Swarm/Teamwork's own start guards cannot
   see autoresearch (their models are closed over their own state); exclusivity
   holds only in the autoresearch-start direction.
13. BUDGET EXHAUSTION IS ONE-WAY (note 12). `BudgetExhausted` sets
    `budgetExhausted` permanently; no modeled event clears it. After re-entry the
    tools still work (guard is `sessionOpened`) but ContinueLoop can never fire
    again. The stop is opaque — wall-clock/cost arithmetic is outside the model
    (note 15).
14. MODE-OFF RUN COMPLETE LEAVES A STALE ARM (note 13). RunComplete is not
    mode-gated; its resume arm survives a later StartAutoresearch (Start does not
    reset loop state). Kept faithful — OMP also records completion unconditionally
    (hub callback) — and AR-RESUME-ARMED treats "armed after re-entry" as
    reachable.
15. NUDGE CAP IS A µPi ADDITION (note 10). OMP's loop is hook-driven and uncapped;
    `maxAutoresearchNudges = 3` mirrors `maxSwarmSettleNudges` (swarm.go L79, value 3). The
    counter resets on the three arming tools, so a strictly tool-driven cycle can
    never exceed 1; cap-blocked states are demonstrated by direct construction.
16. BASELINE HAS A SINGLE WRITER (note 8). Only NewSegment writes `baseline` —
    stronger than OMP, which also sets it at open (init-experiment.ts:101-138).
17. RESUME ARMING FOLDED INTO ONE CONSUMED FLAG (note 9). OMP arms from
    init/run/log (init-experiment.ts:145-146, run-experiment.ts:205-206,
    log-experiment.ts:194-195) and resumes once per completed-unlogged run
    (index.ts:260-266; notePendingRun index.ts:455-464 dedup); the model folds
    both into `armedResume`, consumed by ContinueLoop.
18. TEMPORAL AND PLUMBING ELISIONS (note 15). Timestamps, output capture, commit
    hashes, ASI metadata (helpers.ts:88-107), flagged runs + confidence
    (log-experiment.ts:59-65, state.ts:85-110), baseline-metric search
    (results-data.ts:15,30), harness auto-commit/tree-reset mechanics, prompt
    content (index.ts:282-397), dashboard widget, append_idea variant
    (tools/update-notes.ts), per-run timeout (bounds one run, not the loop),
    wall-clock/cost arithmetic, branch-name allocator (git.ts:187-207; B1
    environment).
19. COMPOSE.LEAN HEADER DOC-DRIFT (doc-only; FIXED in A6 — kept as history).
    Compose.lean's header had cited two theorem ids that did not exist in the
    file: `AR_SWARM_COMPOSE_SWARM_INV` (old header :47; real names:
    `cSwarmInv_preserved` :199 / `cSwarmInv_reachable` :222) and
    `AR_SWARM_COMPOSE_INNER_BOARD_ISOLATION` (old header :59; real names:
    `cStep_inner_board_eq` :284 / `CInnerStar_board_eq` :344). Doc-only drift —
    the properties it describes are proved under the real names (§10.4). The
    header was fixed in A6: it now cites the real names (the A6 header rewrite
    also shifted every theorem line in the file by +1; the §10.4 anchors and
    the real-name lines above reflect the post-A6 numbering).
20. CALLER-SETTABLE `run_id` PARAM (tool-surface deviation; B2, M-B2 iter-2).
    OMP's `run_experiment` schema takes only `timeout_seconds`
    (run-experiment.ts:35-37; A0 anchor table) and its run ids are DB
    autoincrement PKs (storage.ts; item 2). µPi adds an optional caller-settable
    `run_id` param: (a) it makes the model's duplicate-id conjunct
    (`runExperimentGuard`: `findRun s runId = none`) reachable from the tool
    surface and directly testable, and (b) with the param omitted the auto ids
    (`run-N`, first free number) keep the never-reuse property. Deviation from
    OMP autoincrement: ids are caller-chosen strings, not DB-generated
    integers. The theorems are unaffected: a colliding id is rejected by the
    same guard conjunct that blocks OMP-impossible duplicates, so `setRun`'s
    all-rows rewrite still never fires, and the AR-CAP-BOUNDED (log-gate) /
    AR-KEEP-CLEAN counts are over logged runs per segment regardless of id
    shape. Registered test:
    `TestAutoresearchRunExperimentTool/duplicate run id blocked`.
21. PER-RUN TIMEOUT SEMANTICS AND EXIT-CODE SENTINELS (tool-surface deviation;
    B2, M-B2 iter-2; extends item 18's per-run-timeout elision — the timeout
    bounds one run, not the loop, so no model invariant depends on it).
    (a) `timeout_seconds <= 0` means truly unbounded in µPi; OMP falls back to
    ~2_147_000_000 ms (~24.8 days) (run-experiment.ts:117-121; A0 anchor table
    "≤0 ≈ unbounded"). Values above ~4.6e9 seconds are rejected: the cap is
    `maxAutoresearchTimeoutSeconds` = MaxInt64/2 ns (MaxInt64 ns ≈ 9.2e9
    seconds), and the 2x margin absorbs float rounding at the boundary of the
    seconds-to-nanoseconds conversion; a wrapped duration would fire the
    deadline instantly and record a spurious 124. Positive sub-cap timeouts
    are effectively unbounded on practical timescales — a run is aborted only
    via the tool context's cancellation, and a re-init abandons a pending row.
    (b) Exit codes: OMP records `killed=true` with `exitCode null`; the Go
    model's `Run.exitCode : Option Nat` (note 1) stores an int, so killed runs
    record non-negative sentinels inside the domain — 124 for the timeout kill
    (shell convention), 128+signum for a signal kill (os/exec's -1 is outside
    the domain; mapped in `autoresearch_exit_*.go`), and 255 as the documented
    unknown-signal sentinel on platforms without POSIX signals. Registered
    tests:
    `TestAutoresearchRunExperimentTool/timeout kills the harness and records 124`,
    `/signal-killed harness maps into the non-negative exit domain`,
    `/out-of-range timeout is rejected, not wrapped`.

A0 anchor-table quirks (unreachable `onActiveBranch` guard, OMP_AUTORESEARCH_DB_DIR
divergence, stale `baseline_warning`, duplicated branch readers): recorded in the
A0 table §6; only the cap re-supply rule is model-relevant (item 1), the rest are
elided (item 18) or avoided by design (one open session per branch tag, note 6).

### 10.3 Bounded-search limits (Explore.lean)

- TRUNCATION: BFS runs at depth ≤ 8 with a 1000-state cap; the cap IS hit (the
  visited set overshoots to 1229 states / 9298 edges because a frontier level
  expands past the cap, and the driver prints a truncation warning). The printed
  state count is a LOWER BOUND on the reachable set, not an enumeration of it.
- UNEXPLORED PARAMETER REGIONS (documented, not proven absent): cap values other
  than {none, 2} (e.g. 0, 1), metric values other than {some 120/some 110, none}
  (e.g. 0, negative), and a third run id. The A3 challenger judged these
  behaviorally inert at the explored depth; they remain unexplored.
- REACHABILITY PRINTS: the explorer's `capOffReachable` predicate
  (!sessionOpened ∧ ∃ Logged run ∧ !budgetExhausted) is labeled "cap-induced
  mode-off" in Explore.lean but is also satisfied by a plain StopAutoresearch —
  the predicate does not establish cap-inducedness (A4 challenger MAJOR). The
  fact is documented here as "mode-off reachable" only. The underlying
  cap-induced fact is true and independently witnessed: within the depth-8 bounded
  search there is a trace where the cap flips the mode off (cap 2; two discard
  logs in segment 0; the second log's effect — `logExperimentEffect`,
  Model.lean:527 — sets `sessionOpened := false`), matching the capS0..capS7
  demo in Model.lean. Do not cite the explore output line as evidence of
  cap-inducedness.
- Invariant PASS is within the bounded search only; the unbounded statements are
  the single-step lemmas + AR-* theorems of §10.1.

### 10.4 AR-SWARM-COMPOSE (slice A5, Compose.lean) — model-level; Go wiring deferred

`formal/Autoresearch/Compose.lean` (merged to main) proves the composition row
(dispatching an autoresearch lineage as a swarm unit) at the MODEL level only.
The Go wiring of swarm-composed lineages (experiment unit type, metric payload
on units, collect-ranking, lineage execution inside the dispatched worker) is
phase-2 work (plan.md "Deferred"); every row below is **GAP** (no Go test; Go
wiring deferred). Wording caveat: the PayloadOpacity example family
instantiates FIVE of the six Swarm protocol theorems directly on composed
boards; SwarmBoundedConcurrency is LIFTED, not applied directly (a composed
trace is not a Swarm StepStar from `swarmInitialState`) —
`AR_SWARM_COMPOSE_BOUNDED_CONCURRENCY` proves the same bound via the board
projection.

| Property | Lean theorem(s) (Compose.lean) | Scope / caveat |
|---|---|---|
| SwarmInv on the composed board | `cSwarmInv_preserved` (:199), `cSwarmInv_reachable` (:222) | board component only; the lineage list plays no role (payload-opacity) |
| Unique unit ids along a composed trace | `AR_SWARM_COMPOSE_UNIQUE_IDS` (:233) | corollary of `cSwarmInv_reachable`; the opaque lineage handles never collide |
| Bounded concurrency | `AR_SWARM_COMPOSE_BOUNDED_CONCURRENCY` (:241) | lifted form of SwarmBoundedConcurrency (caveat above) |
| Mode exclusivity (no composed event activates Teamwork) | `AR_SWARM_COMPOSE_MODE_EXCLUSIVITY` (:251) | board component |
| Inner/outer isolation | `cStep_inner_board_eq` (:284), `cStep_swarm_lineages_eq` (:280), `CInnerStar_board_eq` (:344) | structural from `cStep` |
| Done-metric payload | `AR_SWARM_COMPOSE_DONE_METRIC` (:311), `AR_SWARM_COMPOSE_PAYLOAD_STRING` (:324) | payload pinned to the AR_BEST_METRIC fold at reachable endpoints; Done extraction deferred to the Go wiring |
| Per-lineage cap intact under unit-hood | `AR_SWARM_COMPOSE_CAP_INTACT` (:392) | inner-trace scoped: the log-gate property of the lineage's own `CInnerStar` trace; the board never enters the statement |

### 10.5 Design philosophy (Karpathy ground truth)

The researcher-clause milestone (plan slices L1–L4, G1–G5) hardens the
*researcher* half of Karpathy's loop: the delivered comparator half froze the
harness command, METRIC parser, keep-gate, one-pending, branch-scoped clear,
caps and nudge budget; the cram incident (BugLedger (n)) showed a loop that
plateaus in-space and then stops with an unsurveyed escalation plus a blocking
`ask_question`. The six user-endorsed tenets map to the artifact as follows.

Source pin: `karpathy/autoresearch`, default branch `master`, commit
`228791fb499afffb54b46200aca536f79142f117` (pinned at G6 via `git ls-remote
--symref https://github.com/karpathy/autoresearch HEAD`, whose recorded output
— `ref: refs/heads/master<TAB>HEAD` plus the sha line — is kept at
teamwork/logs/g6-pin-symref.log; replaces the deleted `/tmp/autoresearch`
snapshot the Model.lean header cites — that cite is historical). The
load-bearing
clauses — three layers (frozen `prepare.py` protocol / open `train.py`
hypothesis space / human-edited `program.md` org code), "NEVER STOP … do NOT
pause to ask the human if you should continue", the plateau "think harder"
repertoire, and the simplicity criterion — are quoted in the plan's Context
section.

| Tenet | Lean artifact | Go mechanism | Go test |
|---|---|---|---|
| 1. Freeze the protocol, not the object | Protocol is environment, never a modeled event; the measurement side is `Run.parsedMetric` + `MetricDirection` (Model.lean note 1); no event edits the harness command or eval set | `run_experiment` executes the fixed harness command; `parseAutoresearchMetrics` parses METRIC lines (`autoresearch_tools.go`) | `TestAutoresearchMetricParser`; the 35 fixtures pin the run/log state+event schema |
| 2. The artifact is a hypothesis space, not a parameterization | By design NO `ResearchMove`/hypothesis-space event (plan "Out of scope"): mechanism edits are ordinary `RunExperiment`→`LogExperiment`→keep/discard iterations, indistinguishable at the model level | No new tool surface for "space edits"; the existing run/log tools carry them | `TestAutoresearchEffectTraces/happy path` (a mechanism edit logs exactly like a parameter edit) |
| 3. Plateau is a stimulus, not a terminal | `plateauStreak` is derived from the ledger tail (no state field), `plateauThreshold = 3` documented deviation (note 16); `AR_PLATEAU_LEDGER_LOCAL` (Proofs.lean:998) proves LEDGER LOCALITY ONLY (the streak changes only via the LogExperiment keep-reset rule, NewSegment resets, every other event leaves it fixed — no StepStar/non-terminal corollary); the model's `continueLoopGuard` carries no plateau conjunct | `plateauStreak` (`autoresearch.go:197`) conditions ONLY `escalateGuard`; `onAutoresearchBeforeSettle` has no plateau branch | `TestAutoresearchBeforeSettleTable/"plateau is not terminal: armed continue at plateauStreak >= threshold"` (9dd180a2e); fixture `autoresearch-plateau-continue-ok` |
| 4. Escalation is a surveyed artifact, not a question | `Escalate` event + `escalations` field, distinct from human `StopAutoresearch` (note 16); `AR_ESCALATION_SURVEYED` (Proofs.lean:887): at plateau the guard requires non-empty directions | `escalate` tool (`autoresearch_tools.go:682`), `escalateGuard`/`escalateEffect` (`autoresearch.go:384`/:534); `ask_question` blocked with a redirect while mode on (`checkAutoresearchAskQuestionToolCall`, `autoresearch.go:839`; `OnToolCall` wiring `extension.go:106`; reason constant `autoresearch.go:832`) | `TestAutoresearchEscalateTool`, `TestAutoresearchPlateauEscalation`, `TestAutoresearchAskQuestionBlock`; fixtures `autoresearch-escalation-unsurveyed-block` / `-surveyed-ok` |
| 5. Keep/discard weighs complexity | `LogExperiment` gains the optional `justification` arg; `AR_KEEP_JUSTIFIED` (Proofs.lean:915); `AR_KEEP_CLEAN` re-proved under the extended conjunct | `logExperimentGuard` (`autoresearch.go:346`) + `autoresearchKeepJustificationOK` (:257): a non-improving keep needs a justification | fixtures `autoresearch-keep-unjustified-block` / `-keep-justified-ok` (the 120=120 tie pair); `TestAutoresearchLogExperimentTool` |
| 6. Human edits the program, agent edits the artifact | Notes carry no invariant content: `UpdateNotes` guard/effect only (Model.lean) | `update_notes` tool + `append_idea` variant (`autoresearch_tools.go`); the researcher clause itself is µPi org-code: `autoresearchResearcherClause` (`autoresearch.go:1070`) injected into the start message (`autoresearchStartMessage`, :1084) and the continuation nudge (`autoresearchContinueNudge`, `autoresearch_loop.go:181`) | `TestAutoresearchUpdateNotesTool`, `TestAutoresearchAppendIdea`; doctrine: `TestAutoresearchResearcherDoctrine` |

Doctrine notes (the clause text, `autoresearch.go:1070-1080`):

- **NEVER STOP** (tenet 4's unattended half): the clause is carried verbatim in
  the start message and every continuation nudge; `ask_question` is blocked at
  the Controller layer while mode is on, with the redirect "write findings to
  notes, record directions via escalate, or `/autoresearch off`" —
  unattended semantics enforced at the tool layer, not hoped for (G4).
- **Plateau as stimulus** with the five repertoire moves, all ordinary logged
  experiments (no new event): re-read the in-scope files for new angles; read
  the papers/docs they reference; combine previous near-misses from the notes;
  try more radical architectural changes; decompose the goal into sub-metrics.
- **Escalate-with-map is the only sanctioned stop**: the `escalate` tool takes a
  `summary` of the stuck mechanism plus `directions` (the map); at plateau the
  guard rejects an empty map (`AR_ESCALATION_SURVEYED`). Wording tension with
  the mechanical caps: §10.6-8.
- **Simplicity criterion**: equal-or-better with less code is a keep; a tiny
  gain bought with a hack is not. Judgment stays prompt-side — the gate carries
  only the decidable fragment (justification presence), no complexity proxy
  (plan "Out of scope").
- **ask_question block redirect**: the block reason itself carries the doctrine
  (`autoresearchAskQuestionBlockReason`, `autoresearch.go:832`).

The cram incident class this slice guards (BugLedger (n)): an unsurveyed
escalation plus a blocking question. Model side: `AR_ESCALATION_SURVEYED`
makes an escalation at plateau impossible without directions. Go side: the
`ask_question` block removes the blocking-question stall (for the
subagent-session hole in that block, §10.6-10a); the `escalate` tool gives
the agent a sanctioned, non-blocking stop that carries a map — directions are
required at plateau, the only place the guard demands them (§10.6-6).

### 10.6 Deviations register — researcher clause (slice G6; gate origins G1–G5)

Each entry: item, deviation, rationale, gate origin. Carried from the gate
reviews (teamwork/GATE_STATUS.md); docs-only slice — every behavior below is
as-built, nothing is changed here.

1. **plateauThreshold = 3** — Karpathy's `program.md` defines no threshold;
   `plateauThreshold = 3` (`autoresearch.go:39`; Model.lean note 16) is a µPi
   addition. Rationale: a documented constant; the streak is derived and
   ledger-local and the threshold only conditions escalation — tenet 3 means no
   terminal depends on it. Origin: L1 (T1).
2. **Escalate vs Stop** — `Escalate` is an agent-initiated terminal DISTINCT
   from the human `StopAutoresearch`; the `escalate` tool supersedes the plain
   stop path (it records the `Escalation`, then stops the mode). Rationale:
   tenet 4 — a stop at plateau must carry a map; the run ledger and session
   records survive for re-entry. Origin: L1 note 16 (T1), G1 (T5).
3. **ask_question block is Controller-level only** — the block is a tool-call
   rejection (`Block: true` + redirect reason) in the Controller `OnToolCall`
   path (`extension.go:106`); no UI changes, and `ask_question` is untouched
   while mode is off. Rationale: unattended semantics enforced where the tool
   call is dispatched; the plan scoped out UI work. Origin: G4 (T8).
4. **Justification is an event-local fragment** — `LogExperiment`'s
   `:justification` is NOT persisted to state (Model.lean note 17; the effect
   drops it). Rationale: mirrors OMP, where the agent's explanation lives in
   the tool call, not the run row; `AR_KEEP_JUSTIFIED` is therefore guard-local
   and the persisted-state theorems (`AR_KEEP_CLEAN`) are unaffected. Origin:
   L2 carry (T2), implemented G1 (T5).
5. **Prompt elision** — the researcher clause content is elided from the model
   (Model.lean note 15); doctrine lives Go/doc-side only and never touches the
   state or guards. Rationale: prompt text has no state-invariant content;
   modeling it would enlarge the event surface for no theorem. Origin: G3 (T7).
6. **directions optional vs the plan's minItems 1** — the `escalate` schema
   declares `directions` as an optional array WITHOUT `minItems: 1`
   (`autoresearch_tools.go:698`); the guard requires non-empty directions at
   plateau, matching the Lean `escalateGuard`. Rationale: a schema-level
   minItems would block pre-plateau escalations (allowed and useful — tenet 3
   makes plateau a stimulus, not a gate on escalating); the requirement belongs
   in the guard, where the Lean model states it. Origin: G1 challenger M6,
   ruled to the register at the T6 no-op.
7. **Escalate summary trim** — `escalateExecute` trims `summary` and rejects
   empty-after-trim (`autoresearch_tools.go:715-717`); the recorded `Escalation
   .Summary` is the trimmed form. Rationale: normalization at the tool boundary;
   the model's `summary` is an opaque string. Origin: G1 challenger M5 (T5).
8. **Doctrine/nudge wording tension: cap vs only-sanctioned-stop** — the clause
   says "the only sanctioned stop is a surveyed escalation", yet the nudge
   budget (`maxAutoresearchNudges = 3`, note 10), the per-segment iteration cap
   (note 5) and opaque budget exhaustion can end the loop mechanically without
   an `Escalate` event. The doctrine wording is normative (what the agent
   should do); the caps are mechanical backstops proved separately
   (`AR_NUDGE_BOUNDED`, `AR_CAP_BOUNDED` log-gate form) — no theorem claims the
   caps are escalation-only. Origin: G3 reviewer M1 (T7).
9. **Doctrine test pins helpers, not wiring; weak markers** —
   `TestAutoresearchResearcherDoctrine` asserts short markers ("NEVER STOP",
   "plateau", "escalate") via `strings.Contains` in the start message and
   nudge; the G3-audit wiring probe showed the test stays green if the call
   site reverts to an inline pre-G3 form (it pins `autoresearchResearcherClause`
   content, not the wiring), and the markers are weak to loss of individual
   clause elements. Suggested follow-up: pin with
   `strings.Contains(text, autoresearchResearcherClause)`. Origin: G3
   challenger minors 1–2 + auditor wiring probe (T7).
10. **ask_question block limitations** — (a) the block does NOT inherit to
    subagent sessions: each session builds a fresh Controller, so an
    autoresearch session's children can still call `ask_question` (follow-up:
    propagate the mode or block at the shared tool layer); (b) the G4 test
    indexes `pi.OnToolCallHandlers[0]` (`autoresearch_loop_test.go:572`):
    production registers a single `OnReadOnlyTransparentToolCall` handler
    (`extension.go:89`) with the inline autoresearch check (`extension.go:106`),
    but a future SECOND OnToolCall registration in the factory would retarget
    the test's `handlers[0]` pick; (c) the check ignores `c.disposed`
    (harmless: a disposed controller processes no tool calls); (d) test coverage
    exercises the Fake fallback lane only (Fake lacks
    `ReadOnlyTransparentToolCallRegistrar`). Origin: G4 challenger minors (T8).
11. **Non-carrying `:tests` entries in the manifest** — some `:tests` lists in
    `spec_manifest.csexp` name tests that do not carry the claim (context
    listings; the carrying witness is the `satisfies_lean_claim` call-site).
    Concretely (G5 challenger m1): `TestSpecOracleDifferential` is listed as a
    witness test on the AR-KEEP-JUSTIFIED / AR-PLATEAU-LEDGER_LOCAL rows but
    carries no `satisfies_lean_claim` call for those refs; the rows are carried
    by other tests, so this is cosmetic and was NOT fixed at 9dd180a2e.
    Disposition: documented; no manifest change in this docs-only slice.
    Origin: G5 reviewer minor + G5 challenger m1 (T9).
12. **AR_BEST_METRIC none-metric equivalence under keep-clean** — the
    direction-aware fold returns `none`/`ok=false` when no kept run has a
    parsed metric; under `AR_KEEP_CLEAN` every keep-logged run HAS a parsed
    metric, so the `none` branch is exercised only in the vacuous region (zero
    kept runs) — the Lean `none` ↔ Go `ok=false` equivalence is not
    independently falsifiable through kept-run states. Origin: G5 challenger
    m3 (T9).
13. **Invalid-MetricDirection behavior inconsistency (documented, not fixed)**
    — `autoresearchBestMetric` (`autoresearch.go:218`) keeps the FIRST kept
    metric when `MetricDirection` is neither `lower` nor `higher` (neither
    comparison branch fires), while `autoresearchMetricImproves` (:241) treats
    any non-`lower` direction as `higher` (strict `best < m`). The two disagree
    on an unknown direction. Unreachable through the tool surface: the init
    parser rejects unknown directions (`autoresearch_tools.go:222-228`,
    "direction must be 'lower' or 'higher'") and the Lean `MetricDirection`
    enum has exactly two constructors — the inconsistency is reachable only by
    direct state construction. DOCUMENTED current behavior; G6 is docs-only,
    so no code change. Origin: G1 challenger M4 (T5).
14. **Event-locality assertion is weak (len check); locality is structural**
    — `TestAutoresearchKeepJustificationTool`'s "event-local" assertion is only
    `len(st.Runs) == 2` (G5 challenger m2); the earlier G1 reviewer flagged a
    tautological event-locality assertion (carried at T5). Event-locality is
    nonetheless STRUCTURAL: `AutoresearchRun` has no justification field and
    `logExperimentEffect` does not persist it (Model.lean note 17), so the
    property holds by construction. Disposition: documented; hardening the
    test assertion is a follow-up, out of this docs-only slice. Origin: G1
    reviewer minor 3 (carried) + G5 challenger m2 (T5/T9).
15. **G5 worker-report mislabel (disposition only)** — the G5 worker report
    said "spec_coverage_test.go changes: registered tests wiring", but that
    file is untouched by the slice; the wiring is via `SatisfiesLeanClaim`
    calls in the two autoresearch test files. Report-wording only; no artifact
    change needed. Origin: G5 reviewer minor 3 (T9).
16. **Stale `activeMode` comment (pre-existing; disposition only)** —
    `state.go:30` enumerates `"" | "grill" | "plan" | "goal" | "teamwork"`
    and omits `swarm`/`autoresearch`. PRE-EXISTING (not from the G4 diff);
    not fixed in this docs-only slice. Origin: G4 reviewer minor (T8).

A0 anchor-table quirks and the slice-A7 register remain §10.2; this register
covers only the researcher-clause slice.

## 11. Hub ('Hardened wait'): wait/scoped-wait/claim ↔ Lean ↔ Go ↔ tests

The background-job hub model: `formal/Hub/State.lean` (jobs, waiters, hub
messages) and `formal/Hub/Transition.lean` (guards/effects, `step`,
preservation theorems); bounded BFS explorer in `formal/Hub/Explore.lean`
(`Hub.Explore.run`, invoked by `lake exe explore`). Model semantics are the
as-built Go on current main; the root ownership token `""` and the hub address
`"root"` are kept distinct (State.lean header). Fixtures:
`fixtures/hub-{incident-post-fix,bug-a,bug-b,f5-reporter-blocked}.csexp`;
the pre-fix counterexample (root reporter steals a scoped waiter's entry when
the guard is keyed only on root waiters) is documented in Transition.lean and
was the motivation for F5 (board N10).

| Property (spec ID) | Lean theorem(s) | Go mechanism (anchor) | Go test | Coverage |
|---|---|---|---|---|
| WaitWellDefined (HU-WAIT-WELL-DEFINED, P1) | `Hub.waitWellDefined_preservation`; binder `Hub.waitBeginBinds` (non-empty scope, positive dur, events bound, scope copied F3) | `wait.go` `WaitTool.Execute` P1 gate + `computeWaitScope` (wait.go:401); `jobs.go` `Manager.WaitAndTakeUnreportedScoped` (jobs.go:626) single-lock claim+register | `TestHubSpecWaitScopedBindingPreserved` (wait_spec_test.go, claim-bearing, scanned pkg); behavioral: `TestWaitScopeIncidentSub8WaitsOnSub7Job`; `TestWaitScopeEmptyReturnsImmediately` (wait_scope_micropi_test.go); `TestWaiterScopeCopiedAtRegistration` (scoped_claim_fixes_test.go) | T |
| InterruptCoverage (HU-INTERRUPT-COVERAGE, P2) | `Hub.interruptCoverage_preservation` (UserInput(to a) / AgentMessage(to a) / EndJob(j) with j owned or watched by a ⇒ parked `a` woken or claimable) | `jobs.go` `Manager.WakeAgent` (jobs.go:750); `hub.go` `Manager.SendMessage` audience wakes (hub.go:104); `interactive_transcript.go` `InteractiveMode.wakeUserInput` (:848) | `TestHubSpecInterruptCoverageWakesAudience` (wait_spec_test.go, claim-bearing, scanned pkg); behavioral: `TestScopedWaiterWokenByAudienceEvents`, `TestScopedWakeTargeting` (scoped_wait_test.go); `TestUserSteerWakesParkedWait` (interactive_user_input_wake_test.go); `TestChildTurnReportWakesSubagentParentScopedWait` (wait_report_path_test.go); `TestSubagentHubMailboxAndIdleWakeup` (hub_subagents_test.go) | T |
| NoScopedSteal (HU-NO-SCOPED-STEAL, P3 + F5) | `Hub.noScopedSteal_preservation`; corollary `Hub.noScopedSteal_entry_survives`; per-job F5 block lemma `Hub.reporterBlocked_of_allPendingClaimed` | `jobs.go` `Manager.takeUnreportedIfNoWaiters` + `waiterClaimsLocked` per-job deferral; `JobReporter.report` | `TestHubSpecNoScopedStealReporterBlocked` (wait_spec_test.go, claim-bearing, scanned pkg); behavioral: `TestJobReporterNotBlockedBySubagentWaiter`, `TestJobReporterLeavesSubagentJobToItsWaiter` (jobs_test.go); `TestScopedTakeAudience` (scoped_wait_test.go); `TestClaimAddressedIndependentOfReportGate`, `TestSendMessageDeliverErrorRollsBackAddressed` (scoped_claim_fixes_test.go); `TestWaitAndTakeUnreportedNoJobReporterTheftRace` (jobs_test.go) | T |
| Explorer soundness (HU-SUCC-SOUND) | `Hub.Explore.successors_sound` (explored edges ⊆ `Hub.step`); incident/BugA/BugB trace re-reachability | bounded hub exploration (`formal/Hub/Explore.lean`, `lake exe explore`) | — | **GAP** (P): model-level witness, mirrors TW-SUCC-SOUND/SW-SUCC-SOUND |

F5 encoding note: the root reporter (`Claim ""`) defers per job: it claims only
pending reports that no parked waiter's audience can claim (`reporterCanClaimJobB`),
and its claim guard (`!reporterBlockedB s`) blocks when every pending report is
held back for a parked waiter. Unrelated root reports still wake the idle root
immediately while a subagent is parked on its own jobs, without stealing any
report a parked waiter can claim. Per-instance ladder keying (board N13) is
collapsed into the per-call `dur` parameter, as documented in State.lean.

Scope note (challenger finding 6, board N25): two Go wake/retention paths are
OUTSIDE the modeled surface. (1) `notifyParent` (hub.go:65) — a subagent turn
report waking its parent's audience — is not a modeled event; the model's
`EndJob` covers job completion, and the parent-report wake is covered
behaviorally by `TestChildTurnReportWakesSubagentParentScopedWait` (the
addressed-message path of `SendMessage` IS modeled, as Bug B). (2) prune and
retention (F4: maxEndedJobs/maxHubMessages caps, addressed-entry retention in
`pruneLocked`) — the model has no caps; every explored state is finite by the
bounded BFS instance, and cap-driven eviction is not represented.

Fixtures pin the four behavioral claims through the real Lean model functions
(`lake build Fixtures` + `lake exe spec-oracle --check`): the post-fix incident
(sub8 woken, bg2 terminal), Bug A (UserInput wakes a parked root wait), Bug B
(addressed hub message wakes + claimable entry), and the F5 block (root claim
blocked while a scoped waiter is parked).

---

## Chat Recall (`formal/ChatRecall.lean`, ADR 0001)

Links the Lean 4 specification in [`formal/ChatRecall.lean`](./ChatRecall.lean) to the planned Go extension (`coding/chatrecallext/`, wired in `coding/create_agent_session.go`) and `gpi.json` arithmetic contracts.

| Lean Symbol | Target Go File & Symbol (planned) | Seam / Atomicity Assumption |
|---|---|---|
| `State.activeBranch` | `extension.ReadonlySessionManager.GetBranch()` | Single snapshot slice taken at the start of `chat_search` / `chat_read`; never reads `GetEntries()` or sibling branches |
| `State.firstKeptEntryId` | Latest `CompactionEntry.FirstKeptEntryID` on the `GetBranch()` snapshot | Derived from the same `GetBranch()` snapshot as `activeBranch` |
| `State.edits` / `EditOverlay` | `ContextEditEntry` overlays on the `GetBranch()` snapshot (`coding/chatrecallext/record.go: buildRecallRecord`) | Latest `context_edit` per target ID wins; deletions are fail-closed and never resurrected by later replacements |
| `isRecallableKind` | `coding/chatrecallext/record.go: classifyEntry` | Excludes `thinking` blocks, `chat_search`/`chat_read` own tool calls/results (`selfRecall`), non-displayable custom entries, and metadata entries |
| `buildRecallRecord` | `coding/chatrecallext/record.go: buildRecallRecord` | Pure derivation over the single `GetBranch()` snapshot; tags entries strictly before `firstKeptEntryID` with `IsCompacted = true` |
| `clampSearchLimit` | `coding/chatrecallext/bounds.go: clampSearchLimitU32` (also `gpi.json`) | Pure `uint32` clamp: `0 → 8`, `> 20 → 20` |
| `clampNeighborCount` | `coding/chatrecallext/bounds.go: clampNeighborCountU32` (also `gpi.json`) | Pure `uint32` clamp: `> 5 → 5` |
| `clampReadMaxChars` | `coding/chatrecallext/bounds.go: clampReadMaxCharsU32` (also `gpi.json`) | Pure `uint32` clamp: `0 → 6000`, `< 500 → 500`, `> 16000 → 16000` |
| `allocateReadBudgets` | `coding/chatrecallext/bounds.go: allocateReadBudgetsU32` (also `gpi.json`) | Target entry always gets at least `maxChars / 2` (or full length if `≤ maxChars`), neighbors share only `maxChars - targetAlloc` |
| `searchHits` | `coding/chatrecallext/search.go: searchRecallRecord` | Case-insensitive tokenization; exact-phrase + all-terms (AND) ranked first; partial-term (OR) fallback runs ONLY when zero AND hits exist; snippets capped at `240` runes |
| `readWindow` | `coding/chatrecallext/read.go: readRecallWindow` | Fail-closed error (`not found`) when `id` is absent from the derived `RecallRecord` (off-branch, deleted, or excluded); `before`/`after` count only recallable entries |

### Atomicity Assumptions (Chat Recall)
1. **Single-Snapshot Consistency:** Production `chat_search` and `chat_read` MUST call `sessionManager.GetBranch()` once per tool invocation and compute `firstKeptEntryID`, `context_edit` overlays, and the `RecallRecord` strictly from that single snapshot (never mixing `GetBranch()` with a separate `GetEntry(id)` call that could observe a sibling branch or a concurrent mutation).
2. **Session Isolation:** Each tool invocation resolves `sessionManager` exclusively from the caller's execution context (`ctx`), so main sessions and subagent sessions can never cross-read each other's logs.
3. **Read-Only Purity:** Neither `chat_search` nor `chat_read` mutates `SessionManager`; both are safe in read-only modes (`/plan`, `/review`) and under concurrent tool execution.
4. **Excluded (`tdd-only`) surface:** Snippet centering/ellipsis formatting, exact BM25/phrase tie-breaking weights, and prompt-hint wording are verified via unit tests rather than Lean proofs.

---

## Vibecode Mode (`formal/Vibecode.lean`, ADR-0002)

| Lean Symbol | Production File & Symbol | Seam / Atomicity Assumption |
|---|---|---|
| `Vibecode.Mode` | `coding/workflows/config.go: VibecodeConfig.EffectiveMode` + `coding/workflows/vibecode.go: effectiveVibecodeModeLocked` / `setVibecodeMode` (`off` / `suggest` / `auto`) | Persisted global default in `settings.json` (`vibecode.mode`), overridden in-memory per session by `/vibe` under `c.mu`. |
| `Vibecode.isAutonomousWorkflow` | `coding/workflows/vibecode.go: isAutonomousVibecodeWorkflow` | Closed allowlist (`hydra`, `goal`, `teamwork`, `swarm`, `autoresearch`); hard-excludes `architect`, `grill-me`, `plan`. |
| `Vibecode.Config` | `coding/workflows/config.go: VibecodeConfig` + `internal/codingagent/upi_settings_menu.go` | Read under `c.configLocked()`; edited in `/settings` Tab `8: Vibecode`. Negative cap values fall back to safe defaults (never `0`/unlimited). |
| `Vibecode.allowAskQuestion` | `coding/workflows/vibecode.go: checkVibecodeAskQuestionToolCall` | Invoked in `OnReadOnlyTransparentToolCall`; blocks `ask_question` fail-closed whenever `vibecodeMode == auto`. |
| `Vibecode.dispatchToolActive` | `coding/workflows/state.go: syncActiveWorkflowTools` | Enables `vibecode_dispatch` (`DefaultActive: false`) iff `vibecodeMode != off && !isSubagent`; zero prompt/tool overhead when `off`. |
| `Vibecode.withinCap` | `coding/workflows/vibecode.go: vibecodeWithinCapU32` (`gpi.json` target) | Checked under `c.mu` before dispatch and incremented on accepted dispatch. |
| `Vibecode.tryDispatch` / `step (.dispatch ...)` | `coding/workflows/vibecode.go: executeVibecodeDispatch` | Holds `c.mu` across mode/activeWorkflow/`vibecodeStartingWorkflow`/cap/cooldown checks; releases `c.mu` only during blocking `suggest` UI prompt and model switch, then re-checks state and commits atomically under `c.mu` before starting the workflow. |
| `Vibecode.acquireLease` / `releaseLease` | `coding/workflows/vibecode.go: acquireVibecodeModelLease` / `releaseModelLease` | Records `(savedModel, switchedModel)` only after `sess.SetModel` succeeds; on unavailable model emits warning and leaves lease `nil`. On workflow end/stop/abort, restores `savedModel` iff `sameAIModel` (`ID` and `ProviderMeta.ProviderID`) matches `switchedModel`. On `/vibe off` (or settings-driven `off`) during an active workflow, folds `coordLease` into `workflowLease` so `endWorkflow` restores the original base model. |
| `Vibecode.step .startUserTurn` | `coding/workflows/extension.go: OnBeforeAgentStart` (`onVibecodeUserTurnStart`) | Resets `dispatchesThisTurn = 0` and `declinedThisTurn = false` under `c.mu` only when `activeMode == ""` (idle user turn, not synthetic workflow follow-ups); syncs coordinator lease and active workflow tools on mode changes. |
| `Vibecode.step .endWorkflow` | `coding/workflows/state.go` (`syncActiveWorkflowTools`) / `coding/workflows/vibecode.go` (`releaseVibecodeWorkflowLease`) | Releases `workflowLease` under `c.mu` whenever a Vibecode-dispatched workflow exits. |

### Atomicity Assumptions & Excluded (`tdd-only`) Surface

1. **Suggest-mode UI & concurrent dispatch race guard:** `tryDispatch` is atomic in Lean; in Go, the blocking `ask_question` dialog in `suggest` mode and `acquireVibecodeModelLease` run without holding `c.mu`, so `executeVibecodeDispatch` re-verifies `activeWorkflow == ""`, `!vibecodeStartingWorkflow`, `mode`, and caps under `c.mu` and sets `vibecodeStartingWorkflow = true` atomically before starting the workflow.
2. **Model-switch fallback:** `sess.SetModel` is fallible; the `ModelLease` is stored **only** if `SetModel` succeeds. If it fails, a warning is surfaced and the current session model is kept with `workflowLease = nil`.
3. **Excluded (`tdd-only`) surface:** `/settings` Tab `8: Vibecode` UI rendering, keyboard navigation, choice cycling, `/goal` `[VIBECODE AUTO-DECIDE]` blocker nudge heuristics, and prompt-instruction wording are verified via Go unit tests rather than Lean proofs.
