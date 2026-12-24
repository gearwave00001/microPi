package subagents

import (
	"context"
	"path/filepath"
	"testing"
)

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

