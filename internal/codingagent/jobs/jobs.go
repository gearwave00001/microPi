// Package jobs manages backgrounded bash commands, wakeup notifications, and reporting.
package jobs

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// JobStatus represents the lifecycle state of a background job.
type JobStatus string

const (
	StatusRunning        JobStatus = "running"
	StatusIdle           JobStatus = "idle"
	StatusWaitingInput   JobStatus = "waiting_for_input"
	StatusWaitingMessage JobStatus = "waiting_for_message"
	StatusDone           JobStatus = "done"
	StatusFailed         JobStatus = "failed"
	StatusKilled         JobStatus = "killed"
	StatusTimedOut       JobStatus = "timed out"
)

// IsTerminal reports whether the status represents a finished job that cannot run again.
func (s JobStatus) IsTerminal() bool {
	switch s {
	case StatusDone, StatusFailed, StatusKilled, StatusTimedOut:
		return true
	default:
		return false
	}
}

// JobKind distinguishes background bash commands from subagents in the unified hub.
type JobKind string

const (
	KindBash     JobKind = "bash"
	KindSubagent JobKind = "subagent"
)

// ReportedBy indicates how an ended job was reported to the agent.
type ReportedBy string

const (
	ReportedWait    ReportedBy = "wait"
	ReportedBash    ReportedBy = "bash"
	ReportedMessage ReportedBy = "message"
)

// KillOrigin identifies what initiated termination of a background job.
type KillOrigin string

const (
	KillOriginHarnessTimeout  KillOrigin = "harness_timeout"
	KillOriginManualKill      KillOrigin = "manual_kill"
	KillOriginSessionDispose  KillOrigin = "session_dispose"
	KillOriginHarnessShutdown KillOrigin = "harness_shutdown"
	KillOriginExternalSignal  KillOrigin = "external_signal"
)

// EndDetails carries optional structured termination metadata for an ended job.
type EndDetails struct {
	KillOrigin KillOrigin
	Signal     string
	Error      string
}

const (
	// BackgroundJobMessageType is the customType of the message reporting ended jobs.
	BackgroundJobMessageType = "background-job"
	// JobSettleWindow is how long a waiter/reporter collects after one job ends so concurrent completions group together.
	JobSettleWindow = 1500 * time.Millisecond
	maxEndedJobs    = 50
	maxHubMessages  = 500
)

// TranscriptEntry is one structured entry of a subagent's live or recorded transcript.
type TranscriptEntry struct {
	Role      string    `json:"role"`
	Text      string    `json:"text"`
	ToolName  string    `json:"toolName,omitempty"`
	IsError   bool      `json:"isError,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// HubMessage is a message routed between agents (root <-> subagent, peer <-> peer) over the hub.
type HubMessage struct {
	ID        string    `json:"id"`
	Seq       uint64    `json:"seq"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
}

// Job represents a command or subagent running or completed in the background hub.
type Job struct {
	ID             string
	Kind           JobKind
	ParentID       string
	Role           string
	AgentType      string
	Model          string
	ThinkingLevel  string
	WorktreePath   string
	WorktreeBranch string
	TranscriptPath string
	StateDetail    string
	LastMessage    string
	PendingReport  string
	Command        string
	CWD            string
	PID            int
	StartedAt      time.Time
	BackgroundedAt time.Time
	OutputFile     string
	Status         JobStatus
	ExitCode       *int
	EndedAt        *time.Time
	Tail           string
	ReportedBy     ReportedBy
	KillOrigin     KillOrigin `json:"killOrigin,omitempty"`
	Signal         string     `json:"signal,omitempty"`
	Error          string     `json:"error,omitempty"`
	silent         bool
	// PendingAddressed holds hub messages addressed to this agent that no scoped take has claimed yet.
	// µPi: 'Hardened wait' D6: an addressed SendMessage records the message here so the recipient's
	// next scoped wait can claim it; inbox delivery is separate and unchanged.
	PendingAddressed []HubMessage
}

// EffectiveKind returns KindBash when Kind is empty (preserving legacy bash job defaults).
func (j Job) EffectiveKind() JobKind {
	if j.Kind == "" {
		return KindBash
	}
	return j.Kind
}

// JobSpec describes a command or subagent being handed to the background job manager.
type JobSpec struct {
	IDPrefix       string
	Kind           JobKind
	ParentID       string
	Role           string
	AgentType      string
	Model          string
	ThinkingLevel  string
	WorktreePath   string
	WorktreeBranch string
	TranscriptPath string
	StateDetail    string
	Command        string
	CWD            string
	PID            int
	StartedAt      time.Time
	OutputFile     string
	Output         func() string
	Kill           func()
	Deliver        func(HubMessage) error
	Transcript     func() []TranscriptEntry
}

// JobHandle allows the running command or subagent to signal updates and completion.
type JobHandle struct {
	Job *Job
	mgr *Manager
}

// End marks the job as finished with the given status, exit code, and output tail.
func (h *JobHandle) End(status JobStatus, exitCode *int, tail string) {
	if h == nil || h.mgr == nil || h.Job == nil {
		return
	}
	h.mgr.endJob(h.Job.ID, status, exitCode, tail, EndDetails{}, false)
}

