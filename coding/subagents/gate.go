package subagents

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrNoCapacity is returned when a hard route has no free slot. Callers must
// queue the task instead of falling back to another route.
var ErrNoCapacity = errors.New("capacity gate: no free slot on any eligible route")

// Lease is a capacity reservation on one route. Release is conditional on
// the exact Lease ID, so duplicate or stale terminal events release nothing.
// In shared-authority mode, TaskID/BatchID name the pre-registered ledger
// rows created transactionally at acquire time.
type Lease struct {
	ID         string
	RouteName  string
	RunID      string
	TaskID     string
	BatchID    string
	Attempt    int
	Counted    bool // false for capacityMode "none" routes (no cap enforced)
	AcquiredAt time.Time
}

// Gate is the capacity gate: one authority for route selection, lease
// acquisition/release, and per-route metrics. It is in-process and
// single-root in this phase; the shared-file ledger (Phase 3) moves the
// same acquire/release semantics behind a shared store.
type Gate struct {
	mu              sync.Mutex
	routes          []RouteSpec // hard routes only, in configured order
	uncapped        map[string]RouteSpec
	leadRoute       string
	leadSubagentMax int
	strategy        string // "round-robin" (default), "utilization", or "most-free"
	globalMax       int
	active          map[string]int // route name -> counted active leases (local mirror in shared mode)
	leases          map[string]*Lease
	cursor          int // index into routes (worker routes only) for tie-breaking
	seq             uint64
	dispatchedTotal int
	releasedByReason map[string]int
	// shared is the shared-authority ledger (sharedLedgerPath). When set,
	// acquire/release decisions are made transactionally against it so
	// multiple roots on one host count against one pool.
	shared *Ledger
	token  string // per-process lease ID prefix in shared mode
}

// NewGate builds a gate from a parsed Config. Hard routes come from
// EffectiveRoutes; capacityMode "none" routes are kept for uncapped launches
// but never participate in free-slot selection.
func NewGate(cfg Config) *Gate {
	g := &Gate{
		uncapped:         make(map[string]RouteSpec),
		leadRoute:        cfg.CapacityGate.LeadRoute,
		leadSubagentMax:  cfg.CapacityGate.LeadSubagentMaxOrDefault(),
		strategy:         cfg.CapacityGate.StrategyOrDefault(),
		globalMax:        cfg.MaxConcurrent,
		active:           make(map[string]int),
		leases:           make(map[string]*Lease),
		releasedByReason: make(map[string]int),
	}
	for _, r := range cfg.EffectiveRoutes() {
		if r.IsHard() {
			g.routes = append(g.routes, r)
		} else {
			g.uncapped[r.Name] = r
		}
	}
	return g
}

// workerRoutes returns hard routes excluding the lead route, in configured
// order. The lead route is reserved and never participates in worker
// selection. Single-route setups (one machine, no separate worker pool)
// fall back to all hard routes: excluding the lead would leave bulk
// placement with no candidates at all, and a user with one engine has
// opted out of lead protection by having nowhere else to send work.
func (g *Gate) workerRoutes() []RouteSpec {
	out := make([]RouteSpec, 0, len(g.routes))
	for _, r := range g.routes {
		if r.Name != g.leadRoute {
			out = append(out, r)
		}
	}
	if len(out) == 0 && len(g.routes) > 0 {
		return g.routes
	}
	return out
}

// Route returns the hard or uncapped route by name.
func (g *Gate) Route(name string) (RouteSpec, bool) {
	for _, r := range g.routes {
		if r.Name == name {
			return r, true
		}
	}
	r, ok := g.uncapped[name]
	return r, ok
}

// AcquireWorker selects a worker route by the gate strategy: count-based
// round-robin by default (fewest active leases, so routes stay within one
// count of each other), lowest active/maxConcurrent under "utilization", or
// largest absolute free count under "most-free". Ties break by the
// round-robin cursor. When provider is non-empty, only routes serving that
// provider are candidates — the model pins placement, so a request naming
// another provider's model is never placed on a mismatched route. Returns
// ErrNoCapacity when every eligible route is full or the global cap is
// reached; a plain error when no worker route serves the provider at all.
// The lead route is never a candidate (named rule: bulk placement excludes
// leadRoute; only an explicit pin may use it) — except in single-route
// setups, where excluding it would leave no candidates at all.
// EnableShared switches the gate to shared-authority mode: acquire and
// release decisions are made transactionally against the shared ledger so
// multiple roots on one host count against one pool. The in-memory counts
// become a local mirror used for metrics only.
func (g *Gate) EnableShared(l *Ledger) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shared != nil {
		return
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	g.token = hex.EncodeToString(b[:])
	g.shared = l
}

