package subagents

import (
	"errors"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
)

func gateCfg(routes []RouteSpec, leadRoute string, leadMax, globalMax int) Config {
	cfg := DefaultConfig()
	cfg.MaxConcurrent = globalMax
	cfg.CapacityGate = CapacityGateConfig{
		Enabled:         true,
		LeadRoute:       leadRoute,
		LeadSubagentMax: leadMax,
		Routes:          routes,
	}
	return cfg
}

func hardRoute(name string, cap int) RouteSpec {
	return RouteSpec{Name: name, Provider: name, Target: "local", MaxConcurrent: cap, CapacityMode: CapacityHard}
}

func TestGateRoundRobinEqualFree(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws224", 4), hardRoute("ws226", 4),
	}, "", 1, 20))
	want := []string{"ws222", "ws224", "ws226", "ws222"}
	for i, w := range want {
		lease, err := g.AcquireWorker("run", i+1, "")
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if lease.RouteName != w {
			t.Fatalf("acquire %d route = %s, want %s", i, lease.RouteName, w)
		}
	}
}

func TestGateSkipAheadToEmptierWorker(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws224", 4), hardRoute("ws226", 4),
	}, "", 1, 20))
	// Cursor is on ws222 (busy: 1 free), but ws224/ws226 have 2 free each.
	// Tie between ws224 and ws226 breaks by cursor order: ws224 wins.
	g.active["ws222"] = 3
	g.active["ws224"] = 2
	g.active["ws226"] = 2
	lease, err := g.AcquireWorker("next", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if lease.RouteName != "ws224" {
		t.Fatalf("route = %s, want ws224 (cursor tie-break)", lease.RouteName)
	}
	// Now ws226 is strictly emptier than the cursor route ws222.
	g.active["ws222"] = 3
	g.active["ws224"] = 3
	g.active["ws226"] = 1
	lease, err = g.AcquireWorker("next2", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if lease.RouteName != "ws226" {
		t.Fatalf("route = %s, want ws226 (skip ahead to emptiest)", lease.RouteName)
	}
}

// Count-based round-robin (default): routes stay within one count of each
// other regardless of cap asymmetry. Six acquires on caps 4/6/6 land
// exactly 2/2/2, in config order.
func TestGateRoundRobinBalancesCounts(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws224", 6), hardRoute("ws226", 6),
	}, "", 1, 20))
	want := []string{"ws222", "ws224", "ws226", "ws222", "ws224", "ws226"}
	for i, w := range want {
		lease, err := g.AcquireWorker("r", i, "")
		if err != nil {
			t.Fatal(err)
		}
		if lease.RouteName != w {
			t.Fatalf("acquire %d route = %s, want %s (count round-robin)", i, lease.RouteName, w)
		}
	}
	// A route at cap is skipped; the others keep alternating.
	g.active["ws222"] = 4 // at cap
	g.active["ws224"] = 2
	g.active["ws226"] = 2
	lease, err := g.AcquireWorker("r", 7, "")
	if err != nil {
		t.Fatal(err)
	}
	if lease.RouteName == "ws222" {
		t.Fatal("round-robin picked a route at cap")
	}
}

// Utilization ranks by active/maxConcurrent instead of raw count.
func TestGateUtilizationBalancesRatios(t *testing.T) {
	cfg := gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws224", 6), hardRoute("ws226", 6),
	}, "", 1, 20)
	cfg.CapacityGate.Strategy = "utilization"
	g := NewGate(cfg)
	counts := map[string]int{}
	for i := 0; i < 6; i++ {
		lease, err := g.AcquireWorker("r", i, "")
		if err != nil {
			t.Fatal(err)
		}
		counts[lease.RouteName]++
	}
	if counts["ws222"] == 0 || counts["ws222"] > 2 {
		t.Fatalf("ws222 count = %d under utilization, want 1-2: %v", counts["ws222"], counts)
	}
}