// EndWithDetails marks the job as finished with the given status, exit code, tail, and structured metadata.
func (h *JobHandle) EndWithDetails(status JobStatus, exitCode *int, tail string, details EndDetails) {
	if h == nil || h.mgr == nil || h.Job == nil {
		return
	}
	h.mgr.endJob(h.Job.ID, status, exitCode, tail, details, false)
}

// EndSilent marks the job as finished and already reported under m.mu without emitting
// listener events or waking waiters for this job.
func (h *JobHandle) EndSilent(status JobStatus, exitCode *int, tail string) {
	if h == nil || h.mgr == nil || h.Job == nil {
		return
	}
	h.mgr.endJob(h.Job.ID, status, exitCode, tail, EndDetails{}, true)
}

// SetSilent marks the job as permanently silenced under m.mu so subsequent
// NotifyParent and outbound SendMessage calls cannot enqueue reports, clear
// ReportedBy, or wake listeners/waiters.
func (h *JobHandle) SetSilent() {
	if h == nil || h.mgr == nil || h.Job == nil {
		return
	}
	h.mgr.SetSilent(h.Job.ID)
}

// SetSilent marks job id as permanently silenced under m.mu, setting ReportedBy
// to ReportedMessage and clearing PendingReport so subsequent NotifyParent and
// outbound SendMessage calls are no-ops.
func (m *Manager) SetSilent(id string) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	for _, j := range m.jobs {
		if j.ID == id {
			j.silent = true
			j.ReportedBy = ReportedMessage
			j.PendingReport = ""
			break
		}
	}
	m.mu.Unlock()
}

// Event is emitted on job start, update, end, or hub message delivery.
type Event struct {
	Type    string // "start", "update", "end", or "message"
	Job     Job
	Message *HubMessage
}

// WaitOutcome explains why WaitForEnd returned.
type WaitOutcome string

const (
	OutcomeEnded   WaitOutcome = "ended"
	OutcomeTimeout WaitOutcome = "timeout"
	OutcomeWoken   WaitOutcome = "woken"
	OutcomeAborted WaitOutcome = "aborted"
)

// JobScope is the set of hub job IDs a scoped waiter follows ('Hardened wait' D4). A job in
// the set that ends wakes the waiter, and reports of jobs in the set are claimable by it.
// An empty or nil scope keeps the hub-wide legacy wake behavior: any job event wakes the waiter.
type JobScope map[string]bool

type waiterEntry struct {
	endCh  chan struct{}
	wakeCh chan struct{}
	// owner is the hub agent ID of the session the wait belongs to: "" for the root session,
	// a subagent's instance ID otherwise. µPi: 'Hardened wait' D4: wakes and claims scope to it.
	owner string
	// scope is the set of jobs this waiter follows; empty means hub-wide legacy wake behavior.
	scope JobScope
	// wakeOnly marks non-claiming wake listeners (e.g. invoke_subagent(wait: true)) that should
	// be interrupted by WakeAgent / addressed messages without claiming reports or deferring JobReporter.
	wakeOnly bool
}

type foregroundEntry struct {
	owner string
	ch    chan struct{}
	once  sync.Once
}

// Manager tracks background bash jobs, subagents, and hub mailbox messages for a session.
type Manager struct {
	mu           sync.Mutex
	jobs         []*Job
	specs        map[string]JobSpec
	killing      map[string]KillOrigin
	endChs       map[string]chan struct{}
	listeners    map[int]func(Event)
	nextLisID    int
	waiters      map[*waiterEntry]struct{}
	foreground   map[*foregroundEntry]struct{}
	count        int
	subCount     int
	messages     []HubMessage
	msgSeq       uint64
	settleWindow time.Duration
	// µPi: per-job process-tree activity baselines for liveness delta reporting on wait timeout.
	lastActivity map[string]ActivitySample
}

func (m *Manager) settleDuration() time.Duration {
	if m.settleWindow > 0 {
		return m.settleWindow
	}
	return JobSettleWindow
}

// NewManager creates an empty background job Manager.
func NewManager() *Manager {
	return &Manager{
		specs:        make(map[string]JobSpec),
		killing:      make(map[string]KillOrigin),
		endChs:       make(map[string]chan struct{}),
		listeners:    make(map[int]func(Event)),
		waiters:      make(map[*waiterEntry]struct{}),
		lastActivity: make(map[string]ActivitySample),
	}
}

