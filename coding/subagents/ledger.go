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

func parseRFC3339(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
}

const (
	// leaseHeartbeatInterval is how often a live gated turn refreshes
	// runs.last_heartbeat. leaseStaleAfter must stay well above it: a
	// lease whose heartbeat (or, when never stamped, its acquired_at)
	// is older than this belongs to a dead owner and is reaped.
	leaseHeartbeatInterval = 20 * time.Second
	leaseStaleAfter        = 90 * time.Second
)

var terminalRunStates = map[string]bool{
	"completed": true, "failed": true, "cancelled": true, "unknown": true,
}

// reapStaleTx releases held leases that can never legitimately be held
// again: leases on terminal runs, and leases on pending/running runs
// whose owner stopped heartbeating (process crash between acquire and
// turn end). Stale runs are marked 'unknown' so the reap is visible in
// the ledger instead of silently vanishing. Timestamps are parsed in
// Go: RFC3339Nano strings do not order lexicographically.
// execQuerier is satisfied by both *sql.Tx and *sql.Conn, so reapStaleTx
// can run inside either a deferred or an immediate transaction.
type execQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// beginImmediate opens a dedicated connection and starts a BEGIN
// IMMEDIATE transaction, taking the write lock up front. A deferred
// BEGIN takes no lock until the first write, so two roots could both
// read "room remains" and then both insert, overshooting the cap.
func (l *Ledger) beginImmediate(ctx context.Context) (*sql.Conn, error) {
	conn, err := l.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func reapStaleTx(q execQuerier, ctx context.Context, now time.Time, cutoff time.Time) (int, error) {
	rows, err := q.QueryContext(ctx, `SELECT l.id, l.run_id, l.acquired_at, r.state, r.last_heartbeat
		FROM leases l JOIN runs r ON r.id = l.run_id WHERE l.released_at = ''`)
	if err != nil {
		return 0, err
	}
	type held struct{ id, runID, acquiredAt, state, heartbeat string }
	var heldLeases []held
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.id, &h.runID, &h.acquiredAt, &h.state, &h.heartbeat); err != nil {
			rows.Close()
			return 0, err
		}
		heldLeases = append(heldLeases, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	reaped := 0
	for _, h := range heldLeases {
		reason := ""
		switch {
		case terminalRunStates[h.state]:
			reason = "run_terminal"
		case h.state == "pending" || h.state == "running":
			if hb, ok := parseRFC3339(h.heartbeat); ok && hb.Before(cutoff) {
				reason = "stale_heartbeat"
			} else if !ok || h.heartbeat == "" {
				if acq, ok := parseRFC3339(h.acquiredAt); ok && acq.Before(cutoff) {
					reason = "stale_heartbeat"
				}
			}
		}
		if reason == "" {
			continue
		}
		if reason == "stale_heartbeat" {
			if _, err := q.ExecContext(ctx, `UPDATE runs SET state = 'unknown', ended_at = ? WHERE id = ? AND state IN ('pending','running')`, nowStr, h.runID); err != nil {
				return reaped, err
			}
		}
		if _, err := q.ExecContext(ctx, `UPDATE leases SET released_at = ?, release_reason = ? WHERE id = ? AND released_at = ''`, nowStr, reason, h.id); err != nil {
			return reaped, err
		}
		reaped++
	}
	return reaped, nil
}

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
	ctx := context.Background()
	conn, err := l.beginImmediate(ctx)
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
		_ = conn.Close()
	}()
	nowTime := time.Now().UTC()
	now := nowTime.Format(time.RFC3339Nano)
	// Reap leases left behind by a crash: terminal runs, and runs whose
	// owner stopped heartbeating. Without this, a crashed session holds
	// its hard-capped route slot forever.
	if _, err := reapStaleTx(conn, ctx, nowTime, nowTime.Add(-leaseStaleAfter)); err != nil {
		return false, err
	}
	var routeActive, totalActive int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM leases WHERE released_at = '' AND route = ?`, route).Scan(&routeActive); err != nil {
		return false, err
	}
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM leases WHERE released_at = ''`).Scan(&totalActive); err != nil {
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
	if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO batches(id, submitter, wave, created_at) VALUES(?, '', 0, ?)`, batchID, now); err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO tasks(id, batch_id, role, route, state, queue_pos, created_at, updated_at) VALUES(?, ?, ?, ?, 'pending', 0, ?, ?)`, taskID, batchID, role, route, now, now); err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO runs(id, task_id, attempt, subagent_id, session_path, state) VALUES(?, ?, 1, '', '', 'pending')`, runID, taskID); err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO leases(id, run_id, route, acquired_at) VALUES(?, ?, ?, ?)`, leaseID, runID, route, now); err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return false, err
	}
	committed = true
	return true, nil
}