// "most-free" preserves the legacy greedy behavior when explicitly selected.
func TestGateMostFreeStrategyLegacy(t *testing.T) {
	cfg := gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws224", 6), hardRoute("ws226", 6),
	}, "", 1, 20)
	cfg.CapacityGate.Strategy = "most-free"
	g := NewGate(cfg)
	want := []string{"ws224", "ws226"}
	for i, w := range want {
		lease, err := g.AcquireWorker("r", i, "")
		if err != nil {
			t.Fatal(err)
		}
		if lease.RouteName != w {
			t.Fatalf("acquire %d route = %s, want %s (most-free)", i, lease.RouteName, w)
		}
	}
}

// resolveGateModel must never fall back across providers: a lease on one
// route must not silently run another route's model.
func TestResolveGateModelStrictProvider(t *testing.T) {
	cfg := DefaultConfig()
	parent := &ai.Model{ID: "faux-1", ProviderMeta: ai.ProviderMetadata{ProviderID: "faux-sub"}}
	route := RouteSpec{Name: "ws224", Provider: "faux-sub", Model: "faux-1"}

	// Bare ID pins to the route provider and matches the parent exactly.
	m, err := resolveGateModel(nil, cfg, "research", "faux-1", "", route, parent)
	if err != nil || m != parent {
		t.Fatalf("bare ID: m=%v err=%v, want parent", m, err)
	}
	// Empty request falls through to the route model, then the parent.
	m, err = resolveGateModel(nil, cfg, "research", "", "", route, parent)
	if err != nil || m != parent {
		t.Fatalf("route model: m=%v err=%v, want parent", m, err)
	}
	// A candidate naming a different provider is an error, not a fallback.
	if _, err := resolveGateModel(nil, cfg, "research", "ws222/faux-1", "", route, parent); err == nil {
		t.Fatal("wrong-provider candidate: want error")
	}
	// Inherit with a parent on another provider is an error.
	other := &ai.Model{ID: "faux-1", ProviderMeta: ai.ProviderMetadata{ProviderID: "ws222"}}
	if _, err := resolveGateModel(nil, cfg, "research", "", "", RouteSpec{Name: "ws224", Provider: "faux-sub"}, other); err == nil {
		t.Fatal("cross-provider inherit: want error")
	}
	// Unknown model on the right provider (no runtime) is an error.
	if _, err := resolveGateModel(nil, cfg, "research", "nope-1", "", route, parent); err == nil {
		t.Fatal("unknown model: want error")
	}
}

// A provider pin filters candidates before placement: every acquire for
// ws224 lands on ws224, fills it, then reports ErrNoCapacity instead of
// spilling onto a route whose provider cannot serve the model.
func TestGateProviderFilterPinsPlacement(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws224", 6), hardRoute("ws226", 6),
	}, "", 1, 20))
	for i := 0; i < 6; i++ {
		lease, err := g.AcquireWorker("r", i, "ws224")
		if err != nil {
			t.Fatal(err)
		}
		if lease.RouteName != "ws224" {
			t.Fatalf("acquire %d route = %s, want ws224 (provider filter)", i, lease.RouteName)
		}
	}
	if _, err := g.AcquireWorker("r", 7, "ws224"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("err = %v, want ErrNoCapacity when the only serving route is full", err)
	}
	if _, err := g.AcquireWorker("r", 8, "no-such-provider"); err == nil || errors.Is(err, ErrNoCapacity) {
		t.Fatalf("err = %v, want a no-serving-route error (not ErrNoCapacity)", err)
	}
	// Unfiltered acquires still round-robin across all workers.
	lease, err := g.AcquireWorker("r", 9, "")
	if err != nil {
		t.Fatal(err)
	}
	if lease.RouteName == "ws224" {
		t.Fatal("unfiltered acquire picked the full ws224")
	}
}

// Bulk placement never uses the lead route while workers have free slots,
// even when the lead route is completely idle.
func TestGateBulkPlacementNeverUsesLeadRoute(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws224", 6), hardRoute("ws227", 4),
	}, "ws227", 1, 20))
	for i := 0; i < 10; i++ {
		lease, err := g.AcquireWorker("r", i, "")
		if err != nil {
			t.Fatal(err)
		}
		if lease.RouteName == "ws227" {
			t.Fatalf("bulk acquire %d placed on lead route ws227", i)
		}
	}
	if _, err := g.AcquireWorker("r", 11, ""); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("err = %v, want ErrNoCapacity once workers are full (lead stays reserved)", err)
	}
	if g.Active("ws227") != 0 {
		t.Fatalf("lead route active = %d, want 0", g.Active("ws227"))
	}
}