// Add registers a command or subagent in the hub.
func (m *Manager) Add(spec JobSpec, backgroundedAt time.Time) *JobHandle {
	if backgroundedAt.IsZero() {
		backgroundedAt = time.Now()
	}
	if spec.StartedAt.IsZero() {
		spec.StartedAt = backgroundedAt
	}
	kind := spec.Kind
	if kind == "" {
		kind = KindBash
	}
	var initActivity ActivitySample
	hasInitActivity := false
	if spec.PID > 0 && kind == KindBash && JobLivenessEnabled() {
		initActivity, hasInitActivity = SampleProcessTree(spec.PID)
	}
	m.mu.Lock()
	var id string
	switch {
	case spec.IDPrefix != "" && kind == KindSubagent:
		m.subCount++
		id = fmt.Sprintf("%s%d", spec.IDPrefix, m.subCount)
	case spec.IDPrefix != "":
		m.count++
		id = fmt.Sprintf("%s%d", spec.IDPrefix, m.count)
	case kind == KindSubagent:
		m.subCount++
		id = fmt.Sprintf("sub%d", m.subCount)
	default:
		m.count++
		id = fmt.Sprintf("bg%d", m.count)
	}
	job := &Job{
		ID:             id,
		Kind:           kind,
		ParentID:       spec.ParentID,
		Role:           spec.Role,
		AgentType:      spec.AgentType,
		Model:          spec.Model,
		ThinkingLevel:  spec.ThinkingLevel,
		WorktreePath:   spec.WorktreePath,
		WorktreeBranch: spec.WorktreeBranch,
		TranscriptPath: spec.TranscriptPath,
		StateDetail:    spec.StateDetail,
		Command:        spec.Command,
		CWD:            spec.CWD,
		PID:            spec.PID,
		StartedAt:      spec.StartedAt,
		BackgroundedAt: backgroundedAt,
		OutputFile:     spec.OutputFile,
		Status:         StatusRunning,
	}
	m.jobs = append(m.jobs, job)
	m.specs[id] = spec
	if m.endChs == nil {
		m.endChs = make(map[string]chan struct{})
	}
	m.endChs[id] = make(chan struct{})
	if hasInitActivity {
		if m.lastActivity == nil {
			m.lastActivity = make(map[string]ActivitySample)
		}
		m.lastActivity[id] = initActivity
	}
	lis := m.copyListenersLocked()
	snap := *job
	m.mu.Unlock()

	for _, fn := range lis {
		fn(Event{Type: "start", Job: snap})
	}
	return &JobHandle{Job: job, mgr: m}
}

func signalNameFromExitCode(code int) string {
	switch code {
	case 129:
		return "SIGHUP"
	case 130:
		return "SIGINT"
	case 131:
		return "SIGQUIT"
	case 134:
		return "SIGABRT"
	case 137:
		return "SIGKILL"
	case 139:
		return "SIGSEGV"
	case 141:
		return "SIGPIPE"
	case 142:
		return "SIGALRM"
	case 143:
		return "SIGTERM"
	default:
		return ""
	}
}

func (m *Manager) endJob(id string, status JobStatus, exitCode *int, tail string, details EndDetails, silent bool) {
	m.mu.Lock()
	var target *Job
	for _, j := range m.jobs {
		if j.ID == id {
			target = j
			break
		}
	}
	if target == nil || target.Status.IsTerminal() {
		m.mu.Unlock()
		return
	}
	if origin, killed := m.killing[id]; killed {
		delete(m.killing, id)
		status = StatusKilled
		if details.KillOrigin == "" {
			details.KillOrigin = origin
		}
	}
	if status == StatusTimedOut && details.KillOrigin == "" {
		details.KillOrigin = KillOriginHarnessTimeout
	}
	if details.Signal == "" && status != StatusDone && exitCode != nil {
		details.Signal = signalNameFromExitCode(*exitCode)
	}
	now := time.Now()
	target.Status = status
	target.ExitCode = exitCode
	target.EndedAt = &now
	target.Tail = tail
	target.PendingReport = ""
	target.KillOrigin = details.KillOrigin
	target.Signal = details.Signal
	target.Error = details.Error
	if target.silent {
		silent = true
	}
	if silent {
		target.silent = true
		target.ReportedBy = ReportedMessage
	}
	delete(m.specs, id)
	delete(m.lastActivity, id)
	var endCh chan struct{}
	if ch, ok := m.endChs[id]; ok {
		endCh = ch
		delete(m.endChs, id)
	}
	m.pruneLocked()
	lis := m.copyListenersLocked()
	snap := *target
	var waiters []*waiterEntry
	if !silent {
		// µPi: 'Hardened wait' D4: only waiters whose audience includes this job are signaled;
		// hub-wide legacy waiters (empty scope) still see every event.
		waiters = m.waitersForJobLocked(target)
	}
	m.mu.Unlock()

	if endCh != nil {
		close(endCh)
	}
	if silent {
		// Emit a non-wake UI refresh event so footer/drawer status redraws immediately
		// without triggering JobReporter (which filters "end"/"update") or waking waiters.
		for _, fn := range lis {
			fn(Event{Type: "silent_end", Job: snap})
		}
		return
	}
	for _, fn := range lis {
		fn(Event{Type: "end", Job: snap})
	}
	notifyWaiters(waiters, OutcomeEnded)
}

// waitersForJobLocked returns the waiters whose audience includes job j: hub-wide legacy
// waiters (empty scope), waiters watching j, and waiters whose session owns j (j.ParentID).
// µPi: 'Hardened wait' D4: a scoped waiter is never interrupted by an event outside its scope.
func (m *Manager) waitersForJobLocked(j *Job) []*waiterEntry {
	var out []*waiterEntry
	for w := range m.waiters {
		if w.wakeOnly {
			continue
		}
		if len(w.scope) == 0 || w.scope[j.ID] || j.ParentID == w.owner {
			out = append(out, w)
		}
	}
	return out
}

func (m *Manager) copyListenersLocked() []func(Event) {
	out := make([]func(Event), 0, len(m.listeners))
	for _, fn := range m.listeners {
		out = append(out, fn)
	}
	return out
}

