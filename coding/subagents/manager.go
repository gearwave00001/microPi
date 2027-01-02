package subagents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/builtin"
	"github.com/MichaelKinsy/PiG/coding/websearchext"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/internal/codingagent/remote"
)

const defaultIdleActorTTL = 10 * time.Minute

// ExtraChildToolProvider supplies additional tools to spawned child subagents (e.g. teamwork task-board tools).
type ExtraChildToolProvider func(agentID, role, agentType string) []extension.ToolDefinition

// InvokeSpec describes one subagent launch request.
type InvokeSpec struct {
	TypeName      string `json:"type_name"`
	Role          string `json:"role"`
	Prompt        string `json:"prompt"`
	Model         string `json:"model,omitempty"`
	ThinkingLevel string `json:"thinking_level,omitempty"`
	Workspace     string `json:"workspace,omitempty"` // "inherit" (default) | "worktree"
	// µPi: optional execution host ("inherit", "local", "auto", configured host name, or SSH target user@host[:/dir]).
	Host string `json:"host,omitempty"`
	// µPi: Item 10 — fork mode seeds the child with the parent's completed-turn prefix for KV-cache reuse.
	Fork            bool   `json:"fork,omitempty"`
	WaitForSlot     *bool  `json:"waitForSlot,omitempty"` // optional per-call override for subagents.waitForSlot
	ParentID        string `json:"-"`
	Depth           int    `json:"-"`
	KeepWorktree    bool   `json:"-"`
	SilentParent    bool   `json:"-"` // when true (e.g. internal InvokeAndWait), skip automatic parent JobReporter steer
	InterruptOnWake bool   `json:"-"` // when true (invoke_subagent wait: true), return early if a user/hub message wakes the caller
	OneShot         bool   `json:"-"` // when true, close the child actor cleanly after its first turn settles
	CWD             string `json:"-"` // optional explicit working directory override (e.g. verifier auditing a worktree)
	// Verdict makes the subagent a judge: it gets the verdict tool, its turn ends with a recorded pass/fail
	// decision, and InvokeAndWait returns that decision as InvokeResult.Verdict.
	Verdict             bool   `json:"verdict,omitempty"`
	reuseWorktreePath   string // internal: reuse an existing preserved worktree on local Migrate
	reuseWorktreeBranch string // internal: branch paired with reuseWorktreePath
	gateLease           *Lease // internal: pre-acquired capacity-gate lease (wave batches)
}

// InvokeResult is returned when a subagent is launched (and optionally waited on).
type InvokeResult struct {
	ID             string `json:"id"`
	Role           string `json:"role"`
	TypeName       string `json:"typeName"`
	Model          string `json:"model,omitempty"`
	ThinkingLevel  string `json:"thinkingLevel,omitempty"`
	Host           string `json:"host,omitempty"`
	Workspace      string `json:"workspace"`
	WorktreePath   string `json:"worktreePath,omitempty"`
	WorktreeBranch string `json:"worktreeBranch,omitempty"`
	TranscriptPath string `json:"transcriptPath,omitempty"`
	Status         string `json:"status"`
	Interrupted    bool   `json:"interrupted,omitempty"`
	Output         string `json:"output,omitempty"`
	Error          string `json:"error,omitempty"`
	// Verdict is the decision a judge (InvokeSpec.Verdict) recorded in its first turn; nil when it recorded none.
	Verdict *Verdict `json:"verdict,omitempty"`
	// VerdictNudges is how often the judge was asked again for ending its turn without a verdict.
	VerdictNudges int `json:"verdictNudges,omitempty"`
	// µPi: Item 10 — KV-cache fork metadata.
	CachePrefixShared    bool `json:"cache_prefix_shared,omitempty"`
	ForkedPrefixMessages int  `json:"forked_prefix_messages,omitempty"`
}

// SubagentInfo summarizes an existing subagent for manage_subagents("list").
type SubagentInfo struct {
	ID             string `json:"id"`
	ParentID       string `json:"parentId,omitempty"`
	Role           string `json:"role"`
	Type           string `json:"type"`
	Model          string `json:"model,omitempty"`
	ThinkingLevel  string `json:"thinkingLevel,omitempty"`
	Host           string `json:"host,omitempty"`
	State          string `json:"state"`
	StateDetail    string `json:"stateDetail,omitempty"`
	WorktreePath   string `json:"worktreePath,omitempty"`
	WorktreeBranch string `json:"worktreeBranch,omitempty"`
	TranscriptPath string `json:"transcriptPath,omitempty"`
	LastMessage    string `json:"lastMessage,omitempty"`
}

// Manager coordinates all subagents attached to a root coding.Session and its unified jobs.Manager hub.
type Manager struct {
	rootSess *coding.Session
	hub      *jobs.Manager

	mu             sync.Mutex
	instances      map[string]*subagentInstance
	inFlight       int
	hostInFlight   map[string]int
	slotWaiters    []*slotWaiter
	hostRemotes    map[string]*remote.Manager
	customRoles    map[string]RoleSpec
	extraProviders []ExtraChildToolProvider
	idleTTL        time.Duration
	disposed       bool
	gate           *Gate // capacity gate, lazily built when capacityGate.enabled
	ledger         *Ledger
	queued         []queuedTask
	queueSeq       uint64 // queued-task IDs (queued-N)
	batchSeq       uint64 // batch IDs (batch-N); separate so IDs stay contiguous
	dispatching    bool
	sharedPollOnce sync.Once // shared-mode queue promotion poll
}

type subagentInstance struct {
	id             string
	parentID       string
	depth          int
	role           string
	typeName       string
	readOnly       bool
	modelLabel     string
	thinkingLevel  string
	hostName       string
	cwd            string
	repoCWD        string
	worktreePath   string
	worktreeBranch string
	keepWorktree   bool
	silentParent   bool
	oneShot        bool
	verdictTool    bool
	transcriptPath string

	mgr    *Manager
	sess   *coding.Session
	svcs   *coding.AgentSessionServices
	handle *jobs.JobHandle
	inbox  chan jobs.HubMessage
	cancel context.CancelFunc
	done   chan struct{}

	mu                   sync.Mutex
	running              bool
	migrating            bool
	closed               bool
	killed               bool
	gateLease            *Lease        // held only during a turn when the capacity gate is on
	gateRoute            string        // route name for gate re-acquisition on idle wakes
	heartbeatStop        chan struct{} // stops the lease-heartbeat goroutine for the current turn
	suppressParentNotify bool          // µPi: C0 — skip parent reports & hub notifications on user pause/stop
	inFlightTools        int           // µPi: #96 active tool executions; 0 means safe to interrupt model generation
	steerInterrupted     bool          // µPi: #96 true when deliver() aborted active generation to steer immediately
	transcript           []jobs.TranscriptEntry
	lastOutput           string
	lastErr              string
	// verdict is what the verdict tool recorded in the running turn; lastVerdict is the verdict at the end of
	// the last completed turn, which InvokeAndWait returns.
	verdict     *Verdict
	lastVerdict *Verdict
	lastNudges  int
	turnWaiter  chan struct{}
}

var (
	registryMu sync.Mutex
	managers   = map[*jobs.Manager]*Manager{}
)

// ForSession returns (creating if needed) the subagent Manager attached to rootSess's hub.
func ForSession(rootSess *coding.Session) *Manager {
	if rootSess == nil {
		return nil
	}
	hub := rootSess.BackgroundJobs()
	if hub == nil {
		return nil
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if mgr, ok := managers[hub]; ok {
		return mgr
	}
	mgr := &Manager{
		rootSess:     rootSess,
		hub:          hub,
		instances:    make(map[string]*subagentInstance),
		hostInFlight: make(map[string]int),
		hostRemotes:  make(map[string]*remote.Manager),
		customRoles:  make(map[string]RoleSpec),
		idleTTL:      defaultIdleActorTTL,
	}
	managers[hub] = mgr
	return mgr
}

// ReleaseSession detaches and disposes the subagent Manager for rootSess.
func ReleaseSession(rootSess *coding.Session) {
	if rootSess == nil || rootSess.BackgroundJobs() == nil {
		return
	}
	hub := rootSess.BackgroundJobs()
	registryMu.Lock()
	mgr := managers[hub]
	delete(managers, hub)
	registryMu.Unlock()
	if mgr != nil {
		mgr.Dispose()
	}
}

// RegisterExtraChildToolProvider registers a callback adding domain-specific tools to spawned subagents.
func (m *Manager) RegisterExtraChildToolProvider(fn ExtraChildToolProvider) {
	if m == nil || fn == nil {
		return
	}
	m.mu.Lock()
	m.extraProviders = append(m.extraProviders, fn)
	m.mu.Unlock()
}

// Config reads the current subagent configuration from the root session's SettingsManager.
func (m *Manager) Config() Config {
	if m == nil || m.rootSess == nil || m.rootSess.Services() == nil {
		return DefaultConfig()
	}
	return LoadConfig(m.rootSess.Services().SettingsManager())
}

// resolveGateRoute maps an invoke spec to a route without acquiring a
// lease: explicit host route, role override route, or largest-free worker
// selection for auto/empty/inherit hosts. Non-route hosts are rejected
// when the gate is enabled.
func (m *Manager) resolveGateRoute(cfg Config, spec InvokeSpec) (RouteSpec, bool, error) {
	host := strings.TrimSpace(spec.Host)
	if host != "" {
		if route, ok := m.gate.Route(host); ok {
			return route, true, nil
		}
	}
	if ov, ok := cfg.Roles[strings.ToLower(strings.TrimSpace(spec.TypeName))]; ok && len(ov.Routes) == 1 {
		// Single-element routes array = a pin. Multi-element arrays are
		// allowlists handled by gateAcquireForSpec; report as unpinned
		// here so callers fall through to the allowlist path.
		route, ok := m.gate.Route(strings.TrimSpace(ov.Routes[0]))
		if !ok {
			return RouteSpec{}, false, fmt.Errorf("capacity gate: role %q references unknown route %q", spec.TypeName, ov.Routes[0])
		}
		return route, true, nil
	}
	if host == "" || strings.EqualFold(host, "inherit") || strings.EqualFold(host, "auto") {
		return RouteSpec{}, false, nil
	}
	return RouteSpec{}, false, fmt.Errorf("capacity gate: host %q is not a configured route", host)
}

// gateRequiredProvider derives the provider a spec's model is pinned to, so
// placement can filter candidate routes before choosing one. It returns ""
// when the model does not name a provider explicitly (empty/inherit, bare
// model ID, or unmapped tier): those resolve against whichever route is
// picked. Precedence mirrors resolveGateModel: explicit spec model, role
// override, then tier mapping.
func gateRequiredProvider(cfg Config, spec InvokeSpec) string {
	candidate := strings.TrimSpace(spec.Model)
	if candidate == "" || strings.EqualFold(candidate, "inherit") {
		if ov, ok := cfg.Roles[strings.ToLower(strings.TrimSpace(spec.TypeName))]; ok && strings.TrimSpace(ov.Model) != "" && !strings.EqualFold(strings.TrimSpace(ov.Model), "inherit") {
			candidate = ov.Model
		}
	}
	if candidate == "" || strings.EqualFold(candidate, "inherit") {
		return ""
	}
	if mapped, ok := cfg.Tiers[strings.ToLower(candidate)]; ok {
		if mapped == "" || strings.EqualFold(mapped, "inherit") {
			return ""
		}
		candidate = mapped
	} else if lower := strings.ToLower(candidate); lower == "fast" || lower == "balanced" || lower == "strong" {
		return ""
	}
	if prov, _, ok := strings.Cut(candidate, "/"); ok {
		return strings.TrimSpace(prov)
	}
	return ""
}

// resolveGateRouteAllowlist returns the role's routes array
// (subagents.roles[name].routes), validated against the gate's routes.
// An explicit host takes precedence and yields (nil, nil); no routes
// configured also yields (nil, nil). One element is a pin, several are
// an allowlist — gateAcquireForSpec distinguishes them.
func (m *Manager) resolveGateRouteAllowlist(cfg Config, spec InvokeSpec) ([]RouteSpec, error) {
	if strings.TrimSpace(spec.Host) != "" {
		return nil, nil
	}
	ov, ok := cfg.Roles[strings.ToLower(strings.TrimSpace(spec.TypeName))]
	if !ok || len(ov.Routes) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(ov.Routes))
	out := make([]RouteSpec, 0, len(ov.Routes))
	for _, name := range ov.Routes {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		route, ok := m.gate.Route(name)
		if !ok {
			return nil, fmt.Errorf("capacity gate: role %q references unknown route %q in routes allowlist", spec.TypeName, name)
		}
		out = append(out, route)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// gateAcquireForSpec reserves a lease for a gated invoke: explicit host or
// single route pin (AcquireLead/AcquireRoute), route allowlist
// (AcquireWorkerAllowlist), or the worker pool (AcquireWorker).
func (m *Manager) gateAcquireForSpec(cfg Config, spec InvokeSpec) (*Lease, RouteSpec, error) {
	if allowed, err := m.resolveGateRouteAllowlist(cfg, spec); err != nil {
		return nil, RouteSpec{}, err
	} else if len(allowed) == 1 {
		route := allowed[0]
		if route.Name == m.gate.leadRoute {
			lease, err := m.gate.AcquireLead("", 0)
			return lease, route, err
		}
		lease, err := m.gate.AcquireRoute(route.Name, "", 0)
		return lease, route, err
	} else if len(allowed) > 1 {
		lease, err := m.gate.AcquireWorkerAllowlist("", 0, gateRequiredProvider(cfg, spec), allowed)
		if err != nil {
			return nil, RouteSpec{}, err
		}
		route, _ := m.gate.Route(lease.RouteName)
		return lease, route, nil
	}
	route, named, err := m.resolveGateRoute(cfg, spec)
	if err != nil {
		return nil, RouteSpec{}, err
	}
	if !named {
		lease, err := m.gate.AcquireWorker("", 0, gateRequiredProvider(cfg, spec))
		if err != nil {
			return nil, RouteSpec{}, err
		}
		route, _ := m.gate.Route(lease.RouteName)
		return lease, route, nil
	}
	if route.Name == m.gate.leadRoute {
		lease, err := m.gate.AcquireLead("", 0)
		return lease, route, err
	}
	lease, err := m.gate.AcquireRoute(route.Name, "", 0)
	return lease, route, err
}

// gateAcquireLocked resolves the route for a gated invoke and reserves a
// lease. Caller must hold m.mu and have built m.gate.
func (m *Manager) gateAcquireLocked(cfg Config, spec InvokeSpec) (*Lease, RouteSpec, error) {
	return m.gateAcquireForSpec(cfg, spec)
}

func (m *Manager) gateAcquireNamed(route RouteSpec, spec InvokeSpec) (*Lease, RouteSpec, error) {
	if route.Name == m.gate.leadRoute {
		lease, err := m.gate.AcquireLead("", 0)
		return lease, route, err
	}
	lease, err := m.gate.AcquireRoute(route.Name, "", 0)
	return lease, route, err
}

// queuedTask is a batch task waiting for capacity. Wave groups share a
// BatchID and dispatch all-or-nothing. Target is the resolved wait
// description (route name, "provider:<name>", or "auto"); WaitFor is the
// route name or provider the task is waiting on ("" for unpinned pool
// tasks), used for per-route queue-depth reporting.
type queuedTask struct {
	ID          string
	BatchID     string
	Spec        InvokeSpec
	ParentID    string
	ParentDepth int
	Wave        bool
	Target      string
	WaitFor     string
}

// ensureGate builds the capacity gate when enabled and returns it.
// ensureGateShared builds the gate when enabled and, when a
// sharedLedgerPath is configured, switches it to shared-authority mode.
// It fails closed: a configured shared path that cannot be opened is an
// error, never a silent fallback to per-root counting.
func (m *Manager) ensureGateShared(cfg Config) error {
	if m == nil {
		return errors.New("subagent manager is not initialized")
	}
	if !cfg.CapacityGate.Enabled {
		return nil
	}
	if strings.TrimSpace(cfg.CapacityGate.SharedLedgerPath) == "" {
		m.mu.Lock()
		if m.gate == nil {
			m.gate = NewGate(cfg)
		}
		m.mu.Unlock()
		return nil
	}
	l := m.ensureLedger()
	if l == nil {
		return errors.New("capacity gate: shared ledger unavailable (fail closed)")
	}
	m.mu.Lock()
	if m.gate == nil {
		m.gate = NewGate(cfg)
	}
	m.gate.EnableShared(l)
	m.mu.Unlock()
	m.startSharedQueuePoll()
	return nil
}

func (m *Manager) ensureGate() *Gate {
	if m == nil {
		return nil
	}
	cfg := m.Config()
	if !cfg.CapacityGate.Enabled {
		return nil
	}
	// Display paths (Hosts) ignore fail-closed errors; the gate may be
	// in-memory until a gated launch wires the shared ledger.
	_ = m.ensureGateShared(cfg)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gate
}

// startSharedQueuePoll retries queue promotion on a timer in shared mode:
// another root's release does not trigger this root's dispatchQueued, so
// without the poll a queued task would wait until this root's own next
// turn end. The poll only fires while the queue is non-empty.
func (m *Manager) startSharedQueuePoll() {
	m.sharedPollOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(500 * time.Millisecond)
			defer ticker.Stop()
			for range ticker.C {
				m.mu.Lock()
				dead := m.disposed
				pending := len(m.queued) > 0
				m.mu.Unlock()
				if dead {
					return
				}
				if pending {
					_ = m.dispatchQueued(context.Background())
				}
			}
		}()
	})
}

