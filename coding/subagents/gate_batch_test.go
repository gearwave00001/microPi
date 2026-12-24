package subagents

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

func writeGateSettings(t *testing.T, agentDir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGatedBatchQueuesOverflowInsteadOfPartialError(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeGateSettings(t, agentDir, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 1, "capacityMode": "hard"}
				]
			}
		}
	}`)
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)

	args, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{"type_name": "research", "prompt": "first", "host": "only"},
			{"type_name": "research", "prompt": "second", "host": "only"},
		},
	})
	result, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, args)
	if err != nil {
		t.Fatalf("gated batch returned error: %v", err)
	}
	meta, _ := result.Details.(map[string]any)
	launched, _ := meta["subagents"].([]InvokeResult)
	queued, _ := meta["queued"].([]queuedOutcome)
	if len(launched) != 1 {
		t.Fatalf("launched = %d, want 1", len(launched))
	}
	if len(queued) != 1 || queued[0].Status != "queued" {
		t.Fatalf("queued = %+v, want one queued outcome", queued)
	}

	// First turn ends (lease released) -> queued task dispatches.
	hub := rootSess.BackgroundJobs()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.queued)
		mgr.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	mgr.mu.Lock()
	n := len(mgr.queued)
	mgr.mu.Unlock()
	if n != 0 {
		t.Fatalf("queued still = %d after first turn ended", n)
	}
	// Both instances must have run their first turn and settled idle.
	for _, id := range []string{"sub1", "sub2"} {
		j, ok := hub.Get(id)
		if !ok {
			t.Fatalf("job %s missing after queued dispatch", id)
		}
		if j.Status != jobs.StatusIdle && j.Status != jobs.StatusDone {
			t.Fatalf("job %s status = %s, want idle or done", id, j.Status)
		}
	}
}

// One invalid entry must not veto the batch: the valid subset launches
// and the invalid entry is reported in the rejected block by index.
func TestGatedBatchPartialAdmission(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeGateSettings(t, agentDir, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 2, "capacityMode": "hard"}
				]
			}
		}
	}`)
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)

	args, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{"type_name": "research", "prompt": "valid", "host": "only"},
			{"type_name": "research", "prompt": "bad host", "host": "nope"},
			{"type_name": "bogus-role", "prompt": "bad role", "host": "only"},
		},
	})
	result, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, args)
	if err != nil {
		t.Fatalf("partial batch returned error: %v", err)
	}
	meta, _ := result.Details.(map[string]any)
	launched, _ := meta["subagents"].([]InvokeResult)
	if len(launched) != 1 {
		t.Fatalf("launched = %d, want 1 (the valid entry)", len(launched))
	}
	rejected, _ := meta["rejected"].([]rejectedOutcome)
	if len(rejected) != 2 {
		t.Fatalf("rejected = %+v, want 2 entries", rejected)
	}
	if rejected[0].Index != 1 || rejected[1].Index != 2 {
		t.Fatalf("rejected indices = %d, %d; want 1, 2", rejected[0].Index, rejected[1].Index)
	}
	if rejected[0].Reason == "" || rejected[1].Reason == "" {
		t.Fatalf("rejected entries need reasons: %+v", rejected)
	}
}

