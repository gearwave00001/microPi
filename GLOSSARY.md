# µPi Domain Glossary

Shared ubiquitous language across Go code, ADRs, and Lean 4 specifications (`formal/`).

## Session & Chat Recall

- **Session Log**: The append-only JSONL tree persisted on disk for one conversation (`~/.micropi/agent/sessions/<cwd>/<timestamp>_<id>.jsonl`) and mirrored in memory by `SessionManager`. Compaction never deletes entries from the Session Log.
- **Active Branch**: The linear sequence of `SessionEntry` records from the session root to the current leaf (`ReadonlySessionManager.GetBranch()`). Sibling/abandoned branches are outside the Active Branch.
- **Compaction Boundary (`firstKeptEntryID`)**: The first entry ID on the Active Branch that remains in the live model context after the most recent `CompactionEntry`. Entries strictly preceding it on the Active Branch are **Compacted** (`isCompacted = true`); entries at or after it are **In-Context**.
- **Context Edit (`context_edit`)**: A session entry that either **deletes** (tombstones) or **replaces** the effective text of an earlier target entry. Deletions are irreversible for recall (non-resurrection).
- **Recallable Entry**: An entry on the Active Branch that is eligible for `chat_search` and `chat_read`:
  - Role/kind is one of `user`, `assistant` (visible text + compact tool-call signature, never `thinking` blocks), `toolResult`, `bash_execution`, or displayable `custom_message`.
  - Not a self-recall entry (tool call or tool result belonging to `chat_search` or `chat_read`).
  - Not deleted by a `context_edit` entry on the Active Branch.
- **Recall Record**: The ordered list of all **Recallable Entries** along the Active Branch, with any `context_edit` replacements already applied and each entry tagged with its `isCompacted` status.
- **Chat Search (`chat_search`)**: Read-only search over the current session's **Recall Record**. Uses case-insensitive token matching with exact-phrase + all-terms (AND) priority, falling back to partial-term (OR) matching only when zero AND hits exist. Capped at `limit` ∈ `[1, 20]` (default `8`), with snippets capped at `240` runes.
- **Chat Read (`chat_read`)**: Read-only retrieval of one target entry by `id` from the **Recall Record** plus up to `before` ∈ `[0, 5]` (default `1`) preceding and `after` ∈ `[0, 5]` (default `1`) following **Recallable Entries**. Enforces a total character budget `max_chars` ∈ `[500, 16000]` (default `6000`) with **target-priority allocation** so large neighbor tool outputs cannot starve the target entry.
- **Session Scope**: Strict isolation guaranteeing `chat_search` and `chat_read` read only from the caller's own `ReadonlySessionManager` (main session or subagent's own session), never across sessions or parent/child boundaries.

## Vibecode Mode

- **Vibecode Mode (`VibecodeMode`)**: Session-scoped autonomous orchestration mode with three states: `off` (default, tool inactive), `suggest` (agent proposes a workflow via `ask_question` confirmation dialog), and `auto` (agent dispatches allowed workflows automatically and `ask_question` is blocked fail-closed). Global default is persisted under `vibecode.mode` in `settings.json`; `/vibe [off|suggest|auto|status]` overrides the active session in memory without mutating `settings.json`.
- **Autonomous Workflow (`VibecodeWorkflow`)**: The closed set of hands-off workflows eligible for Vibecode dispatch: `hydra`, `goal`, `teamwork`, `swarm`, and `autoresearch` (opt-in, default disabled). Interactive workflows requiring user input (`architect`, `grill-me`, `plan`) are excluded by invariant.
- **Vibecode Dispatch (`vibecode_dispatch`)**: The workflow-orchestration tool exposed only when `VibecodeMode != off` and outside subagents. Blocked while any workflow is already active (`activeMode != ""`), after a turn decline in `suggest` mode (`declinedThisTurn`), or once `maxDispatchesPerTurn` / `maxDispatchesPerSession` is reached.
- **Turn Cooldown (`declinedThisTurn`)**: Per-user-turn latch set when the user declines or cancels a `suggest`-mode proposal (or when no interactive UI is available). Prevents repeated proposals within the same user turn; cleared on the next user turn.
- **Temporary Model Lease (`ModelLease`)**: Records `(savedModel, switchedModel)` when Vibecode temporarily switches the session model to `vibecode.models.<workflow>` (or `vibecode.models.coordinator`). On workflow completion, stop, or abort, the session restores `savedModel` **iff** `currentModel == switchedModel`; if the user manually switched models in the meantime, the user's choice is preserved and the lease is cleared. If the configured target model is unavailable, Vibecode warns and falls back to the current session model without creating a lease.