// ensureLedger opens the delegation ledger when the gate is enabled.
// SharedLedgerPath wins; otherwise the ledger lives beside the root
// session file. Returns nil when the root session has no path.
func (m *Manager) ensureLedger() *Ledger {
	if m == nil || m.rootSess == nil {
		return nil
	}
	cfg := m.Config()
	if !cfg.CapacityGate.Enabled {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ledger != nil {
		return m.ledger
	}
	path := strings.TrimSpace(cfg.CapacityGate.SharedLedgerPath)
	if path == "" {
		if rootPath := m.rootSess.Path(); rootPath != "" {
			path = filepath.Join(filepath.Dir(rootPath), "delegation-ledger.db")
		}
	}
	if path == "" {
		return nil
	}
	l, err := OpenLedger(path)
	if err != nil {
		return nil
	}
	if _, _, recErr := l.RecoverOnOpen(context.Background()); recErr != nil {
		// Recovery reporting is best-effort; the ledger remains usable.
		_ = recErr
	}
	m.ledger = l
	return l
}

// startLeaseHeartbeat refreshes the ledger run's liveness stamp while a
// gated turn runs, so a crashed owner's lease can be reaped as stale
// instead of holding a hard-capped route forever. Restarts any previous
// heartbeat (idle-wake re-acquires get a new run row).
func (m *Manager) startLeaseHeartbeat(inst *subagentInstance, runID string) {
	if runID == "" {
		return
	}
	stop := make(chan struct{})
	inst.mu.Lock()
	if inst.heartbeatStop != nil {
		close(inst.heartbeatStop)
	}
	inst.heartbeatStop = stop
	inst.mu.Unlock()
	if l := m.ensureLedger(); l != nil {
		_ = l.HeartbeatRun(runID) // stamp now; the ticker only proves liveness from here
	}
	go func() {
		ticker := time.NewTicker(leaseHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if l := m.ensureLedger(); l != nil {
					_ = l.HeartbeatRun(runID)
				}
			}
		}
	}()
}

func (m *Manager) stopLeaseHeartbeat(inst *subagentInstance) {
	inst.mu.Lock()
	if inst.heartbeatStop != nil {
		close(inst.heartbeatStop)
		inst.heartbeatStop = nil
	}
	inst.mu.Unlock()
}

// recordDispatch persists batch/task/run/lease rows for a gated launch.
// Called at registration, before the first turn starts. In shared mode
// the rows were created transactionally at acquire time; only link and
// mark running here.
func (m *Manager) recordDispatch(inst *subagentInstance, batchID string, lease *Lease) {
	l := m.ensureLedger()
	if l == nil || lease == nil {
		return
	}
	if lease.RunID != "" {
		_ = l.LinkRun(lease.RunID, inst.id, inst.transcriptPath)
		_ = l.MarkRunState(lease.RunID, "running")
		_ = l.SetTaskState(lease.TaskID, "running")
		m.startLeaseHeartbeat(inst, lease.RunID)
		return
	}
	taskID := "task-" + inst.id
	runID := "run-" + inst.id
	_ = l.RecordBatch(batchID, inst.parentID, false)
	_ = l.RecordTask(taskID, batchID, inst.typeName, lease.RouteName, "running", 0)
	_ = l.RecordRun(runID, taskID, 1, inst.id, inst.transcriptPath, "running")
	_ = l.RecordLease(lease.ID, runID, lease.RouteName)
	m.startLeaseHeartbeat(inst, runID)
}

// releaseWakeLease drops a gate lease acquired by tryGateWake when the
// turn never started (slot wait cancelled). Without this the lease and
// its heartbeat live forever: the run never reaches a turn end.
func (m *Manager) releaseWakeLease(inst *subagentInstance) {
	inst.mu.Lock()
	lease := inst.gateLease
	inst.gateLease = nil
	inst.mu.Unlock()
	if lease == nil || m.gate == nil {
		return
	}
	m.gate.Release(lease.ID, "wake_cancelled")
	m.recordTurnEnd(inst, lease, "wake_cancelled")
}

// recordTurnEnd persists a terminal event and releases the ledger lease
// for a gated turn. turnErr empty means completed.
func (m *Manager) recordTurnEnd(inst *subagentInstance, lease *Lease, turnErr string) {
	m.stopLeaseHeartbeat(inst)
	l := m.ensureLedger()
	if l == nil || lease == nil {
		return
	}
	kind, state := "completed", "completed"
	if turnErr != "" {
		kind, state = "failed", "failed"
	}
	runID, taskID := "run-"+inst.id, "task-"+inst.id
	if lease.RunID != "" {
		runID, taskID = lease.RunID, lease.TaskID
	}
	_ = l.RecordEvent(fmt.Sprintf("%s:%s:%d", runID, kind, time.Now().UnixNano()), runID, kind, "")
	_ = l.MarkRunState(runID, state)
	_ = l.SetTaskState(taskID, state)
	_, _ = l.ReleaseLease(lease.ID, state)
}

// queuedTarget resolves what a queued task is waiting on: the pinned
// route name, "provider:<name>" for a provider-filtered model, or "auto"
// for an unpinned pool task. waitFor is the route name or provider used
// for per-route queue-depth counts ("" for unpinned pool tasks).
func (m *Manager) queuedTarget(cfg Config, spec InvokeSpec) (target, waitFor string) {
	if allowed, err := m.resolveGateRouteAllowlist(cfg, spec); err == nil && len(allowed) > 1 {
		names := make([]string, len(allowed))
		for i, r := range allowed {
			names[i] = r.Name
		}
		return "routes:" + strings.Join(names, ","), ""
	}
	if route, named, err := m.resolveGateRoute(cfg, spec); err == nil && named {
		return route.Name, route.Name
	}
	if provider := gateRequiredProvider(cfg, spec); provider != "" {
		return "provider:" + provider, provider
	}
	return "auto", ""
}

func (m *Manager) enqueueQueued(cfg Config, batchID string, spec InvokeSpec, parentID string, parentDepth int, wave bool) string {
	target, waitFor := m.queuedTarget(cfg, spec)
	m.mu.Lock()
	m.queueSeq++
	id := fmt.Sprintf("queued-%d", m.queueSeq)
	m.queued = append(m.queued, queuedTask{
		ID:          id,
		BatchID:     batchID,
		Spec:        spec,
		ParentID:    parentID,
		ParentDepth: parentDepth,
		Wave:        wave,
		Target:      target,
		WaitFor:     waitFor,
	})
	m.mu.Unlock()
	// Persist the queued task so a restart can see what never launched.
	if l := m.ensureLedger(); l != nil {
		_ = l.RecordBatch(batchID, parentID, wave)
		_ = l.RecordTask(id, batchID, spec.TypeName, target, "queued", 0)
	}
	return id
}

// dispatchQueued launches queued tasks in FIFO order while capacity allows.
// Wave groups dispatch all-or-nothing. Returns the instances launched.
// Safe to call concurrently; a second caller returns immediately while a
// dispatch is in progress.
func (m *Manager) dispatchQueued(ctx context.Context) []InvokeResult {
	if m == nil {
		return nil
	}
	if err := m.ensureGateShared(m.Config()); err != nil {
		return nil
	}
	m.mu.Lock()
	if m.dispatching || len(m.queued) == 0 {
		m.mu.Unlock()
		return nil
	}
	m.dispatching = true
	head := m.queued[0]
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.dispatching = false
		m.mu.Unlock()
	}()

	m.mu.Lock()
	if len(m.queued) == 0 {
		// Queue was purged (KillAll/CancelQueued) between the two
		// lock acquisitions above.
		m.mu.Unlock()
		return nil
	}
	if !m.queued[0].Wave {
		entry := m.queued[0]
		m.queued = m.queued[1:]
		m.mu.Unlock()
		spec := entry.Spec
		spec.ParentID = entry.ParentID
		spec.Depth = entry.ParentDepth + 1
		if res, err := m.Invoke(ctx, spec); err == nil {
			if l := m.ensureLedger(); l != nil {
				_ = l.SetTaskState(entry.ID, "running")
			}
			return []InvokeResult{res}
		} else if errors.Is(err, ErrNoCapacity) {
			// Capacity vanished between check and launch: requeue at head.
			m.mu.Lock()
			m.queued = append([]queuedTask{entry}, m.queued...)
			m.mu.Unlock()
		}
		// Any other error is permanent (bad role, unresolvable model):
		// drop the task instead of poisoning the head of the FIFO.
		return nil
	}
	// Wave head: reserve all leases for the group, then launch.
	m.mu.Unlock()
	return m.dispatchWaveGroup(ctx, head.BatchID)
}

// dispatchWaveGroup reserves leases for every queued task in a wave batch
// and launches them with pre-acquired leases. If any reservation fails,
// all reserved leases are released and the group stays queued.
func (m *Manager) dispatchWaveGroup(ctx context.Context, batchID string) []InvokeResult {
	cfg := m.Config()
	m.mu.Lock()
	var group []queuedTask
	rest := m.queued[:0]
	for _, q := range m.queued {
		if q.Wave && q.BatchID == batchID {
			group = append(group, q)
		} else {
			rest = append(rest, q)
		}
	}
	m.queued = rest
	m.mu.Unlock()

	type reserved struct {
		entry queuedTask
		lease *Lease
	}
	var held []reserved
	var launched []InvokeResult
	for _, entry := range group {
		spec := entry.Spec
		spec.ParentID = entry.ParentID
		spec.Depth = entry.ParentDepth + 1
		var lease *Lease
		var err error
		if lease, _, err = m.gateAcquireForSpec(cfg, spec); err != nil {
			goto rollback
		}
		held = append(held, reserved{entry: entry, lease: lease})
	}
	for idx, h := range held {
		spec := h.entry.Spec
		spec.ParentID = h.entry.ParentID
		spec.Depth = h.entry.ParentDepth + 1
		spec.gateLease = h.lease
		if res, err := m.Invoke(ctx, spec); err != nil {
			m.gate.Release(h.lease.ID, "setup_failed")
			// Unlaunched remainder stays queued: the group was
			// already removed above, so dropping it here loses
			// work silently. Requeue in original order.
			requeue := make([]queuedTask, 0, len(held)-idx)
			if errors.Is(err, ErrNoCapacity) {
				requeue = append(requeue, h.entry)
			}
			for _, remaining := range held[idx+1:] {
				m.gate.Release(remaining.lease.ID, "setup_failed")
				requeue = append(requeue, remaining.entry)
			}
			if len(requeue) > 0 {
				m.mu.Lock()
				m.queued = append(requeue, m.queued...)
				m.mu.Unlock()
			}
			break
		} else {
			if l := m.ensureLedger(); l != nil {
				_ = l.SetTaskState(h.entry.ID, "running")
			}
			launched = append(launched, res)
		}
	}
	return launched

rollback:
	for _, h := range held {
		m.gate.Release(h.lease.ID, "setup_failed")
	}
	m.mu.Lock()
	m.queued = append(group, m.queued...)
	m.mu.Unlock()
	return nil
}

type queuedOutcome struct {
	ID       string `json:"id"`
	BatchID  string `json:"batch_id"`
	TypeName string `json:"type_name,omitempty"`
	Host     string `json:"host,omitempty"`
	Status   string `json:"status"`
}

// rejectedOutcome reports one batch entry that was not admitted, with its
// position in the caller's array and the reason. Non-wave batches admit the
// valid subset and report rejects here instead of vetoing the whole batch.
type rejectedOutcome struct {
	Index    int    `json:"index"`
	TypeName string `json:"type_name,omitempty"`
	Host     string `json:"host,omitempty"`
	Reason   string `json:"reason"`
}