// Single-route setups: when the only route is also the lead route, bulk
// placement falls back to it instead of failing with no candidates.
func TestGateSingleRouteLeadFallback(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("solo", 20),
	}, "solo", 1, 20))
	for i := 0; i < 3; i++ {
		lease, err := g.AcquireWorker("r", i, "")
		if err != nil {
			t.Fatalf("single-route acquire %d: %v", i, err)
		}
		if lease.RouteName != "solo" {
			t.Fatalf("route = %s, want solo", lease.RouteName)
		}
	}
	if g.Active("solo") != 3 {
		t.Fatalf("active = %d, want 3", g.Active("solo"))
	}
}

// Shared authority: two gates on one ledger count against one pool.
// Gate A filling the route leaves no room for gate B, and B's Hosts
// view sees A's leases.
func TestGateSharedAuthorityAcrossRoots(t *testing.T) {
	l, err := OpenLedger(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	mk := func() *Gate {
		g := NewGate(gateCfg([]RouteSpec{
			hardRoute("ws224", 2),
		}, "", 1, 20))
		g.EnableShared(l)
		return g
	}
	a, b := mk(), mk()
	for i := 0; i < 2; i++ {
		if _, err := a.AcquireWorker("a", i, ""); err != nil {
			t.Fatalf("gate A acquire %d: %v", i, err)
		}
	}
	if _, err := b.AcquireWorker("b", 1, ""); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("gate B acquire err = %v, want ErrNoCapacity (A holds both slots)", err)
	}
	if got := b.Active("ws224"); got != 2 {
		t.Fatalf("gate B sees active = %d, want 2 (shared counts)", got)
	}
	// A release frees a slot for B.
	leases := a.leases
	for _, lease := range leases {
		if a.Release(lease.ID, "turn_complete") {
			break
		}
	}
	lease, err := b.AcquireWorker("b", 2, "")
	if err != nil {
		t.Fatalf("gate B acquire after A release: %v", err)
	}
	if lease.RouteName != "ws224" {
		t.Fatalf("route = %s, want ws224", lease.RouteName)
	}
}

func TestGateNoCapacityWhenAllFull(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{hardRoute("only", 2)}, "", 1, 20))
	for i := 0; i < 2; i++ {
		if _, err := g.AcquireWorker("r", i, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.AcquireWorker("r", 3, ""); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("err = %v, want ErrNoCapacity", err)
	}
}

func TestGateGlobalCap(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("a", 6), hardRoute("b", 6),
	}, "", 1, 3))
	for i := 0; i < 3; i++ {
		if _, err := g.AcquireWorker("r", i, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.AcquireWorker("r", 4, ""); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("err = %v, want ErrNoCapacity at global cap", err)
	}
}

func TestGateLeadReserve(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws227", 4),
	}, "ws227", 1, 20))
	if _, err := g.AcquireLead("rev", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := g.AcquireLead("rev2", 1); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("second lead lease err = %v, want ErrNoCapacity", err)
	}
	// Worker selection must never pick the lead route.
	for i := 0; i < 4; i++ {
		lease, err := g.AcquireWorker("w", i, "")
		if err != nil {
			t.Fatal(err)
		}
		if lease.RouteName == "ws227" {
			t.Fatalf("worker acquire picked lead route ws227")
		}
	}
}

func TestGateLeadMaxTwo(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws227", 4),
	}, "ws227", 2, 20))
	for i := 0; i < 2; i++ {
		if _, err := g.AcquireLead("rev", i); err != nil {
			t.Fatalf("lead lease %d: %v", i, err)
		}
	}
	if _, err := g.AcquireLead("rev", 3); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("third lead lease err = %v, want ErrNoCapacity", err)
	}
}