func (m *Manager) pruneLocked() {
	ended := 0
	for _, j := range m.jobs {
		if j.Status.IsTerminal() {
			ended++
		}
	}
	for i := 0; i < len(m.jobs) && ended > maxEndedJobs; {
		j := m.jobs[i]
		// µPi: 'Hardened wait' D6: an ended job with addressed messages nobody claimed stays until pruned past the cap.
		if j.Status.IsTerminal() && j.ReportedBy != "" && j.PendingReport == "" && len(j.PendingAddressed) == 0 {
			m.jobs = append(m.jobs[:i], m.jobs[i+1:]...)
			ended--
		} else {
			i++
		}
	}
}

// IsSilent reports whether job id was marked permanently silent via SetSilent or EndSilent.
func (m *Manager) IsSilent(id string) bool {
	if m == nil || id == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.ID == id {
			return j.silent
		}
	}
	return false
}

// List returns snapshots of all tracked jobs, oldest first.
func (m *Manager) List() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, len(m.jobs))
	for i, j := range m.jobs {
		out[i] = *j
	}
	return out
}

// Get returns a snapshot of a job by ID.
func (m *Manager) Get(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.ID == id {
			return *j, true
		}
	}
	return Job{}, false
}

// Running returns snapshots of currently running jobs.
func (m *Manager) Running() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Job
	for _, j := range m.jobs {
		if j.Status == StatusRunning {
			out = append(out, *j)
		}
	}
	return out
}

// Output returns live output for a running job or the stored tail for an ended job.
func (m *Manager) Output(id string) string {
	m.mu.Lock()
	spec, ok := m.specs[id]
	var tail string
	if !ok {
		for _, j := range m.jobs {
			if j.ID == id {
				tail = j.Tail
				break
			}
		}
	}
	m.mu.Unlock()
	if ok && spec.Output != nil {
		return spec.Output()
	}
	return tail
}

// SetPID updates the recorded PID for an active job (for example, when OnSpawn fires after auto-backgrounding).
func (m *Manager) SetPID(id string, pid int) {
	if pid <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.ID == id {
			j.PID = pid
			break
		}
	}
}

// Kill stops a running or idle job/subagent by ID with manual_kill attribution.
func (m *Manager) Kill(id string) bool {
	return m.KillWithOrigin(id, KillOriginManualKill)
}

// KillWithOrigin stops a running or idle job/subagent by ID and records the kill origin.
func (m *Manager) KillWithOrigin(id string, origin KillOrigin) bool {
	m.mu.Lock()
	spec, ok := m.specs[id]
	if !ok || spec.Kill == nil {
		m.mu.Unlock()
		return false
	}
	if origin == "" {
		origin = KillOriginManualKill
	}
	if _, already := m.killing[id]; !already {
		m.killing[id] = origin
	}
	m.mu.Unlock()
	spec.Kill()
	return true
}

const killAllWaitTimeout = 2 * time.Second

// KillAll stops every non-terminal job and subagent with session_dispose attribution,
// waiting briefly for killed jobs to finish cleanup.
func (m *Manager) KillAll() {
	m.KillAllWithOrigin(KillOriginSessionDispose)
}

// KillAllWithOrigin stops every non-terminal job and subagent with the given origin
// and waits briefly for killed jobs with a Kill callback to reach a terminal state.
func (m *Manager) KillAllWithOrigin(origin KillOrigin) {
	m.mu.Lock()
	var ids []string
	var waitChs []chan struct{}
	for _, j := range m.jobs {
		if !j.Status.IsTerminal() {
			ids = append(ids, j.ID)
			if spec, ok := m.specs[j.ID]; ok && spec.Kill != nil {
				if ch, has := m.endChs[j.ID]; has {
					waitChs = append(waitChs, ch)
				}
			}
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.KillWithOrigin(id, origin)
	}
	if len(waitChs) == 0 {
		return
	}
	timer := time.NewTimer(killAllWaitTimeout)
	defer timer.Stop()
	for _, ch := range waitChs {
		select {
		case <-ch:
		case <-timer.C:
			return
		}
	}
}

// TakeUnreported returns ended jobs and subagents with pending parent reports, marking them as reported by `by`.
func (m *Manager) TakeUnreported(by ReportedBy) []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.takeUnreportedLocked(by)
}

func (m *Manager) takeUnreportedLocked(by ReportedBy) []Job {
	if by == "" {
		by = ReportedWait
	}
	var out []Job
	for _, j := range m.jobs {
		if (j.Status.IsTerminal() && j.ReportedBy == "") || j.PendingReport != "" {
			j.ReportedBy = by
			snap := *j
			j.PendingReport = ""
			out = append(out, snap)
		}
	}
	return out
}