// executeInvokeGated is the capacity-gate path for invoke_subagent batches:
// pre-validate each entry, then gate per task (or reserve a wave), and
// return explicit launched/queued/rejected outcomes. Non-wave batches
// partial-admit: one invalid entry is reported by index and the valid
// subset proceeds. Waves stay all-or-nothing by design, with the offending
// index named in the error.
func (m *Manager) executeInvokeGated(ctx context.Context, parentID string, parentDepth int, specs []InvokeSpec, wait, wave bool) (extension.AgentToolResult, error) {
	cfg := m.Config()
	m.mu.Lock()
	m.batchSeq++
	batchID := fmt.Sprintf("batch-%d", m.batchSeq)
	m.mu.Unlock()

	var prepared []InvokeSpec
	var preparedIdx []int
	var rejected []rejectedOutcome
	for i, spec := range specs {
		if parentID != jobs.RootAgentID {
			spec.ParentID = parentID
		}
		spec.Depth = parentDepth + 1
		if wait {
			spec.SilentParent = true
			// Ported from upstream b197e6a8c: the non-gated executeInvoke sets
			// this; without it the gate path blocks on wait:true until the
			// child settles even when the user/hub wakes the caller.
			spec.InterruptOnWake = true
		}
		var reason string
		switch {
		case spec.Depth > cfg.MaxDepth:
			reason = fmt.Sprintf("depth %d exceeds maxDepth %d", spec.Depth, cfg.MaxDepth)
		default:
			if _, ok := m.ResolveRole(spec.TypeName); !ok {
				reason = fmt.Sprintf("unknown subagent type %q", spec.TypeName)
			} else if _, _, err := m.resolveGateRoute(cfg, spec); err != nil {
				reason = err.Error()
			} else if _, err := m.resolveGateRouteAllowlist(cfg, spec); err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			if wave {
				return extension.AgentToolResult{}, fmt.Errorf("capacity gate: wave rejected at index %d: %s", i, reason)
			}
			rejected = append(rejected, rejectedOutcome{Index: i, TypeName: spec.TypeName, Host: spec.Host, Reason: reason})
			continue
		}
		prepared = append(prepared, spec)
		preparedIdx = append(preparedIdx, i)
	}

	if wave {
		return m.executeWaveGated(ctx, batchID, prepared, wait)
	}

	var launched []InvokeResult
	var queued []queuedOutcome
	for pos, spec := range prepared {
		var res InvokeResult
		var err error
		if wait {
			res, err = m.InvokeAndWait(ctx, spec)
		} else {
			res, err = m.Invoke(ctx, spec)
		}
		if err != nil {
			if errors.Is(err, ErrNoCapacity) {
				target, _ := m.queuedTarget(cfg, spec)
				qid := m.enqueueQueued(cfg, batchID, spec, spec.ParentID, spec.Depth-1, false)
				queued = append(queued, queuedOutcome{ID: qid, BatchID: batchID, TypeName: spec.TypeName, Host: target, Status: "queued"})
				continue
			}
			rejected = append(rejected, rejectedOutcome{Index: preparedIdx[pos], TypeName: spec.TypeName, Host: spec.Host, Reason: err.Error()})
			continue
		}
		launched = append(launched, res)
	}
	if wait && len(queued) > 0 {
		m.waitForQueuedBatch(ctx, batchID)
	}
	return m.gatedInvokeResult(launched, queued, rejected, batchID, wait), nil
}

func (m *Manager) executeWaveGated(ctx context.Context, batchID string, prepared []InvokeSpec, wait bool) (extension.AgentToolResult, error) {
	cfg := m.Config()
	if err := m.ensureGateShared(cfg); err != nil {
		return extension.AgentToolResult{}, err
	}
	type reserved struct {
		spec  InvokeSpec
		lease *Lease
	}
	var held []reserved
	for _, spec := range prepared {
		var lease *Lease
		var err error
		if lease, _, err = m.gateAcquireForSpec(cfg, spec); err != nil {
			for _, h := range held {
				m.gate.Release(h.lease.ID, "setup_failed")
			}
			if errors.Is(err, ErrNoCapacity) {
				var queued []queuedOutcome
				for _, s := range prepared {
					target, _ := m.queuedTarget(cfg, s)
					qid := m.enqueueQueued(cfg, batchID, s, s.ParentID, s.Depth-1, true)
					queued = append(queued, queuedOutcome{ID: qid, BatchID: batchID, TypeName: s.TypeName, Host: target, Status: "queued"})
				}
				return m.gatedInvokeResult(nil, queued, nil, batchID, wait), nil
			}
			return extension.AgentToolResult{}, err
		}
		held = append(held, reserved{spec: spec, lease: lease})
	}
	var launched []InvokeResult
	for idx, h := range held {
		spec := h.spec
		spec.gateLease = h.lease
		if wait {
			spec.SilentParent = true
			spec.InterruptOnWake = true // see executeInvokeGated
		}
		var res InvokeResult
		var err error
		if wait {
			res, err = m.InvokeAndWait(ctx, spec)
		} else {
			res, err = m.Invoke(ctx, spec)
		}
		if err != nil {
			// Release leases for specs that never launched; launched
			// instances own their leases now. Requeue the remainder
			// instead of dropping it.
			var queued []queuedOutcome
			if errors.Is(err, ErrNoCapacity) {
				target, _ := m.queuedTarget(cfg, h.spec)
				qid := m.enqueueQueued(cfg, batchID, h.spec, h.spec.ParentID, h.spec.Depth-1, true)
				queued = append(queued, queuedOutcome{ID: qid, BatchID: batchID, TypeName: h.spec.TypeName, Host: target, Status: "queued"})
			}
			for _, remaining := range held[idx+1:] {
				m.gate.Release(remaining.lease.ID, "setup_failed")
				target, _ := m.queuedTarget(cfg, remaining.spec)
				qid := m.enqueueQueued(cfg, batchID, remaining.spec, remaining.spec.ParentID, remaining.spec.Depth-1, true)
				queued = append(queued, queuedOutcome{ID: qid, BatchID: batchID, TypeName: remaining.spec.TypeName, Host: target, Status: "queued"})
			}
			return m.partialInvokeResult(launched, queued, batchID, err)
		}
		launched = append(launched, res)
	}
	return m.gatedInvokeResult(launched, nil, nil, batchID, wait), nil
}

// waitForQueuedBatch dispatches queued tasks for a batch until none remain
// queued, then waits for dispatched instances to settle.
func (m *Manager) waitForQueuedBatch(ctx context.Context, batchID string) {
	for {
		launched := m.dispatchQueued(ctx)
		for _, res := range launched {
			if inst := m.lookup(res.ID); inst != nil {
				select {
				case <-inst.done:
				case <-ctx.Done():
					return
				}
			}
		}
		m.mu.Lock()
		remaining := 0
		for _, q := range m.queued {
			if q.BatchID == batchID {
				remaining++
			}
		}
		m.mu.Unlock()
		if remaining == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (m *Manager) gatedInvokeResult(launched []InvokeResult, queued []queuedOutcome, rejected []rejectedOutcome, batchID string, wait bool) extension.AgentToolResult {
	if launched == nil {
		launched = []InvokeResult{}
	}
	meta := map[string]any{"batch_id": batchID, "subagents": launched}
	if len(queued) > 0 {
		meta["queued"] = queued
	}
	if len(rejected) > 0 {
		meta["rejected"] = rejected
	}
	verb := "Launched"
	if wait {
		verb = "Completed"
	}
	msg := fmt.Sprintf("%s subagent(s) (batch %s):\n%s", verb, batchID, marshalToolJSON(launched))
	if wait {
		interrupted := 0
		for _, r := range launched {
			if r.Interrupted {
				interrupted++
			}
		}
		if interrupted > 0 {
			msg = fmt.Sprintf("Wait interrupted by an incoming message (%d subagent(s) still running in background — handle the message now; they will report back when done, or use wait / manage_subagents) (batch %s):\n%s",
				interrupted, batchID, marshalToolJSON(launched))
		}
	}
	if len(launched) == 0 && len(queued) > 0 {
		msg += fmt.Sprintf("\n(all routes full — %d task(s) queued for capacity)", len(queued))
	}
	if len(queued) > 0 {
		msg += fmt.Sprintf("\nQueued (batch %s):\n%s", batchID, marshalToolJSON(queued))
	}
	if len(rejected) > 0 {
		msg += fmt.Sprintf("\nRejected (batch %s):\n%s", batchID, marshalToolJSON(rejected))
	}
	return textToolResult(msg, meta)
}

func (m *Manager) partialInvokeResult(launched []InvokeResult, queued []queuedOutcome, batchID string, err error) (extension.AgentToolResult, error) {
	meta := map[string]any{"batch_id": batchID, "subagents": launched, "error": err.Error()}
	if len(queued) > 0 {
		meta["queued"] = queued
	}
	return textToolResult(fmt.Sprintf("batch %s partially completed before error: %v", batchID, err), meta), err
}

// DefineRole registers a dynamic custom subagent role for this session.
// Built-in role names cannot be shadowed to prevent read-only guard bypasses.
func (m *Manager) DefineRole(spec RoleSpec) error {
	spec.Name = strings.ToLower(strings.TrimSpace(spec.Name))
	if spec.Name == "" {
		return errors.New("subagent role name is required")
	}
	if _, isBuiltin := BuiltinRoles()[spec.Name]; isBuiltin {
		return fmt.Errorf("cannot override built-in subagent role %q; choose a distinct custom name", spec.Name)
	}
	if strings.TrimSpace(spec.SystemPrompt) == "" {
		return errors.New("subagent system_prompt is required")
	}
	if spec.Description == "" {
		spec.Description = "Custom subagent " + spec.Name
	}
	m.mu.Lock()
	m.customRoles[spec.Name] = spec
	m.mu.Unlock()
	return nil
}

// ResolveRole finds a role by name across built-in presets, dynamic custom roles, and project/global Markdown files.
func (m *Manager) ResolveRole(name string) (RoleSpec, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		key = "self"
	}
	// Built-in roles take precedence so custom roles cannot silently weaken built-in read-only roles.
	if spec, ok := BuiltinRoles()[key]; ok {
		return spec, true
	}
	m.mu.Lock()
	if custom, ok := m.customRoles[key]; ok {
		m.mu.Unlock()
		return custom, true
	}
	m.mu.Unlock()

	var agentDir, cwd string
	if m.rootSess != nil {
		cwd = m.rootSess.CWD()
		if svcs := m.rootSess.Services(); svcs != nil {
			agentDir = svcs.AgentDir()
		}
	}
	if fileRoles := DiscoverFileRoles(agentDir, cwd); len(fileRoles) > 0 {
		if spec, ok := fileRoles[key]; ok {
			return spec, true
		}
	}
	return RoleSpec{}, false
}

// IsRoleReadOnly reports whether the resolved role is strictly read-only (no edits, no test bash, no nested subagents).
func (m *Manager) IsRoleReadOnly(name string) bool {
	if m == nil {
		return false
	}
	spec, ok := m.ResolveRole(name)
	if !ok {
		return false
	}
	return isSpecStrictlyReadOnly(spec)
}

// parseReadOnlyBashInput folds command and tty keys with strings.EqualFold to align with
// Go encoding/json Unicode case folding, failing closed on duplicate, missing, or ill-typed keys.
func ParseReadOnlyBashInput(input map[string]any) (cmd string, tty bool, errReason string) {
	var (
		cmdCount int
		ttyCount int
	)
	for k, v := range input {
		trimmed := strings.TrimSpace(k)
		switch {
		case strings.EqualFold(trimmed, "command"):
			cmdCount++
			s, ok := v.(string)
			if !ok {
				return "", false, "bash command must be a string"
			}
			cmd = s
		case strings.EqualFold(trimmed, "tty"):
			ttyCount++
			if v == nil {
				continue
			}
			b, ok := v.(bool)
			if !ok {
				return "", false, "bash tty must be a boolean"
			}
			tty = b
		}
	}
	if cmdCount > 1 {
		return "", false, "duplicate bash command keys"
	}
	if ttyCount > 1 {
		return "", false, "duplicate bash tty keys"
	}
	if cmdCount == 0 {
		return "", false, "missing bash command"
	}
	return cmd, tty, ""
}

// isSpecStrictlyReadOnly reports whether a role grants zero mutation, test-bash, subagent, or MCP privileges.
func isSpecStrictlyReadOnly(spec RoleSpec) bool {
	return !spec.EnableWrite && spec.ReadOnlyBash && !spec.AllowTestBash && !spec.EnableSubagents && !spec.EnableMCP
}

// IsSubagentReadOnly reports whether an existing subagent instance was launched with a strictly read-only role.
func (m *Manager) IsSubagentReadOnly(id string) bool {
	inst := m.lookup(id)
	if inst == nil {
		return false
	}
	return inst.readOnly
}

// HasRunningDescendants reports whether any descendant subagent of parentID is currently running.
func (m *Manager) HasRunningDescendants(parentID string) bool {
	if m == nil || parentID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	visited := map[string]bool{parentID: true}
	queue := []string{parentID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for cid, inst := range m.instances {
			if inst.parentID != cur || visited[cid] {
				continue
			}
			visited[cid] = true
			inst.mu.Lock()
			isRun := inst.running && !inst.closed
			inst.mu.Unlock()
			if isRun {
				return true
			}
			queue = append(queue, cid)
		}
	}
	return false
}

// HasActiveDescendants reports whether any descendant subagent of parentID is still alive (not closed).
// µPi: prevents an idle parent/orchestrator from expiring to StatusDone while any child subagent is still active.
func (m *Manager) HasActiveDescendants(parentID string) bool {
	if m == nil || parentID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasActiveDescendantsLocked(parentID)
}

func (m *Manager) hasActiveDescendantsLocked(parentID string) bool {
	visited := map[string]bool{parentID: true}
	queue := []string{parentID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for cid, inst := range m.instances {
			if inst.parentID != cur || visited[cid] {
				continue
			}
			visited[cid] = true
			inst.mu.Lock()
			alive := !inst.closed
			inst.mu.Unlock()
			if alive {
				return true
			}
			queue = append(queue, cid)
		}
	}
	return false
}

// tryCloseOnIdle atomically checks (under m.mu -> inst.mu) that inst has zero active descendants
// and an empty inbox, and if so marks inst.closed=true and removes it from m.instances in the same
// critical section. Prevents both spawn-vs-TTL orphans and message-at-boundary drops.
// µPi: formal BugLedger fixes (f) and (h).
func (m *Manager) tryCloseOnIdle(inst *subagentInstance) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hasActiveDescendantsLocked(inst.id) {
		return false
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.closed || inst.migrating {
		if inst.closed {
			delete(m.instances, inst.id)
			return true
		}
		return false
	}
	if len(inst.inbox) > 0 {
		return false
	}
	inst.running = false
	inst.closed = true
	// Keep inst.id in m.instances until runLoop's defer completes cleanup so Manager.Dispose waits for it.
	return true
}

// AvailableRoles lists all built-in, file-discovered, and custom roles.
func (m *Manager) AvailableRoles() []RoleSpec {
	merged := make(map[string]RoleSpec)
	var agentDir, cwd string
	if m.rootSess != nil {
		cwd = m.rootSess.CWD()
		if svcs := m.rootSess.Services(); svcs != nil {
			agentDir = svcs.AgentDir()
		}
	}
	for k, v := range DiscoverFileRoles(agentDir, cwd) {
		merged[k] = v
	}
	m.mu.Lock()
	for k, v := range m.customRoles {
		merged[k] = v
	}
	m.mu.Unlock()
	for k, v := range BuiltinRoles() {
		merged[k] = v
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]RoleSpec, 0, len(keys))
	for _, k := range keys {
		out = append(out, merged[k])
	}
	return out
}

