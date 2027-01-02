package subagents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

type slotWaiter struct {
	parentID string        // "" for root; non-empty when a running subagent is blocked waiting for a slot
	hostSpec string        // requested spec.Host (empty, "auto", or named host)
	ch       chan struct{} // buffered(1) wakeup signal
}

func (m *Manager) notifySlotWaiters() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.notifySlotWaitersLocked()
	m.mu.Unlock()
}

// notifySlotWaitersLocked wakes all parked slot waiters (caller must hold m.mu).
// Strict FIFO among waiters competing for the same pool is enforced in tryAcquireSlotLocked.
func (m *Manager) notifySlotWaitersLocked() {
	for _, w := range m.slotWaiters {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

func (m *Manager) runningSlotCountLocked() int {
	runningCount := m.inFlight
	for _, inst := range m.instances {
		inst.mu.Lock()
		if inst.running && !inst.closed {
			runningCount++
		}
		inst.mu.Unlock()
	}
	return runningCount
}

func (m *Manager) removeSlotWaiterLocked(target *slotWaiter) {
	idx := slices.Index(m.slotWaiters, target)
	if idx >= 0 {
		m.slotWaiters = append(m.slotWaiters[:idx], m.slotWaiters[idx+1:]...)
	}
}

// isFirstEligibleWaiterLocked returns true if no earlier waiter in m.slotWaiters
// can currently acquire a slot (enforcing FIFO without head-of-line blocking across
// distinct host pools). Caller must hold m.mu.
func (m *Manager) isFirstEligibleWaiterLocked(cfg Config, self *slotWaiter, runningCount int) bool {
	if runningCount >= cfg.MaxConcurrent {
		return false
	}
	for _, w := range m.slotWaiters {
		if w == self {
			return true
		}
		if _, err := m.resolveHostLocked(cfg, w.hostSpec); err == nil {
			// An earlier waiter in FIFO order is eligible to run right now; ensure it is awake and let it go first.
			select {
			case w.ch <- struct{}{}:
			default:
			}
			return false
		}
	}
	return true
}

type hostConstraintKind uint8

const (
	hostConstraintNone hostConstraintKind = iota
	hostConstraintNamed
	hostConstraintAuto
)

type hostConstraint struct {
	kind          hostConstraintKind
	hostKey       string // normalized lowercase HostSpec.Name when kind == hostConstraintNamed
	displayName   string // original HostSpec.Name for diagnostics
	maxConcurrent int    // HostSpec.MaxConcurrent when kind == hostConstraintNamed
}

func resolveHostConstraint(cfg Config, requested string) hostConstraint {
	req := strings.TrimSpace(requested)
	if req == "" || strings.EqualFold(req, "inherit") {
		return hostConstraint{kind: hostConstraintNone}
	}
	if strings.EqualFold(req, "auto") {
		if len(cfg.Hosts) == 0 {
			return hostConstraint{kind: hostConstraintNone}
		}
		return hostConstraint{kind: hostConstraintAuto}
	}
	for _, h := range cfg.Hosts {
		if strings.EqualFold(h.Name, req) || strings.EqualFold(h.Target, req) {
			if h.MaxConcurrent <= 0 {
				return hostConstraint{kind: hostConstraintNone}
			}
			return hostConstraint{
				kind:          hostConstraintNamed,
				hostKey:       strings.ToLower(h.Name),
				displayName:   h.Name,
				maxConcurrent: h.MaxConcurrent,
			}
		}
	}
	return hostConstraint{kind: hostConstraintNone}
}

// detectSlotDeadlockLocked checks via fixed-point progressability analysis whether the caller
// (self if already queued, or a candidate waiter with parentID/hostSpec) can never acquire a
// slot because all holders of its required global or host pool are themselves transitively
// blocked waiting for slots. Caller must hold m.mu.
func (m *Manager) detectSlotDeadlockLocked(cfg Config, runningCount int, self *slotWaiter, parentID, hostSpec string) error {
	if runningCount <= 0 {
		return nil
	}

	type runningInst struct {
		hostKey string
	}
	running := make(map[string]runningInst, len(m.instances))
	for id, inst := range m.instances {
		inst.mu.Lock()
		active := inst.running && !inst.closed
		hKey := strings.ToLower(strings.TrimSpace(inst.hostName))
		inst.mu.Unlock()
		if active {
			running[id] = runningInst{hostKey: hKey}
		}
	}

	candidate := self
	if candidate == nil {
		candidate = &slotWaiter{parentID: parentID, hostSpec: hostSpec}
	}

	waitersByParent := make(map[string][]*slotWaiter, len(m.slotWaiters)+1)
	addWaiter := func(w *slotWaiter) {
		pid := strings.TrimSpace(w.parentID)
		if pid == "" || strings.EqualFold(pid, jobs.RootAgentID) {
			return
		}
		if _, isRunning := running[pid]; isRunning {
			waitersByParent[pid] = append(waitersByParent[pid], w)
		}
	}
	for _, w := range m.slotWaiters {
		addWaiter(w)
	}
	if self == nil {
		addWaiter(candidate)
	}
	if len(waitersByParent) == 0 {
		return nil
	}

	hostCounts := m.activeHostCountsLocked()
	progressable := make(map[string]bool, len(running))
	for id := range running {
		if _, blocked := waitersByParent[id]; !blocked {
			progressable[id] = true
		}
	}

	canWaiterProgress := func(w *slotWaiter) bool {
		if runningCount >= cfg.MaxConcurrent && m.inFlight == 0 && len(progressable) == 0 {
			return false
		}
		hc := resolveHostConstraint(cfg, w.hostSpec)
		switch hc.kind {
		case hostConstraintNone:
			return true
		case hostConstraintNamed:
			if checkHostCapacity(hostCounts[hc.hostKey], hc.maxConcurrent) || m.hostInFlight[hc.hostKey] > 0 {
				return true
			}
			for id := range progressable {
				if running[id].hostKey == hc.hostKey {
					return true
				}
			}
			return false
		case hostConstraintAuto:
			for _, h := range cfg.Hosts {
				hKey := strings.ToLower(h.Name)
				if checkHostCapacity(hostCounts[hKey], h.MaxConcurrent) || m.hostInFlight[hKey] > 0 {
					return true
				}
				for id := range progressable {
					if running[id].hostKey == hKey {
						return true
					}
				}
			}
			return false
		default:
			return true
		}
	}

	for {
		changed := false
		for pid, ws := range waitersByParent {
			if progressable[pid] {
				continue
			}
			allOK := true
			for _, w := range ws {
				if !canWaiterProgress(w) {
					allOK = false
					break
				}
			}
			if allOK {
				progressable[pid] = true
				changed = true
			}
		}
		if !changed {
			break
		}
	}

	if canWaiterProgress(candidate) {
		return nil
	}

	if runningCount >= cfg.MaxConcurrent && m.inFlight == 0 && len(progressable) == 0 {
		return fmt.Errorf("subagent slot deadlock detected: all %d/%d running subagent(s) are waiting for a free slot (increase subagents.maxConcurrent)", runningCount, cfg.MaxConcurrent)
	}
	hc := resolveHostConstraint(cfg, candidate.hostSpec)
	switch hc.kind {
	case hostConstraintNamed:
		return fmt.Errorf("subagent slot deadlock detected: host %q (%d/%d running) is held by waiting subagent(s) (increase subagents.hosts[].maxConcurrent)", hc.displayName, hostCounts[hc.hostKey], hc.maxConcurrent)
	case hostConstraintAuto:
		return errors.New("subagent slot deadlock detected: all configured subagents.hosts pool slots are held by waiting subagent(s) (increase subagents.hosts[].maxConcurrent)")
	default:
		return fmt.Errorf("subagent slot deadlock detected: all %d/%d running subagent(s) are waiting for a free slot (increase subagents.maxConcurrent)", runningCount, cfg.MaxConcurrent)
	}
}

func (m *Manager) computeHostKeyLocked(chosenHost resolvedHost) string {
	hostKey := strings.ToLower(strings.TrimSpace(chosenHost.name))
	if hostKey == "" {
		if rootRemote := m.rootSess.Remote(); rootRemote != nil {
			if t, ok := rootRemote.Target(); ok {
				hostKey = strings.ToLower(strings.TrimSpace(t.Host))
			}
		}
		if hostKey == "" {
			hostKey = "local"
		}
	}
	return hostKey
}

// acquireInvokeSlot atomically checks disposal, resolves host capacity, and reserves a global +
// per-host concurrency slot. When waitForSlot is false (default), it fails fast when full.
// When waitForSlot is true, it queues in FIFO order until capacity opens, ctx is cancelled,
// Manager is disposed, or a nested-subagent slot deadlock is detected.
func (m *Manager) acquireInvokeSlot(ctx context.Context, cfg Config, spec InvokeSpec, waitForSlot bool) (resolvedHost, string, []ExtraChildToolProvider, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var waiter *slotWaiter
	defer func() {
		if waiter != nil {
			m.mu.Lock()
			m.removeSlotWaiterLocked(waiter)
			m.notifySlotWaitersLocked()
			m.mu.Unlock()
		}
	}()

	firstIter := true
	for {
		if !firstIter {
			cfg = m.Config()
			if spec.WaitForSlot == nil {
				waitForSlot = cfg.WaitForSlot
			}
		}
		firstIter = false

		m.mu.Lock()
		if m.disposed {
			m.mu.Unlock()
			return resolvedHost{}, "", nil, errors.New("subagent manager is disposed")
		}
		if spec.ParentID != "" && !strings.EqualFold(spec.ParentID, jobs.RootAgentID) {
			parent, ok := m.instances[spec.ParentID]
			parentDead := !ok
			if ok {
				parent.mu.Lock()
				parentDead = parent.closed || parent.killed || parent.suppressParentNotify
				parent.mu.Unlock()
			}
			if parentDead {
				m.mu.Unlock()
				return resolvedHost{}, "", nil, fmt.Errorf("parent subagent %s is no longer active", spec.ParentID)
			}
		}

		runningCount := m.runningSlotCountLocked()
		var chosenHost resolvedHost
		var capErr error

		if runningCount >= cfg.MaxConcurrent {
			capErr = fmt.Errorf("subagent concurrency limit reached (%d/%d running)", runningCount, cfg.MaxConcurrent)
		} else if waitForSlot && !m.isFirstEligibleWaiterLocked(cfg, waiter, runningCount) {
			// Another earlier waiter is eligible; yield and wait for it to claim the slot.
			capErr = fmt.Errorf("subagent concurrency limit reached (%d/%d running)", runningCount, cfg.MaxConcurrent)
		} else {
			h, hostErr := m.resolveHostLocked(cfg, spec.Host)
			if hostErr != nil {
				if !waitForSlot || !errors.Is(hostErr, errHostAtCapacity) {
					m.mu.Unlock()
					return resolvedHost{}, "", nil, hostErr
				}
				capErr = hostErr
			} else {
				chosenHost = h
			}
		}

		if capErr == nil {
			hostKey := m.computeHostKeyLocked(chosenHost)
			m.inFlight++
			if m.hostInFlight == nil {
				m.hostInFlight = make(map[string]int)
			}
			m.hostInFlight[hostKey]++
			extraProviders := append([]ExtraChildToolProvider(nil), m.extraProviders...)
			if waiter != nil {
				m.removeSlotWaiterLocked(waiter)
				waiter = nil
				// If additional slots remain free, wake the next waiter in line.
				m.notifySlotWaitersLocked()
			}
			m.mu.Unlock()
			return chosenHost, hostKey, extraProviders, nil
		}

		if !waitForSlot {
			m.mu.Unlock()
			return resolvedHost{}, "", nil, capErr
		}

		if dlErr := m.detectSlotDeadlockLocked(cfg, runningCount, waiter, spec.ParentID, spec.Host); dlErr != nil {
			m.mu.Unlock()
			return resolvedHost{}, "", nil, dlErr
		}

		if waiter == nil {
			waiter = &slotWaiter{
				parentID: spec.ParentID,
				hostSpec: spec.Host,
				ch:       make(chan struct{}, 1),
			}
			m.slotWaiters = append(m.slotWaiters, waiter)
		}
		waitCh := waiter.ch
		m.mu.Unlock()

		select {
		case <-waitCh:
			continue
		case <-ctx.Done():
			return resolvedHost{}, "", nil, fmt.Errorf("subagent waitForSlot cancelled: %w", ctx.Err())
		}
	}
}

// acquireTurnSlot acquires a concurrency slot for a follow-up turn on an already-registered
// idle subagent (woken via send_message / inbox) and atomically sets inst.running = true
// under m.mu so woken idle subagents never bypass subagents.maxConcurrent or per-host caps.
func (m *Manager) acquireTurnSlot(ctx context.Context, inst *subagentInstance) error {
	if ctx == nil {
		ctx = context.Background()
	}

	var waiter *slotWaiter
	defer func() {
		if waiter != nil {
			m.mu.Lock()
			m.removeSlotWaiterLocked(waiter)
			m.notifySlotWaitersLocked()
			m.mu.Unlock()
		}
	}()

	notifiedWaiting := false
	for {
		cfg := m.Config()

		m.mu.Lock()
		if m.disposed {
			m.mu.Unlock()
			return errors.New("subagent manager is disposed")
		}
		inst.mu.Lock()
		inactive := inst.closed || inst.killed || inst.suppressParentNotify
		alreadyRunning := inst.running
		hostName := inst.hostName
		parentID := inst.parentID
		if !inactive && alreadyRunning {
			inst.inFlightTools = 0
			inst.steerInterrupted = false
			inst.verdict = nil
		}
		inst.mu.Unlock()
		if inactive {
			m.mu.Unlock()
			return errors.New("subagent is no longer active")
		}
		if alreadyRunning {
			m.mu.Unlock()
			return nil
		}

		runningCount := m.runningSlotCountLocked()
		canRun := runningCount < cfg.MaxConcurrent && m.isFirstEligibleWaiterLocked(cfg, waiter, runningCount)
		if canRun && strings.TrimSpace(hostName) != "" {
			if _, hostErr := m.resolveHostLocked(cfg, hostName); hostErr != nil && errors.Is(hostErr, errHostAtCapacity) {
				canRun = false
			}
		}

		if canRun {
			inst.mu.Lock()
			if inst.closed || inst.killed || inst.suppressParentNotify {
				inst.mu.Unlock()
				m.mu.Unlock()
				return errors.New("subagent is no longer active")
			}
			inst.running = true
			inst.inFlightTools = 0
			inst.steerInterrupted = false
			inst.verdict = nil
			inst.mu.Unlock()

			if waiter != nil {
				m.removeSlotWaiterLocked(waiter)
				waiter = nil
			}
			m.notifySlotWaitersLocked()
			m.mu.Unlock()
			return nil
		}

		if waiter == nil {
			waiter = &slotWaiter{
				parentID: parentID,
				hostSpec: hostName,
				ch:       make(chan struct{}, 1),
			}
			m.slotWaiters = append(m.slotWaiters, waiter)
		}
		waitCh := waiter.ch
		m.mu.Unlock()

		if !notifiedWaiting && inst.handle != nil {
			notifiedWaiting = true
			inst.handle.Update(func(j *jobs.Job) {
				j.StateDetail = "waiting for slot"
			})
		}

		select {
		case <-waitCh:
			continue
		case <-ctx.Done():
			return fmt.Errorf("subagent turn wait cancelled: %w", ctx.Err())
		}
	}
}