// claimUnreportedLocked claims the reports and addressed messages the audience (owner, scope)
// may take, under m.mu. owner "" (root) claims every unreported job report, the legacy fallback
// sink; other agents claim only reports of jobs they own (j.ParentID == owner) or watch (scope),
// and addressed messages are claimed only by the agent they are addressed to.
// µPi: 'Hardened wait' D5 audience-aware take.
func (m *Manager) claimUnreportedLocked(by ReportedBy, owner string, scope JobScope) []Job {
	if by == "" {
		by = ReportedWait
	}
	var out []Job
	for _, j := range m.jobs {
		// µPi: 'Hardened wait' F1: addressed claims are evaluated independently of the
		// report-pending gate. A job whose pending report is outside this audience must
		// not hide addressed messages on the same job from their recipient.
		addressed := m.takeAddressedLocked(j, owner)
		reportPending := (j.Status.IsTerminal() && j.ReportedBy == "") || j.PendingReport != ""
		claimReport := reportPending && m.claimableLocked(j, owner, scope)
		if !claimReport && len(addressed) == 0 {
			continue
		}
		// Snapshot before clearing so the claimed report body survives into the caller's
		// result (a subagent turn report lives only in PendingReport).
		snap := *j
		snap.PendingAddressed = addressed
		if claimReport {
			j.ReportedBy = by
			j.PendingReport = ""
			snap.ReportedBy = by
		} else {
			// µPi: 'Hardened wait' M3 MAJOR-1: an addressed-only claim must not carry the
			// unclaimed report body into the caller's result: the report is still pending for
			// its rightful audience, and rendering it here would disclose it early (the D6
			// parent scenario: a child's turn report to a subagent parent). The live job keeps
			// its PendingReport and Tail untouched.
			snap.PendingReport = ""
			snap.Tail = ""
		}
		out = append(out, snap)
	}
	return out
}

// claimableLocked reports whether the audience (owner, scope) may claim job j's ended-job or
// parent report. Root claims any report; other agents claim only jobs they own or watch. A job
// with ParentID "" belongs to root, so a subagent never claims it as its own.
func (m *Manager) claimableLocked(j *Job, owner string, scope JobScope) bool {
	if owner == "" {
		return true
	}
	return j.ParentID == owner || scope[j.ID]
}

// takeAddressedLocked removes and returns the hub messages addressed to owner that sit on job j.
// Root claims no one's addressed messages: they belong to the recipient session.
// The remainder is rebuilt as a new slice so snapshots handed out earlier keep their own array.
// µPi: 'Hardened wait' D6.
func (m *Manager) takeAddressedLocked(j *Job, owner string) []HubMessage {
	if owner == "" || len(j.PendingAddressed) == 0 {
		return nil
	}
	var claimed, rest []HubMessage
	for _, msg := range j.PendingAddressed {
		if msg.To == owner {
			claimed = append(claimed, msg)
			continue
		}
		rest = append(rest, msg)
	}
	j.PendingAddressed = rest
	return claimed
}

// takeUnreportedIfNoWaiters claims, under m.mu, the unreported jobs no active waiter may claim, and reports whether
// any unreported job was left for a waiter.
// µPi: prevents JobReporter from stealing completions between HasWaiters and TakeUnreported. Only a waiter whose
// audience includes a job holds that job back: a subagent parked in wait or a foreground bash must not hold back the
// root's report of its own background job, or the idle root never wakes while any subagent is waiting.
func (m *Manager) takeUnreportedIfNoWaiters(by ReportedBy) ([]Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.waiters) == 0 {
		return m.takeUnreportedLocked(by), false
	}
	if by == "" {
		by = ReportedWait
	}
	var out []Job
	deferred := false
	for _, j := range m.jobs {
		if !((j.Status.IsTerminal() && j.ReportedBy == "") || j.PendingReport != "") {
			continue
		}
		if m.waiterClaimsLocked(j) {
			deferred = true
			continue
		}
		j.ReportedBy = by
		snap := *j
		j.PendingReport = ""
		out = append(out, snap)
	}
	return out, deferred
}

// waiterClaimsLocked reports whether an active waiter may claim job j's report.
func (m *Manager) waiterClaimsLocked(j *Job) bool {
	for w := range m.waiters {
		if w.wakeOnly {
			continue
		}
		if m.claimableLocked(j, w.owner, w.scope) {
			return true
		}
	}
	return false
}

func (m *Manager) hasRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.Status == StatusRunning {
			return true
		}
	}
	return false
}

// HasUnreported reports whether any ended job or subagent report has not been reported yet.
func (m *Manager) HasUnreported() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasUnreportedLocked()
}

// HasWaiters reports whether a wait call is currently blocked on jobs.
func (m *Manager) HasWaiters() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for w := range m.waiters {
		if !w.wakeOnly {
			return true
		}
	}
	return false
}

// WaiterCount reports how many wait calls are currently blocked on jobs.
func (m *Manager) WaiterCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for w := range m.waiters {
		if !w.wakeOnly {
			n++
		}
	}
	return n
}

// WaitForEnd blocks until a job ends or a subagent posts a parent report (plus JobSettleWindow if more are still running),
// or until d elapses, Wake is called, or ctx is canceled.
func (m *Manager) WaitForEnd(ctx context.Context, d time.Duration) WaitOutcome {
	outcome, _ := m.waitForEnd(ctx, d, false, "", "", nil)
	return outcome
}

// WaitAndTakeUnreported blocks like WaitForEnd and atomically claims all unreported jobs
// before unregistering its waiter, preventing JobReporter from stealing completions during
// the settle window or between wait completion and TakeUnreported.
// µPi: atomic wait+take closing the WaitForEnd/TakeUnreported TOCTOU windows against JobReporter.
func (m *Manager) WaitAndTakeUnreported(ctx context.Context, d time.Duration, by ReportedBy) (WaitOutcome, []Job) {
	return m.waitForEnd(ctx, d, true, by, "", nil)
}