// Invoke starts a new background subagent registered on the root hub and returns immediately.
func (m *Manager) Invoke(ctx context.Context, spec InvokeSpec) (InvokeResult, error) {
	res, _, err := m.invoke(ctx, spec)
	return res, err
}

func (m *Manager) invoke(ctx context.Context, spec InvokeSpec) (InvokeResult, *subagentInstance, error) {
	if m == nil || m.rootSess == nil || m.hub == nil {
		return InvokeResult{}, nil, errors.New("subagent manager is not initialized")
	}
	if strings.TrimSpace(spec.Prompt) == "" {
		return InvokeResult{}, nil, errors.New("subagent prompt is required")
	}
	cfg := m.Config()
	nextDepth := spec.Depth
	if nextDepth <= 0 {
		nextDepth = 1
	}
	if nextDepth > cfg.MaxDepth {
		return InvokeResult{}, nil, fmt.Errorf("subagent depth limit reached (depth %d > maxDepth %d)", nextDepth, cfg.MaxDepth)
	}

	// Atomically check disposal, resolve host capacity, and reserve global + per-host concurrency slots under m.mu.
	// When the capacity gate is enabled, a gate lease replaces the legacy
	// inFlight/hostInFlight reservation. Otherwise acquireInvokeSlot parks
	// in the waitForSlot FIFO queue until a concurrency/host slot opens.
	gated := cfg.CapacityGate.Enabled
	if gated {
		// Build (and, for sharedLedgerPath, wire the shared authority)
		// before taking m.mu: ensureGateShared locks internally and
		// fails closed when a configured shared ledger is unavailable.
		if err := m.ensureGateShared(cfg); err != nil {
			return InvokeResult{}, nil, err
		}
	}
	var chosenHost resolvedHost
	var hostKey string
	var gateLease *Lease
	var gateRoute RouteSpec
	var extraProviders []ExtraChildToolProvider
	if gated {
		m.mu.Lock()
		if m.disposed {
			m.mu.Unlock()
			return InvokeResult{}, nil, errors.New("subagent manager is disposed")
		}
		if spec.gateLease != nil {
			// Wave batches reserve leases up front; use the pre-acquired one.
			gateLease = spec.gateLease
			if route, ok := m.gate.Route(gateLease.RouteName); ok {
				gateRoute = route
				chosenHost = resolvedHost{name: route.Name, target: route.Target, maxConcurrent: route.MaxConcurrent}
			}
			hostKey = strings.ToLower(strings.TrimSpace(gateLease.RouteName))
		} else {
			lease, route, err := m.gateAcquireLocked(cfg, spec)
			if err != nil {
				m.mu.Unlock()
				return InvokeResult{}, nil, err
			}
			gateLease = lease
			gateRoute = route
			chosenHost = resolvedHost{name: route.Name, target: route.Target, maxConcurrent: route.MaxConcurrent}
			hostKey = strings.ToLower(strings.TrimSpace(route.Name))
		}
		extraProviders = append([]ExtraChildToolProvider(nil), m.extraProviders...)
		m.mu.Unlock()
	} else {
		waitForSlot := cfg.WaitForSlot
		if spec.WaitForSlot != nil {
			waitForSlot = *spec.WaitForSlot
		}
		var slotErr error
		chosenHost, hostKey, extraProviders, slotErr = m.acquireInvokeSlot(ctx, cfg, spec, waitForSlot)
		if slotErr != nil {
			return InvokeResult{}, nil, slotErr
		}
	}

	slotReserved := true
	releaseSlot := func() {
		if gated || !slotReserved {
			return
		}
		slotReserved = false
		m.mu.Lock()
		m.inFlight--
		m.hostInFlight[hostKey]--
		if m.hostInFlight[hostKey] <= 0 {
			delete(m.hostInFlight, hostKey)
		}
		m.notifySlotWaitersLocked()
		m.mu.Unlock()
	}
	defer releaseSlot()
	leaseTransferred := false
	defer func() {
		if gated && gateLease != nil && !leaseTransferred {
			m.gate.Release(gateLease.ID, "setup_failed")
		}
	}()

	// µPi: Item 10 — check subagent cache-reuse setting/kill-switch and default omitted type_name to "self".
	if spec.Fork {
		if !SubagentCacheReuseEnabled() || !cfg.CacheReuseEnabled() {
			return InvokeResult{}, nil, errors.New("subagent cache reuse is disabled (subagents.cacheReuse=false or MICROPI_SUBAGENT_CACHE_REUSE=0)")
		}
		if strings.TrimSpace(spec.TypeName) == "" {
			spec.TypeName = "self"
		}
	}

	roleSpec, ok := m.ResolveRole(spec.TypeName)
	if !ok {
		return InvokeResult{}, nil, fmt.Errorf("unknown subagent type %q (define it with define_subagent or use a built-in role: %s)", spec.TypeName, BuiltinRoleList())
	}
	if spec.Fork && roleSpec.NoProjectContext {
		return InvokeResult{}, nil, fmt.Errorf("subagent role %q disables project context (inheritProjectContext: false) and cannot be launched with fork: true", roleSpec.Name)
	}
	roleLabel := strings.TrimSpace(spec.Role)
	if roleLabel == "" {
		roleLabel = roleSpec.Name
	}

	rootSvcs := m.rootSess.Services()
	if rootSvcs == nil {
		return InvokeResult{}, nil, errors.New("root session services unavailable")
	}

	parentSess := m.rootSess
	parentCWD := m.rootSess.CWD()
	if spec.ParentID != "" {
		if parentInst := m.lookup(spec.ParentID); parentInst != nil {
			if parentInst.cwd != "" {
				parentCWD = parentInst.cwd
			}
			if parentInst.sess != nil {
				parentSess = parentInst.sess
			}
		}
	}
	if strings.TrimSpace(spec.CWD) != "" {
		parentCWD = strings.TrimSpace(spec.CWD)
	}

	childCWD := parentCWD
	workspaceMode := "inherit"
	var wtPath, wtBranch string
	inst := &subagentInstance{
		parentID:     spec.ParentID,
		depth:        nextDepth,
		role:         roleLabel,
		typeName:     roleSpec.Name,
		readOnly:     isSpecStrictlyReadOnly(roleSpec),
		repoCWD:      m.rootSess.CWD(),
		keepWorktree: spec.KeepWorktree,
		silentParent: spec.SilentParent,
		oneShot:      spec.OneShot,
		verdictTool:  spec.Verdict,
		mgr:          m,
		inbox:        make(chan jobs.HubMessage, 32),
		done:         make(chan struct{}),
		running:      true,
		turnWaiter:   make(chan struct{}),
	}

	parentModel := parentSess.Model()
	parentThinking := parentSess.ThinkingLevel()
	var model *ai.Model
	var thinking ai.ModelThinkingLevel
	perModelThinkingFor := func(target *ai.Model) string {
		if rootSvcs == nil || rootSvcs.SettingsManager() == nil {
			return ""
		}
		sm := rootSvcs.SettingsManager()
		// Check per-tier thinking level override when the requested/role model spec names a tier.
		tierCand := strings.ToLower(strings.TrimSpace(spec.Model))
		if tierCand == "" || tierCand == "inherit" {
			if ov, ok := cfg.Roles[strings.ToLower(roleSpec.Name)]; ok && ov.Model != "" && !strings.EqualFold(ov.Model, "inherit") {
				tierCand = strings.ToLower(strings.TrimSpace(ov.Model))
			} else {
				tierCand = strings.ToLower(strings.TrimSpace(roleSpec.Model))
			}
		}
		if tierCand == "fast" || tierCand == "balanced" || tierCand == "strong" {
			if tierLv := sm.GetModelRoleThinkingLevel("tier:" + tierCand); tierLv != "" {
				return string(tierLv)
			}
		}
		if target == nil {
			return ""
		}
		return string(sm.GetModelThinkingLevel(target.ProviderID(), target.ID))
	}
	if spec.Fork {
		// µPi: Item 10 — fork inherits parent model & thinking level unless explicitly overridden in spec.
		if gated {
			// Gated forks must run on the leased route's provider: no
			// cross-provider fallback, ever.
			if strings.TrimSpace(spec.Model) != "" {
				var merr error
				model, merr = resolveGateModel(rootSvcs.ModelRuntime(), cfg, roleSpec.Name, spec.Model, "", gateRoute, parentModel)
				if merr != nil {
					return InvokeResult{}, nil, merr
				}
			} else {
				if parentModel == nil || parentModel.ProviderID() != gateRoute.Provider {
					return InvokeResult{}, nil, fmt.Errorf("capacity gate: fork inherits parent model, which is not on route %q provider %q", gateRoute.Name, gateRoute.Provider)
				}
				model = parentModel
			}
		} else if strings.TrimSpace(spec.Model) != "" {
			var modelErr error
			model, modelErr = ResolveModelChecked(rootSvcs.ModelRuntime(), cfg, roleSpec.Name, spec.Model, "", parentModel)
			if modelErr != nil {
				return InvokeResult{}, nil, modelErr
			}
		} else {
			model = parentModel
		}
		if strings.TrimSpace(spec.ThinkingLevel) != "" {
			thinking = ResolveThinkingLevel(cfg, roleSpec.Name, spec.ThinkingLevel, "", parentThinking, model, perModelThinkingFor(model))
		} else if trimmedSpecModel := strings.TrimSpace(spec.Model); trimmedSpecModel != "" && !strings.EqualFold(trimmedSpecModel, "inherit") {
			if pm := perModelThinkingFor(model); pm != "" {
				thinking = ai.ClampThinkingLevel(model, ai.ModelThinkingLevel(pm))
			} else {
				thinking = ai.ClampThinkingLevel(model, parentThinking)
			}
		} else {
			thinking = ai.ClampThinkingLevel(model, parentThinking)
		}
	} else if gated {
		// Strict provider-bound resolution: the model must exist on the
		// leased route's provider. ResolveModel's substring fallback is
		// forbidden here — it silently placed ws224/ws226 work on ws222.
		var merr error
		model, merr = resolveGateModel(rootSvcs.ModelRuntime(), cfg, roleSpec.Name, spec.Model, roleSpec.Model, gateRoute, parentModel)
		if merr != nil {
			return InvokeResult{}, nil, merr
		}
		thinking = ResolveThinkingLevel(cfg, roleSpec.Name, spec.ThinkingLevel, roleSpec.ThinkingLevel, m.rootSess.ThinkingLevel(), model)
	} else {
		var modelErr error
		model, modelErr = ResolveModelChecked(rootSvcs.ModelRuntime(), cfg, roleSpec.Name, spec.Model, roleSpec.Model, m.rootSess.Model())
		if modelErr != nil {
			return InvokeResult{}, nil, modelErr
		}
		thinking = ResolveThinkingLevel(cfg, roleSpec.Name, spec.ThinkingLevel, roleSpec.ThinkingLevel, m.rootSess.ThinkingLevel(), model, perModelThinkingFor(model))
	}
	if model != nil {
		inst.modelLabel = model.ProviderID() + "/" + model.ID
	}
	inst.thinkingLevel = string(thinking)

	// Register on unified Hub first to get the canonical subagent ID (sub1, sub2, ...).
	handle := m.hub.Add(jobs.JobSpec{
		Kind:          jobs.KindSubagent,
		ParentID:      spec.ParentID,
		Role:          roleLabel,
		AgentType:     roleSpec.Name,
		Model:         inst.modelLabel,
		ThinkingLevel: inst.thinkingLevel,
		StateDetail:   "starting",
		Command:       oneLineSummary(spec.Prompt, 120),
		CWD:           childCWD,
		Output:        inst.liveOutput,
		Kill:          func() { m.killTree(inst.id) },
		Deliver:       inst.deliver,
		Transcript:    inst.snapshotTranscript,
	}, time.Now())
	inst.id = handle.Job.ID
	inst.handle = handle

	var remoteMgr *remote.Manager
	switch {
	case chosenHost.target == "":
		remoteMgr = m.rootSess.Remote()
		if t, ok := remoteMgr.Target(); ok {
			inst.hostName = t.Host
		} else {
			inst.hostName = "local"
		}
	case strings.EqualFold(chosenHost.target, "local"):
		remoteMgr = nil
		inst.hostName = chosenHost.name
	default:
		var connErr error
		remoteMgr, connErr = m.getOrConnectRemote(ctx, chosenHost.target)
		if connErr != nil {
			m.cleanupFailedStart(inst, connErr)
			return InvokeResult{}, nil, connErr
		}
		inst.hostName = chosenHost.name
	}
	remoteTarget, remoteActive := remoteMgr.Target()
	if !remoteActive && spec.reuseWorktreePath != "" {
		wtPath, wtBranch = spec.reuseWorktreePath, spec.reuseWorktreeBranch
		childCWD = wtPath
		workspaceMode = "worktree"
		inst.mu.Lock()
		inst.worktreePath = wtPath
		inst.worktreeBranch = wtBranch
		inst.mu.Unlock()
		handle.Update(func(j *jobs.Job) {
			j.CWD = childCWD
			j.WorktreePath = wtPath
			j.WorktreeBranch = wtBranch
		})
	} else if !remoteActive && strings.EqualFold(strings.TrimSpace(spec.Workspace), "worktree") {
		wtBase := ""
		if agentDir := rootSvcs.AgentDir(); agentDir != "" {
			sessKey := sanitizeBranchSegment(m.rootSess.ID())
			wtBase = filepath.Join(agentDir, "worktrees", sessKey)
		}
		p, br, wtErr := CreateWorktreeIn(ctx, m.rootSess.CWD(), wtBase, inst.id, roleLabel)
		if wtErr != nil {
			// µPi: fail closed when workspace=worktree is explicitly requested outside a git repo
			// instead of silently degrading to shared-checkout edits (BugLedger finding d).
			m.cleanupFailedStart(inst, wtErr)
			if errors.Is(wtErr, ErrNotGitRepo) {
				return InvokeResult{}, nil, fmt.Errorf("create worktree for subagent %s: workspace=worktree requires a git repository (CWD %q is not a git repo); use workspace=inherit or launch from inside the git repository", inst.id, m.rootSess.CWD())
			}
			return InvokeResult{}, nil, fmt.Errorf("create worktree for subagent %s: %w", inst.id, wtErr)
		} else {
			wtPath, wtBranch = p, br
			childCWD = wtPath
			workspaceMode = "worktree"
			inst.mu.Lock()
			inst.worktreePath = wtPath
			inst.worktreeBranch = wtBranch
			inst.mu.Unlock()
			handle.Update(func(j *jobs.Job) {
				j.CWD = childCWD
				j.WorktreePath = wtPath
				j.WorktreeBranch = wtBranch
			})
		}
	}
	inst.cwd = childCWD

	// Build inline guards & optional MCP extension.
	var inlineExts []extension.InlineExtension
	var extraExtPaths []string
	if roleSpec.ReadOnlyBash && !roleSpec.EnableWrite && !roleSpec.AllowTestBash {
		inlineExts = append(inlineExts, extension.NamedInlineExtension{
			Name: "subagent-readonly-guard",
			Factory: func(pi extension.API) error {
				extension.OnReadOnlyTransparentToolCall(pi, func(_ context.Context, rawEvt extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
					evt, ok := rawEvt.(extension.CustomToolCallEvent)
					if !ok {
						return extension.ToolCallEventResult{}, nil
					}
					if evt.ToolName == "edit" || evt.ToolName == "write" || evt.ToolName == "powershell" || evt.ToolName == "write_stdin" {
						return extension.ToolCallEventResult{
							Block:  true,
							Reason: fmt.Sprintf("Subagent role %q is read-only: %s is disabled.", roleSpec.Name, evt.ToolName),
						}, nil
					}
					if evt.ToolName == "bash" {
						// µPi: Item 10/11 — interactive PTY bash sessions can send arbitrary input and mutate state.
						cmd, tty, errReason := ParseReadOnlyBashInput(evt.Input)
						if errReason != "" {
							return extension.ToolCallEventResult{
								Block:  true,
								Reason: fmt.Sprintf("Subagent role %q is read-only: invalid bash call (%s).", roleSpec.Name, errReason),
							}, nil
						}
						if tty {
							return extension.ToolCallEventResult{
								Block:  true,
								Reason: fmt.Sprintf("Subagent role %q is read-only: interactive tty bash is disabled.", roleSpec.Name),
							}, nil
						}
						if !IsSafeReadOnlyBash(cmd) {
							return extension.ToolCallEventResult{
								Block:  true,
								Reason: fmt.Sprintf("Subagent role %q is read-only: mutating bash command blocked (%s).", roleSpec.Name, oneLineSummary(cmd, 80)),
							}, nil
						}
					}
					if evt.ToolName == "bash_chain" {
						// Match steps, command, and on_fail with strings.EqualFold to align with Go json.Unmarshal Unicode case folding.
						var (
							stepsCount  int
							rawStepsVal any
						)
						for k, v := range evt.Input {
							if strings.EqualFold(strings.TrimSpace(k), "steps") {
								stepsCount++
								rawStepsVal = v
							}
						}
						if stepsCount > 1 {
							return extension.ToolCallEventResult{
								Block:  true,
								Reason: fmt.Sprintf("Subagent role %q is read-only: bash_chain has duplicate steps keys.", roleSpec.Name),
							}, nil
						}
						rawSteps, ok := rawStepsVal.([]any)
						if stepsCount == 0 || !ok || len(rawSteps) == 0 {
							return extension.ToolCallEventResult{
								Block:  true,
								Reason: fmt.Sprintf("Subagent role %q is read-only: bash_chain steps could not be validated.", roleSpec.Name),
							}, nil
						}
						for _, raw := range rawSteps {
							m, ok := raw.(map[string]any)
							if !ok {
								return extension.ToolCallEventResult{
									Block:  true,
									Reason: fmt.Sprintf("Subagent role %q is read-only: bash_chain step could not be validated.", roleSpec.Name),
								}, nil
							}
							var (
								cmdCount    int
								cmdVal      any
								onFailCount int
							)
							for k, v := range m {
								trimmed := strings.TrimSpace(k)
								switch {
								case strings.EqualFold(trimmed, "command"):
									cmdCount++
									cmdVal = v
									cmd, ok := v.(string)
									if !ok || strings.TrimSpace(cmd) == "" || !IsSafeReadOnlyBash(cmd) {
										return extension.ToolCallEventResult{
											Block:  true,
											Reason: fmt.Sprintf("Subagent role %q is read-only: mutating bash_chain command blocked (%s).", roleSpec.Name, oneLineSummary(fmt.Sprint(v), 80)),
										}, nil
									}
								case strings.EqualFold(trimmed, "on_fail"):
									onFailCount++
									if v != nil {
										onFail, ok := v.(string)
										if !ok || (strings.TrimSpace(onFail) != "" && !IsSafeReadOnlyBash(onFail)) {
											return extension.ToolCallEventResult{
												Block:  true,
												Reason: fmt.Sprintf("Subagent role %q is read-only: mutating bash_chain on_fail command blocked (%s).", roleSpec.Name, oneLineSummary(fmt.Sprint(v), 80)),
											}, nil
										}
									}
								}
							}
							if cmdCount == 0 || cmdVal == nil {
								return extension.ToolCallEventResult{
									Block:  true,
									Reason: fmt.Sprintf("Subagent role %q is read-only: bash_chain step command is missing.", roleSpec.Name),
								}, nil
							}
							if cmdCount > 1 {
								return extension.ToolCallEventResult{
									Block:  true,
									Reason: fmt.Sprintf("Subagent role %q is read-only: bash_chain step has duplicate command keys.", roleSpec.Name),
								}, nil
							}
							if onFailCount > 1 {
								return extension.ToolCallEventResult{
									Block:  true,
									Reason: fmt.Sprintf("Subagent role %q is read-only: bash_chain step has duplicate on_fail keys.", roleSpec.Name),
								}, nil
							}
						}
					}
					return extension.ToolCallEventResult{}, nil
				})
				return nil
			},
		})
	} else if !roleSpec.EnableWrite {
		inlineExts = append(inlineExts, extension.NamedInlineExtension{
			Name: "subagent-nowrite-guard",
			Factory: func(pi extension.API) error {
				extension.OnReadOnlyTransparentToolCall(pi, func(_ context.Context, rawEvt extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
					evt, ok := rawEvt.(extension.CustomToolCallEvent)
					if !ok {
						return extension.ToolCallEventResult{}, nil
					}
					if evt.ToolName == "edit" || evt.ToolName == "write" || evt.ToolName == "powershell" || evt.ToolName == "write_stdin" {
						return extension.ToolCallEventResult{
							Block:  true,
							Reason: fmt.Sprintf("Subagent role %q cannot edit files directly (%s blocked).", roleSpec.Name, evt.ToolName),
						}, nil
					}
					if roleSpec.ReadOnlyBash && evt.ToolName == "bash" {
						ttyCount := 0
						tty := false
						ttyBad := false
						for k, v := range evt.Input {
							if strings.EqualFold(strings.TrimSpace(k), "tty") {
								ttyCount++
								if v == nil {
									continue
								}
								b, ok := v.(bool)
								if !ok {
									ttyBad = true
									continue
								}
								tty = b
							}
						}
						if ttyCount > 1 || ttyBad || tty {
							return extension.ToolCallEventResult{
								Block:  true,
								Reason: fmt.Sprintf("Subagent role %q is read-only: interactive tty bash is disabled.", roleSpec.Name),
							}, nil
						}
					}
					return extension.ToolCallEventResult{}, nil
				})
				return nil
			},
		})
	}
	// Web search is opt-in per role (frontmatter `web: true`, define_subagent
	// enable_web_search, or subagents.roles[name].web in settings). Non-fork
	// children otherwise get NoExtensions and cannot web_search/web_fetch at
	// all — hydra/architect peers then have no retrieval path of their own.
	webEnabled := roleSpec.EnableWebSearch
	if ov, ok := cfg.Roles[strings.ToLower(strings.TrimSpace(spec.TypeName))]; ok && ov.Web {
		webEnabled = true
	}
	if webEnabled && !spec.Fork {
		inlineExts = append(inlineExts, websearchext.InlineExtension())
		extraExtPaths = append(extraExtPaths, "builtin:websearch")
	}

	// µPi: Item 10 — fork mode preserves parent tool schemas for KV-cache prefix reuse, so
	// role-level subagent and explicit tool allowlist restrictions must be enforced at execution time.
	if spec.Fork && (!roleSpec.EnableSubagents || nextDepth >= cfg.MaxDepth || roleSpec.ToolsSpecified || len(roleSpec.Tools) > 0) {
		blockSubagents := !roleSpec.EnableSubagents || nextDepth >= cfg.MaxDepth
		enforceZeroTools := roleSpec.ToolsSpecified && len(roleSpec.Tools) == 0
		allowedTools := slices.Clone(roleSpec.Tools)
		inlineExts = append(inlineExts, extension.NamedInlineExtension{
			Name: "subagent-fork-role-guard",
			Factory: func(pi extension.API) error {
				extension.OnReadOnlyTransparentToolCall(pi, func(_ context.Context, rawEvt extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
					evt, ok := rawEvt.(extension.CustomToolCallEvent)
					if !ok {
						return extension.ToolCallEventResult{}, nil
					}
					if enforceZeroTools {
						return extension.ToolCallEventResult{
							Block:  true,
							Reason: fmt.Sprintf("Subagent role %q does not allow any tools (blocked %q).", roleSpec.Name, evt.ToolName),
						}, nil
					}
					if blockSubagents && (evt.ToolName == "invoke_subagent" || evt.ToolName == "manage_subagents" || evt.ToolName == "define_subagent") {
						return extension.ToolCallEventResult{
							Block:  true,
							Reason: fmt.Sprintf("Subagent role %q cannot use %s (subagents disabled or max depth reached).", roleSpec.Name, evt.ToolName),
						}, nil
					}
					if len(allowedTools) > 0 && evt.ToolName != "send_message" && !(spec.Verdict && evt.ToolName == "verdict") && !slices.Contains(allowedTools, evt.ToolName) {
						return extension.ToolCallEventResult{
							Block:  true,
							Reason: fmt.Sprintf("Subagent role %q does not allow tool %q.", roleSpec.Name, evt.ToolName),
						}, nil
					}
					return extension.ToolCallEventResult{}, nil
				})
				return nil
			},
		})
	}
	if spec.Verdict {
		// Block further tool calls in the same turn once a judge has recorded a verdict.
		inlineExts = append(inlineExts, extension.NamedInlineExtension{
			Name: "subagent-verdict-guard",
			Factory: func(pi extension.API) error {
				extension.OnReadOnlyTransparentToolCall(pi, func(_ context.Context, _ extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
					if inst.hasVerdict() {
						return extension.ToolCallEventResult{
							Block:  true,
							Reason: "Verdict already recorded; judge turn has ended.",
						}, nil
					}
					return extension.ToolCallEventResult{}, nil
				})
				return nil
			},
		})
	}
	if roleSpec.EnableMCP {
		var bOpts builtin.Options
		bOpts.ConfigureMcp(rootSvcs.AgentDir(), codingagent.ConfigDirName(), nil, nil)
		for _, entry := range builtin.All(bOpts) {
			if entry.Name == "mcp" {
				inlineExts = append(inlineExts, extension.NamedInlineExtension{
					Name:        entry.Name,
					Factory:     entry.Factory,
					Replaceable: entry.Replaceable,
					Builtin:     true,
				})
				extraExtPaths = append(extraExtPaths, "builtin:mcp")
				break
			}
		}
	}

	// µPi: Item 10 — fork mode captures parent completed-turn prefix and preserves exact parent
	// SystemPrompt + tool declarations for byte-identical KV-cache prefix reuse.
	var (
		forkPrefix        []agent.AgentMessage
		cachePrefixShared bool
		initialPrompt     = spec.Prompt
		resLoaderOpts     *coding.DefaultResourceLoaderOptions
		parentActiveTools []string
		parentSysPrompt   string
	)
	if spec.Fork {
		forkPrefix = completedTurnPrefix(parentSess.Messages())
		parentSysPrompt = parentSess.SystemPrompt()
		parentActiveTools = parentSess.ActiveToolNames()
		initialPrompt = buildForkUserPrompt(inst.id, roleLabel, roleSpec, spec.ParentID, wtBranch, wtPath, spec.Prompt)
		if spec.Verdict {
			// The fork keeps the parent's system prompt, so judge mode is stated in the appended user message.
			initialPrompt += "\n\n" + judgeInstructions
		}
		resLoaderOpts = &coding.DefaultResourceLoaderOptions{
			NoExtensions:             true,
			NoThemes:                 true,
			NoPromptTemplates:        true,
			NoSkills:                 roleSpec.NoSkills,
			ExtensionFactories:       inlineExts,
			AdditionalExtensionPaths: extraExtPaths,
		}
	} else {
		var sysPrompt strings.Builder
		sysPrompt.WriteString(roleSpec.SystemPrompt)
		fmt.Fprintf(&sysPrompt, "\n\nSubagent runtime identity:\n- Your hub ID: %s\n- Your role: %s (type: %s)\n- Parent recipient ID: %s\n", inst.id, roleLabel, roleSpec.Name, parentRecipient(spec.ParentID))
		if wtBranch != "" {
			fmt.Fprintf(&sysPrompt, "- Isolated git worktree branch: %s (path: %s)\n", wtBranch, wtPath)
		}
		if remoteActive {
			fmt.Fprintf(&sysPrompt, "- Remote SSH target: %s:%s (file and shell tools execute on the remote host)\n", remoteTarget.Host, remoteTarget.Dir)
		}
		sysPrompt.WriteString("- Use send_message to communicate asynchronously with your parent or peers. Your final reply automatically reports back to your parent.\n")
		if spec.Verdict {
			// Judge mode gets its own system-prompt section: the role prompt is shared with plain invocations
			// and must not tie the role to a verdict format.
			sysPrompt.WriteString("\n" + judgeInstructions + "\n")
		}
		resLoaderOpts = &coding.DefaultResourceLoaderOptions{
			NoExtensions:             true,
			NoThemes:                 true,
			NoPromptTemplates:        true,
			NoProjectContextFiles:    roleSpec.NoProjectContext,
			NoSkills:                 roleSpec.NoSkills,
			AppendSystemPrompt:       []string{sysPrompt.String()},
			ExtensionFactories:       inlineExts,
			AdditionalExtensionPaths: extraExtPaths,
		}
	}

	childSvcs, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:                   childCWD,
		AgentDir:              rootSvcs.AgentDir(),
		ModelRuntime:          rootSvcs.ModelRuntime(),
		SettingsManager:       rootSvcs.SettingsManager(),
		ResourceLoaderOptions: resLoaderOpts,
	})
	if err != nil {
		m.cleanupFailedStart(inst, err)
		return InvokeResult{}, nil, fmt.Errorf("create subagent services: %w", err)
	}

	// Build persisted child session manager from childSvcs (not rootSvcs) so worktree children stamp childCWD as Session.CWD().
	var childSM *coding.SessionManager
	if rootPath := m.rootSess.Path(); rootPath != "" {
		subDir := filepath.Join(filepath.Dir(rootPath), "subagents", m.rootSess.ID())
		if mkErr := os.MkdirAll(subDir, 0o700); mkErr == nil {
			if sm, smErr := coding.SessionManagerFor(childSvcs, coding.SessionStartOptions{
				SessionDir: subDir,
				SessionID:  inst.id,
			}); smErr == nil {
				childSM = sm
				inst.transcriptPath = sm.Path()
				handle.Update(func(j *jobs.Job) {
					j.TranscriptPath = inst.transcriptPath
					j.OutputFile = inst.transcriptPath
				})
			}
		}
	}
	if childSM == nil {
		sm, smErr := coding.NewInMemorySessionManager(childCWD)
		if smErr != nil {
			childSvcs.Close()
			m.cleanupFailedStart(inst, smErr)
			return InvokeResult{}, nil, smErr
		}
		childSM = sm
	}

	// Assemble child custom tools: always send_message, plus subagent tools if allowed (or present in parent for fork KV-cache parity).
	var sendTool extension.ToolDefinition
	if spec.Fork {
		sendTool = m.makeForkSendMessageTool(inst.id)
	} else {
		sendTool = m.makeSendMessageTool(inst.id, spec.ParentID)
	}
	customTools := []extension.ToolDefinition{sendTool}
	if spec.Verdict {
		customTools = append(customTools, m.makeVerdictTool(inst))
	}
	includeSubagentTools := roleSpec.EnableSubagents && nextDepth < cfg.MaxDepth
	if spec.Fork && (slices.Contains(parentActiveTools, "invoke_subagent") || slices.Contains(parentActiveTools, "manage_subagents") || slices.Contains(parentActiveTools, "define_subagent")) {
		includeSubagentTools = true
	}
	if includeSubagentTools {
		customTools = append(customTools,
			m.makeInvokeTool(inst.id, nextDepth),
			m.makeManageTool(inst.id),
			m.makeDefineTool(),
		)
	}
	for _, provider := range extraProviders {
		customTools = append(customTools, provider(inst.id, roleLabel, roleSpec.Name)...)
	}

	createOpts := coding.CreateAgentSessionFromServicesOptions{
		Services:             childSvcs,
		SessionManager:       childSM,
		Model:                model,
		ThinkingLevel:        thinking,
		CustomTools:          customTools,
		BackgroundJobs:       m.hub,
		SharedBackgroundJobs: true,
		// µPi: the subagent acts as its own hub identity; its background jobs and wait scopes carry it ('Hardened wait' D1).
		HubAgentID:        inst.id,
		Remote:            remoteMgr,
		SharedRemote:      remoteMgr != nil,
		SkipDocsearchWarm: workspaceMode == "worktree" || remoteActive || roleSpec.NoProjectContext,
	}
	if m.rootSess != nil {
		guardCWD := childCWD
		createOpts.ProviderGuard = &coding.ProviderGuard{
			CheckRequest: func(ctx context.Context, payload any, reqModel *ai.Model, cwd string) (any, error) {
				if guardCWD != "" {
					cwd = guardCWD
				}
				return m.rootSess.CheckProviderRequest(ctx, payload, reqModel, cwd)
			},
			CheckHeaders: func(ctx context.Context, headers ai.ProviderHeaders, reqModel *ai.Model, cwd string) (ai.ProviderHeaders, error) {
				if guardCWD != "" {
					cwd = guardCWD
				}
				return m.rootSess.CheckProviderHeaders(ctx, headers, reqModel, cwd)
			},
		}
	}
	if spec.Fork {
		// µPi: preserve parent's exact tool declarations and SystemPrompt when forking; restricted
		// roles remain enforced at execution time by the inline read-only/no-write tool call hooks.
		// A forked judge additionally gets the verdict tool, which costs it the shared cache prefix.
		if len(parentActiveTools) > 0 {
			createOpts.Tools = slices.Clone(parentActiveTools)
			if spec.Verdict {
				createOpts.Tools = append(createOpts.Tools, "verdict")
			}
		}
	} else {
		if roleSpec.ToolsSpecified && len(roleSpec.Tools) == 0 {
			createOpts.Tools = []string{}
		} else if len(roleSpec.Tools) > 0 {
			tools := slices.Clone(roleSpec.Tools)
			if !slices.Contains(tools, "send_message") {
				tools = append(tools, "send_message")
			}
			if spec.Verdict && !slices.Contains(tools, "verdict") {
				tools = append(tools, "verdict")
			}
			createOpts.Tools = tools
		} else if !roleSpec.EnableWrite {
			createOpts.ExcludeTools = []string{"edit", "write", "powershell"}
		}
	}

	if spec.Fork && len(forkPrefix) > 0 {
		for _, m := range forkPrefix {
			_, _ = childSM.AppendMessage(m)
		}
	}

	created, err := coding.CreateAgentSessionFromServices(createOpts)
	if err != nil {
		childSvcs.Close()
		m.cleanupFailedStart(inst, err)
		return InvokeResult{}, nil, fmt.Errorf("create subagent session: %w", err)
	}
	_ = created.Session.BindExtensions(context.Background(), coding.ExtensionBindings{
		Mode: extension.ModePrint,
	})
	if spec.Verdict {
		// End the judge's turn immediately once verdict is recorded, even when verdict was batched
		// with other tool calls whose own Terminate flag is false.
		prevFinish := created.Session.Agent().FinishTurnHook()
		created.Session.Agent().SetFinishTurn(func(ctx context.Context, turn agent.AgentTurnContext) (*agent.AgentTurnDecision, error) {
			if inst.hasVerdict() {
				return &agent.AgentTurnDecision{Action: agent.AgentTurnEnd}, nil
			}
			if prevFinish != nil {
				return prevFinish(ctx, turn)
			}
			return nil, nil
		})
	}

	if spec.Fork && len(forkPrefix) > 0 {
		if len(created.Session.Messages()) == 0 {
			created.Session.Agent().SetMessages(forkPrefix)
		}
		sameModel := model != nil && parentModel != nil && model.ID == parentModel.ID && model.ProviderID() == parentModel.ProviderID()
		samePrompt := created.Session.SystemPrompt() == parentSysPrompt
		sameTools := slices.Equal(created.Session.ActiveToolNames(), parentActiveTools)
		cachePrefixShared = sameModel && samePrompt && sameTools && workspaceMode == "inherit"
	}

	runCtx, cancel := context.WithCancel(context.Background())
	inst.sess = created.Session
	inst.svcs = childSvcs
	inst.cancel = cancel

	// Re-check disposed and parent liveness under m.mu before registering and launching runLoop
	// so Dispose never leaks a child and a child can never slip under a terminal/closing parent (BugLedger f).
	m.mu.Lock()
	parentDead := false
	parentSuppressed := false
	parentKeepWT := false
	if spec.ParentID != "" && !strings.EqualFold(spec.ParentID, jobs.RootAgentID) {
		parent, ok := m.instances[spec.ParentID]
		if !ok {
			parentDead = true
		} else {
			parent.mu.Lock()
			parentSuppressed = parent.suppressParentNotify
			parentKeepWT = parent.keepWorktree
			parentDead = parent.closed || parent.killed || parentSuppressed
			parent.mu.Unlock()
		}
	}
	if m.disposed || parentDead {
		if !gated {
			m.inFlight--
			m.hostInFlight[hostKey]--
			if m.hostInFlight[hostKey] <= 0 {
				delete(m.hostInFlight, hostKey)
			}
		}
		slotReserved = false
		m.notifySlotWaitersLocked()
		m.mu.Unlock()
		if parentDead && !parentSuppressed && spec.ParentID != "" && !strings.EqualFold(spec.ParentID, jobs.RootAgentID) && m.hub != nil {
			parentSuppressed = m.hub.IsSilent(spec.ParentID)
		}
		if parentSuppressed && inst.handle != nil {
			inst.handle.SetSilent()
		}
		if parentKeepWT {
			inst.mu.Lock()
			inst.keepWorktree = true
			inst.mu.Unlock()
		}
		cancel()
		_ = created.Session.Close()
		childSvcs.Close()
		errMsg := "subagent manager is disposed"
		if parentDead {
			errMsg = fmt.Sprintf("parent subagent %s is no longer active", spec.ParentID)
		}
		m.cleanupFailedStart(inst, errors.New(errMsg))
		return InvokeResult{}, nil, errors.New(errMsg)
	}
	unsub := created.Session.Subscribe(inst.onAgentEvent)
	m.instances[inst.id] = inst
	if gated {
		inst.gateLease = gateLease
		inst.gateRoute = gateRoute.Name
		leaseTransferred = true
		m.mu.Unlock()
		m.recordDispatch(inst, "single-"+inst.id, gateLease)
		m.mu.Lock()
	} else {
		m.inFlight--
		m.hostInFlight[hostKey]--
		if m.hostInFlight[hostKey] <= 0 {
			delete(m.hostInFlight, hostKey)
		}
	}
	slotReserved = false
	m.mu.Unlock()

	go inst.runLoop(runCtx, initialPrompt, unsub)

	return InvokeResult{
		ID:                   inst.id,
		Role:                 roleLabel,
		TypeName:             roleSpec.Name,
		Model:                inst.modelLabel,
		ThinkingLevel:        inst.thinkingLevel,
		Host:                 inst.hostName,
		Workspace:            workspaceMode,
		WorktreePath:         wtPath,
		WorktreeBranch:       wtBranch,
		TranscriptPath:       inst.transcriptPath,
		Status:               string(jobs.StatusRunning),
		CachePrefixShared:    cachePrefixShared,
		ForkedPrefixMessages: len(forkPrefix),
	}, inst, nil
}

