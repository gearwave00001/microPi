package subagents

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
)

type gatedSlotProvider struct {
	onStream func(prompt string)
}

func (p *gatedSlotProvider) ID() string   { return "faux-slot" }
func (p *gatedSlotProvider) Close() error { return nil }

func (p *gatedSlotProvider) Stream(_ context.Context, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	msgs := transcript.Messages()
	lastUser := ""
	for i := len(msgs) - 1; i >= 0; i-- {
		if um, ok := msgs[i].(ai.UserMessage); ok {
			switch c := um.Content.(type) {
			case ai.UserText:
				lastUser = string(c)
			case ai.UserContentBlocks:
				for _, b := range c {
					if tc, ok := b.(ai.TextContent); ok {
						lastUser = tc.Text
						break
					}
				}
			}
			break
		}
	}
	if p.onStream != nil {
		p.onStream(lastUser)
	}
	reply := "done: " + strings.TrimSpace(lastUser)
	msg := &ai.AssistantMessage{
		Provider:   p.ID(),
		Model:      "faux-1",
		StopReason: ai.StopReasonStop,
		Content:    []ai.AssistantContentBlock{ai.TextContent{Text: reply}},
	}
	stream := ai.NewAssistantMessageEventStream()
	_ = stream.Push(ai.StartEvent{Partial: msg})
	_ = stream.Push(ai.TextStartEvent{ContentIndex: 0})
	_ = stream.Push(ai.TextDeltaEvent{ContentIndex: 0, Delta: reply})
	_ = stream.Push(ai.TextEndEvent{ContentIndex: 0, Content: reply})
	_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: msg})
	return stream, nil
}

func writeSubagentAgentSettings(t *testing.T, agentDir, jsonBody string) {
	t.Helper()
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(jsonBody), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
}