// sharedAcquire reserves a slot transactionally in the shared ledger.
// Caller must hold g.mu.
func (g *Gate) sharedAcquire(route RouteSpec, attempt int, leadCap int) (*Lease, error) {
	g.seq++
	leaseID := fmt.Sprintf("lease-%s-%d", g.token, g.seq)
	runID := fmt.Sprintf("run-%s-%d", g.token, g.seq)
	taskID := fmt.Sprintf("task-%s-%d", g.token, g.seq)
	batchID := fmt.Sprintf("batch-%s-%d", g.token, g.seq)
	ok, err := g.shared.TryAcquireLease(leaseID, runID, taskID, batchID, "", route.Name, route.MaxConcurrent, g.globalMax, leadCap)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNoCapacity
	}
	lease := &Lease{
		ID:         leaseID,
		RouteName:  route.Name,
		RunID:      runID,
		TaskID:     taskID,
		BatchID:    batchID,
		Attempt:    attempt,
		Counted:    true,
		AcquiredAt: time.Now(),
	}
	g.leases[lease.ID] = lease
	g.active[route.Name]++
	g.dispatchedTotal++
	return lease, nil
}

// selectWorkerLocked picks a worker by the gate strategy against the given
// active counts. Caller must hold g.mu. Returns -1 when all are full.
func (g *Gate) selectWorkerLocked(workers []RouteSpec, active map[string]int) int {
	// Scan in cursor order so ties break by the round-robin cursor.
	// "round-robin" (default) picks the fewest active leases, keeping
	// routes within one count of each other; "utilization" ranks by
	// active/maxConcurrent; "most-free" ranks by absolute free count.
	// Full routes are skipped in every strategy.
	best := -1
	bestFree := 0
	for offset := range workers {
		idx := (g.cursor + offset) % len(workers)
		r := workers[idx]
		free := r.MaxConcurrent - active[r.Name]
		if free <= 0 {
			continue
		}
		if best < 0 {
			best, bestFree = idx, free
			continue
		}
		cur := workers[best]
		switch g.strategy {
		case "most-free":
			if free > bestFree {
				best, bestFree = idx, free
			}
		case "utilization":
			if active[r.Name]*cur.MaxConcurrent < active[cur.Name]*r.MaxConcurrent {
				best, bestFree = idx, free
			}
		default: // round-robin: fewest active
			if active[r.Name] < active[cur.Name] {
				best, bestFree = idx, free
			}
		}
	}
	return best
}

// AcquireWorkerAllowlist reserves a worker slot on one of the allowed
// routes only, using the same strategy (fewest active / utilization /
// most-free) over the allowlist. Routes outside the allowlist are never
// picked, even when idle — an allowlist is a hard boundary, not a
// preference. The allowlist order is preserved for tie-breaking.
func (g *Gate) AcquireWorkerAllowlist(runID string, attempt int, provider string, allowed []RouteSpec) (*Lease, error) {
	return g.acquireWorkerFiltered(runID, attempt, provider, allowed)
}

func (g *Gate) AcquireWorker(runID string, attempt int, provider string) (*Lease, error) {
	return g.acquireWorkerFiltered(runID, attempt, provider, nil)
}

func (g *Gate) acquireWorkerFiltered(runID string, attempt int, provider string, allowed []RouteSpec) (*Lease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	workers := g.workerRoutes()
	if len(allowed) > 0 {
		// Preserve allowlist order; use the gate's canonical route specs
		// and skip the lead route — an allowlist of only non-worker
		// routes is an empty candidate set below.
		filtered := make([]RouteSpec, 0, len(allowed))
		for _, r := range allowed {
			if canonical, ok := g.Route(r.Name); ok && r.Name != g.leadRoute {
				filtered = append(filtered, canonical)
			}
		}
		workers = filtered
	}
	if provider != "" {
		filtered := workers[:0:0]
		for _, r := range workers {
			if r.Provider == provider {
				filtered = append(filtered, r)
			}
		}
		if len(filtered) == 0 {
			return nil, fmt.Errorf("capacity gate: no worker route serves provider %q", provider)
		}
		workers = filtered
	}
	if len(workers) == 0 {
		return nil, errors.New("capacity gate: no worker routes configured")
	}
	active := g.active
	if g.shared != nil {
		// Shared authority: select against the shared counts, not this
		// root's mirror. Fail closed when the store is unreadable.
		snap, err := g.shared.ActiveLeasesAll()
		if err != nil {
			return nil, err
		}
		active = snap
	}
	if g.globalMax > 0 {
		total := 0
		for _, n := range active {
			total += n
		}
		if total >= g.globalMax {
			return nil, ErrNoCapacity
		}
	}
	best := g.selectWorkerLocked(workers, active)
	if best < 0 {
		return nil, ErrNoCapacity
	}
	chosen := workers[best]
	g.cursor = (best + 1) % len(workers)
	if g.shared != nil {
		return g.sharedAcquire(chosen, attempt, 0)
	}
	return g.acquireLocked(chosen, runID, attempt), nil
}