// InvokeAndWait launches a subagent and blocks until its first turn settles (idle/done/failed/killed),
// an incoming message wakes the caller (when spec.InterruptOnWake is true), or ctx cancels.
func (m *Manager) InvokeAndWait(ctx context.Context, spec InvokeSpec) (InvokeResult, error) {
	// Register wake listener before m.invoke so a message arriving during worktree/session
	// setup is never missed before we enter the select below.
	var wakeCh <-chan struct{}
	if spec.InterruptOnWake && m.hub != nil {
		owner := spec.ParentID
		if owner == jobs.RootAgentID {
			owner = ""
		}
		var unregister func()
		wakeCh, unregister = m.hub.RegisterWake(owner)
		defer unregister()
	}

	res, inst, err := m.invoke(ctx, spec)
	if err != nil {
		return res, err
	}
	if inst == nil {
		return res, nil
	}
	inst.mu.Lock()
	waitCh := inst.turnWaiter
	inst.mu.Unlock()

	select {
	case <-waitCh:
	case <-inst.done:
	case <-wakeCh:
		inst.mu.Lock()
		select {
		case <-waitCh:
			res.Output = inst.lastOutput
			res.Error = inst.lastErr
			res.Verdict = inst.lastVerdict
			res.VerdictNudges = inst.lastNudges
			inst.mu.Unlock()
			if job, ok := m.hub.Get(res.ID); ok {
				res.Status = string(job.Status)
			}
		default:
			// Leave the subagent running in the background and re-enable parent notification
			// so its eventual completion is reported to the caller.
			inst.silentParent = false
			res.Output = inst.lastOutput
			res.Error = inst.lastErr
			res.Interrupted = true
			res.Status = string(jobs.StatusRunning)
			inst.mu.Unlock()
		}
		return res, nil
	case <-ctx.Done():
		m.Kill(res.ID)
		return res, ctx.Err()
	}

	inst.mu.Lock()
	res.Output = inst.lastOutput
	res.Error = inst.lastErr
	res.Verdict = inst.lastVerdict
	res.VerdictNudges = inst.lastNudges
	inst.mu.Unlock()
	if job, ok := m.hub.Get(res.ID); ok {
		res.Status = string(job.Status)
	}
	return res, nil
}

