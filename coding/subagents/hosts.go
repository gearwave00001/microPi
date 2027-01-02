package subagents

// µPi: Per-subagent execution host pool, free-capacity tracking, and compact-and-migrate handoff.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/internal/codingagent/remote"
)

// HostStatus reports live capacity and availability for one subagent execution host.
type HostStatus struct {
	Name          string `json:"name"`
	Target        string `json:"target"`
	Active        int    `json:"active"`
	MaxConcurrent int    `json:"maxConcurrent"`
	Free          int    `json:"free"` // -1 when MaxConcurrent <= 0 (unbounded)
	Available     bool   `json:"available"`
	// Queued counts capacity-gate tasks waiting on this route: pinned
	// tasks for the route, provider-filtered tasks for any route serving
	// the provider, and unpinned pool tasks (waiting on any worker).
	Queued int `json:"queued,omitempty"`
}

// MigrateSpec describes a compact-and-move request for an existing subagent session.
type MigrateSpec struct {
	ID                  string `json:"id"`
	Host                string `json:"host,omitempty"`
	Model               string `json:"model,omitempty"`
	ThinkingLevel       string `json:"thinking_level,omitempty"`
	Prompt              string `json:"prompt,omitempty"`
	CompactInstructions string `json:"compact_instructions,omitempty"`
	Wait                bool   `json:"wait,omitempty"`
}

// MigrateResult summarizes the outcome of a subagent migration.
type MigrateResult struct {
	OldID     string `json:"oldId"`
	NewID     string `json:"newId"`
	Host      string `json:"host,omitempty"`
	Model     string `json:"model,omitempty"`
	Compacted   bool   `json:"compacted"`
	Status      string `json:"status"`
	Interrupted bool   `json:"interrupted,omitempty"`
	Output      string `json:"output,omitempty"`
	Error     string `json:"error,omitempty"`
}

type resolvedHost struct {
	name          string // display/key name ("local", pool name, or SSH target)
	target        string // "" (inherit), "local", or SSH spec "user@host[:/dir]"
	maxConcurrent int    // 0 = unbounded by host pool (only global MaxConcurrent applies)
}

// activeHostCountsLocked counts running + in-flight subagents per normalized host name.
// Caller must hold m.mu.
func (m *Manager) activeHostCountsLocked() map[string]int {
	return m.activeHostCountsExcludingLocked("")
}

func (m *Manager) activeHostCountsExcludingLocked(excludeID string) map[string]int {
	counts := make(map[string]int, len(m.hostInFlight)+4)
	for k, n := range m.hostInFlight {
		if n > 0 {
			counts[k] += n
		}
	}
	for id, inst := range m.instances {
		if excludeID != "" && id == excludeID {
			continue
		}
		inst.mu.Lock()
		isActive := inst.running && !inst.closed
		hKey := strings.ToLower(strings.TrimSpace(inst.hostName))
		inst.mu.Unlock()
		if isActive && hKey != "" {
			counts[hKey]++
		}
	}
	return counts
}

// hostHasCapacity reports whether a host with maxConcurrent slots (0 = unbounded)
// can accept another subagent given active running/in-flight subagents.
func hostHasCapacity(active, maxConcurrent uint32) bool {
	return maxConcurrent == 0 || active < maxConcurrent
}

func checkHostCapacity(active, maxConcurrent int) bool {
	if active < 0 {
		active = 0
	}
	if maxConcurrent <= 0 {
		return hostHasCapacity(0, 0)
	}
	if uint64(active) > math.MaxUint32 || uint64(maxConcurrent) > math.MaxUint32 {
		return active < maxConcurrent
	}
	return hostHasCapacity(uint32(active), uint32(maxConcurrent))
}

// resolveHostLocked selects the target host and validates per-host concurrency.
// Caller must hold m.mu.
func (m *Manager) resolveHostLocked(cfg Config, requested string) (resolvedHost, error) {
	return m.resolveHostExcludingLocked(cfg, requested, "")
}

var errHostAtCapacity = errors.New("subagent host at capacity")