func TestWaitForSlotQueuesFIFOAndRespectsMaxConcurrent(t *testing.T) {
	gate1 := make(chan struct{})
	started1 := make(chan struct{})
	var mu sync.Mutex
	order := []string{}

	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeSubagentAgentSettings(t, agentDir, `{"subagents": {"maxConcurrent": 1, "waitForSlot": true}}`)

	sess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, &gatedSlotProvider{
		onStream: func(prompt string) {
			switch {
			case strings.Contains(prompt, "TASK-1"):
				select {
				case <-started1:
				default:
					close(started1)
				}
				<-gate1
				mu.Lock()
				order = append(order, "TASK-1")
				mu.Unlock()
			case strings.Contains(prompt, "TASK-2"):
				mu.Lock()
				order = append(order, "TASK-2")
				mu.Unlock()
			case strings.Contains(prompt, "TASK-3"):
				mu.Lock()
				order = append(order, "TASK-3")
				mu.Unlock()
			}
		},
	})
	mgr := ForSession(sess)
	if mgr == nil {
		t.Fatal("expected subagent manager")
	}

	// Launch TASK-1 to occupy the single slot (1/1).
	res1, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Worker 1",
		Prompt:   "TASK-1",
	})
	if err != nil {
		t.Fatalf("invoke TASK-1: %v", err)
	}
	<-started1

	// Launch TASK-2 while 1/1 is occupied — must queue instead of failing fast.
	res2Ch := make(chan InvokeResult, 1)
	err2Ch := make(chan error, 1)
	go func() {
		r, err := mgr.Invoke(context.Background(), InvokeSpec{
			TypeName: "research",
			Role:     "Worker 2",
			Prompt:   "TASK-2",
		})
		if err != nil {
			err2Ch <- err
			return
		}
		res2Ch <- r
	}()

	// Wait until TASK-2 is parked in slotWaiters, then enqueue TASK-3 behind it.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.slotWaiters)
		mgr.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	res3Ch := make(chan InvokeResult, 1)
	err3Ch := make(chan error, 1)
	go func() {
		r, err := mgr.Invoke(context.Background(), InvokeSpec{
			TypeName: "research",
			Role:     "Worker 3",
			Prompt:   "TASK-3",
		})
		if err != nil {
			err3Ch <- err
			return
		}
		res3Ch <- r
	}()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.slotWaiters)
		mgr.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Release TASK-1; TASK-2 must acquire the slot before TASK-3 (FIFO).
	close(gate1)

	select {
	case err := <-err2Ch:
		t.Fatalf("TASK-2 failed: %v", err)
	case r2 := <-res2Ch:
		if r2.ID == "" || r2.ID == res1.ID {
			t.Fatalf("unexpected TASK-2 result: %+v", r2)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TASK-2 to acquire slot")
	}

	select {
	case err := <-err3Ch:
		t.Fatalf("TASK-3 failed: %v", err)
	case r3 := <-res3Ch:
		if r3.ID == "" {
			t.Fatalf("unexpected TASK-3 result: %+v", r3)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TASK-3 to acquire slot")
	}

	// Wait for TASK-3 turn to complete and verify FIFO execution order.
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		mu.Lock()
		doneCount := len(order)
		mu.Unlock()
		if doneCount == 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if len(gotOrder) != 3 || gotOrder[0] != "TASK-1" || gotOrder[1] != "TASK-2" || gotOrder[2] != "TASK-3" {
		t.Fatalf("expected FIFO order [TASK-1 TASK-2 TASK-3], got %v", gotOrder)
	}
}

func TestWaitForSlotDeadlockGuardAndContextCancel(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})

	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeSubagentAgentSettings(t, agentDir, `{"subagents": {"maxConcurrent": 1, "waitForSlot": true}}`)

	sess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, &gatedSlotProvider{
		onStream: func(_ string) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-gate
		},
	})
	defer close(gate)

	mgr := ForSession(sess)

	// Verify LoadConfig parsed waitForSlot=true.
	cfg := LoadConfig(sess.SettingsManager())
	if !cfg.WaitForSlot || cfg.MaxConcurrent != 1 {
		t.Fatalf("LoadConfig = %+v, want MaxConcurrent=1 WaitForSlot=true", cfg)
	}

	// Occupy the single slot with sub1.
	res1, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Parent",
		Prompt:   "hold slot",
	})
	if err != nil {
		t.Fatalf("invoke sub1: %v", err)
	}
	<-started

	// Nested subagent deadlock: sub1 itself tries to invoke a child while occupying 1/1.
	_, err = mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Child",
		Prompt:   "would deadlock",
		ParentID: res1.ID,
		Depth:    1,
	})
	if err == nil || !strings.Contains(err.Error(), "deadlock") {
		t.Fatalf("expected deadlock error when 1/1 running subagent waits for itself, got %v", err)
	}

	// Context cancellation while root is waiting in FIFO queue must return promptly.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err = mgr.Invoke(ctx, InvokeSpec{
		TypeName: "research",
		Role:     "Cancelled Waiter",
		Prompt:   "should cancel",
	})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected waitForSlot cancellation error, got %v", err)
	}

	// Explicit WaitForSlot=false override still fails immediately.
	failFast := false
	_, err = mgr.Invoke(context.Background(), InvokeSpec{
		TypeName:    "research",
		Role:        "Fail Fast",
		Prompt:      "should fail fast",
		WaitForSlot: &failFast,
	})
	if err == nil || !strings.Contains(err.Error(), "concurrency limit reached") {
		t.Fatalf("expected immediate concurrency limit error when WaitForSlot=false, got %v", err)
	}
}