// AcquireLead reserves one subagent slot on the lead route, enforcing
// leadSubagentMax. Returns ErrNoCapacity when the lead subagent cap is hit.
func (g *Gate) AcquireLead(runID string, attempt int) (*Lease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.leadRoute == "" {
		return nil, errors.New("capacity gate: no lead route configured")
	}
	var route RouteSpec
	found := false
	for _, r := range g.routes {
		if r.Name == g.leadRoute {
			route, found = r, true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("capacity gate: lead route %q is not a hard route", g.leadRoute)
	}
	if g.shared != nil {
		// Both caps bind in the shared transaction: route cap and
		// leadSubagentMax.
		return g.sharedAcquire(route, attempt, g.leadSubagentMax)
	}
	// Both caps bind: the lead-subagent cap (1 by default) and the route's
	// own maxConcurrent. Neither may be ignored because of the other.
	if g.active[route.Name] >= g.leadSubagentMax || g.active[route.Name] >= route.MaxConcurrent {
		return nil, ErrNoCapacity
	}
	if g.globalMax > 0 && g.totalActiveLocked() >= g.globalMax {
		return nil, ErrNoCapacity
	}
	return g.acquireLocked(route, runID, attempt), nil
}

// AcquireRoute reserves one slot on a named route: hard routes enforce free
// count and the global cap; "none" routes launch uncapped.
func (g *Gate) AcquireRoute(routeName, runID string, attempt int) (*Lease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.routes {
		if r.Name == routeName {
			if g.shared != nil {
				return g.sharedAcquire(r, attempt, 0)
			}
			if g.active[r.Name] >= r.MaxConcurrent {
				return nil, ErrNoCapacity
			}
			if g.globalMax > 0 && g.totalActiveLocked() >= g.globalMax {
				return nil, ErrNoCapacity
			}
			return g.acquireLocked(r, runID, attempt), nil
		}
	}
	if r, ok := g.uncapped[routeName]; ok {
		return g.newLeaseLocked(r, runID, attempt, false), nil
	}
	return nil, fmt.Errorf("capacity gate: unknown route %q", routeName)
}

// AcquireUncapped records a launch on a capacityMode "none" route without
// enforcing any cap. The returned lease releases as a no-op.
func (g *Gate) AcquireUncapped(routeName, runID string, attempt int) (*Lease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.uncapped[routeName]
	if !ok {
		return nil, fmt.Errorf("capacity gate: route %q is not an uncapped route", routeName)
	}
	return g.newLeaseLocked(r, runID, attempt, false), nil
}

func (g *Gate) acquireLocked(route RouteSpec, runID string, attempt int) *Lease {
	lease := g.newLeaseLocked(route, runID, attempt, true)
	g.active[route.Name]++
	return lease
}

func (g *Gate) newLeaseLocked(route RouteSpec, runID string, attempt int, counted bool) *Lease {
	g.seq++
	lease := &Lease{
		ID:         fmt.Sprintf("lease-%d", g.seq),
		RouteName:  route.Name,
		RunID:      runID,
		Attempt:    attempt,
		Counted:    counted,
		AcquiredAt: time.Now(),
	}
	g.leases[lease.ID] = lease
	g.dispatchedTotal++
	return lease
}

func (g *Gate) totalActiveLocked() int {
	total := 0
	for _, n := range g.active {
		total += n
	}
	return total
}

// Release releases exactly one lease, identified by its ID. Returns false
// for unknown or already-released IDs, so duplicate terminal events cannot
// decrement another attempt's slot.
func (g *Gate) Release(leaseID, reason string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	lease, ok := g.leases[leaseID]
	if !ok {
		return false
	}
	delete(g.leases, leaseID)
	if lease.Counted {
		if g.active[lease.RouteName] > 0 {
			g.active[lease.RouteName]--
		}
		if g.shared != nil {
			// Conditional release in the shared store: a second or stale
			// release is a no-op there too.
			_, _ = g.shared.ReleaseLease(lease.ID, reason)
		}
	}
	if reason == "" {
		reason = "released"
	}
	g.releasedByReason[reason]++
	return true
}

// Active returns the counted active leases on a route. In shared mode the
// count comes from the shared ledger so other roots' leases are included;
// the local mirror is only a fallback when the store is unreadable.
func (g *Gate) Active(routeName string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shared != nil {
		if n, err := g.shared.ActiveLeases(routeName); err == nil {
			return n
		}
	}
	return g.active[routeName]
}

// Free returns free slots on a hard route (negative when over cap).
func (g *Gate) Free(routeName string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.routes {
		if r.Name == routeName {
			return r.MaxConcurrent - g.active[routeName]
		}
	}
	return 0
}

// Metrics returns cumulative dispatched and released-by-reason counts.
func (g *Gate) Metrics() (dispatched int, released map[string]int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.releasedByReason))
	for k, v := range g.releasedByReason {
		out[k] = v
	}
	return g.dispatchedTotal, out
}