func (m *Manager) cleanupFailedStart(inst *subagentInstance, err error) {
	inst.mu.Lock()
	wtPath := inst.worktreePath
	wtBranch := inst.worktreeBranch
	keepWT := inst.keepWorktree
	inst.closed = true
	inst.running = false
	inst.mu.Unlock()
	if !keepWT && (wtPath != "" || wtBranch != "") {
		RemoveWorktree(context.Background(), inst.repoCWD, wtPath, wtBranch)
	}
	if inst.handle != nil {
		inst.handle.End(jobs.StatusFailed, nil, err.Error())
	}
	close(inst.done)
}

func (m *Manager) lookup(id string) *subagentInstance {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.instances[id]
}

// SendMessage sends a hub message from `from` to `to`.
func (m *Manager) SendMessage(from, to, body string) (jobs.HubMessage, error) {
	if m == nil || m.hub == nil {
		return jobs.HubMessage{}, errors.New("subagent hub unavailable")
	}
	return m.hub.SendMessage(from, to, body)
}

// List returns live metadata for all tracked subagents.
func (m *Manager) List() []SubagentInfo {
	if m == nil || m.hub == nil {
		return nil
	}
	subs := m.hub.Subagents()
	out := make([]SubagentInfo, 0, len(subs))
	for _, j := range subs {
		var hostName string
		if inst := m.lookup(j.ID); inst != nil {
			hostName = inst.hostName
		}
		out = append(out, SubagentInfo{
			ID:             j.ID,
			ParentID:       j.ParentID,
			Role:           j.Role,
			Type:           j.AgentType,
			Model:          j.Model,
			ThinkingLevel:  j.ThinkingLevel,
			Host:           hostName,
			State:          string(j.Status),
			StateDetail:    j.StateDetail,
			WorktreePath:   j.WorktreePath,
			WorktreeBranch: j.WorktreeBranch,
			TranscriptPath: j.TranscriptPath,
			LastMessage:    j.LastMessage,
		})
	}
	// Queued capacity-gate tasks have no hub entry yet; surface them so
	// operators can see pending work instead of treating it as lost.
	m.mu.Lock()
	queued := append([]queuedTask(nil), m.queued...)
	m.mu.Unlock()
	for _, q := range queued {
		role := strings.TrimSpace(q.Spec.Role)
		if role == "" {
			role = q.Spec.TypeName
		}
		host := q.Target
		if host == "" {
			host = strings.TrimSpace(q.Spec.Host)
		}
		out = append(out, SubagentInfo{
			ID:          q.ID,
			ParentID:    q.ParentID,
			Role:        role,
			Type:        q.Spec.TypeName,
			Host:        host,
			State:       "queued",
			StateDetail: "waiting for capacity",
			LastMessage: "queued in batch " + q.BatchID,
		})
	}
	return out
}