func (m *Manager) resolveHostExcludingLocked(cfg Config, requested, excludeID string) (resolvedHost, error) {
	req := strings.TrimSpace(requested)
	if req == "" || strings.EqualFold(req, "inherit") {
		return resolvedHost{}, nil
	}
	counts := m.activeHostCountsExcludingLocked(excludeID)

	if strings.EqualFold(req, "auto") {
		if len(cfg.Hosts) == 0 {
			return resolvedHost{name: "local", target: "local"}, nil
		}
		var best *HostSpec
		bestFree := 0
		bestActive := 0
		for i := range cfg.Hosts {
			h := &cfg.Hosts[i]
			active := counts[strings.ToLower(h.Name)]
			if !checkHostCapacity(active, h.MaxConcurrent) {
				continue
			}
			free := h.MaxConcurrent - active
			if h.MaxConcurrent <= 0 {
				free = math.MaxInt
			}
			if best == nil || free > bestFree || (free == bestFree && active < bestActive) {
				best = h
				bestFree = free
				bestActive = active
			}
		}
		if best == nil {
			return resolvedHost{}, fmt.Errorf("%w: no free subagent host available in subagents.hosts pool", errHostAtCapacity)
		}
		return resolvedHost{name: best.Name, target: best.Target, maxConcurrent: best.MaxConcurrent}, nil
	}

	// Check configured host pool by name or target.
	for _, h := range cfg.Hosts {
		if strings.EqualFold(h.Name, req) || strings.EqualFold(h.Target, req) {
			active := counts[strings.ToLower(h.Name)]
			if !checkHostCapacity(active, h.MaxConcurrent) {
				return resolvedHost{}, fmt.Errorf("%w: host %q is at capacity (%d/%d running)", errHostAtCapacity, h.Name, active, h.MaxConcurrent)
			}
			return resolvedHost{name: h.Name, target: h.Target, maxConcurrent: h.MaxConcurrent}, nil
		}
	}

	if strings.EqualFold(req, "local") {
		return resolvedHost{name: "local", target: "local"}, nil
	}

	// Ad-hoc SSH target (e.g. "user@host:/dir" or "host").
	return resolvedHost{name: req, target: req}, nil
}

func hostFreeAndAvailable(active, maxConcurrent int) (free int, available bool) {
	if maxConcurrent <= 0 {
		return -1, true
	}
	free = max(maxConcurrent-active, 0)
	return free, free > 0
}

// Hosts returns live capacity and availability for every configured host in
// subagents.hosts (plus "local" and any ad-hoc active remote hosts). When the
// capacity gate is enabled, routes are reported from gate state instead, with
// the lead route's effective cap min(maxConcurrent, leadSubagentMax).
func (m *Manager) Hosts() []HostStatus {
	if m == nil {
		return nil
	}
	cfg := m.Config()
	if cfg.CapacityGate.Enabled {
		return m.gateHosts(cfg)
	}
	m.mu.Lock()
	counts := m.activeHostCountsLocked()
	m.mu.Unlock()

	seen := make(map[string]bool, len(cfg.Hosts)+2)
	out := make([]HostStatus, 0, len(cfg.Hosts)+1)
	for _, h := range cfg.Hosts {
		key := strings.ToLower(h.Name)
		seen[key] = true
		active := counts[key]
		free, available := hostFreeAndAvailable(active, h.MaxConcurrent)
		out = append(out, HostStatus{
			Name:          h.Name,
			Target:        h.Target,
			Active:        active,
			MaxConcurrent: h.MaxConcurrent,
			Free:          free,
			Available:     available,
		})
	}
	if !seen["local"] {
		active := counts["local"]
		free, available := hostFreeAndAvailable(active, cfg.MaxConcurrent)
		out = append(out, HostStatus{
			Name:          "local",
			Target:        "local",
			Active:        active,
			MaxConcurrent: cfg.MaxConcurrent,
			Free:          free,
			Available:     available,
		})
		seen["local"] = true
	}
	// Include any ad-hoc hosts currently running subagents.
	extraKeys := make([]string, 0)
	for k, n := range counts {
		if n > 0 && !seen[k] {
			extraKeys = append(extraKeys, k)
		}
	}
	slices.Sort(extraKeys)
	for _, k := range extraKeys {
		active := counts[k]
		free, available := hostFreeAndAvailable(active, cfg.MaxConcurrent)
		out = append(out, HostStatus{
			Name:          k,
			Target:        k,
			Active:        active,
			MaxConcurrent: cfg.MaxConcurrent,
			Free:          free,
			Available:     available,
		})
	}
	return out
}