func TestWaitForSlotPerHostDeadlockAndNoHeadOfLineBlocking(t *testing.T) {
	gateA := make(chan struct{})
	startedA := make(chan struct{})
	gateLocal := make(chan struct{})
	startedLocal := make(chan struct{})

	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeSubagentAgentSettings(t, agentDir, `{
		"subagents": {
			"maxConcurrent": 6,
			"waitForSlot": true,
			"hosts": [
				{"name": "gpu-a", "target": "local", "maxConcurrent": 1},
				{"name": "gpu-b", "target": "local", "maxConcurrent": 1}
			]
		}
	}`)

	sess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, &gatedSlotProvider{
		onStream: func(prompt string) {
			switch {
			case strings.Contains(prompt, "HOLD-GPU-A"):
				select {
				case <-startedA:
				default:
					close(startedA)
				}
				<-gateA
			case strings.Contains(prompt, "HOLD-LOCAL"):
				select {
				case <-startedLocal:
				default:
					close(startedLocal)
				}
				<-gateLocal
			}
		},
	})
	defer func() {
		select {
		case <-gateA:
		default:
			close(gateA)
		}
		select {
		case <-gateLocal:
		default:
			close(gateLocal)
		}
	}()

	mgr := ForSession(sess)

	// Occupy gpu-a (1/1) AND local (2/6 global) so global slots remain free.
	resA, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "GPU-A Holder",
		Prompt:   "HOLD-GPU-A",
		Host:     "gpu-a",
	})
	if err != nil {
		t.Fatalf("invoke gpu-a: %v", err)
	}
	<-startedA

	_, err = mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Local Holder",
		Prompt:   "HOLD-LOCAL",
		Host:     "inherit",
	})
	if err != nil {
		t.Fatalf("invoke local: %v", err)
	}
	<-startedLocal

	// Per-host deadlock: subagent on gpu-a tries to invoke on gpu-a while another
	// subagent is running on local (2/6 global, 1/1 on gpu-a). Must fail fast with deadlock.
	_, err = mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "GPU-A Child",
		Prompt:   "would deadlock on gpu-a",
		Host:     "gpu-a",
		ParentID: resA.ID,
		Depth:    1,
	})
	if err == nil || !strings.Contains(err.Error(), "deadlock") || !strings.Contains(err.Error(), "gpu-a") {
		t.Fatalf("expected per-host deadlock error for gpu-a, got %v", err)
	}

	// Queue a root waiter on gpu-a (full), then verify a waiter for gpu-b (free) is NOT head-of-line blocked.
	gpuAWaiterDone := make(chan error, 1)
	go func() {
		_, invokeErr := mgr.Invoke(context.Background(), InvokeSpec{
			TypeName: "research",
			Role:     "GPU-A Queued",
			Prompt:   "RUN-ON-GPU-A",
			Host:     "gpu-a",
		})
		gpuAWaiterDone <- invokeErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.slotWaiters)
		mgr.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	resB, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "GPU-B Immediate",
		Prompt:   "RUN-ON-GPU-B",
		Host:     "gpu-b",
	})
	if err != nil {
		t.Fatalf("expected gpu-b invocation to bypass blocked gpu-a waiter, got %v", err)
	}
	if resB.Host != "gpu-b" {
		t.Fatalf("gpu-b host = %q, want gpu-b", resB.Host)
	}

	// Release gpu-a; the queued gpu-a waiter must now acquire the slot.
	close(gateA)
	select {
	case err := <-gpuAWaiterDone:
		if err != nil {
			t.Fatalf("queued gpu-a waiter failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for queued gpu-a waiter after gpu-a freed")
	}
}

func TestWaitForSlotCrossHostCycleAndAutoPoolDeadlock(t *testing.T) {
	gateA := make(chan struct{})
	gateB := make(chan struct{})
	gateL := make(chan struct{})
	startedA := make(chan struct{})
	startedB := make(chan struct{})
	startedL := make(chan struct{})

	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeSubagentAgentSettings(t, agentDir, `{
		"subagents": {
			"maxConcurrent": 6,
			"waitForSlot": true,
			"hosts": [
				{"name": "gpu-a", "target": "local", "maxConcurrent": 1},
				{"name": "gpu-b", "target": "local", "maxConcurrent": 1}
			]
		}
	}`)

	sess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, &gatedSlotProvider{
		onStream: func(prompt string) {
			switch {
			case strings.Contains(prompt, "HOLD-A"):
				select {
				case <-startedA:
				default:
					close(startedA)
				}
				<-gateA
			case strings.Contains(prompt, "HOLD-B"):
				select {
				case <-startedB:
				default:
					close(startedB)
				}
				<-gateB
			case strings.Contains(prompt, "HOLD-L"):
				select {
				case <-startedL:
				default:
					close(startedL)
				}
				<-gateL
			}
		},
	})
	defer func() {
		close(gateA)
		close(gateL)
	}()

	mgr := ForSession(sess)

	resA, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "A",
		Prompt:   "HOLD-A",
		Host:     "gpu-a",
	})
	if err != nil {
		t.Fatalf("invoke A: %v", err)
	}
	<-startedA

	resB, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "B",
		Prompt:   "HOLD-B",
		Host:     "gpu-b",
	})
	if err != nil {
		t.Fatalf("invoke B: %v", err)
	}
	<-startedB

	_, err = mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "L",
		Prompt:   "HOLD-L",
		Host:     "inherit",
	})
	if err != nil {
		t.Fatalf("invoke L: %v", err)
	}
	<-startedL

	// A (on gpu-a) waits for gpu-b (held by B). Not a deadlock yet because B is progressable.
	aWaitDone := make(chan error, 1)
	go func() {
		_, invokeErr := mgr.Invoke(context.Background(), InvokeSpec{
			TypeName: "research",
			Role:     "A->B",
			Prompt:   "child on b",
			Host:     "gpu-b",
			ParentID: resA.ID,
			Depth:    1,
		})
		aWaitDone <- invokeErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.slotWaiters)
		mgr.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Now B (on gpu-b) asks for gpu-a -> 2-host cycle (even though L is running on local!).
	_, err = mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "B->A",
		Prompt:   "cycle on a",
		Host:     "gpu-a",
		ParentID: resB.ID,
		Depth:    1,
	})
	if err == nil || !strings.Contains(err.Error(), "deadlock") {
		t.Fatalf("expected cross-host cycle deadlock error, got %v", err)
	}

	// B asking for "auto" also deadlocks because both gpu-a and gpu-b are held by A and B.
	_, err = mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "B->auto",
		Prompt:   "cycle on auto",
		Host:     "auto",
		ParentID: resB.ID,
		Depth:    1,
	})
	if err == nil || !strings.Contains(err.Error(), "deadlock") {
		t.Fatalf("expected auto-pool deadlock error, got %v", err)
	}

	// Release B so A's parked waiter unblocks and completes.
	close(gateB)
	select {
	case err := <-aWaitDone:
		if err != nil {
			t.Fatalf("A's waiter should unblock once B finishes, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for A's waiter after B finished")
	}
}

