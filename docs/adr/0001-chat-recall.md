# ADR 0001: Lossless Compaction via On-Demand Chat Recall (`chat_search` + `chat_read`)

- **Status:** Accepted
- **Date:** 2026-12-23
- **Formal Spec:** [`formal/ChatRecall.lean`](../../formal/ChatRecall.lean)
- **Correspondence Map:** [`formal/Correspondence.md`](../../formal/Correspondence.md)

## Context

In long µPi sessions (especially `/goal`, `/teamwork`, and iterative debugging), auto-compaction trims older turns into a summary so the model stays within its context window. Summaries inevitably lose exact values (constants, flags, error strings, layout numbers, prior decisions).

Because µPi already persists every session losslessly as an append-only JSONL tree exposed via `extension.ReadonlySessionManager`, the full uncompacted history is already available locally with zero external infrastructure (no vector DB, no embeddings).

## Decision

1. **Two always-registered read-only tools (`chat_search`, `chat_read`):**
   - Mirrors the familiar `grep` → `read` workflow.
   - Always registered from turn 1 so the tool schema stays KV-cache-stable across compaction boundaries.
   - Concise prompt distinction from codebase tools (`grep`/`read`), with an explicit post-compaction hint.
2. **Active-Branch-only, fail-closed scoping:**
   - Both tools operate strictly on the caller's own `ReadonlySessionManager.GetBranch()` (Root → CurrentLeaf).
   - `chat_read(id)` returns `not found` for any `id` not on the Active Branch (including discarded sibling branches and other sessions).
   - Both compacted and in-context turns on the Active Branch are searchable; entries strictly preceding the latest compaction's `firstKeptEntryID` are badged `[compacted]`.
3. **Strict content hygiene & redaction invariants:**
   - Searchable/readable: `user`, `assistant` (visible text + compact tool-call signatures), `toolResult`, `bash_execution`, and displayable `custom_message`. Optional `role` filter (`all | user | assistant | tool`).
   - Excluded: `thinking` blocks (noisy internal reasoning) and `chat_search`/`chat_read` own tool calls/results (prevents recursive snippet-of-snippet pollution).
   - `context_edit` entries are strictly honored: deleted entries are never searchable or readable (non-resurrection); replaced entries return only the replacement content.
4. **Bounded search & target-priority read budgets:**
   - `chat_search(query, role?, limit?)`: case-insensitive token matching; exact-phrase + all-terms (AND) matches rank first; partial-term (OR) fallback triggers only when zero AND matches exist. `limit` default `8`, hard cap `20`; snippets max `240` runes.
   - `chat_read(id, before?, after?, max_chars?)`: `before`/`after` default `1`, hard cap `5` each, counting only **Recallable Entries** (skipping deleted/invisible entries). Total budget default `6000`, hard cap `16000` chars; the target entry receives priority budget so oversized neighbor tool outputs cannot starve it.
5. **Read-only & subagent safety:**
   - Both tools are pure read-only and allowed in read-only modes (`/plan`, `/review`) as well as in subagent sessions, where each subagent is strictly scoped to its own `ReadonlySessionManager`.

## Consequences

- **Positive:**
  - Zero KV-cache penalty from dynamic tool-list changes.
  - Zero external dependencies; millisecond in-memory search over the Active Branch.
  - Guaranteed non-resurrection of redacted/deleted entries and guaranteed bounded token cost per recall.
- **Trade-offs:**
  - Models must spend 1–2 tool calls (`chat_search` → `chat_read`) when recalling pre-compaction details instead of having everything in prompt context.
  - Discarded sibling branches are intentionally unreachable via `chat_read` to prevent branch confusion.