// collectDescendants returns all descendant subagent IDs of rootID (cycle-safe).
func (m *Manager) collectDescendants(rootID string) []string {
	var descendants []string
	m.mu.Lock()
	visited := map[string]bool{rootID: true}
	var walk func(parent string)
	walk = func(parent string) {
		for cid, inst := range m.instances {
			if inst.parentID == parent && !visited[cid] {
				visited[cid] = true
				descendants = append(descendants, cid)
				walk(cid)
			}
		}
	}
	walk(rootID)
	m.mu.Unlock()
	return descendants
}

// killTree terminates inst id and all of its descendants without re-entering m.hub.Kill(id).
// Used as the JobSpec.Kill callback so killing via TUI Hub or Desktop KillJob cascades cleanly.
func (m *Manager) killTree(id string) {
	parentSuppressed := false
	parentKeepWT := false
	if inst := m.lookup(id); inst != nil {
		inst.mu.Lock()
		parentSuppressed = inst.suppressParentNotify
		parentKeepWT = inst.keepWorktree
		inst.mu.Unlock()
	}
	for _, cid := range m.collectDescendants(id) {
		if parentSuppressed {
			m.hub.SetSilent(cid)
		}
		if cinst := m.lookup(cid); cinst != nil && (parentSuppressed || parentKeepWT) {
			cinst.mu.Lock()
			if parentSuppressed {
				cinst.suppressParentNotify = true
			}
			if parentKeepWT {
				cinst.keepWorktree = true
			}
			cinst.mu.Unlock()
		}
		m.hub.Kill(cid)
	}
	if inst := m.lookup(id); inst != nil {
		inst.kill()
	}
}

// CancelQueued removes one queued (not yet launched) task by its queued-N
// ID and marks it cancelled in the ledger. Returns false when no queued
// task has that ID. Wave groups keep their remaining members.
func (m *Manager) CancelQueued(id string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	for i, q := range m.queued {
		if q.ID == id {
			m.queued = append(m.queued[:i], m.queued[i+1:]...)
			m.mu.Unlock()
			if l := m.ensureLedger(); l != nil {
				_ = l.SetTaskState(id, "cancelled")
			}
			return true
		}
	}
	m.mu.Unlock()
	return false
}

// Kill terminates a subagent and all of its descendant subagents recursively.
func (m *Manager) Kill(id string) bool {
	if m == nil || m.hub == nil {
		return false
	}
	for _, cid := range m.collectDescendants(id) {
		m.hub.Kill(cid)
	}
	return m.hub.Kill(id)
}

// silentDrainOwner is a sentinel owner ID that matches no real subagent so
// WaitAndTakeUnreportedScoped claims only the job IDs explicitly listed in scope.
const silentDrainOwner = "__silent_kill__"

// drainHubReports marks pending or unreported terminal hub reports for ids as already
// reported so the root session's JobReporter cannot wake a turn for them.
func (m *Manager) drainHubReports(ids []string) {
	if m == nil || m.hub == nil || len(ids) == 0 {
		return
	}
	scope := make(jobs.JobScope, len(ids))
	for _, id := range ids {
		if id != "" {
			scope[id] = true
		}
	}
	if len(scope) == 0 {
		return
	}
	_, _ = m.hub.WaitAndTakeUnreportedScoped(context.Background(), 0, jobs.ReportedMessage, silentDrainOwner, scope)
}

func (m *Manager) killSilentIDs(ids []string, preserveWorktrees bool) error {
	if m == nil || m.hub == nil {
		return errors.New("subagent manager is not initialized")
	}
	if len(ids) == 0 {
		return nil
	}
	var waitChs []chan struct{}
	for _, id := range ids {
		// Permanently silence on the hub before setting suppressParentNotify, draining,
		// or canceling so an in-flight NotifyParent/SendMessage cannot reopen a report.
		m.hub.SetSilent(id)
		if inst := m.lookup(id); inst != nil {
			inst.mu.Lock()
			inst.suppressParentNotify = true
			if preserveWorktrees {
				inst.keepWorktree = true
			}
			done := inst.done
			inst.mu.Unlock()
			if done != nil {
				waitChs = append(waitChs, done)
			}
		}
	}
	// Drain any pre-existing PendingReport or already-terminal report before canceling.
	m.drainHubReports(ids)
	for _, id := range ids {
		m.hub.Kill(id)
	}
	if len(waitChs) > 0 {
		timer := time.NewTimer(3 * time.Second)
		for _, ch := range waitChs {
			select {
			case <-ch:
			case <-timer.C:
				goto drainedWait
			}
		}
	drainedWait:
		timer.Stop()
	}
	// Drain again now that runLoop defers have transitioned killed jobs to StatusKilled.
	m.drainHubReports(ids)
	return nil
}

// KillSilent terminates subagent id and all of its descendants without waking the parent
// session or leaving unreported hub/job reports behind.
// µPi: C0 — used by /teamwork stop and /swarm stop.
func (m *Manager) KillSilent(id string) error {
	if m == nil || m.hub == nil {
		return errors.New("subagent manager is not initialized")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("subagent id is required")
	}
	descendants := m.collectDescendants(id)
	allIDs := make([]string, 0, len(descendants)+1)
	allIDs = append(allIDs, descendants...)
	allIDs = append(allIDs, id)
	return m.killSilentIDs(allIDs, false)
}

// KillPreservingWorktreesSilent terminates subagent id and all of its descendants while
// preserving their git worktrees and suppressing parent wake-up notifications.
// µPi: C0 — used by /teamwork pause and /swarm pause.
func (m *Manager) KillPreservingWorktreesSilent(id string) error {
	if m == nil || m.hub == nil {
		return errors.New("subagent manager is not initialized")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("subagent id is required")
	}
	descendants := m.collectDescendants(id)
	allIDs := make([]string, 0, len(descendants)+1)
	allIDs = append(allIDs, descendants...)
	allIDs = append(allIDs, id)
	return m.killSilentIDs(allIDs, true)
}

// KillPreservingWorktrees terminates subagent id and all of its descendants while marking
// their git worktrees preserved so a paused workflow can inspect or resume them later.
// µPi: backs /teamwork pause.
func (m *Manager) KillPreservingWorktrees(id string) bool {
	if m == nil || m.hub == nil {
		return false
	}
	for _, cid := range m.collectDescendants(id) {
		m.PreserveWorktree(cid, true)
		m.hub.Kill(cid)
	}
	m.PreserveWorktree(id, true)
	return m.hub.Kill(id)
}

// KillAll terminates every active subagent managed by this Manager.
func (m *Manager) KillAll() {
	if m == nil || m.hub == nil {
		return
	}
	// Terminate every live instance, but only mid-turn instances are
	// marked killed: an idle instance whose last turn completed keeps
	// its completed state instead of being relabeled "killed".
	for _, sub := range m.hub.ActiveSubagents() {
		inst := m.lookup(sub.ID)
		if inst == nil {
			continue
		}
		inst.mu.Lock()
		running := inst.running && !inst.closed
		inst.mu.Unlock()
		if running {
			m.hub.Kill(sub.ID)
		} else {
			inst.stopIdle()
		}
	}
	// Purge the capacity-gate queue too: killed queued tasks must not
	// dispatch later as phantom completions.
	m.mu.Lock()
	purged := m.queued
	m.queued = nil
	m.mu.Unlock()
	if len(purged) > 0 {
		if l := m.ensureLedger(); l != nil {
			for _, q := range purged {
				_ = l.SetTaskState(q.ID, "cancelled")
			}
		}
	}
}

// PreserveWorktree marks a subagent's worktree as kept (e.g., on merge conflict for user review).
func (m *Manager) PreserveWorktree(id string, keep bool) {
	if inst := m.lookup(id); inst != nil {
		inst.mu.Lock()
		inst.keepWorktree = keep
		inst.mu.Unlock()
	}
}

// WorktreeInfo returns the worktree path and branch of subagent id, if any.
func (m *Manager) WorktreeInfo(id string) (wtPath, branch string, ok bool) {
	inst := m.lookup(id)
	if inst == nil {
		return "", "", false
	}
	inst.mu.Lock()
	wtPath = inst.worktreePath
	branch = inst.worktreeBranch
	inst.mu.Unlock()
	if wtPath == "" {
		return "", "", false
	}
	return wtPath, branch, true
}

// ClearWorktree clears a subagent's tracked worktree after successful merge & cleanup.
func (m *Manager) ClearWorktree(id string) {
	inst := m.lookup(id)
	if inst == nil {
		return
	}
	inst.mu.Lock()
	inst.worktreePath = ""
	inst.worktreeBranch = ""
	inst.mu.Unlock()
	if inst.handle != nil {
		inst.handle.Update(func(j *jobs.Job) {
			j.WorktreePath = ""
			j.WorktreeBranch = ""
		})
	}
}

// Dispose stops all subagents and waits briefly for cleanup.
func (m *Manager) Dispose() {
	m.mu.Lock()
	if m.disposed {
		m.mu.Unlock()
		return
	}
	m.disposed = true
	all := make([]*subagentInstance, 0, len(m.instances))
	for _, inst := range m.instances {
		all = append(all, inst)
	}
	remotes := make([]*remote.Manager, 0, len(m.hostRemotes))
	for _, rm := range m.hostRemotes {
		remotes = append(remotes, rm)
	}
	m.hostRemotes = nil
	m.notifySlotWaitersLocked()
	m.mu.Unlock()

	for _, inst := range all {
		inst.kill()
	}
	deadline := time.After(3 * time.Second)
	for _, inst := range all {
		select {
		case <-inst.done:
		case <-deadline:
			for _, rm := range remotes {
				rm.Disconnect()
			}
			return
		}
	}
	for _, rm := range remotes {
		rm.Disconnect()
	}
}

func (inst *subagentInstance) appendTranscript(entry jobs.TranscriptEntry) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}
	inst.mu.Lock()
	inst.transcript = append(inst.transcript, entry)
	if len(inst.transcript) > 200 {
		inst.transcript = inst.transcript[len(inst.transcript)-200:]
	}
	inst.mu.Unlock()
}

func (inst *subagentInstance) snapshotTranscript() []jobs.TranscriptEntry {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	out := make([]jobs.TranscriptEntry, len(inst.transcript))
	copy(out, inst.transcript)
	return out
}