func TestWaitForSlotMultiWaiterGlobalDeadlock(t *testing.T) {
	gate1 := make(chan struct{})
	gate2 := make(chan struct{})
	started1 := make(chan struct{})
	started2 := make(chan struct{})

	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeSubagentAgentSettings(t, agentDir, `{"subagents": {"maxConcurrent": 2, "waitForSlot": true}}`)

	sess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, &gatedSlotProvider{
		onStream: func(prompt string) {
			switch {
			case strings.Contains(prompt, "HOLD-1"):
				select {
				case <-started1:
				default:
					close(started1)
				}
				<-gate1
			case strings.Contains(prompt, "HOLD-2"):
				select {
				case <-started2:
				default:
					close(started2)
				}
				<-gate2
			}
		},
	})
	defer close(gate1)

	mgr := ForSession(sess)

	res1, err := mgr.Invoke(context.Background(), InvokeSpec{TypeName: "research", Role: "S1", Prompt: "HOLD-1"})
	if err != nil {
		t.Fatalf("invoke S1: %v", err)
	}
	<-started1

	res2, err := mgr.Invoke(context.Background(), InvokeSpec{TypeName: "research", Role: "S2", Prompt: "HOLD-2"})
	if err != nil {
		t.Fatalf("invoke S2: %v", err)
	}
	<-started2

	// S1 parks waiting for a slot; S2 is still working so this is not deadlocked.
	s1WaitDone := make(chan error, 1)
	go func() {
		_, invokeErr := mgr.Invoke(context.Background(), InvokeSpec{
			TypeName: "research",
			Role:     "S1-child",
			Prompt:   "child of s1",
			ParentID: res1.ID,
			Depth:    1,
		})
		s1WaitDone <- invokeErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.slotWaiters)
		mgr.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Now S2 tries to invoke a child: both 2/2 running subagents would be waiting -> deadlock!
	_, err = mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "S2-child",
		Prompt:   "child of s2",
		ParentID: res2.ID,
		Depth:    1,
	})
	if err == nil || !strings.Contains(err.Error(), "deadlock") {
		t.Fatalf("expected 2/2 multi-waiter deadlock error, got %v", err)
	}

	// S2 finishes -> S1's waiter acquires the freed slot.
	close(gate2)
	select {
	case err := <-s1WaitDone:
		if err != nil {
			t.Fatalf("S1 waiter failed after S2 released slot: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for S1 waiter after S2 finished")
	}
}

