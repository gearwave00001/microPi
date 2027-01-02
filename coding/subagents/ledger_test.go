package subagents

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func backdate(t *testing.T, l *Ledger, query string, args ...any) {
	t.Helper()
	if _, err := l.db.Exec(query, args...); err != nil {
		t.Fatalf("backdate %q: %v", query, err)
	}
}

func twoHoursAgo() string { return time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano) }

func TestLedgerRecordAndReleaseIdempotent(t *testing.T) {
	l, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.RecordBatch("batch-1", "root", false); err != nil {
		t.Fatal(err)
	}
	if err := l.RecordTask("task-1", "batch-1", "research", "only", "running", 0); err != nil {
		t.Fatal(err)
	}
	if err := l.RecordRun("run-1", "task-1", 1, "sub1", "/tmp/x.jsonl", "running"); err != nil {
		t.Fatal(err)
	}
	if err := l.RecordLease("lease-1", "run-1", "only"); err != nil {
		t.Fatal(err)
	}
	ok, err := l.ReleaseLease("lease-1", "turn_complete")
	if err != nil || !ok {
		t.Fatalf("first release ok=%v err=%v", ok, err)
	}
	ok, err = l.ReleaseLease("lease-1", "turn_complete")
	if err != nil || ok {
		t.Fatalf("duplicate release ok=%v err=%v, want false", ok, err)
	}
	if err := l.RecordEvent("run-1:completed:1", "run-1", "completed", ""); err != nil {
		t.Fatal(err)
	}
	// Duplicate event key is ignored, not an error.
	if err := l.RecordEvent("run-1:completed:1", "run-1", "completed", ""); err != nil {
		t.Fatalf("duplicate event: %v", err)
	}
	if err := l.MarkRunState("run-1", "completed"); err != nil {
		t.Fatal(err)
	}
	if err := l.RecordDelivery("del-1", "run-1"); err != nil {
		t.Fatal(err)
	}
	if err := l.MarkDelivery("del-1", "delivered"); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerRecoverOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	l, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.RecordBatch("batch-1", "root", false)
	_ = l.RecordTask("task-queued", "batch-1", "research", "only", "queued", 0)
	_ = l.RecordTask("task-run", "batch-1", "research", "only", "running", 0)
	_ = l.RecordRun("run-stale", "task-run", 1, "sub1", "", "running")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l2, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	queued, unknown, err := l2.RecoverOnOpen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 || queued[0] != "task-queued" {
		t.Fatalf("queued = %v, want [task-queued]", queued)
	}
	if len(unknown) != 1 || unknown[0] != "run-stale" {
		t.Fatalf("unknown = %v, want [run-stale]", unknown)
	}
}

