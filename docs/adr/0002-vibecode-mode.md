# ADR-0002: Vibecode Mode (Autonomous Workflow Orchestration)

- **Status:** Accepted
- **Date:** 2026-12-25
- **Formal Spec:** `formal/Vibecode.lean` (compiled, 0 `sorry`, 0 `native_decide`)

## Context

µPi provides specialized autonomous workflows (`/hydra`, `/goal`, `/teamwork`, `/swarm`, `/autoresearch`), but users must manually decide when to invoke each workflow and manually switch models when a workflow benefits from a different model (e.g. a fast research model for `/hydra`, a strong coding model for `/goal`, a parallel worker model for `/swarm`).

Users want an optional **Vibecode Mode** where the agent can either **propose** (`suggest`) or **automatically trigger** (`auto`) autonomous workflows with per-workflow allowlists, per-workflow model routing, and bounded chaining until the user's goal is completely done.

## Decision

1. **Tri-state mode (`off | suggest | auto`) with session-local `/vibe` override:**
   - Global default lives in `settings.json` under `vibecode.mode` (default `"off"`), edited via a dedicated **8th tab (`Vibecode`)** in `/settings`.
   - `/vibe [off|suggest|auto|status]` overrides the current session in memory without touching `settings.json`.
   - `vibecode_dispatch(workflow, reason, task)` is only activated when `mode != off` and outside subagents, imposing zero prompt/tool overhead when disabled.

2. **Strict hands-off workflow allowlist:**
   - Only non-interactive workflows (`hydra`, `goal`, `teamwork`, `swarm`, `autoresearch`) are eligible.
   - Interactive workflows (`architect`, `grill-me`, `plan`) are **hard-excluded by invariant**.
   - Each of the 5 eligible workflows has an individual toggle (`vibecode.allow.<wf>`): `hydra`, `goal`, `teamwork`, `swarm` default `true`; `autoresearch` defaults `false` (opt-in).

3. **Full autonomy in `auto` mode; fail-closed confirmation in `suggest` mode:**
   - In `auto` mode, `ask_question` is **blocked fail-closed** so the agent never stalls waiting for user input.
   - In `suggest` mode, `vibecode_dispatch` presents an `ask_question` confirmation dialog (*Run now* / *Run & switch to auto* / *Decline*). Headless runs (no UI) fail closed. Decline/cancel latches `declinedThisTurn = true` to prevent nagging within the same user turn.

4. **No nesting, bounded sequential chaining:**
   - `vibecode_dispatch` is blocked whenever any workflow is currently active (`activeMode != ""`) or inside a subagent.
   - Sequential chaining (e.g. `hydra` completes -> `swarm` or `teamwork` or `goal`) is permitted within configurable caps: `vibecode.maxDispatchesPerTurn` (default `2`, `0` = unlimited) and `vibecode.maxDispatchesPerSession` (default `10`, `0` = unlimited).

5. **Per-workflow & coordinator model routing with safe lease restoration:**
   - Tab `8: Vibecode` provides optional model overrides (`""` = inherit current session model) for `coordinator`, `hydra`, `goal`, `teamwork`, `swarm`, and `autoresearch`.
   - Switching to a workflow model creates a `ModelLease{savedModel, switchedModel}`. On workflow end/stop/abort, `savedModel` is restored **iff** the user did not manually switch models (`currentModel == switchedModel`).
   - If the configured model cannot be resolved or switched, Vibecode emits a warning and falls back to the current session model without creating a lease.

## Consequences

- **Positive:** Hands-off end-to-end execution with per-workflow model optimization, zero overhead when `off`, and formally verified safety against recursion, runaway loops, interactive stalls, and clobbered user model choices.
- **Trade-offs:** `auto` mode intentionally blocks `ask_question`, meaning ambiguous prompts rely on the agent's documented defaults rather than interactive clarification (users who want interactive clarification should use `suggest` or `/architect`).