func TestWaitForSlotParentKillAndDisposeWakeup(t *testing.T) {
	gate1 := make(chan struct{})
	gate2 := make(chan struct{})
	started1 := make(chan struct{})
	started2 := make(chan struct{})

	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeSubagentAgentSettings(t, agentDir, `{"subagents": {"maxConcurrent": 2, "waitForSlot": true}}`)

	sess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, &gatedSlotProvider{
		onStream: func(prompt string) {
			switch {
			case strings.Contains(prompt, "HOLD-1"):
				select {
				case <-started1:
				default:
					close(started1)
				}
				<-gate1
			case strings.Contains(prompt, "HOLD-2"):
				select {
				case <-started2:
				default:
					close(started2)
				}
				<-gate2
			}
		},
	})
	defer func() {
		select {
		case <-gate1:
		default:
			close(gate1)
		}
		select {
		case <-gate2:
		default:
			close(gate2)
		}
	}()

	mgr := ForSession(sess)

	res1, err := mgr.Invoke(context.Background(), InvokeSpec{TypeName: "research", Role: "P1", Prompt: "HOLD-1"})
	if err != nil {
		t.Fatalf("invoke P1: %v", err)
	}
	<-started1

	_, err = mgr.Invoke(context.Background(), InvokeSpec{TypeName: "research", Role: "P2", Prompt: "HOLD-2"})
	if err != nil {
		t.Fatalf("invoke P2: %v", err)
	}
	<-started2

	// Park a child waiter under P1 while 2/2 slots are full.
	childErrCh := make(chan error, 1)
	go func() {
		_, invokeErr := mgr.Invoke(context.Background(), InvokeSpec{
			TypeName: "research",
			Role:     "P1-child",
			Prompt:   "child",
			ParentID: res1.ID,
			Depth:    1,
		})
		childErrCh <- invokeErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.slotWaiters)
		mgr.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Killing P1 must immediately wake the parked child waiter with "no longer active".
	mgr.Kill(res1.ID)
	select {
	case err := <-childErrCh:
		if err == nil || !strings.Contains(err.Error(), "no longer active") {
			t.Fatalf("expected parent-dead error after Kill(P1), got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parked child waiter to wake on parent Kill")
	}

	// Refill slot 2/2 and test Dispose() waking a parked root waiter immediately.
	started3 := make(chan struct{})
	mgr.mu.Lock()
	// Hold a synthetic inFlight slot so 2/2 are full (P2 + inFlight=1).
	mgr.inFlight++
	mgr.mu.Unlock()
	_ = started3

	rootWaitErrCh := make(chan error, 1)
	go func() {
		_, invokeErr := mgr.Invoke(context.Background(), InvokeSpec{
			TypeName: "research",
			Role:     "Root Waiter",
			Prompt:   "should wake on dispose",
		})
		rootWaitErrCh <- invokeErr
	}()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.slotWaiters)
		mgr.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mgr.mu.Lock()
	mgr.inFlight--
	mgr.mu.Unlock()

	close(gate1)
	close(gate2)
	mgr.Dispose()

	select {
	case err := <-rootWaitErrCh:
		if err == nil || !strings.Contains(err.Error(), "disposed") {
			t.Fatalf("expected disposed error on Dispose(), got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parked root waiter to wake on Dispose()")
	}
}

func TestWaitForSlotFIFONoQueueJumpingAndDefaultFailFast(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()
	// Omit waitForSlot -> must default to false (fail-fast).
	writeSubagentAgentSettings(t, agentDir, `{"subagents": {"maxConcurrent": 2}}`)

	sess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, &gatedSlotProvider{})
	mgr := ForSession(sess)
	if cfg := mgr.Config(); cfg.WaitForSlot {
		t.Fatalf("expected default WaitForSlot=false, got true")
	}

	// Simulate an already-queued waiter W1 that is eligible (runningCount=0 < 2),
	// and verify a newly arriving waitForSlot=true caller does not jump ahead of W1.
	w1 := &slotWaiter{hostSpec: "local", ch: make(chan struct{}, 1)}
	mgr.mu.Lock()
	mgr.slotWaiters = append(mgr.slotWaiters, w1)
	mgr.mu.Unlock()

	waitTrue := true
	newCallerDone := make(chan error, 1)
	go func() {
		_, err := mgr.Invoke(context.Background(), InvokeSpec{
			TypeName:    "research",
			Role:        "New Caller",
			Prompt:      "must not jump queue",
			Host:        "local",
			WaitForSlot: &waitTrue,
		})
		newCallerDone <- err
	}()

	// New caller must park behind w1 (len(slotWaiters)==2) and ensure w1 is signalled.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.slotWaiters)
		mgr.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mgr.mu.Lock()
	queued := len(mgr.slotWaiters)
	firstIsW1 := queued >= 1 && mgr.slotWaiters[0] == w1
	mgr.mu.Unlock()
	if queued != 2 || !firstIsW1 {
		t.Fatalf("expected new caller queued behind w1 (len=2, first=w1), got len=%d firstIsW1=%v", queued, firstIsW1)
	}

	// Remove w1 and notify: new caller must now acquire the slot and succeed.
	mgr.mu.Lock()
	mgr.removeSlotWaiterLocked(w1)
	mgr.notifySlotWaitersLocked()
	mgr.mu.Unlock()

	select {
	case err := <-newCallerDone:
		if err != nil {
			t.Fatalf("new caller failed after w1 left queue: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for new caller after w1 left queue")
	}
}