// gateHosts reports capacity from the gate: active counts are lease counts,
// and the lead route's cap is the stricter of maxConcurrent and
// leadSubagentMax. Uncapped routes report Free -1 / Available true.
func (m *Manager) gateHosts(cfg Config) []HostStatus {
	gate := m.ensureGate()
	if gate == nil {
		return nil
	}
	m.mu.Lock()
	queued := append([]queuedTask(nil), m.queued...)
	m.mu.Unlock()
	countQueued := func(r RouteSpec) int {
		n := 0
		for _, q := range queued {
			switch {
			case q.WaitFor == "":
				// Unpinned pool task: waiting on any worker route.
				if r.IsHard() && r.Name != gate.leadRoute {
					n++
				}
			case q.WaitFor == r.Name || q.WaitFor == r.Provider:
				n++
			}
		}
		return n
	}
	out := make([]HostStatus, 0, len(cfg.EffectiveRoutes()))
	for _, r := range cfg.EffectiveRoutes() {
		if !r.IsHard() {
			out = append(out, HostStatus{
				Name: r.Name, Target: r.Target, Active: 0,
				MaxConcurrent: 0, Free: -1, Available: true,
			})
			continue
		}
		cap := r.MaxConcurrent
		if r.Name == gate.leadRoute && gate.leadSubagentMax > 0 && gate.leadSubagentMax < cap {
			cap = gate.leadSubagentMax
		}
		active := gate.Active(r.Name)
		free, available := hostFreeAndAvailable(active, cap)
		out = append(out, HostStatus{
			Name: r.Name, Target: r.Target, Active: active,
			MaxConcurrent: cap, Free: free, Available: available,
			Queued: countQueued(r),
		})
	}
	return out
}

// getOrConnectRemote returns a shared, connected *remote.Manager for target.
func (m *Manager) getOrConnectRemote(ctx context.Context, target string) (*remote.Manager, error) {
	key := strings.TrimSpace(target)
	if key == "" {
		return nil, errors.New("empty remote host target")
	}
	m.mu.Lock()
	if existing, ok := m.hostRemotes[key]; ok && existing.Active() {
		m.mu.Unlock()
		return existing, nil
	}
	m.mu.Unlock()

	rm := remote.NewManager(m.rootSess.CWD())
	if _, err := rm.ConnectContext(ctx, key); err != nil {
		return nil, fmt.Errorf("connect to subagent host %q: %w", key, err)
	}

	m.mu.Lock()
	if m.disposed {
		m.mu.Unlock()
		rm.Disconnect()
		return nil, errors.New("subagent manager is disposed")
	}
	if existing, ok := m.hostRemotes[key]; ok && existing.Active() {
		m.mu.Unlock()
		rm.Disconnect()
		return existing, nil
	}
	if m.hostRemotes == nil {
		m.hostRemotes = make(map[string]*remote.Manager)
	}
	m.hostRemotes[key] = rm
	m.mu.Unlock()
	return rm, nil
}