// WaitAndTakeUnreportedScoped blocks like WaitAndTakeUnreported, but the waiter belongs to hub
// agent owner ("" for the root session) and follows the job set scope: it wakes only on events
// within its audience (jobs in scope, jobs it owns, or wakes addressed to it) and claims only
// reports in its audience. An empty scope keeps the hub-wide legacy wake behavior; the claim
// stays audience-bound (owner "" claims every unreported report).
// µPi: 'Hardened wait' D4/D5: scoped wait for subagent sessions; S3 computes the scope from
// the wait tool's on/targets inputs plus the caller's own jobs.
func (m *Manager) WaitAndTakeUnreportedScoped(ctx context.Context, d time.Duration, by ReportedBy, owner string, scope JobScope) (WaitOutcome, []Job) {
	return m.waitForEnd(ctx, d, true, by, owner, scope)
}

func (m *Manager) waitForEnd(ctx context.Context, d time.Duration, take bool, by ReportedBy, owner string, scope JobScope) (WaitOutcome, []Job) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return OutcomeAborted, nil
	}

	m.mu.Lock()
	if take {
		if ended := m.claimUnreportedLocked(by, owner, scope); len(ended) > 0 {
			m.mu.Unlock()
			return OutcomeEnded, ended
		}
	} else if m.hasUnreportedLocked() {
		m.mu.Unlock()
		return OutcomeEnded, nil
	}
	if d <= 0 {
		m.mu.Unlock()
		return OutcomeTimeout, nil
	}
	// µPi: 'Hardened wait' F3: copy the caller's scope at registration. Callers build their
	// scope per call and may reuse or mutate the map afterwards; the manager's reads under
	// m.mu must never race that mutation. An empty scope stays empty (hub-wide legacy).
	registeredScope := scope
	if len(scope) > 0 {
		registeredScope = make(JobScope, len(scope))
		for id := range scope {
			registeredScope[id] = true
		}
	}
	w := &waiterEntry{
		endCh:  make(chan struct{}, 1),
		wakeCh: make(chan struct{}, 1),
		owner:  owner,
		scope:  registeredScope,
	}
	m.waiters[w] = struct{}{}
	m.mu.Unlock()

	removed := false
	defer func() {
		if !removed {
			m.mu.Lock()
			delete(m.waiters, w)
			m.mu.Unlock()
		}
	}()

	timer := time.NewTimer(d)
	defer timer.Stop()

	var outcome WaitOutcome
	select {
	case <-w.endCh:
		outcome = OutcomeEnded
	case <-w.wakeCh:
		outcome = OutcomeWoken
	case <-timer.C:
		outcome = OutcomeTimeout
	case <-ctx.Done():
		outcome = OutcomeAborted
	}

	if outcome == OutcomeEnded && m.hasRunning() {
		// Settle window: keep the same waiter w registered so concurrent completions
		// batch into one report without opening a gap for JobReporter.
		settleTimer := time.NewTimer(m.settleDuration())
		defer settleTimer.Stop()
	settleLoop:
		for m.hasRunning() {
			select {
			case <-w.endCh:
			case <-w.wakeCh:
				break settleLoop
			case <-settleTimer.C:
				break settleLoop
			case <-ctx.Done():
				break settleLoop
			}
		}
	}

	m.mu.Lock()
	var ended []Job
	if take && outcome != OutcomeAborted {
		ended = m.claimUnreportedLocked(by, owner, scope)
		if len(ended) > 0 {
			outcome = OutcomeEnded
		}
	}
	delete(m.waiters, w)
	removed = true
	m.mu.Unlock()

	return outcome, ended
}

func (m *Manager) hasUnreportedLocked() bool {
	for _, j := range m.jobs {
		if (j.Status.IsTerminal() && j.ReportedBy == "") || j.PendingReport != "" {
			return true
		}
	}
	return false
}

// Wake wakes every blocked wait owned by the root session (hub agent ID ""), e.g. user input,
// and cuts any settle window short. Waits owned by subagent sessions are not interrupted; use
// WakeAgent for them. µPi: 'Hardened wait' D4: hub-wide wake stays root-scoped so a user message
// to one session cannot interrupt another session's parked wait.
func (m *Manager) Wake() {
	m.WakeAgent("")
}

// WakeAgent wakes the blocked waits owned by hub agent agentID ("" for the root session, a
// subagent's instance ID otherwise) and cuts any settle window short. Waiters owned by other
// agents are not signaled. Waking a waiter that already returned is a no-op.
// µPi: 'Hardened wait' D4 targeted wake.
func (m *Manager) WakeAgent(agentID string) {
	m.mu.Lock()
	var waiters []*waiterEntry
	for w := range m.waiters {
		if w.owner == agentID {
			waiters = append(waiters, w)
		}
	}
	m.mu.Unlock()
	notifyWaiters(waiters, OutcomeWoken)
}

// RegisterWake registers a wake-only listener for hub agent owner ("" for the root session,
// a subagent's instance ID otherwise). The returned channel receives when WakeAgent(owner)
// or an addressed hub message to owner arrives. Unlike WaitAndTakeUnreportedScoped, it does
// not claim job reports or defer JobReporter (Hardened Wait F5).
func (m *Manager) RegisterWake(owner string) (<-chan struct{}, func()) {
	w := &waiterEntry{
		endCh:    make(chan struct{}, 1),
		wakeCh:   make(chan struct{}, 1),
		owner:    owner,
		wakeOnly: true,
	}
	m.mu.Lock()
	m.waiters[w] = struct{}{}
	m.mu.Unlock()
	var once sync.Once
	unregister := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.waiters, w)
			m.mu.Unlock()
		})
	}
	return w.wakeCh, unregister
}

