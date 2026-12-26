package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	// Pure-Go SQLite driver (CGO_ENABLED=0 compatible, already pinned in go.mod).
	_ "modernc.org/sqlite"
)

const currentSchemaVersion = 2

const schemaV1SQL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	applied_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS evidence (
	id               TEXT PRIMARY KEY,
	scope_key        TEXT NOT NULL,
	source_kind      TEXT NOT NULL,
	body             TEXT NOT NULL,
	session_id       TEXT NOT NULL DEFAULT '',
	entry_id         TEXT NOT NULL DEFAULT '',
	file_paths_json  TEXT NOT NULL DEFAULT '[]',
	file_hashes_json TEXT NOT NULL DEFAULT '{}',
	created_at       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_evidence_scope ON evidence(scope_key);

CREATE TABLE IF NOT EXISTS memories (
	id                   TEXT PRIMARY KEY,
	scope_key            TEXT NOT NULL,
	kind                 TEXT NOT NULL,
	subject              TEXT NOT NULL,
	predicate            TEXT NOT NULL,
	value                TEXT NOT NULL,
	canonical_key        TEXT NOT NULL,
	status               TEXT NOT NULL,
	valid_from           TEXT NOT NULL,
	valid_to             TEXT,
	recorded_at          TEXT NOT NULL,
	expired_at           TEXT,
	created_by           TEXT NOT NULL,
	approved_by          TEXT NOT NULL DEFAULT '',
	approved_at          TEXT,
	last_reviewed_at     TEXT,
	review_interval_days INTEGER NOT NULL DEFAULT 30,
	supersedes_id        TEXT NOT NULL DEFAULT '',
	stale_reason         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_memories_scope_status ON memories(scope_key, status);
CREATE INDEX IF NOT EXISTS idx_memories_scope_key ON memories(scope_key, canonical_key);

CREATE TABLE IF NOT EXISTS memory_evidence (
	memory_id   TEXT NOT NULL,
	evidence_id TEXT NOT NULL,
	linked_at   TEXT NOT NULL,
	PRIMARY KEY (memory_id, evidence_id),
	FOREIGN KEY (memory_id) REFERENCES memories(id) ON DELETE CASCADE,
	FOREIGN KEY (evidence_id) REFERENCES evidence(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_memory_evidence_ev ON memory_evidence(evidence_id);

CREATE TABLE IF NOT EXISTS rejected_values (
	id               TEXT PRIMARY KEY,
	scope_key        TEXT NOT NULL,
	canonical_key    TEXT NOT NULL,
	normalized_value TEXT NOT NULL,
	reason           TEXT NOT NULL DEFAULT '',
	rejected_by      TEXT NOT NULL,
	rejected_at      TEXT NOT NULL,
	expires_at       TEXT
);
CREATE INDEX IF NOT EXISTS idx_rejected_lookup ON rejected_values(scope_key, canonical_key, normalized_value);

CREATE TABLE IF NOT EXISTS mutation_audit (
	seq         INTEGER PRIMARY KEY AUTOINCREMENT,
	ts          TEXT NOT NULL,
	actor       TEXT NOT NULL,
	action      TEXT NOT NULL,
	scope_key   TEXT NOT NULL,
	target_id   TEXT NOT NULL,
	before_json TEXT NOT NULL DEFAULT '',
	after_json  TEXT NOT NULL DEFAULT '',
	reason      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_audit_scope ON mutation_audit(scope_key, seq);

CREATE TRIGGER IF NOT EXISTS trg_mutation_audit_no_update
BEFORE UPDATE ON mutation_audit
BEGIN
	SELECT RAISE(ABORT, 'mutation_audit is append-only');
END;

CREATE TRIGGER IF NOT EXISTS trg_mutation_audit_no_delete
BEFORE DELETE ON mutation_audit
BEGIN
	SELECT RAISE(ABORT, 'mutation_audit is append-only');
END;

CREATE TABLE IF NOT EXISTS retrieval_events (
	id                 TEXT PRIMARY KEY,
	ts                 TEXT NOT NULL,
	scope_key          TEXT NOT NULL,
	query              TEXT NOT NULL,
	candidate_ids_json TEXT NOT NULL,
	injected_ids_json  TEXT NOT NULL,
	dropped_count      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_retrieval_scope ON retrieval_events(scope_key, ts);

CREATE TABLE IF NOT EXISTS export_copies (
	id          TEXT PRIMARY KEY,
	scope_key   TEXT NOT NULL,
	target_path TEXT NOT NULL,
	exported_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_export_scope ON export_copies(scope_key);

CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
	memory_id UNINDEXED,
	scope_key UNINDEXED,
	kind UNINDEXED,
	subject,
	predicate,
	value,
	evidence_body,
	tokenize='unicode61'
);
`

// Store owns the SQLite connection for persistent project memories.
// All reads and writes go through a ScopedHandle so scope cannot be omitted.
type Store struct {
	db   *sql.DB
	path string
	now  func() time.Time
}

// ScopedHandle binds a single project or system scope key to a Store.
type ScopedHandle struct {
	store    *Store
	scopeKey string
}

// Open opens or initializes the SQLite memory database at dbPath.
func Open(dbPath string) (*Store, error) {
	if dbPath == "" {
		return nil, fmt.Errorf("%w: empty db path", ErrInvalidInput)
	}
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, fmt.Errorf("memory: create db directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("memory: open sqlite: %w", err)
	}
	// Single connection serializes writers cleanly inside the process and keeps :memory: consistent.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = NORMAL;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("memory: %s: %w", p, err)
		}
	}

	s := &Store{
		db:   db,
		path: dbPath,
		now:  func() time.Time { return time.Now().UTC() },
	}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Path returns the filesystem path of the SQLite database.
func (s *Store) Path() string { return s.path }

// Scope returns a ScopedHandle bound to scopeKey.
func (s *Store) Scope(scopeKey string) (*ScopedHandle, error) {
	if scopeKey == "" {
		return nil, fmt.Errorf("%w: empty scope key", ErrInvalidInput)
	}
	return &ScopedHandle{store: s, scopeKey: scopeKey}, nil
}

// ForCWD derives the canonical project scope key for cwd (unifying git worktrees and
// clones sharing the same origin remote), transparently migrates any legacy path-hashed
// rows for this checkout into the canonical scope, and returns a ScopedHandle for it.
func (s *Store) ForCWD(cwd string) (*ScopedHandle, error) {
	if cwd == "" {
		return nil, fmt.Errorf("%w: empty cwd", ErrInvalidInput)
	}
	id := resolveProjectIdentity(cwd)
	for _, legacy := range id.legacyScopes {
		if err := s.migrateLegacyScope(legacy, id.canonicalScope); err != nil {
			return nil, err
		}
	}
	return s.Scope(id.canonicalScope)
}

// migrateLegacyScope atomically moves rows from a legacy path-hashed scope key to
// canonicalScope using BEGIN IMMEDIATE while preserving mutation_audit's append-only
// invariant and reconciling any duplicate active/verified canonical_key collisions.
func (s *Store) migrateLegacyScope(legacyScope, canonicalScope string) error {
	if legacyScope == "" || canonicalScope == "" || legacyScope == canonicalScope {
		return nil
	}
	ctx := context.Background()
	conn, err := s.beginImmediate(ctx)
	if err != nil {
		return fmt.Errorf("memory: begin legacy scope migration: %w", err)
	}

	var hasLegacy int
	err = conn.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM memories WHERE scope_key = ?
			UNION ALL SELECT 1 FROM evidence WHERE scope_key = ?
			UNION ALL SELECT 1 FROM rejected_values WHERE scope_key = ?
			UNION ALL SELECT 1 FROM retrieval_events WHERE scope_key = ?
			UNION ALL SELECT 1 FROM export_copies WHERE scope_key = ?
			UNION ALL SELECT 1 FROM memories_fts WHERE scope_key = ?
		)`, legacyScope, legacyScope, legacyScope, legacyScope, legacyScope, legacyScope).Scan(&hasLegacy)
	if err != nil {
		rollbackConn(conn)
		return fmt.Errorf("memory: check legacy scope: %w", err)
	}
	if hasLegacy == 0 {
		return commitConn(ctx, conn)
	}

	nowStr := formatTime(s.now())
	// Reconcile verified duplicates before moving: if canonicalScope already has a verified
	// memory for the same canonical_key, mark the migrating legacy row superseded so the
	// unified scope never holds duplicate active verified memories.
	if _, err := conn.ExecContext(ctx, `
		UPDATE memories
		SET status = ?, valid_to = COALESCE(valid_to, ?), expired_at = COALESCE(expired_at, ?)
		WHERE scope_key = ?
		  AND status = ?
		  AND EXISTS (
			SELECT 1 FROM memories existing
			WHERE existing.scope_key = ?
			  AND existing.canonical_key = memories.canonical_key
			  AND existing.status = ?
		  )`,
		string(StatusSuperseded), nowStr, nowStr,
		legacyScope, string(StatusVerified),
		canonicalScope, string(StatusVerified),
	); err != nil {
		rollbackConn(conn)
		return fmt.Errorf("memory: reconcile legacy scope collisions: %w", err)
	}

	for _, stmt := range []string{
		`UPDATE evidence SET scope_key = ? WHERE scope_key = ?`,
		`UPDATE memories SET scope_key = ? WHERE scope_key = ?`,
		`UPDATE rejected_values SET scope_key = ? WHERE scope_key = ?`,
		`UPDATE retrieval_events SET scope_key = ? WHERE scope_key = ?`,
		`UPDATE export_copies SET scope_key = ? WHERE scope_key = ?`,
		`UPDATE memories_fts SET scope_key = ? WHERE scope_key = ?`,
	} {
		if _, err := conn.ExecContext(ctx, stmt, canonicalScope, legacyScope); err != nil {
			rollbackConn(conn)
			return fmt.Errorf("memory: migrate legacy scope (%s): %w", stmt, err)
		}
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT INTO mutation_audit(ts, actor, action, scope_key, target_id, before_json, after_json, reason)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		nowStr,
		string(ActorSystem),
		"scope_migrate",
		canonicalScope,
		legacyScope,
		fmt.Sprintf(`{"scope_key":%q}`, legacyScope),
		fmt.Sprintf(`{"scope_key":%q}`, canonicalScope),
		"unified git worktree/origin project scope",
	); err != nil {
		rollbackConn(conn)
		return fmt.Errorf("memory: record scope migration audit: %w", err)
	}
	if err := commitConn(ctx, conn); err != nil {
		return fmt.Errorf("memory: commit legacy scope migration: %w", err)
	}
	return nil
}

// System returns a ScopedHandle bound to ScopeSystem (system-wide persistent facts).
func (s *Store) System() *ScopedHandle {
	return &ScopedHandle{store: s, scopeKey: ScopeSystem}
}

// ScopeKey returns the immutable scope key bound to this handle.
func (h *ScopedHandle) ScopeKey() string { return h.scopeKey }

func (s *Store) migrate() error {
	if _, err := s.db.Exec(schemaV1SQL); err != nil {
		return fmt.Errorf("memory: apply schema: %w", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("memory: begin migration: %w", err)
	}
	rollback := func() { _ = tx.Rollback() }
	var maxVer int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&maxVer); err != nil && !errors.Is(err, sql.ErrNoRows) {
		rollback()
		return fmt.Errorf("memory: read schema version: %w", err)
	}
	if maxVer == 1 {
		// Upgrade existing v1 databases by adding periodic review tracking columns.
		for _, stmt := range []string{
			`ALTER TABLE memories ADD COLUMN last_reviewed_at TEXT`,
			`ALTER TABLE memories ADD COLUMN review_interval_days INTEGER NOT NULL DEFAULT 30`,
			`UPDATE memories SET last_reviewed_at = COALESCE(approved_at, recorded_at) WHERE status = 'verified' AND last_reviewed_at IS NULL`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				rollback()
				return fmt.Errorf("memory: migrate v1->v2: %w", err)
			}
		}
	}
	if maxVer < currentSchemaVersion {
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO schema_migrations(version, applied_at) VALUES (?, ?)`,
			currentSchemaVersion,
			formatTime(s.now()),
		); err != nil {
			rollback()
			return fmt.Errorf("memory: record schema version: %w", err)
		}
	}
	return tx.Commit()
}

// beginImmediate starts a write transaction using BEGIN IMMEDIATE so concurrent writers
// serialize upfront instead of failing mid-transaction with SQLITE_BUSY.
func (s *Store) beginImmediate(ctx context.Context) (*sql.Conn, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func rollbackConn(conn *sql.Conn) {
	_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
	_ = conn.Close()
}

func commitConn(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		_ = conn.Close()
		return err
	}
	return conn.Close()
}

// fixedTimeLayout preserves lexicographical ordering in SQLite TEXT comparisons
// (unlike RFC3339Nano, which strips trailing zeros and makes ".5Z" sort before "Z").
const fixedTimeLayout = "2006-01-02T15:04:05.000000000Z"

func formatTime(t time.Time) string {
	return t.UTC().Format(fixedTimeLayout)
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func parseNullableTime(ns sql.NullString) *time.Time {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	t := parseTime(ns.String)
	return &t
}
