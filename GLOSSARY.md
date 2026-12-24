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
