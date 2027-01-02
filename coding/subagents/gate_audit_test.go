package subagents

import (
	"context"
	"testing"
)

// µPi: a wake whose slot wait is cancelled after tryGateWake acquired a
// lease must release it; otherwise the lease (and its heartbeat) live
// forever and a hard-capped route slot is permanently lost.
func TestReleaseWakeLeaseFreesSlot(t *testing.T) {
	mgr, _ := gateStressSession(t, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 1, "capacityMode": "hard"}
				]
			}
		}
	}`)
	gate := mgr.ensureGate()
	if gate == nil {
		t.Fatal("gate not enabled")
	}
	lease, err := gate.AcquireRoute("only", "wake", 1)
	if err != nil {
		t.Fatal(err)
	}
	inst := &subagentInstance{mgr: mgr, id: "wake-inst"}
	inst.gateLease = lease
	mgr.releaseWakeLease(inst)
	if inst.gateLease != nil {
		t.Fatal("gateLease not cleared by releaseWakeLease")
	}
	if got := gate.Active("only"); got != 0 {
		t.Fatalf("active after releaseWakeLease = %d, want 0", got)
	}
	// Idempotent: a second call must not panic or double-release.
	mgr.releaseWakeLease(inst)
}

// µPi: a permanently invalid queued task must be dropped, not requeued
// at the head forever (poison head-of-line).
func TestDispatchQueuedDropsPermanentError(t *testing.T) {
	mgr, _ := gateStressSession(t, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 1, "capacityMode": "hard"}
				]
			}
		}
	}`)
	if mgr.ensureGate() == nil {
		t.Fatal("gate not enabled")
	}
	mgr.enqueueQueued(mgr.Config(), "batch-poison", InvokeSpec{TypeName: "no-such-role", Prompt: "x", Host: "only"}, "", 0, false)
	mgr.dispatchQueued(context.Background())
	mgr.mu.Lock()
	n := len(mgr.queued)
	mgr.mu.Unlock()
	if n != 0 {
		t.Fatalf("queue length after permanent-error dispatch = %d, want 0 (dropped)", n)
	}
}

// µPi: when a wave group's launch fails partway, the unlaunched
// remainder must stay queued instead of being silently dropped.
func TestDispatchWaveGroupRequeuesRemainder(t *testing.T) {
	mgr, _ := gateStressSession(t, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 2, "capacityMode": "hard"}
				]
			}
		}
	}`)
	if mgr.ensureGate() == nil {
		t.Fatal("gate not enabled")
	}
	cfg := mgr.Config()
	mgr.enqueueQueued(cfg, "batch-wave", InvokeSpec{TypeName: "no-such-role", Prompt: "bad", Host: "only"}, "", 0, true)
	mgr.enqueueQueued(cfg, "batch-wave", InvokeSpec{TypeName: "research", Prompt: "good", Host: "only"}, "", 0, true)
	mgr.dispatchQueued(context.Background())
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if len(mgr.queued) != 1 {
		t.Fatalf("queued after wave launch failure = %d, want 1 (remainder requeued)", len(mgr.queued))
	}
	if mgr.queued[0].Spec.TypeName != "research" {
		t.Fatalf("requeued task = %q, want research", mgr.queued[0].Spec.TypeName)
	}
}