func (inst *subagentInstance) liveOutput() string {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	var b strings.Builder
	for _, e := range inst.transcript {
		fmt.Fprintf(&b, "[%s] %s", e.Role, e.Text)
		if !strings.HasSuffix(e.Text, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func (inst *subagentInstance) onAgentEvent(ev agent.AgentEvent) {
	switch e := ev.(type) {
	case agent.ToolExecutionStartEvent:
		inst.mu.Lock()
		inst.inFlightTools++
		inst.mu.Unlock()
		detail := "tool: " + e.ToolName
		inst.handle.Update(func(j *jobs.Job) { j.StateDetail = detail })
		argsText := ""
		if len(e.Args) > 0 {
			argsText = oneLineSummary(string(e.Args), 120)
		}
		inst.appendTranscript(jobs.TranscriptEntry{
			Role:     "tool",
			ToolName: e.ToolName,
			Text:     fmt.Sprintf("%s %s", e.ToolName, argsText),
		})
	case agent.ToolExecutionEndEvent:
		inst.mu.Lock()
		if inst.inFlightTools > 0 {
			inst.inFlightTools--
		}
		inst.mu.Unlock()
		if e.IsError {
			inst.appendTranscript(jobs.TranscriptEntry{
				Role:     "tool",
				ToolName: e.ToolName,
				IsError:  true,
				Text:     fmt.Sprintf("%s failed", e.ToolName),
			})
		}
		inst.handle.Update(func(j *jobs.Job) { j.StateDetail = "thinking" })
	case agent.MessageEndEvent:
		if e.Message.Assistant != nil {
			if txt := extractAssistantMessageText(e.Message.Assistant); txt != "" {
				inst.appendTranscript(jobs.TranscriptEntry{
					Role: "assistant",
					Text: txt,
				})
			}
		}
	}
}

func (inst *subagentInstance) deliver(msg jobs.HubMessage) error {
	formatted := hubMessageText(msg)
	inst.appendTranscript(jobs.TranscriptEntry{
		Role: "message",
		Text: fmt.Sprintf("from %s: %s", msg.From, msg.Body),
	})
	// µPi: hold inst.mu across closed check and non-blocking inbox send so tryCloseOnIdle
	// can never close an instance after a message was admitted to its inbox (BugLedger h).
	inst.mu.Lock()
	if inst.closed {
		inst.mu.Unlock()
		return fmt.Errorf("subagent %s is closed", inst.id)
	}
	if inst.migrating {
		inst.mu.Unlock()
		return fmt.Errorf("subagent %s is migrating", inst.id)
	}
	isRunning := inst.running
	inFlightTools := inst.inFlightTools
	sess := inst.sess
	if isRunning && sess != nil && sess.IsStreaming() {
		if inFlightTools > 0 {
			// µPi: #96 a tool (e.g. edit/write/bash) is actively executing; queue the steer so
			// in-flight writes finish cleanly and agent_loop picks up the steer right after.
			inst.mu.Unlock()
			sess.QueueSteer(formatted, nil)
			return nil
		}
		// µPi: #96 active model generation with 0 in-flight tools: enqueue on inbox and abort
		// the current stream so runPrompt immediately pivots to the steering message without
		// waiting for the stalled generation to finish or emit a tool call.
		select {
		case inst.inbox <- msg:
			inst.steerInterrupted = true
			inst.mu.Unlock()
			sess.RequestAbort()
			return nil
		default:
			inst.mu.Unlock()
			return fmt.Errorf("subagent %s inbox is full", inst.id)
		}
	}
	select {
	case inst.inbox <- msg:
		inst.mu.Unlock()
		return nil
	default:
		inst.mu.Unlock()
		return fmt.Errorf("subagent %s inbox is full", inst.id)
	}
}

func (inst *subagentInstance) kill() {
	inst.mu.Lock()
	if inst.closed {
		inst.mu.Unlock()
		return
	}
	inst.closed = true
	inst.killed = true
	cancel := inst.cancel
	sess := inst.sess
	inst.mu.Unlock()

	if inst.mgr != nil {
		inst.mgr.notifySlotWaiters()
	}
	if cancel != nil {
		cancel()
	}
	if sess != nil {
		sess.RequestAbort()
	}
}

// stopIdle terminates an idle instance whose last turn already completed,
// without marking it killed: the runLoop exit keeps the completed terminal
// state instead of relabeling a successful turn as a kill.
func (inst *subagentInstance) stopIdle() {
	inst.mu.Lock()
	if inst.closed {
		inst.mu.Unlock()
		return
	}
	inst.closed = true
	cancel := inst.cancel
	sess := inst.sess
	inst.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if sess != nil {
		sess.RequestAbort()
	}
}

// sendTurn delivers text to the subagent session, then runs any steering message that queued up while it ran.
func (inst *subagentInstance) sendTurn(ctx context.Context, text string) error {
	_, sendErr := inst.sess.Send(ctx, text)
	// Drain any steering message that raced into the session's pending queue right as Send exited.
	for ctx.Err() == nil && inst.sess.HasPendingMessages() {
		if _, err := inst.sess.Agent().ContinueMessages(ctx); err != nil {
			if sendErr == nil {
				sendErr = err
			}
			break
		}
	}
	return sendErr
}

// extractTurnOutcome inspects messages appended during a Send() call so provider/LLM errors
// (where Session.Send returns err == nil with StopReasonError on the assistant message) are
// surfaced cleanly instead of silently hanging or replaying a stale previous turn's text.
func extractTurnOutcome(sess *coding.Session, prevMsgCount int, sendErr error) (reply string, turnErr string) {
	if sendErr != nil {
		turnErr = sendErr.Error()
	}
	if sess != nil {
		msgs := sess.Messages()
		if prevMsgCount < 0 || prevMsgCount > len(msgs) {
			prevMsgCount = 0
		}
		var lastErrMsg string
		for i := len(msgs) - 1; i >= prevMsgCount; i-- {
			asst := msgs[i].Assistant
			if asst == nil {
				continue
			}
			if reply == "" {
				if txt := extractAssistantMessageText(asst); txt != "" {
					reply = txt
				}
			}
			if lastErrMsg == "" && (asst.StopReason == ai.StopReasonError || asst.StopReason == ai.StopReasonAborted) {
				if strings.TrimSpace(asst.ErrorMessage) != "" {
					lastErrMsg = strings.TrimSpace(asst.ErrorMessage)
				} else {
					lastErrMsg = string(asst.StopReason)
				}
			}
		}
		if turnErr == "" && lastErrMsg != "" {
			turnErr = lastErrMsg
		}
		if turnErr == "" && sess.Agent() != nil {
			if ae := strings.TrimSpace(sess.Agent().ErrorMessage()); ae != "" && reply == "" {
				turnErr = ae
			}
		}
	}
	if turnErr != "" && reply == "" {
		reply = "Error: " + turnErr
	}
	return reply, turnErr
}

// runTurnWithSteer runs one turn and pivots cleanly if deliver() aborted an active
// model-generation stream to deliver a steering message. Shared by runPrompt and nudgeForVerdict.
func (inst *subagentInstance) runTurnWithSteer(ctx context.Context, promptText string, resetVerdictOnSteer bool) (prevCount int, sendErr error) {
	currentPrompt := promptText
	for {
		inst.appendTranscript(jobs.TranscriptEntry{Role: "user", Text: currentPrompt})

		prevCount = 0
		if inst.sess != nil {
			prevCount = len(inst.sess.Messages())
		}
		sendErr = inst.sendTurn(ctx, currentPrompt)

		// µPi: #96 if deliver() intentionally aborted an active model-generation stream
		// to deliver a steering message, pivot immediately to the queued steering message
		// without reporting a spurious abort error or flickering idle.
		inst.mu.Lock()
		wasSteerInterrupted := inst.steerInterrupted
		inst.steerInterrupted = false
		inst.inFlightTools = 0
		inst.mu.Unlock()

		if wasSteerInterrupted && ctx.Err() == nil {
			select {
			case nextMsg := <-inst.inbox:
				if resetVerdictOnSteer {
					inst.mu.Lock()
					inst.verdict = nil
					inst.mu.Unlock()
				}
				currentPrompt = hubMessageText(nextMsg)
				sendErr = nil
				inst.handle.Update(func(j *jobs.Job) {
					j.Status = jobs.StatusRunning
					j.StateDetail = "steered"
				})
				continue
			default:
			}
		}

		break
	}
	return prevCount, sendErr
}

func (inst *subagentInstance) runLoop(ctx context.Context, initialPrompt string, unsub func()) {
	defer func() {
		if unsub != nil {
			unsub()
		}
		inst.mu.Lock()
		inst.running = false
		inst.closed = true
		wasKilled := inst.killed
		tail := inst.lastOutput
		if tail == "" && inst.lastErr != "" {
			tail = inst.lastErr
		}
		wtPath := inst.worktreePath
		wtBranch := inst.worktreeBranch
		if inst.turnWaiter != nil {
			select {
			case <-inst.turnWaiter:
			default:
				close(inst.turnWaiter)
			}
		}
		inst.mu.Unlock()

		// µPi: drain and record any queued inbox messages on shutdown/kill so in-flight work items
		// never vanish without a trace (BugLedger i/j).
		for {
			select {
			case dropped := <-inst.inbox:
				inst.appendTranscript(jobs.TranscriptEntry{
					Role: "system",
					Text: fmt.Sprintf("[dropped on shutdown] from %s: %s", dropped.From, dropped.Body),
				})
			default:
				goto inboxDrained
			}
		}
	inboxDrained:

		if inst.sess != nil {
			_ = inst.sess.Close()
		}
		if inst.svcs != nil {
			inst.svcs.Close()
		}
		// Re-read keepWorktree right before removal so a late KillPreservingWorktreesSilent / PreserveWorktree cannot lose its worktree.
		inst.mu.Lock()
		keepWT := inst.keepWorktree
		inst.mu.Unlock()
		if !keepWT && (wtPath != "" || wtBranch != "") {
			RemoveWorktree(context.Background(), inst.repoCWD, wtPath, wtBranch)
		}
		finalStatus := jobs.StatusDone
		if wasKilled {
			finalStatus = jobs.StatusKilled
		}
		inst.mu.Lock()
		suppressed := inst.suppressParentNotify
		silentParent := inst.silentParent
		inst.mu.Unlock()
		// µPi: SilentParent subagents (e.g. InvokeAndWait auditors/back-translators) must also end
		// silently so they do not leak background-job completion steers into the parent's steering queue.
		if suppressed || silentParent {
			inst.handle.EndSilent(finalStatus, nil, tail)
			inst.mgr.drainHubReports([]string{inst.id})
		} else {
			inst.handle.End(finalStatus, nil, tail)
		}

		inst.mgr.mu.Lock()
		delete(inst.mgr.instances, inst.id)
		inst.mgr.notifySlotWaitersLocked()
		inst.mgr.mu.Unlock()

		close(inst.done)
	}()

	runPrompt := func(promptText string, notifyOnFinish bool, acquireSlot bool) bool {
		if acquireSlot {
			if err := inst.mgr.acquireTurnSlot(ctx, inst); err != nil {
				// tryGateWake already acquired a gate lease and
				// started its heartbeat; a cancelled slot wait must
				// release both or the slot leaks forever.
				inst.mgr.releaseWakeLease(inst)
				return false
			}
		} else {
			inst.mu.Lock()
			inst.running = true
			inst.inFlightTools = 0
			inst.steerInterrupted = false
			// A verdict belongs to one turn: a judge woken for another turn records a new one.
			inst.verdict = nil
			inst.mu.Unlock()
		}
		inst.handle.Update(func(j *jobs.Job) {
			j.Status = jobs.StatusRunning
			j.StateDetail = "thinking"
		})

		prevCount, sendErr := inst.runTurnWithSteer(ctx, promptText, true)
		reply, turnErr := extractTurnOutcome(inst.sess, prevCount, sendErr)

		// µPi: a judge that ended without a verdict is asked for it before its turn counts as verdict-less.
		var nudges int
		if inst.verdictTool {
			reply, turnErr, nudges = inst.nudgeForVerdict(ctx, reply, turnErr)
		}

		inst.mu.Lock()
		inst.running = false
		// Per-turn lease: release at turn end; idle wakes re-acquire before
		// the next turn (see tryGateWake).
		hadGateLease := inst.gateLease != nil && inst.mgr.gate != nil
		var endedLease *Lease
		if hadGateLease {
			endedLease = inst.gateLease
			inst.mgr.gate.Release(endedLease.ID, "turn_complete")
			inst.gateLease = nil
		}
		if inst.killed {
			// A kill cancels the turn context; report "killed", not the
			// indistinguishable "context canceled".
			turnErr = "killed"
		}
		inst.lastErr = turnErr
		inst.lastVerdict = inst.verdict
		inst.lastNudges = nudges
		if inst.verdict != nil {
			reply = inst.verdict.report()
		}
		inst.lastOutput = reply
		suppressed := inst.suppressParentNotify
		if inst.turnWaiter != nil {
			select {
			case <-inst.turnWaiter:
			default:
				close(inst.turnWaiter)
			}
		}
		inst.mu.Unlock()
		inst.mgr.notifySlotWaiters()

		// A released lease may unblock queued batch tasks.
		if hadGateLease {
			inst.mgr.recordTurnEnd(inst, endedLease, turnErr)
			inst.mgr.dispatchQueued(ctx)
		}

		if ctx.Err() != nil || suppressed {
			return false
		}

		if turnErr != "" {
			inst.handle.Update(func(j *jobs.Job) {
				j.Status = jobs.StatusIdle
				j.StateDetail = "error: " + oneLineSummary(turnErr, 80)
				j.Tail = reply
				j.LastMessage = reply
			})
		} else {
			inst.handle.Update(func(j *jobs.Job) {
				j.Status = jobs.StatusIdle
				j.StateDetail = ""
				j.Tail = reply
				j.LastMessage = reply
			})
		}

		// µPi: always notify parent on turn completion even when the worker ended with tool calls
		// and empty final text so parent orchestrators never stall waiting for a silent worker.
		inst.mu.Lock()
		suppressed = inst.suppressParentNotify
		silentParent := inst.silentParent
		inst.mu.Unlock()
		if suppressed {
			return false
		}
		if notifyOnFinish && !silentParent {
			reportBody := reply
			if reportBody == "" && turnErr != "" {
				reportBody = "Error: " + turnErr
			}
			if reportBody == "" {
				reportBody = "(subagent finished turn with no text output)"
			}
			if inst.verdictTool && inst.verdict == nil {
				reportBody = "[verdict: none] " + reportBody
			}
			if inst.parentID == "" || inst.parentID == jobs.RootAgentID {
				inst.handle.NotifyParent(reportBody)
			} else {
				// µPi: 'Hardened wait' D6: a child's turn report to a subagent parent goes
				// through hub.SendMessage, which records a claimable addressed entry on the
				// parent's job and wakes the parent session's scoped waiters (the parent's
				// wait tool registers owner = its hub ID, S3). Inbox delivery is unchanged.
				_, _ = inst.mgr.hub.SendMessage(inst.id, inst.parentID, reportBody)
			}
		}
		return true
	}

	if !runPrompt(initialPrompt, true, false) {
		return
	}

	// One-shot actors (e.g. internal verifiers and challengers) exit cleanly after Turn 1.
	if inst.oneShot {
		return
	}

	idleTTL := inst.mgr.idleTTL
	if idleTTL <= 0 {
		idleTTL = defaultIdleActorTTL
	}
	idleTimer := time.NewTimer(idleTTL)
	defer idleTimer.Stop()

	isSuppressed := func() bool {
		inst.mu.Lock()
		s := inst.suppressParentNotify
		inst.mu.Unlock()
		return s
	}

	for {
		if isSuppressed() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-idleTimer.C:
			// µPi: atomically verify zero active descendants and empty inbox before closing
			// and removing from m.instances (BugLedger f & h).
			if inst.mgr.tryCloseOnIdle(inst) {
				return
			}
			if isSuppressed() {
				return
			}
			// Either an active descendant exists or a message is already queued in inst.inbox.
			select {
			case msg := <-inst.inbox:
				if ctx.Err() != nil || isSuppressed() {
					return
				}
				if !inst.tryGateWake(msg) {
					idleTimer.Reset(idleTTL)
					continue
				}
				formatted := hubMessageText(msg)
				if !runPrompt(formatted, true, true) {
					return
				}
				idleTimer.Reset(idleTTL)
			default:
				idleTimer.Reset(idleTTL)
			}
		case msg := <-inst.inbox:
			if ctx.Err() != nil || isSuppressed() {
				return
			}
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			if !inst.tryGateWake(msg) {
				idleTimer.Reset(idleTTL)
				continue
			}
			formatted := hubMessageText(msg)
			if !runPrompt(formatted, true, true) {
				return
			}
			idleTimer.Reset(idleTTL)
		}
	}
}

// tryGateWake re-acquires the gate lease for an idle wake. Returns true when
// the turn may proceed (no gate, or lease acquired). On capacity denial the
// message is requeued to the inbox and false is returned so the wake stays
// pending instead of bypassing the gate.
func (inst *subagentInstance) tryGateWake(msg jobs.HubMessage) bool {
	if inst.mgr == nil || inst.mgr.gate == nil || inst.gateRoute == "" {
		return true
	}
	var lease *Lease
	var err error
	if inst.gateRoute == inst.mgr.gate.leadRoute {
		// Lead-route wakes go through the lead cap, not the route cap.
		lease, err = inst.mgr.gate.AcquireLead(inst.id, 0)
	} else {
		lease, err = inst.mgr.gate.AcquireRoute(inst.gateRoute, inst.id, 0)
	}
	if err == nil {
		inst.mu.Lock()
		inst.gateLease = lease
		inst.mu.Unlock()
		// Shared-mode re-acquires create a fresh run row at acquire
		// time; mark it running and heartbeat it like a first dispatch,
		// or it sits 'pending' and looks dead to the stale reaper.
		if lease.RunID != "" {
			inst.mgr.recordDispatch(inst, "", lease)
		}
		return true
	}
	if errors.Is(err, ErrNoCapacity) {
		select {
		case inst.inbox <- msg:
		default:
			// Inbox full: drop rather than block the idle loop; the sender
			// can re-deliver. Capacity denial is the common path here.
		}
		return false
	}
	return false
}

// hubMessageText is how another agent's message reaches an agent: as a user message, so it names its sender and says the user did not
// write it.
//
// µPi: without that, a subagent can read the orchestrator's message as the user speaking, or the orchestrator a subagent's.
func hubMessageText(msg jobs.HubMessage) string {
	return fmt.Sprintf("[Message from agent %s, delivered by µPi. The user did not write it.]:\n%s", msg.From, msg.Body)
}

func parentRecipient(parentID string) string {
	if parentID == "" {
		return jobs.RootAgentID
	}
	return parentID
}

func oneLineSummary(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxLen <= 0 || utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}

func extractAssistantMessageText(msg *agent.AssistantMessage) string {
	if msg == nil {
		return ""
	}
	var parts []string
	for _, block := range msg.Content {
		if tc, ok := block.(ai.TextContent); ok && strings.TrimSpace(tc.Text) != "" {
			parts = append(parts, strings.TrimSpace(tc.Text))
		}
	}
	return strings.Join(parts, "\n")
}

// MarshalJSONRaw encodes v to indented JSON for tool results.
func marshalToolJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%+v", v)
	}
	return string(b)
}