// RegisterForeground registers an active backgroundable foreground tool call owned by agentID
// ("" for the root session, a subagent's instance ID otherwise). The returned channel is closed
// when RequestBackground(agentID) is called (for example, when a steering message arrives).
// µPi: steering-triggered backgrounding of running foreground tool calls.
func (m *Manager) RegisterForeground(agentID string) (<-chan struct{}, func()) {
	entry := &foregroundEntry{owner: agentID, ch: make(chan struct{})}
	m.mu.Lock()
	if m.foreground == nil {
		m.foreground = make(map[*foregroundEntry]struct{})
	}
	m.foreground[entry] = struct{}{}
	m.mu.Unlock()
	return entry.ch, func() {
		m.mu.Lock()
		delete(m.foreground, entry)
		m.mu.Unlock()
	}
}

// RequestBackground signals every active foreground tool call owned by agentID to move to the
// background immediately so a steering message can be delivered without killing the command.
// Returns the number of foreground calls signaled.
// µPi: steering-triggered backgrounding of running foreground tool calls.
func (m *Manager) RequestBackground(agentID string) int {
	m.mu.Lock()
	var targets []*foregroundEntry
	for e := range m.foreground {
		if e.owner == agentID {
			targets = append(targets, e)
		}
	}
	m.mu.Unlock()
	for _, e := range targets {
		e.once.Do(func() { close(e.ch) })
	}
	return len(targets)
}

// HasForeground reports whether at least one backgroundable foreground tool call owned by
// agentID is currently running.
// µPi: steering-triggered backgrounding of running foreground tool calls.
func (m *Manager) HasForeground(agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for e := range m.foreground {
		if e.owner == agentID {
			return true
		}
	}
	return false
}

// Subscribe registers a listener for job start/update/end/message events and returns an unsubscribe function.
func (m *Manager) Subscribe(fn func(Event)) func() {
	m.mu.Lock()
	m.nextLisID++
	id := m.nextLisID
	m.listeners[id] = fn
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.listeners, id)
		m.mu.Unlock()
	}
}

// formatSeconds mirrors microPi's seconds() (background-jobs.ts): tenths of a second as JavaScript prints them
// ("12 s", "1.5 s"); from a minute on, whole minutes and the seconds rounded ("2 min 5 s").
func formatSeconds(d time.Duration) string {
	s := math.Round(float64(d)/float64(100*time.Millisecond)) / 10
	if s < 60 {
		return strconv.FormatFloat(s, 'f', -1, 64) + " s"
	}
	m := math.Floor(s / 60)
	return fmt.Sprintf("%d min %d s", int(m), int(math.Round(s-m*60)))
}

func describeEnd(job Job) string {
	end := time.Now()
	if job.EndedAt != nil {
		end = *job.EndedAt
	}
	after := formatSeconds(end.Sub(job.StartedAt))
	switch job.Status {
	case StatusKilled:
		var meta []string
		if job.KillOrigin != "" {
			meta = append(meta, "origin: "+string(job.KillOrigin))
		}
		if job.Signal != "" {
			meta = append(meta, job.Signal)
		}
		if len(meta) > 0 {
			return "was stopped (" + strings.Join(meta, ", ") + ") after " + after
		}
		return "was stopped after " + after
	case StatusTimedOut:
		return "was stopped by its timeout after " + after
	default:
		if job.ExitCode == nil {
			if job.Error != "" {
				return "failed (" + job.Error + ") after " + after
			}
			return "ended without an exit code after " + after
		}
		base := fmt.Sprintf("ended with exit code %d", *job.ExitCode)
		var meta []string
		if job.Signal != "" {
			meta = append(meta, job.Signal)
		}
		if job.KillOrigin != "" {
			meta = append(meta, "origin: "+string(job.KillOrigin))
		}
		if len(meta) > 0 {
			base += " (" + strings.Join(meta, ", ") + ")"
		}
		if job.Error != "" {
			base += " (" + job.Error + ")"
		}
		return base + " after " + after
	}
}

func formatSubagentReport(job Job) string {
	var b strings.Builder
	label := job.Role
	if label == "" {
		label = job.AgentType
	}
	if label == "" {
		label = "subagent"
	}
	fmt.Fprintf(&b, "Subagent %s (%s, status: %s)", job.ID, label, job.Status)
	if job.WorktreeBranch != "" {
		fmt.Fprintf(&b, " [worktree: %s]", job.WorktreeBranch)
	}
	b.WriteByte(':')
	body := job.PendingReport
	if body == "" {
		body = job.Tail
	}
	if body != "" {
		b.WriteString("\n\n")
		b.WriteString(body)
	}
	if job.TranscriptPath != "" {
		fmt.Fprintf(&b, "\n\n[Transcript: %s]", job.TranscriptPath)
	}
	return b.String()
}

