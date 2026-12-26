package subagents

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Ledger is the durable delegation record for one root (or, with a shared
// path, for several roots on one host). It is machine truth for dispatch,
// leases, and delivery; MD run notes are the human-readable memory.
// Agents never write it directly — only the capacity gate / manager does.
type Ledger struct {
	db   *sql.DB
	path string
}

const ledgerSchema = `
CREATE TABLE IF NOT EXISTS batches (
	id TEXT PRIMARY KEY,
	submitter TEXT NOT NULL DEFAULT '',
	wave INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	batch_id TEXT NOT NULL REFERENCES batches(id),
	role TEXT NOT NULL DEFAULT '',
	route TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL DEFAULT 'queued',
	queue_pos INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS runs (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	attempt INTEGER NOT NULL DEFAULT 1,
	subagent_id TEXT NOT NULL DEFAULT '',
	session_path TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL DEFAULT 'pending',
	started_at TEXT NOT NULL DEFAULT '',
	ended_at TEXT NOT NULL DEFAULT '',
	last_heartbeat TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS leases (
	id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL REFERENCES runs(id),
	route TEXT NOT NULL DEFAULT '',
	acquired_at TEXT NOT NULL,
	released_at TEXT NOT NULL DEFAULT '',
	release_reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	event_key TEXT NOT NULL UNIQUE,
	run_id TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	payload TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS deliveries (
	id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL REFERENCES runs(id),
	state TEXT NOT NULL DEFAULT 'pending',
	attempts INTEGER NOT NULL DEFAULT 0,
	claim_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tasks_batch ON tasks(batch_id, state);
CREATE INDEX IF NOT EXISTS idx_runs_task ON runs(task_id, state);
CREATE INDEX IF NOT EXISTS idx_events_run ON events(run_id, kind);
`

func OpenLedger(path string) (*Ledger, error) {
	if path == "" {
		return nil, fmt.Errorf("ledger: empty path")
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("ledger: create directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("ledger: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, p := range []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = NORMAL;",
	} {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("ledger: %s: %w", p, err)
		}
	}
	l := &Ledger{db: db, path: path}
	if _, err := db.Exec(ledgerSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ledger: migrate: %w", err)
	}
	return l, nil
}

func (l *Ledger) Close() error {
	if l == nil || l.db == nil {
		return nil
	}
	return l.db.Close()
}

func (l *Ledger) Path() string { return l.path }

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// RecordBatch inserts a batch row (idempotent on id).
func (l *Ledger) RecordBatch(id, submitter string, wave bool) error {
	w := 0
	if wave {
		w = 1
	}
	_, err := l.db.Exec(`INSERT OR IGNORE INTO batches(id, submitter, wave, created_at) VALUES(?, ?, ?, ?)`,
		id, submitter, w, nowRFC3339())
	return err
}

// RecordTask inserts a task row (idempotent on id).
func (l *Ledger) RecordTask(id, batchID, role, route, state string, queuePos int) error {
	now := nowRFC3339()
	_, err := l.db.Exec(`INSERT OR IGNORE INTO tasks(id, batch_id, role, route, state, queue_pos, created_at, updated_at) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		id, batchID, role, route, state, queuePos, now, now)
	return err
}

// SetTaskState transitions a task's state (queued -> running -> completed).
func (l *Ledger) SetTaskState(id, state string) error {
	_, err := l.db.Exec(`UPDATE tasks SET state = ?, updated_at = ? WHERE id = ?`, state, nowRFC3339(), id)
	return err
}

// RecordRun inserts a run row (idempotent on id).
func (l *Ledger) RecordRun(id, taskID string, attempt int, subagentID, sessionPath, state string) error {
	_, err := l.db.Exec(`INSERT OR IGNORE INTO runs(id, task_id, attempt, subagent_id, session_path, state) VALUES(?, ?, ?, ?, ?, ?)`,
		id, taskID, attempt, subagentID, sessionPath, state)
	return err
}

// TryAcquireLease atomically reserves one slot on route in the shared
// ledger: it reaps leases whose run already terminated, then checks the
// route cap, the global cap, and (when leadCap > 0) the lead-subagent
// cap against all roots' held leases, and inserts batch/task/run/lease
// rows only if room remains. Returns (false, nil) when full; the caller
// queues instead of falling back. This is the shared authority for
// multi-main hosts: two roots can never both take the last slot.
func (l *Ledger) TryAcquireLease(leaseID, runID, taskID, batchID, role, route string, cap, globalMax, leadCap int) (bool, error) {
	tx, err := l.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := nowRFC3339()
	// Reap leases left behind by a crash between turn end and release:
	// a lease on a terminal run can never be legitimately held again.
	if _, err := tx.Exec(`UPDATE leases SET released_at = ?, release_reason = 'run_terminal'
		WHERE released_at = '' AND run_id IN (SELECT id FROM runs WHERE state IN ('completed','failed','cancelled','unknown'))`, now); err != nil {
		return false, err
	}
	var routeActive, totalActive int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM leases WHERE released_at = '' AND route = ?`, route).Scan(&routeActive); err != nil {
		return false, err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM leases WHERE released_at = ''`).Scan(&totalActive); err != nil {
		return false, err
	}
	if routeActive >= cap {
		return false, nil
	}
	if leadCap > 0 && routeActive >= leadCap {
		return false, nil
	}
	if globalMax > 0 && totalActive >= globalMax {
		return false, nil
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO batches(id, submitter, wave, created_at) VALUES(?, '', 0, ?)`, batchID, now); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO tasks(id, batch_id, role, route, state, queue_pos, created_at, updated_at) VALUES(?, ?, ?, ?, 'pending', 0, ?, ?)`, taskID, batchID, role, route, now, now); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO runs(id, task_id, attempt, subagent_id, session_path, state) VALUES(?, ?, 1, '', '', 'pending')`, runID, taskID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO leases(id, run_id, route, acquired_at) VALUES(?, ?, ?, ?)`, leaseID, runID, route, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ActiveLeases counts held (unreleased) leases on one route across all roots.
func (l *Ledger) ActiveLeases(route string) (int, error) {
	var n int
	err := l.db.QueryRow(`SELECT COUNT(*) FROM leases WHERE released_at = '' AND route = ?`, route).Scan(&n)
	return n, err
}

// ActiveLeasesAll returns held-lease counts per route across all roots.
func (l *Ledger) ActiveLeasesAll() (map[string]int, error) {
	rows, err := l.db.Query(`SELECT route, COUNT(*) FROM leases WHERE released_at = '' GROUP BY route`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var route string
		var n int
		if err := rows.Scan(&route, &n); err != nil {
			return nil, err
		}
		out[route] = n
	}
	return out, rows.Err()
}

// LinkRun records the launched instance and transcript path on a
// pre-registered (shared-acquire) run row.
func (l *Ledger) LinkRun(runID, subagentID, sessionPath string) error {
	_, err := l.db.Exec(`UPDATE runs SET subagent_id = ?, session_path = ? WHERE id = ?`, subagentID, sessionPath, runID)
	return err
}

// RecordLease inserts a held lease row (idempotent on id).
func (l *Ledger) RecordLease(id, runID, route string) error {
	_, err := l.db.Exec(`INSERT OR IGNORE INTO leases(id, run_id, route, acquired_at) VALUES(?, ?, ?, ?)`,
		id, runID, route, nowRFC3339())
	return err
}

// ReleaseLease marks a lease released, conditional on it not already being
// released. Returns false when the lease is unknown or already released.
func (l *Ledger) ReleaseLease(id, reason string) (bool, error) {
	res, err := l.db.Exec(`UPDATE leases SET released_at = ?, release_reason = ? WHERE id = ? AND released_at = ''`,
		nowRFC3339(), reason, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1, err
}

// RecordEvent appends an event, idempotent on event_key. Heartbeats repeat,
// so callers must include a unique sequence or UUID in the key.
func (l *Ledger) RecordEvent(eventKey, runID, kind, payload string) error {
	_, err := l.db.Exec(`INSERT OR IGNORE INTO events(event_key, run_id, kind, payload, created_at) VALUES(?, ?, ?, ?, ?)`,
		eventKey, runID, kind, payload, nowRFC3339())
	return err
}

// MarkRunState transitions a run's state (e.g. pending -> running -> completed).
func (l *Ledger) MarkRunState(runID, state string) error {
	now := nowRFC3339()
	_, err := l.db.Exec(`UPDATE runs SET state = ?, ended_at = CASE WHEN ? IN ('completed','failed','cancelled','unknown') THEN ? ELSE ended_at END WHERE id = ?`,
		state, state, now, runID)
	return err
}

// RecordDelivery inserts a pending delivery row (idempotent on id).
func (l *Ledger) RecordDelivery(id, runID string) error {
	now := nowRFC3339()
	_, err := l.db.Exec(`INSERT OR IGNORE INTO deliveries(id, run_id, state, created_at, updated_at) VALUES(?, ?, 'pending', ?, ?)`,
		id, runID, now, now)
	return err
}

// MarkDelivery advances a delivery's state (pending -> claimed -> delivered).
func (l *Ledger) MarkDelivery(id, state string) error {
	_, err := l.db.Exec(`UPDATE deliveries SET state = ?, updated_at = ? WHERE id = ?`, state, nowRFC3339(), id)
	return err
}

// QueuedTasks returns tasks still in state 'queued', in insertion order.
func (l *Ledger) QueuedTasks() ([]string, error) {
	rows, err := l.db.Query(`SELECT id FROM tasks WHERE state = 'queued' ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// RecoverOnOpen marks stale 'running' runs as 'unknown' (no live instance
// can own them after a restart) and returns queued task IDs plus the run
// IDs newly marked unknown. It never resurrects a run.
func (l *Ledger) RecoverOnOpen(ctx context.Context) (queued []string, unknown []string, err error) {
	if _, err := l.db.ExecContext(ctx, `UPDATE runs SET state = 'unknown', ended_at = ? WHERE state = 'running'`, nowRFC3339()); err != nil {
		return nil, nil, err
	}
	rows, err := l.db.QueryContext(ctx, `SELECT id FROM runs WHERE state = 'unknown' ORDER BY rowid`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, nil, err
		}
		unknown = append(unknown, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	queued, err = l.QueuedTasks()
	return queued, unknown, err
}