// ReapStale releases leases whose run terminated or whose owner stopped
// heartbeating, and returns how many were reaped. Safe to call on any
// read path: counts after a reap are the true occupancy.
func (l *Ledger) ReapStale() (int, error) {
	ctx := context.Background()
	conn, err := l.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
		_ = conn.Close()
	}()
	now := time.Now().UTC()
	n, err := reapStaleTx(conn, ctx, now, now.Add(-leaseStaleAfter))
	if err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, err
	}
	committed = true
	return n, nil
}

// ActiveLeases counts held (unreleased) leases on one route across all roots.
func (l *Ledger) ActiveLeases(route string) (int, error) {
	_, _ = l.ReapStale() // best-effort: hosts must not render dead leases as load
	var n int
	err := l.db.QueryRow(`SELECT COUNT(*) FROM leases WHERE released_at = '' AND route = ?`, route).Scan(&n)
	return n, err
}

// ActiveLeasesAll returns held-lease counts per route across all roots.
func (l *Ledger) ActiveLeasesAll() (map[string]int, error) {
	_, _ = l.ReapStale()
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

// HeartbeatRun refreshes a live run's liveness stamp. Terminal runs are
// never re-stamped: a heartbeat after termination must not resurrect it.
func (l *Ledger) HeartbeatRun(runID string) error {
	_, err := l.db.Exec(`UPDATE runs SET last_heartbeat = ? WHERE id = ? AND state NOT IN ('completed','failed','cancelled','unknown')`,
		nowRFC3339(), runID)
	return err
}

// MarkRunState transitions a run's state (e.g. pending -> running -> completed).
// Non-terminal transitions also stamp the heartbeat, so a run that has
// just been marked running is never mistaken for a dead one.
func (l *Ledger) MarkRunState(runID, state string) error {
	now := nowRFC3339()
	_, err := l.db.Exec(`UPDATE runs SET state = ?, ended_at = CASE WHEN ? IN ('completed','failed','cancelled','unknown') THEN ? ELSE ended_at END, last_heartbeat = CASE WHEN ? IN ('completed','failed','cancelled','unknown') THEN last_heartbeat ELSE ? END WHERE id = ?`,
		state, state, now, state, now, runID)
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

// RecoverOnOpen marks stale 'running' runs as 'unknown' and releases
// their leases, returning queued task IDs plus all 'unknown' run IDs.
// Only stale runs are touched: in shared mode another root may still be
// running them, and a fresh heartbeat proves it. A run with no heartbeat
// and no held lease is stale by definition; one with a held lease falls
// back to the lease's acquired_at. It never resurrects a run.
func (l *Ledger) RecoverOnOpen(ctx context.Context) (queued []string, unknown []string, err error) {
	now := time.Now().UTC()
	cutoff := now.Add(-leaseStaleAfter)
	nowStr := now.Format(time.RFC3339Nano)
	rows, err := l.db.QueryContext(ctx, `SELECT id, last_heartbeat FROM runs WHERE state = 'running' ORDER BY rowid`)
	if err != nil {
		return nil, nil, err
	}
	type running struct{ id, heartbeat string }
	var live []running
	for rows.Next() {
		var r running
		if err := rows.Scan(&r.id, &r.heartbeat); err != nil {
			rows.Close()
			return nil, nil, err
		}
		live = append(live, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	for _, r := range live {
		stale := false
		if hb, ok := parseRFC3339(r.heartbeat); ok {
			stale = hb.Before(cutoff)
		} else {
			// No heartbeat: only a recently acquired held lease
			// (owner dispatched but has not stamped yet) proves life.
			var acquiredAt string
			qerr := l.db.QueryRowContext(ctx, `SELECT acquired_at FROM leases WHERE run_id = ? AND released_at = '' ORDER BY acquired_at DESC LIMIT 1`, r.id).Scan(&acquiredAt)
			if qerr != nil {
				stale = true // no held lease
			} else if acq, ok := parseRFC3339(acquiredAt); !ok || acq.Before(cutoff) {
				stale = true
			}
		}
		if !stale {
			continue
		}
		if _, err := l.db.ExecContext(ctx, `UPDATE runs SET state = 'unknown', ended_at = ? WHERE id = ? AND state = 'running'`, nowStr, r.id); err != nil {
			return nil, nil, err
		}
		if _, err := l.db.ExecContext(ctx, `UPDATE leases SET released_at = ?, release_reason = 'recovered' WHERE run_id = ? AND released_at = ''`, nowStr, r.id); err != nil {
			return nil, nil, err
		}
	}
	unknownRows, err := l.db.QueryContext(ctx, `SELECT id FROM runs WHERE state = 'unknown' ORDER BY rowid`)
	if err != nil {
		return nil, nil, err
	}
	rows = unknownRows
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