// TestWokenIdleSubagentsRespectMaxConcurrent is the regression test for Issue #105:
// launches two subagents under maxConcurrent: 1, lets both finish Turn 1 and become idle,
// then wakes both simultaneously via SendMessage and verifies peak concurrent Turn 2 == 1.
func TestWokenIdleSubagentsRespectMaxConcurrent(t *testing.T) {
	var (
		mu             sync.Mutex
		activeWakeTurn int
		peakWakeTurn   int
		wakeDoneCount  int
	)
	firstWakeEntered := make(chan struct{})
	releaseFirstWake := make(chan struct{})
	allWakesDone := make(chan struct{})
	var firstWakeOnce sync.Once

	cwd := t.TempDir()
	agentDir := t.TempDir()
	writeSubagentAgentSettings(t, agentDir, `{"subagents": {"maxConcurrent": 1, "waitForSlot": true}}`)

	sess, _ := newTestRootSessionWithProvider(t, cwd, agentDir, &gatedSlotProvider{
		onStream: func(prompt string) {
			if strings.Contains(prompt, "WAKE-TURN") {
				mu.Lock()
				activeWakeTurn++
				if activeWakeTurn > peakWakeTurn {
					peakWakeTurn = activeWakeTurn
				}
				mu.Unlock()

				firstWakeOnce.Do(func() {
					close(firstWakeEntered)
					<-releaseFirstWake
				})

				mu.Lock()
				activeWakeTurn--
				wakeDoneCount++
				if wakeDoneCount == 2 {
					close(allWakesDone)
				}
				mu.Unlock()
			}
		},
	})
	mgr := ForSession(sess)
	if mgr == nil {
		t.Fatal("expected subagent manager")
	}
	defer ReleaseSession(sess)

	// Launch subagent 1 and wait for it to finish Turn 1 and go idle (also verifies no self-deadlock at maxConcurrent=1).
	res1, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Woken Worker 1",
		Prompt:   "INIT-1",
		OneShot:  false,
	})
	if err != nil {
		t.Fatalf("Invoke 1 failed: %v", err)
	}
	waitForIdle := func(id string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			inst := mgr.lookup(id)
			if inst != nil {
				inst.mu.Lock()
				running := inst.running
				inst.mu.Unlock()
				if !running {
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("subagent %s did not become idle in time", id)
	}
	waitForIdle(res1.ID)

	// Launch subagent 2 and wait for it to finish Turn 1 and go idle.
	res2, err := mgr.Invoke(context.Background(), InvokeSpec{
		TypeName: "research",
		Role:     "Woken Worker 2",
		Prompt:   "INIT-2",
		OneShot:  false,
	})
	if err != nil {
		t.Fatalf("Invoke 2 failed: %v", err)
	}
	waitForIdle(res2.ID)

	// Wake BOTH idle subagents simultaneously.
	if _, err := mgr.SendMessage("root", res1.ID, "WAKE-TURN-1"); err != nil {
		t.Fatalf("SendMessage 1 failed: %v", err)
	}
	if _, err := mgr.SendMessage("root", res2.ID, "WAKE-TURN-2"); err != nil {
		t.Fatalf("SendMessage 2 failed: %v", err)
	}

	// Wait for the first woken subagent to enter its turn, then give the second plenty of time
	// to violate maxConcurrent=1 if the bug were present.
	select {
	case <-firstWakeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first woken turn to start")
	}
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	peakWhileHeld := peakWakeTurn
	mu.Unlock()
	if peakWhileHeld != 1 {
		close(releaseFirstWake)
		t.Fatalf("maxConcurrent=1 bypassed while first woken turn was active: peakWakeTurn = %d, want 1", peakWhileHeld)
	}

	close(releaseFirstWake)
	select {
	case <-allWakesDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for both woken turns to complete")
	}

	mu.Lock()
	finalPeak := peakWakeTurn
	mu.Unlock()
	if finalPeak != 1 {
		t.Fatalf("final peakWakeTurn = %d, want 1", finalPeak)
	}
}