// FormatJobReport formats one or more ended jobs or subagent updates into the agent report string.
func FormatJobReport(ended []Job) string {
	one := func(job Job) string {
		if job.EffectiveKind() == KindSubagent {
			return formatSubagentReport(job)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Background job %s (`%s`) %s.", job.ID, job.Command, describeEnd(job))
		if job.Tail != "" {
			b.WriteString("\n\nEnd of its output:\n")
			b.WriteString(job.Tail)
		}
		if job.OutputFile != "" {
			fmt.Fprintf(&b, "\n\n[Full output: %s]", job.OutputFile)
		}
		return b.String()
	}
	if len(ended) == 1 {
		return one(ended[0])
	}
	var b strings.Builder
	allBash := true
	for _, j := range ended {
		if j.EffectiveKind() != KindBash {
			allBash = false
			break
		}
	}
	if allBash {
		fmt.Fprintf(&b, "%d background jobs ended.\n\n", len(ended))
	} else {
		fmt.Fprintf(&b, "%d hub updates.\n\n", len(ended))
	}
	for i, j := range ended {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "── %s ──\n%s", j.ID, one(j))
	}
	return b.String()
}

// DescribeRunningJobs formats a summary of currently running jobs and subagents.
func DescribeRunningJobs(running []Job, now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	parts := make([]string, len(running))
	for i, j := range running {
		if j.EffectiveKind() == KindSubagent {
			label := j.Role
			if label == "" {
				label = j.AgentType
			}
			parts[i] = fmt.Sprintf("%s (subagent %s, running %s)", j.ID, label, formatSeconds(now.Sub(j.StartedAt)))
		} else {
			parts[i] = fmt.Sprintf("%s (`%s`, running %s)", j.ID, j.Command, formatSeconds(now.Sub(j.StartedAt)))
		}
	}
	return strings.Join(parts, ", ")
}

// DescribeRunningJobsWithLiveness formats running jobs and enriches bash jobs that have a PID
// with process-tree CPU/disk activity deltas since the last sample (µPi: MICROPI_JOB_LIVENESS=0 disables).
func (m *Manager) DescribeRunningJobsWithLiveness(running []Job, now time.Time) string {
	if m == nil || !JobLivenessEnabled() {
		return DescribeRunningJobs(running, now)
	}
	if now.IsZero() {
		now = time.Now()
	}
	parts := make([]string, len(running))
	for i, j := range running {
		if j.EffectiveKind() == KindSubagent {
			label := j.Role
			if label == "" {
				label = j.AgentType
			}
			parts[i] = fmt.Sprintf("%s (subagent %s, running %s)", j.ID, label, formatSeconds(now.Sub(j.StartedAt)))
			continue
		}
		liveness := ""
		if j.PID > 0 {
			if cur, ok := SampleProcessTree(j.PID); ok {
				m.mu.Lock()
				prev, hasPrev := m.lastActivity[j.ID]
				if _, ok := m.specs[j.ID]; ok {
					if m.lastActivity == nil {
						m.lastActivity = make(map[string]ActivitySample)
					}
					m.lastActivity[j.ID] = cur
				}
				m.mu.Unlock()
				if hasPrev {
					liveness = ", " + FormatActivityDelta(prev, cur)
				}
			}
		}
		parts[i] = fmt.Sprintf("%s (`%s`, running %s%s)", j.ID, j.Command, formatSeconds(now.Sub(j.StartedAt)), liveness)
	}
	return strings.Join(parts, ", ")
}

// JobReporter batches ended jobs and subagent reports over JobSettleWindow and invokes send when no wait call is active.
type JobReporter struct {
	mgr         *Manager
	send        func([]Job)
	mu          sync.Mutex
	timer       *time.Timer
	disposed    bool
	unsubscribe func()
	wg          sync.WaitGroup
}

// NewJobReporter creates a JobReporter subscribed to mgr.
func NewJobReporter(mgr *Manager, send func([]Job)) *JobReporter {
	r := &JobReporter{mgr: mgr, send: send}
	r.unsubscribe = mgr.Subscribe(func(ev Event) {
		if ev.Type == "end" || (ev.Type == "update" && ev.Job.PendingReport != "") {
			r.schedule()
		}
	})
	return r
}

func (r *JobReporter) schedule() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.disposed || r.timer != nil {
		return
	}
	r.timer = time.AfterFunc(r.mgr.settleDuration(), r.report)
}

func (r *JobReporter) report() {
	r.mu.Lock()
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	if r.disposed {
		r.mu.Unlock()
		return
	}
	// Hold wg across claim+send so Dispose waits instead of letting report claim and drop jobs.
	r.wg.Add(1)
	r.mu.Unlock()
	defer r.wg.Done()

	ended, hadWaiters := r.mgr.takeUnreportedIfNoWaiters(ReportedMessage)
	if hadWaiters {
		r.schedule()
	}
	if len(ended) > 0 && r.send != nil {
		r.mu.Lock()
		if r.disposed {
			r.mu.Unlock()
			return
		}
		r.wg.Add(1)
		r.mu.Unlock()
		go func() {
			defer r.wg.Done()
			r.send(ended)
		}()
	}
}

// jobReporterDisposeTimeout bounds how long Dispose waits for an in-flight report callback
// so a stalled turn or provider cannot hang /new or session close.
var jobReporterDisposeTimeout = 5 * time.Second

// Dispose stops pending timers and unsubscribes from the manager.
func (r *JobReporter) Dispose() {
	r.mu.Lock()
	r.disposed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.mu.Unlock()
	if r.unsubscribe != nil {
		r.unsubscribe()
	}
	// µPi: bound wait so a hung send callback cannot block Session.Close / /new indefinitely.
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.wg.Wait()
	}()
	timer := time.NewTimer(jobReporterDisposeTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}