// Migrate compacts an existing idle subagent's context and relaunches it on a
// target host and/or model in one operation, stopping the old subagent cleanly.
func (m *Manager) Migrate(ctx context.Context, spec MigrateSpec) (MigrateResult, error) {
	if m == nil || m.rootSess == nil || m.hub == nil {
		return MigrateResult{}, errors.New("subagent manager is not initialized")
	}
	oldID := strings.TrimSpace(spec.ID)
	if oldID == "" {
		return MigrateResult{}, errors.New("subagent id is required for migrate")
	}
	inst := m.lookup(oldID)
	if inst == nil {
		return MigrateResult{}, fmt.Errorf("unknown subagent %q", oldID)
	}

	inst.mu.Lock()
	if inst.closed || inst.killed {
		inst.mu.Unlock()
		return MigrateResult{}, fmt.Errorf("subagent %q is already stopped", oldID)
	}
	if inst.running {
		inst.mu.Unlock()
		return MigrateResult{}, fmt.Errorf("subagent %q is currently running; wait for it to become idle before migrating", oldID)
	}
	if inst.migrating {
		inst.mu.Unlock()
		return MigrateResult{}, fmt.Errorf("subagent %q is already migrating", oldID)
	}
	inst.migrating = true
	prevRole := inst.role
	prevType := inst.typeName
	prevParent := inst.parentID
	prevDepth := inst.depth
	prevHost := inst.hostName
	prevModel := inst.modelLabel
	prevThinking := inst.thinkingLevel
	prevWorktreePath := inst.worktreePath
	prevWorktreeBranch := inst.worktreeBranch
	prevWorktree := prevWorktreePath != ""
	prevOutput := inst.lastOutput
	prevVerdictTool := inst.verdictTool
	sess := inst.sess
	inst.mu.Unlock()

	killedOld := false
	defer func() {
		if !killedOld {
			inst.mu.Lock()
			inst.migrating = false
			inst.mu.Unlock()
		}
	}()

	targetHost := strings.TrimSpace(spec.Host)
	if targetHost == "" {
		targetHost = prevHost
	}
	targetModel := strings.TrimSpace(spec.Model)
	if targetModel == "" {
		// Keep inheriting the root model when the child was already on it (avoids rejecting synthetic test models).
		rootModel := m.rootSess.Model()
		if rootModel == nil || prevModel != rootModel.ProviderID()+"/"+rootModel.ID {
			targetModel = prevModel
		}
	}
	targetThinking := strings.TrimSpace(spec.ThinkingLevel)
	if targetThinking == "" {
		targetThinking = prevThinking
	}

	// Validate depth and target host capacity BEFORE compacting or killing the source subagent.
	cfg := m.Config()
	if prevDepth > cfg.MaxDepth {
		return MigrateResult{OldID: oldID}, fmt.Errorf("subagent depth limit reached (depth %d > maxDepth %d)", prevDepth, cfg.MaxDepth)
	}
	m.mu.Lock()
	_, hostErr := m.resolveHostExcludingLocked(cfg, targetHost, oldID)
	m.mu.Unlock()
	if hostErr != nil && !(cfg.WaitForSlot && errors.Is(hostErr, errHostAtCapacity)) {
		return MigrateResult{OldID: oldID}, hostErr
	}

	crossHost := targetHost != "" && !strings.EqualFold(targetHost, prevHost)
	if prevWorktree && crossHost {
		if dirty, err := isWorktreeDirty(ctx, m.rootSess.CWD(), prevWorktreePath, prevWorktreeBranch); err != nil {
			return MigrateResult{OldID: oldID}, fmt.Errorf("cannot verify cleanliness of worktree %s before cross-host migration: %w", prevWorktreePath, err)
		} else if dirty {
			return MigrateResult{OldID: oldID}, fmt.Errorf("refusing cross-host migration of subagent %q: worktree %s (branch %s) has uncommitted changes or commits ahead of HEAD", oldID, prevWorktreePath, prevWorktreeBranch)
		}
	}

	// Step 1: Compact the source session when possible; otherwise synthesize a
	// concise handoff from the recorded transcript so short sessions still migrate.
	var summary string
	compacted := false
	if sess != nil {
		if res, err := sess.Compact(ctx, strings.TrimSpace(spec.CompactInstructions)); err == nil && res != nil && strings.TrimSpace(res.Summary) != "" {
			summary = strings.TrimSpace(res.Summary)
			compacted = true
		}
	}
	if summary == "" {
		summary = buildTranscriptHandoff(inst.snapshotTranscript(), prevOutput)
	}

	workspace := "inherit"
	if prevWorktree {
		workspace = "worktree"
	}

	var promptBuf strings.Builder
	fmt.Fprintf(&promptBuf, "<migrated_session from=%q previous_host=%q previous_model=%q compacted=%t>\n",
		oldID, prevHost, prevModel, compacted)
	promptBuf.WriteString(summary)
	promptBuf.WriteString("\n</migrated_session>\n\n")
	if extra := strings.TrimSpace(spec.Prompt); extra != "" {
		promptBuf.WriteString(extra)
	} else {
		promptBuf.WriteString("You have taken over this migrated subagent session. Continue from the summary above and report your status or next steps.")
	}

	// Step 2: Stop the old subagent and wait briefly for its exit before launching
	// the replacement so its global and per-host concurrency slots are freed.
	reuseWTPath := ""
	reuseWTBranch := ""
	if prevWorktree && !crossHost {
		m.PreserveWorktree(oldID, true)
		reuseWTPath = prevWorktreePath
		reuseWTBranch = prevWorktreeBranch
	}
	killedOld = true
	m.Kill(oldID)
	select {
	case <-inst.done:
	case <-time.After(3 * time.Second):
	}

	invokeSpec := InvokeSpec{
		TypeName:            prevType,
		Role:                prevRole,
		Prompt:              promptBuf.String(),
		Model:               targetModel,
		ThinkingLevel:       targetThinking,
		Workspace:           workspace,
		Host:                targetHost,
		ParentID:            prevParent,
		Depth:               prevDepth,
		SilentParent:        spec.Wait,
		InterruptOnWake:     spec.Wait,
		Verdict:             prevVerdictTool,
		reuseWorktreePath:   reuseWTPath,
		reuseWorktreeBranch: reuseWTBranch,
	}

	var (
		invRes InvokeResult
		err    error
	)
	if spec.Wait {
		invRes, err = m.InvokeAndWait(ctx, invokeSpec)
	} else {
		invRes, err = m.Invoke(ctx, invokeSpec)
	}
	if err != nil {
		if reuseWTPath != "" {
			return MigrateResult{OldID: oldID, Compacted: compacted}, fmt.Errorf("launch migrated subagent (worktree preserved at %s): %w", reuseWTPath, err)
		}
		return MigrateResult{OldID: oldID, Compacted: compacted}, fmt.Errorf("launch migrated subagent: %w", err)
	}
	return MigrateResult{
		OldID:     oldID,
		NewID:     invRes.ID,
		Host:      invRes.Host,
		Model:     invRes.Model,
		Compacted:   compacted,
		Status:      invRes.Status,
		Interrupted: invRes.Interrupted,
		Output:      invRes.Output,
		Error:     invRes.Error,
	}, nil
}

