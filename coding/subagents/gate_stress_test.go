package subagents

// Stress tests that try to break the capacity gate with the live
// configuration shape: heterogeneous worker caps (4/6/6), lead cap 1 on a
// 4-cap route, and batches larger than total capacity. Run with:
//
//	go test -count=1 ./coding/subagents -run 'TestGateStress' -v

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// KillAll terminates idle instances but must not relabel a completed
// turn as "killed": only mid-turn instances are in flight.
func TestKillAllPreservesIdleState(t *testing.T) {
	mgr, hub := gateStressSession(t, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 2, "capacityMode": "hard"}
				]
			}
		}
	}`)
	res, err := mgr.Invoke(context.Background(), InvokeSpec{TypeName: "research", Prompt: "first", Host: "only"})
	if err != nil {
		t.Fatal(err)
	}
	waitForStress(t, "subagent to go idle", 10*time.Second, func() bool {
		j, ok := hub.Get(res.ID)
		return ok && j.Status == jobs.StatusIdle
	})
	mgr.KillAll()
	waitForStress(t, "subagent to terminate after KillAll", 10*time.Second, func() bool {
		j, ok := hub.Get(res.ID)
		return ok && j.Status.IsTerminal()
	})
	j, _ := hub.Get(res.ID)
	if j.Status != jobs.StatusDone {
		t.Fatalf("status after KillAll = %s, want done (completed turn must survive teardown)", j.Status)
	}
}

// Two roots sharing one ledger file: root A holding the only slot
// queues root B's work, and B's queue promotes when A releases —
// even though the release happens in the other root.
func TestSharedLedgerTwoRootsShareCapacity(t *testing.T) {
	sharedPath := filepath.Join(t.TempDir(), "shared.db")
	settings := func() string {
		return `{
			"subagents": {
				"capacityGate": {
					"enabled": true,
					"sharedLedgerPath": "` + sharedPath + `",
					"routes": [
						{"name": "only", "provider": "faux-sub", "target": "local", "maxConcurrent": 1, "capacityMode": "hard"}
					]
				}
			}
		}`
	}
	mkRoot := func() *Manager {
		agentDir := t.TempDir()
		writeGateSettings(t, agentDir, settings())
		rootSess, _ := newTestRootSession(t, t.TempDir(), agentDir)
		return ForSession(rootSess)
	}
	mgrA := mkRoot()
	mgrB := mkRoot()

	gateA := mgrA.ensureGate()
	if gateA == nil {
		t.Fatal("root A gate not built")
	}
	leaseA, err := gateA.AcquireRoute("only", "occupier", 1)
	if err != nil {
		t.Fatal(err)
	}
	// B's invoke must queue: A holds the only slot in the shared pool.
	args, _ := json.Marshal(map[string]any{
		"subagents": []map[string]any{
			{"type_name": "research", "prompt": "B first", "host": "only"},
		},
	})
	result, err := mgrB.executeInvoke(context.Background(), jobs.RootAgentID, 0, args)
	if err != nil {
		t.Fatal(err)
	}
	meta, _ := result.Details.(map[string]any)
	if queued, _ := meta["queued"].([]queuedOutcome); len(queued) != 1 {
		t.Fatalf("B queued = %v, want 1 (A holds the shared slot)", meta["queued"])
	}
	// A releases; B's queue promotes via the shared poll.
	gateA.Release(leaseA.ID, "test")
	waitForStress(t, "B queued task to launch", 15*time.Second, func() bool {
		for _, info := range mgrB.List() {
			if info.State != "queued" {
				return true
			}
		}
		return false
	})
}

func gateStressSession(t *testing.T, settings string) (*Manager, *jobs.Manager) {
	t.Helper()
	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeGateSettings(t, agentDir, settings)
	rootSess, _ := newTestRootSession(t, cwd, agentDir)
	return ForSession(rootSess), rootSess.BackgroundJobs()
}

func waitForStress(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func batchArgs(specs []map[string]any, wave bool) json.RawMessage {
	payload := map[string]any{"subagents": specs}
	if wave {
		payload["wave"] = true
	}
	args, _ := json.Marshal(payload)
	return args
}

func TestGateStressHeterogeneousCaps(t *testing.T) {
	mgr, hub := gateStressSession(t, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"leadRoute": "ws227",
				"leadSubagentMax": 1,
				"routes": [
					{"name": "ws222", "provider": "faux-sub", "target": "local", "maxConcurrent": 4, "capacityMode": "hard"},
					{"name": "ws224", "provider": "faux-sub", "target": "local", "maxConcurrent": 6, "capacityMode": "hard"},
					{"name": "ws226", "provider": "faux-sub", "target": "local", "maxConcurrent": 6, "capacityMode": "hard"},
					{"name": "ws227", "provider": "faux-sub", "target": "local", "maxConcurrent": 4, "capacityMode": "hard"}
				]
			}
		}
	}`)
	gate := mgr.ensureGate()
	if gate == nil {
		t.Fatal("gate not enabled")
	}
	caps := map[string]int{"ws222": 4, "ws224": 6, "ws226": 6, "ws227": 4}
	maxSeen := map[string]int{}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				for name := range caps {
					if a := gate.Active(name); a > maxSeen[name] {
						maxSeen[name] = a
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
	}()

	specs := make([]map[string]any, 0, 20)
	for i := 0; i < 20; i++ {
		specs = append(specs, map[string]any{
			"type_name": "research",
			"prompt":    "stress task",
			"host":      "auto",
		})
	}
	result, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, batchArgs(specs, false))
	if err != nil {
		t.Fatalf("batch returned error: %v", err)
	}
	meta, _ := result.Details.(map[string]any)
	launched, _ := meta["subagents"].([]InvokeResult)
	queued, _ := meta["queued"].([]queuedOutcome)
	if len(launched)+len(queued) != 20 {
		t.Fatalf("launched %d + queued %d, want 20 total", len(launched), len(queued))
	}

	waitForStress(t, "queue to drain", 30*time.Second, func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return len(mgr.queued) == 0
	})
	close(stop)
	wg.Wait()

	for name, cap := range caps {
		if maxSeen[name] > cap {
			t.Errorf("route %s peaked at %d active, cap is %d", name, maxSeen[name], cap)
		}
	}
	if maxSeen["ws227"] != 0 {
		t.Errorf("lead route ws227 saw %d active, want 0 (auto must never pick lead)", maxSeen["ws227"])
	}
	if len(hub.List()) < 20 {
		t.Fatalf("hub has %d jobs, want at least 20 launched", len(hub.List()))
	}
	dispatched, _ := gate.Metrics()
	if dispatched < 20 {
		t.Fatalf("gate dispatched %d, want at least 20", dispatched)
	}
}