// µPi: a crashed owner's lease (never dispatched, no heartbeat, old
// acquired_at) must be reaped on the next acquire instead of holding a
// hard-capped route forever.
func TestLedgerStaleLeaseReapedOnAcquire(t *testing.T) {
	l, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ok, err := l.TryAcquireLease("lease-1", "run-1", "task-1", "batch-1", "research", "only", 1, 0, 0)
	if err != nil || !ok {
		t.Fatalf("first acquire ok=%v err=%v", ok, err)
	}
	backdate(t, l, `UPDATE leases SET acquired_at = ? WHERE id = 'lease-1'`, twoHoursAgo())
	ok, err = l.TryAcquireLease("lease-2", "run-2", "task-2", "batch-2", "research", "only", 1, 0, 0)
	if err != nil || !ok {
		t.Fatalf("second acquire after stale lease: ok=%v err=%v", ok, err)
	}
	var reason string
	if err := l.db.QueryRow(`SELECT release_reason FROM leases WHERE id = 'lease-1'`).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "stale_heartbeat" {
		t.Fatalf("lease-1 release_reason = %q, want stale_heartbeat", reason)
	}
	var state string
	if err := l.db.QueryRow(`SELECT state FROM runs WHERE id = 'run-1'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "unknown" {
		t.Fatalf("run-1 state = %q, want unknown", state)
	}
}

// µPi: two roots racing for a cap-1 route on one shared file must not
// both acquire (deferred transactions let both pass the cap check).
func TestLedgerTryAcquireLeaseConcurrentRoots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")
	open := func() *Ledger {
		l, err := OpenLedger(path)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l1, l2 := open(), open()
	defer l1.Close()
	defer l2.Close()
	var wg sync.WaitGroup
	results := make([]bool, 2)
	for i, l := range []*Ledger{l1, l2} {
		wg.Add(1)
		go func(i int, l *Ledger) {
			defer wg.Done()
			id := fmt.Sprintf("lease-%d", i)
			ok, err := l.TryAcquireLease(id, "run-"+id, "task-"+id, "batch-"+id, "research", "only", 1, 0, 0)
			if err != nil {
				t.Errorf("acquire %d: %v", i, err)
			}
			results[i] = ok
		}(i, l)
	}
	wg.Wait()
	got := 0
	for _, ok := range results {
		if ok {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("concurrent acquires succeeded = %d, want exactly 1", got)
	}
}

// µPi: a live run's fresh heartbeat keeps its lease; once the heartbeat
// goes stale, ReapStale (the hosts/read path) frees the slot.
func TestLedgerFreshHeartbeatKeptStaleReaped(t *testing.T) {
	l, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ok, err := l.TryAcquireLease("lease-1", "run-1", "task-1", "batch-1", "research", "only", 1, 0, 0)
	if err != nil || !ok {
		t.Fatalf("acquire ok=%v err=%v", ok, err)
	}
	if err := l.MarkRunState("run-1", "running"); err != nil { // stamps heartbeat
		t.Fatal(err)
	}
	ok, err = l.TryAcquireLease("lease-2", "run-2", "task-2", "batch-2", "research", "only", 1, 0, 0)
	if err != nil || ok {
		t.Fatalf("second acquire with fresh heartbeat: ok=%v err=%v, want denied", ok, err)
	}
	if n, err := l.ActiveLeases("only"); err != nil || n != 1 {
		t.Fatalf("ActiveLeases = %d, %v; want 1", n, err)
	}
	backdate(t, l, `UPDATE runs SET last_heartbeat = ? WHERE id = 'run-1'`, twoHoursAgo())
	if n, err := l.ReapStale(); err != nil || n != 1 {
		t.Fatalf("ReapStale = %d, %v; want 1", n, err)
	}
	if n, err := l.ActiveLeases("only"); err != nil || n != 0 {
		t.Fatalf("ActiveLeases after reap = %d, %v; want 0", n, err)
	}
}

// µPi: a freshly acquired pending lease (dispatch in flight, no
// heartbeat yet) is not stale.
func TestLedgerFreshPendingLeaseKept(t *testing.T) {
	l, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if ok, err := l.TryAcquireLease("lease-1", "run-1", "task-1", "batch-1", "research", "only", 1, 0, 0); err != nil || !ok {
		t.Fatalf("acquire ok=%v err=%v", ok, err)
	}
	if ok, err := l.TryAcquireLease("lease-2", "run-2", "task-2", "batch-2", "research", "only", 1, 0, 0); err != nil || ok {
		t.Fatalf("second acquire with fresh pending lease: ok=%v err=%v, want denied", ok, err)
	}
}

// µPi: in shared mode RecoverOnOpen must not flip another root's live
// (fresh-heartbeat) running run to unknown.
func TestLedgerRecoverOnOpenKeepsFreshHeartbeat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	l, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.RecordBatch("batch-1", "root", false)
	_ = l.RecordTask("task-1", "batch-1", "research", "only", "running", 0)
	_ = l.RecordRun("run-live", "task-1", 1, "sub1", "", "running")
	if err := l.MarkRunState("run-live", "running"); err != nil { // fresh heartbeat
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l2, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	_, unknown, err := l2.RecoverOnOpen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 {
		t.Fatalf("unknown = %v, want none (fresh heartbeat)", unknown)
	}
	backdate(t, l2, `UPDATE runs SET last_heartbeat = ? WHERE id = 'run-live'`, twoHoursAgo())
	_, unknown, err = l2.RecoverOnOpen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 1 || unknown[0] != "run-live" {
		t.Fatalf("unknown after stale heartbeat = %v, want [run-live]", unknown)
	}
}