// A single unknown-host entry is reported as rejected by index; the
// valid entry still launches (no batch-wide veto).
// Hosts() reports per-route queue depth, and queued List entries show
// the resolved wait target instead of the raw requested host.
func TestGateHostsReportsQueueDepth(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeGateSettings(t, agentDir, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 1, "capacityMode": "hard"}
				]
			}
		}
	}`)
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)

	args, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{"type_name": "research", "prompt": "first", "host": "only"},
			{"type_name": "research", "prompt": "second", "host": "only"},
		},
	})
	if _, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, args); err != nil {
		t.Fatal(err)
	}
	hosts := mgr.Hosts()
	if len(hosts) != 1 || hosts[0].Name != "only" {
		t.Fatalf("hosts = %+v, want one route 'only'", hosts)
	}
	if hosts[0].Queued != 1 {
		t.Fatalf("queued depth = %d, want 1", hosts[0].Queued)
	}
	found := false
	for _, info := range mgr.List() {
		if info.State == "queued" {
			found = true
			if info.Host != "only" {
				t.Fatalf("queued entry host = %q, want resolved route 'only'", info.Host)
			}
		}
	}
	if !found {
		t.Fatal("no queued entry in List()")
	}
}

// A queued task can be cancelled by its queued-N ID without touching
// the running instance or the rest of the queue.
func TestCancelQueuedRemovesOnlyThatTask(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeGateSettings(t, agentDir, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 1, "capacityMode": "hard"}
				]
			}
		}
	}`)
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)

	args, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{"type_name": "research", "prompt": "first", "host": "only"},
			{"type_name": "research", "prompt": "second", "host": "only"},
			{"type_name": "research", "prompt": "third", "host": "only"},
		},
	})
	result, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, args)
	if err != nil {
		t.Fatal(err)
	}
	meta, _ := result.Details.(map[string]any)
	queued, _ := meta["queued"].([]queuedOutcome)
	if len(queued) != 2 {
		t.Fatalf("queued = %d, want 2", len(queued))
	}
	if !mgr.CancelQueued(queued[0].ID) {
		t.Fatalf("CancelQueued(%s) = false, want true", queued[0].ID)
	}
	mgr.mu.Lock()
	remaining := len(mgr.queued)
	mgr.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("queue depth after cancel = %d, want 1", remaining)
	}
	if mgr.CancelQueued(queued[0].ID) {
		t.Fatal("second CancelQueued of the same ID returned true")
	}
	if mgr.CancelQueued("queued-999") {
		t.Fatal("CancelQueued of unknown ID returned true")
	}
}

func TestGatedBatchPrevalidationRejectsUnknownHost(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeGateSettings(t, agentDir, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 2, "capacityMode": "hard"}
				]
			}
		}
	}`)
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)

	args, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{"type_name": "research", "prompt": "ok", "host": "only"},
			{"type_name": "research", "prompt": "bad", "host": "no-such-route"},
		},
	})
	result, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, args)
	if err != nil {
		t.Fatalf("partial batch returned error: %v", err)
	}
	meta, _ := result.Details.(map[string]any)
	if launched, _ := meta["subagents"].([]InvokeResult); len(launched) != 1 {
		t.Fatalf("launched = %d, want 1", len(launched))
	}
	rejected, _ := meta["rejected"].([]rejectedOutcome)
	if len(rejected) != 1 || rejected[0].Index != 1 {
		t.Fatalf("rejected = %+v, want one entry at index 1", rejected)
	}
	mgr.mu.Lock()
	n := len(mgr.queued)
	mgr.mu.Unlock()
	if n != 0 {
		t.Fatalf("queued = %d, want 0", n)
	}
}

func TestGatedWaveQueuesAsUnit(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeGateSettings(t, agentDir, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 1, "capacityMode": "hard"}
				]
			}
		}
	}`)
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	mgr := ForSession(rootSess)

	args, _ := json.Marshal(map[string]any{
		"wave": true,
		"subagents": []map[string]any{
			{"type_name": "research", "prompt": "a", "host": "only"},
			{"type_name": "research", "prompt": "b", "host": "only"},
		},
	})
	result, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, args)
	if err != nil {
		t.Fatalf("wave batch returned error: %v", err)
	}
	meta, _ := result.Details.(map[string]any)
	launched, _ := meta["subagents"].([]InvokeResult)
	queued, _ := meta["queued"].([]queuedOutcome)
	if len(launched) != 0 {
		t.Fatalf("wave launched %d, want 0 (cap 1 < wave size 2)", len(launched))
	}
	if len(queued) != 2 {
		t.Fatalf("wave queued = %d, want 2", len(queued))
	}
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	if len(mgr.queued) != 2 {
		t.Fatalf("internal queue = %d, want 2", len(mgr.queued))
	}
	for _, q := range mgr.queued {
		if !q.Wave {
			t.Fatalf("queued entry %+v not marked wave", q)
		}
	}
}