func TestGateStressLeadCapUnderLoad(t *testing.T) {
	mgr, _ := gateStressSession(t, `{
		"subagents": {
			"capacityGate": {
				"enabled": true,
				"leadRoute": "ws227",
				"leadSubagentMax": 1,
				"routes": [
					{"name": "ws222", "provider": "faux-sub", "target": "local", "maxConcurrent": 4, "capacityMode": "hard"},
					{"name": "ws227", "provider": "faux-sub", "target": "local", "maxConcurrent": 4, "capacityMode": "hard"}
				]
			}
		}
	}`)
	gate := mgr.ensureGate()
	var mu sync.Mutex
	succeeded := 0
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := mgr.Invoke(context.Background(), InvokeSpec{
				TypeName: "research",
				Prompt:   "lead load",
				Host:     "ws227",
			})
			if err == nil {
				mu.Lock()
				succeeded++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if succeeded != 1 {
		t.Fatalf("lead launches succeeded = %d, want exactly 1 (leadSubagentMax)", succeeded)
	}
	if got := gate.Active("ws227"); got != 1 {
		t.Fatalf("lead active = %d, want 1", got)
	}
}

func TestGateStressIdleWakeOverflow(t *testing.T) {
	mgr, hub := gateStressSession(t, `{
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

	resA, err := mgr.Invoke(context.Background(), InvokeSpec{TypeName: "research", Prompt: "first", Host: "only"})
	if err != nil {
		t.Fatal(err)
	}
	waitForStress(t, "first subagent to go idle", 10*time.Second, func() bool {
		j, ok := hub.Get(resA.ID)
		return ok && j.Status == jobs.StatusIdle
	})
	// Occupy the only slot directly, then wake the idle first subagent:
	// tryGateWake must deny and requeue, not bypass the cap.
	occupier, err := gate.AcquireRoute("only", "occupier", 1)
	if err != nil {
		t.Fatal(err)
	}
	inst := mgr.lookup(resA.ID)
	if inst == nil {
		t.Fatal("first subagent instance missing")
	}
	msg := jobs.HubMessage{From: jobs.RootAgentID, To: resA.ID, Body: "wake while full"}
	if inst.tryGateWake(msg) {
		t.Fatal("tryGateWake allowed a wake while the cap was full")
	}
	inst.mu.Lock()
	held := inst.gateLease != nil
	inst.mu.Unlock()
	if held {
		t.Fatal("gateLease set after denied wake")
	}
	if got := gate.Active("only"); got != 1 {
		t.Fatalf("active = %d while denied, want 1", got)
	}
	// Release the slot: the idle loop's retry of the requeued message
	// must now acquire a lease and run the wake turn.
	if !gate.Release(occupier.ID, "turn_complete") {
		t.Fatal("occupier release failed")
	}
	before, _ := gate.Metrics()
	waitForStress(t, "idle wake to acquire a lease after release", 10*time.Second, func() bool {
		after, _ := gate.Metrics()
		return after > before
	})
}

func TestGateStressWaveAllOrNothing(t *testing.T) {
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
	specs := []map[string]any{
		{"type_name": "research", "prompt": "a", "host": "only"},
		{"type_name": "research", "prompt": "b", "host": "only"},
		{"type_name": "research", "prompt": "c", "host": "only"},
	}
	result, err := mgr.executeInvoke(context.Background(), jobs.RootAgentID, 0, batchArgs(specs, true))
	if err != nil {
		t.Fatalf("wave batch returned error: %v", err)
	}
	meta, _ := result.Details.(map[string]any)
	launched, _ := meta["subagents"].([]InvokeResult)
	queued, _ := meta["queued"].([]queuedOutcome)
	if len(launched) != 0 {
		t.Fatalf("wave launched %d, want 0 (wave of 3 > cap 2)", len(launched))
	}
	if len(queued) != 3 {
		t.Fatalf("wave queued = %d, want 3 (all-or-nothing)", len(queued))
	}
}

func TestGateStressGlobalCap(t *testing.T) {
	mgr, _ := gateStressSession(t, `{
		"subagents": {
			"maxConcurrent": 3,
			"capacityGate": {
				"enabled": true,
				"routes": [
					{"name": "a", "provider": "faux-sub", "target": "local", "maxConcurrent": 6, "capacityMode": "hard"},
					{"name": "b", "provider": "faux-sub", "target": "local", "maxConcurrent": 6, "capacityMode": "hard"}
				]
			}
		}
	}`)
	// Launch concurrently: sequential launches let fast turns release
	// leases before the next launch, so the cap would never bind.
	var mu sync.Mutex
	succeeded := 0
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := mgr.Invoke(context.Background(), InvokeSpec{
				TypeName: "research",
				Prompt:   "global cap",
				Host:     "auto",
			})
			if err == nil {
				mu.Lock()
				succeeded++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if succeeded != 3 {
		t.Fatalf("concurrent launches succeeded = %d, want 3 at global cap 3", succeeded)
	}
}