func isWorktreeDirty(ctx context.Context, repoCWD, wtPath, branch string) (bool, error) {
	if wtPath == "" {
		return false, nil
	}
	statusOut, err := runGit(ctx, wtPath, "status", "--porcelain")
	if err != nil {
		return true, err
	}
	if strings.TrimSpace(statusOut) != "" {
		return true, nil
	}
	if branch != "" && repoCWD != "" {
		root, rootErr := GitRepoRoot(ctx, repoCWD)
		if rootErr == nil {
			aheadOut, aheadErr := runGit(ctx, root, "rev-list", "--count", "HEAD.."+branch)
			if aheadErr == nil && strings.TrimSpace(aheadOut) != "0" && strings.TrimSpace(aheadOut) != "" {
				return true, nil
			}
		}
	}
	return false, nil
}

func buildTranscriptHandoff(entries []jobs.TranscriptEntry, lastOutput string) string {
	var b strings.Builder
	const maxEntries = 12
	start := 0
	if len(entries) > maxEntries {
		start = len(entries) - maxEntries
	}
	for _, e := range entries[start:] {
		text := strings.TrimSpace(e.Text)
		if text == "" {
			continue
		}
		if len(text) > 1200 {
			text = text[:1200] + "…"
		}
		if e.ToolName != "" {
			fmt.Fprintf(&b, "- [%s/%s] %s\n", e.Role, e.ToolName, text)
		} else {
			fmt.Fprintf(&b, "- [%s] %s\n", e.Role, text)
		}
	}
	if b.Len() == 0 && strings.TrimSpace(lastOutput) != "" {
		b.WriteString(strings.TrimSpace(lastOutput))
	}
	if b.Len() == 0 {
		return "(no prior transcript entries)"
	}
	return strings.TrimSpace(b.String())
}