func TestGateLeadRouteCapBindsToo(t *testing.T) {
	// leadSubagentMax 2 must not override the route's own maxConcurrent of 1.
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws227", 1),
	}, "ws227", 2, 20))
	if _, err := g.AcquireLead("rev", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := g.AcquireLead("rev", 2); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("second lead lease err = %v, want ErrNoCapacity (route cap 1)", err)
	}
}

func TestGateReleaseIdempotent(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{hardRoute("only", 2)}, "", 1, 20))
	lease, err := g.AcquireWorker("r", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if !g.Release(lease.ID, "turn_complete") {
		t.Fatal("first release returned false")
	}
	if g.Active("only") != 0 {
		t.Fatalf("active = %d after release, want 0", g.Active("only"))
	}
	if g.Release(lease.ID, "turn_complete") {
		t.Fatal("duplicate release returned true")
	}
	if g.Active("only") != 0 {
		t.Fatalf("active = %d after duplicate release, want 0", g.Active("only"))
	}
	if g.Release("lease-999", "stale") {
		t.Fatal("unknown lease release returned true")
	}
	dispatched, released := g.Metrics()
	if dispatched != 1 || released["turn_complete"] != 1 {
		t.Fatalf("metrics dispatched=%d released=%v", dispatched, released)
	}
}

func TestGateUncappedBypass(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("local", 1),
		{Name: "cloud", Provider: "anthropic", Target: "api", CapacityMode: CapacityNone},
	}, "", 1, 20))
	if _, err := g.AcquireWorker("r", 1, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := g.AcquireWorker("r", 2, ""); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("local route err = %v, want ErrNoCapacity", err)
	}
	// Uncapped routes accept unlimited launches and do not consume cap.
	for i := 0; i < 5; i++ {
		lease, err := g.AcquireUncapped("cloud", "r", i)
		if err != nil {
			t.Fatal(err)
		}
		if lease.Counted {
			t.Fatal("uncapped lease marked counted")
		}
		if !g.Release(lease.ID, "completed") {
			t.Fatal("uncapped release returned false")
		}
	}
	if g.Active("local") != 1 {
		t.Fatalf("local active = %d, want 1", g.Active("local"))
	}
}
func TestGateAllowlistNeverPicksExcludedRoute(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 2), hardRoute("ws224", 4), hardRoute("ws226", 2), hardRoute("ws227", 4),
	}, "ws227", 2, 20))
	allowed := []RouteSpec{hardRoute("ws222", 2), hardRoute("ws226", 2)}
	seen := map[string]int{}
	for i := 0; i < 4; i++ {
		lease, err := g.AcquireWorkerAllowlist("run", i+1, "", allowed)
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if lease.RouteName == "ws224" || lease.RouteName == "ws227" {
			t.Fatalf("acquire %d landed on excluded route %s", i, lease.RouteName)
		}
		seen[lease.RouteName]++
	}
	if seen["ws222"] != 2 || seen["ws226"] != 2 {
		t.Fatalf("allowlist distribution = %v, want 2 each on ws222/ws226", seen)
	}
	// Both allowlisted routes are full; ws224 still has capacity but is
	// outside the allowlist, so this must fail rather than spill over.
	if _, err := g.AcquireWorkerAllowlist("run", 5, "", allowed); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("full allowlist err = %v, want ErrNoCapacity", err)
	}
}

func TestGateAllowlistIntersectsProviderFilter(t *testing.T) {
	g := NewGate(gateCfg([]RouteSpec{
		hardRoute("ws222", 4), hardRoute("ws224", 4), hardRoute("ws226", 4), hardRoute("ws227", 4),
	}, "ws227", 2, 20))
	allowed := []RouteSpec{hardRoute("ws222", 4), hardRoute("ws226", 4)}
	lease, err := g.AcquireWorkerAllowlist("run", 1, "ws226", allowed)
	if err != nil {
		t.Fatal(err)
	}
	if lease.RouteName != "ws226" {
		t.Fatalf("route = %s, want ws226 (provider filter within allowlist)", lease.RouteName)
	}
	// Provider with no route inside the allowlist is an error, not a spill.
	if _, err := g.AcquireWorkerAllowlist("run", 2, "ws224", allowed); err == nil {
		t.Fatal("expected error when provider has no route in allowlist")
	}
}
