// µPi: narrow read-only observability and project search facade for external Go hosts
// (such as upi-daemon) that cannot name microPi's internal packages directly.
package coding

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	icodingagent "github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/codingagent/checks"
	"github.com/MichaelKinsy/PiG/internal/codingagent/compaction"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/internal/docsearch"
)

// ProjectConfigDir returns the workspace-local configuration directory (typically <cwd>/.micropi).
func ProjectConfigDir(cwd string) string {
	return icodingagent.ProjectConfigDir(cwd)
}

// ListAllSessions lists all valid session JSONL files across all project directories under agentDir/sessions,
// ordered newest activity first. Empty agentDir falls back to DefaultAgentDir().
func ListAllSessions(agentDir string) ([]SessionInfo, error) {
	if agentDir == "" {
		agentDir = DefaultAgentDir()
	}
	root := filepath.Join(agentDir, "sessions")
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []SessionInfo{}, nil
		}
		return nil, err
	}
	out := make([]SessionInfo, 0)
	for _, entry := range entries {
		subDir := filepath.Join(root, entry.Name())
		info, statErr := os.Stat(subDir)
		if statErr != nil || !info.IsDir() {
			continue
		}
		list, listErr := icodingagent.NewSessionManagerWithDir("", subDir).ListSessions()
		if listErr != nil {
			continue
		}
		out = append(out, list...)
	}
	slices.SortStableFunc(out, func(a, b SessionInfo) int {
		return cmp.Compare(b.Modified.UnixMilli(), a.Modified.UnixMilli())
	})
	return out, nil
}

// ListAllSessionsLite lists lightweight metadata for all valid session JSONL files across all
// project directories under agentDir/sessions, ordered newest activity first, without assembling
// or retaining AllMessagesText. Empty agentDir falls back to DefaultAgentDir().
func ListAllSessionsLite(agentDir string) ([]SessionInfo, error) {
	if agentDir == "" {
		agentDir = DefaultAgentDir()
	}
	return icodingagent.ListAllSessionsLite(agentDir)
}

// InspectSessionFileLite reads lightweight metadata for a single session JSONL file without
// assembling or retaining AllMessagesText.
func InspectSessionFileLite(path string) (SessionInfo, error) {
	return icodingagent.InspectSessionFileLite(path)
}

// ListSessionsForCWD lists all valid session JSONL files for cwd under agentDir, ordered newest activity first.
// Empty agentDir falls back to DefaultAgentDir().
func ListSessionsForCWD(cwd, agentDir string) ([]SessionInfo, error) {
	if agentDir == "" {
		agentDir = DefaultAgentDir()
	}
	dir := icodingagent.GetDefaultSessionDirPath(cwd, agentDir)
	return icodingagent.NewSessionManagerWithDir(cwd, dir).ListSessions()
}

// LoadSessionFile reads an existing session JSONL file from disk without creating a new session on ENOENT.
func LoadSessionFile(path string) (*SessionManager, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	return icodingagent.NewSessionManagerWithDir("", filepath.Dir(path)).Load(path)
}

// TranscriptEntry is a serializable entry in a subagent's live or persisted transcript.
type TranscriptEntry = jobs.TranscriptEntry

// HubMessage is a serializable message routed over the session's unified hub.
type HubMessage = jobs.HubMessage

// JobSnapshot is a serializable snapshot of a background bash job or subagent tracked by a Session.
type JobSnapshot struct {
	ID             string     `json:"id"`
	Kind           string     `json:"kind,omitempty"`
	ParentID       string     `json:"parentId,omitempty"`
	Role           string     `json:"role,omitempty"`
	AgentType      string     `json:"agentType,omitempty"`
	Model          string     `json:"model,omitempty"`
	ThinkingLevel  string     `json:"thinkingLevel,omitempty"`
	WorktreePath   string     `json:"worktreePath,omitempty"`
	WorktreeBranch string     `json:"worktreeBranch,omitempty"`
	TranscriptPath string     `json:"transcriptPath,omitempty"`
	StateDetail    string     `json:"stateDetail,omitempty"`
	LastMessage    string     `json:"lastMessage,omitempty"`
	Command        string     `json:"command"`
	CWD            string     `json:"cwd"`
	PID            int        `json:"pid"`
	StartedAt      time.Time  `json:"startedAt"`
	BackgroundedAt time.Time  `json:"backgroundedAt"`
	Status         string     `json:"status"`
	ExitCode       *int       `json:"exitCode,omitempty"`
	EndedAt        *time.Time `json:"endedAt,omitempty"`
	Tail           string     `json:"tail,omitempty"`
	OutputFile     string     `json:"outputFile,omitempty"`
}

func snapshotFromJob(mgr *jobs.Manager, j jobs.Job) JobSnapshot {
	tail := j.Tail
	if !j.Status.IsTerminal() && mgr != nil {
		if live := mgr.Output(j.ID); live != "" {
			tail = live
		}
	}
	return JobSnapshot{
		ID:             j.ID,
		Kind:           string(j.EffectiveKind()),
		ParentID:       j.ParentID,
		Role:           j.Role,
		AgentType:      j.AgentType,
		Model:          j.Model,
		ThinkingLevel:  j.ThinkingLevel,
		WorktreePath:   j.WorktreePath,
		WorktreeBranch: j.WorktreeBranch,
		TranscriptPath: j.TranscriptPath,
		StateDetail:    j.StateDetail,
		LastMessage:    j.LastMessage,
		Command:        j.Command,
		CWD:            j.CWD,
		PID:            j.PID,
		StartedAt:      j.StartedAt,
		BackgroundedAt: j.BackgroundedAt,
		Status:         string(j.Status),
		ExitCode:       j.ExitCode,
		EndedAt:        j.EndedAt,
		Tail:           tail,
		OutputFile:     j.OutputFile,
	}
}

// JobsSnapshot returns snapshots of all tracked background jobs and subagents for this session, oldest first.
func (s *Session) JobsSnapshot() []JobSnapshot {
	if s == nil || s.backgroundJobs == nil {
		return nil
	}
	list := s.backgroundJobs.List()
	out := make([]JobSnapshot, len(list))
	for i, j := range list {
		out[i] = snapshotFromJob(s.backgroundJobs, j)
	}
	return out
}

// KillJob stops a running or idle background job/subagent by ID.
func (s *Session) KillJob(id string) bool {
	if s == nil || s.backgroundJobs == nil {
		return false
	}
	return s.backgroundJobs.Kill(id)
}

// MessageJob sends a user/root steer message to a tracked subagent via the unified hub.
func (s *Session) MessageJob(id, body string) (HubMessage, error) {
	if s == nil || s.backgroundJobs == nil {
		return HubMessage{}, errors.New("session hub is unavailable")
	}
	return s.backgroundJobs.SendMessage(jobs.RootAgentID, id, body)
}

// JobTranscript returns live or recorded transcript entries for a tracked job/subagent.
func (s *Session) JobTranscript(id string) []TranscriptEntry {
	if s == nil || s.backgroundJobs == nil {
		return nil
	}
	return s.backgroundJobs.Transcript(id)
}

// JobMessages returns hub mailbox messages involving id (or all messages if id is empty).
func (s *Session) JobMessages(id string) []HubMessage {
	if s == nil || s.backgroundJobs == nil {
		return nil
	}
	return s.backgroundJobs.Messages(id)
}

// SubscribeJobs registers a listener for background job and subagent events and returns an unsubscribe function.
func (s *Session) SubscribeJobs(fn func(eventType string, job JobSnapshot)) func() {
	if s == nil || s.backgroundJobs == nil || fn == nil {
		return func() {}
	}
	return s.backgroundJobs.Subscribe(func(ev jobs.Event) {
		fn(ev.Type, snapshotFromJob(s.backgroundJobs, ev.Job))
	})
}

// PlanStepSnapshot is one step in an active /plan checklist.
type PlanStepSnapshot struct {
	Step      int    `json:"step"`
	Text      string `json:"text"`
	Completed bool   `json:"completed"`
}

// PlanSnapshot is the serializable state of /plan for desktop observability.
type PlanSnapshot struct {
	Active       bool               `json:"active"`
	Executing    bool               `json:"executing"`
	AwaitApprove bool               `json:"awaitApprove"`
	Title        string             `json:"title,omitempty"`
	Markdown     string             `json:"markdown,omitempty"`
	ArtifactPath string             `json:"artifactPath,omitempty"`
	Steps        []PlanStepSnapshot `json:"steps,omitempty"`
}

// GoalCriterionSnapshot is one acceptance criterion tracked by /goal.
type GoalCriterionSnapshot struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Done bool   `json:"done"`
}

// GoalSnapshot is the serializable state of /goal for desktop observability.
type GoalSnapshot struct {
	Active            bool                    `json:"active"`
	OriginalObjective string                  `json:"originalObjective,omitempty"`
	Objective         string                  `json:"objective,omitempty"`
	Round             int                     `json:"round"`
	MaxRounds         int                     `json:"maxRounds"`
	MaxDurationMin    int                     `json:"maxDurationMin,omitempty"`
	MaxCostUSD        float64                 `json:"maxCostUSD,omitempty"`
	MaxTokens         int                     `json:"maxTokens,omitempty"`
	ElapsedSec        int                     `json:"elapsedSec,omitempty"`
	StartedAt         *time.Time              `json:"startedAt,omitempty"`
	InitialCostUSD    float64                 `json:"initialCostUSD,omitempty"`
	InitialTokens     int                     `json:"initialTokens,omitempty"`
	VerifyCommands    []string                `json:"verifyCommands,omitempty"`
	Criteria          []GoalCriterionSnapshot `json:"criteria,omitempty"`
	VerifierStatus    string                  `json:"verifierStatus,omitempty"`
	VerifierSummary   string                  `json:"verifierSummary,omitempty"`
	ArtifactPath      string                  `json:"artifactPath,omitempty"`
}

// BoardNote is one shared communication note posted by an agent or the user on the /teamwork or /swarm board.
// µPi: shared agent-to-agent and user-to-agent communication board.
type BoardNote struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // "finding" | "interface" | "warning" | "decision" | "handoff" | "user"
	Topic     string    `json:"topic"`
	Body      string    `json:"body"`
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"createdAt"`
}

// TeamTaskSnapshot is one task on the /teamwork shared task board.
type TeamTaskSnapshot struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Description    string   `json:"description,omitempty"`
	Status         string   `json:"status"` // "pending" | "in_progress" | "review" | "done" | "blocked"
	Role           string   `json:"role,omitempty"`
	Assignee       string   `json:"assignee,omitempty"`
	DependsOn      []string `json:"dependsOn,omitempty"`
	WorktreeBranch string   `json:"worktreeBranch,omitempty"`
	Notes          string   `json:"notes,omitempty"`
}

// TeamworkSnapshot is the serializable state of /teamwork for desktop observability.
type TeamworkSnapshot struct {
	Active            bool               `json:"active"`
	Paused            bool               `json:"paused,omitempty"`
	VictoryConfirmed  bool               `json:"victoryConfirmed,omitempty"`
	OriginalObjective string             `json:"originalObjective,omitempty"`
	Objective         string             `json:"objective,omitempty"`
	OrchestratorID    string             `json:"orchestratorId,omitempty"`
	HeartbeatSec      int                `json:"heartbeatSec,omitempty"`
	StallSec          int                `json:"stallSec,omitempty"`
	Restarts          int                `json:"restarts,omitempty"`
	LastHeartbeat     *time.Time         `json:"lastHeartbeat,omitempty"`
	Tasks             []TeamTaskSnapshot `json:"tasks,omitempty"`
	BoardNotes        []BoardNote        `json:"boardNotes,omitempty"`
	ArtifactPath      string             `json:"artifactPath,omitempty"`
}

// SwarmUnitSnapshot describes one independent work unit in a /swarm fan-out/fan-in run.
// µPi: exposed in WorkflowSnapshot for live Swarm UI panels.
type SwarmUnitSnapshot struct {
	ID             string     `json:"id"`
	Title          string     `json:"title"`
	TypeName       string     `json:"typeName"`
	Workspace      string     `json:"workspace,omitempty"`
	Model          string     `json:"model,omitempty"`
	Status         string     `json:"status"` // "pending" | "running" | "done" | "failed"
	WorkerID       string     `json:"workerId,omitempty"`
	WorktreeBranch string     `json:"worktreeBranch,omitempty"`
	ResultPath     string     `json:"resultPath,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	Error          string     `json:"error,omitempty"`
	Retries        int        `json:"retries,omitempty"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	CompletedAt    *time.Time `json:"completedAt,omitempty"`
}

// SwarmSnapshot describes the live state of a /swarm fan-out/fan-in session.
// µPi: exposed in WorkflowSnapshot for live Swarm UI panels.
type SwarmSnapshot struct {
	Active            bool                `json:"active"`
	Paused            bool                `json:"paused,omitempty"`
	OriginalObjective string              `json:"originalObjective,omitempty"`
	Objective         string              `json:"objective,omitempty"`
	MaxConcurrent     int                 `json:"maxConcurrent,omitempty"`
	MaxRetries        int                 `json:"maxRetries,omitempty"`
	ArtifactPath      string              `json:"artifactPath,omitempty"`
	SynthesisPath     string              `json:"synthesisPath,omitempty"`
	SynthesisMarkdown string              `json:"synthesisMarkdown,omitempty"`
	Units             []SwarmUnitSnapshot `json:"units,omitempty"`
	BoardNotes        []BoardNote         `json:"boardNotes,omitempty"`
}

// StepSnapshot is one item in a session's live ordered step checklist (update_steps).
type StepSnapshot struct {
	Title  string `json:"title"`
	Status string `json:"status"` // "pending" | "in_progress" | "done" | "skipped" | "failed"
}

// WorkflowSnapshot aggregates the live state of all built-in microPi workflows for a session.
type WorkflowSnapshot struct {
	ActiveMode    string            `json:"activeMode,omitempty"` // "" | "grill" | "plan" | "goal" | "teamwork" | "swarm" | "hydra" | "autoresearch"
	DeepReasoning bool              `json:"deepReasoning"`
	DeepPhase     string            `json:"deepPhase,omitempty"`
	GrillTopic    string            `json:"grillTopic,omitempty"`
	HydraTopic    string            `json:"hydraTopic,omitempty"`
	HydraPeers    int               `json:"hydraPeers,omitempty"`
	Steps         []StepSnapshot    `json:"steps,omitempty"`
	Plan          *PlanSnapshot     `json:"plan,omitempty"`
	Goal          *GoalSnapshot     `json:"goal,omitempty"`
	Teamwork      *TeamworkSnapshot `json:"teamwork,omitempty"`
	Swarm         *SwarmSnapshot    `json:"swarm,omitempty"`
}

// WorkflowController is implemented by the built-in workflows extension to expose live state and UI actions.
type WorkflowController interface {
	Snapshot() WorkflowSnapshot
	Subscribe(fn func(WorkflowSnapshot)) func()
	Action(ctx context.Context, action string, payload map[string]any) (WorkflowSnapshot, error)
	Dispose()
}

// WorkflowSnapshot returns the current workflow state for this session (zero value when workflows are not active).
func (s *Session) WorkflowSnapshot() WorkflowSnapshot {
	if ctrl := s.WorkflowController(); ctrl != nil {
		return ctrl.Snapshot()
	}
	return WorkflowSnapshot{}
}

// SubscribeWorkflow listens for live workflow state changes on this session.
func (s *Session) SubscribeWorkflow(fn func(WorkflowSnapshot)) func() {
	if ctrl := s.WorkflowController(); ctrl != nil && fn != nil {
		return ctrl.Subscribe(fn)
	}
	return func() {}
}

// ExecuteWorkflowAction invokes a structured UI workflow action (e.g. plan_approve, goal_stop, deep_toggle).
func (s *Session) ExecuteWorkflowAction(ctx context.Context, action string, payload map[string]any) (WorkflowSnapshot, error) {
	ctrl := s.WorkflowController()
	if ctrl == nil {
		return WorkflowSnapshot{}, errors.New("workflows extension is not active on this session")
	}
	return ctrl.Action(ctx, action, payload)
}

func (s *Session) remoteActive() bool {
	return s != nil && s.remoteMgr != nil && s.remoteMgr.Active()
}

// ChecksEnabled reports whether background compiler checks are active for this session.
func (s *Session) ChecksEnabled() bool {
	return s != nil && !s.remoteActive() && s.backgroundChecks != nil && s.backgroundChecks.Enabled()
}

// SetChecksEnabled toggles background compiler and linter checks on or off for this session
// and returns the updated ChecksSnapshot. While SSH remote mode is active, local checks stay
// paused and the desired state is applied once remote disconnects.
func (s *Session) SetChecksEnabled(enabled bool) ChecksSnapshot {
	if s == nil || s.backgroundChecks == nil {
		return ChecksSnapshot{Diagnostics: []CheckDiagnostic{}}
	}
	s.remoteChecksMu.Lock()
	s.remoteChecksDesiredSet = true
	s.remoteChecksDesiredEnabled = enabled
	s.remoteChecksPaused = s.remoteActive()
	s.remoteChecksSeq++
	s.reconcileRemoteChecksLocked()
	return s.ChecksSnapshot()
}

// SetChecksEnabledBool is a convenience wrapper over SetChecksEnabled for packages that cannot import coding.ChecksSnapshot.
// µPi: used by InteractiveMode /settings "Background checks" toggle.
func (s *Session) SetChecksEnabledBool(enabled bool) {
	_ = s.SetChecksEnabled(enabled)
}

// ChecksBusy reports whether any post-edit background check is currently running or pending.
func (s *Session) ChecksBusy() bool {
	return s != nil && !s.remoteActive() && s.backgroundChecks != nil && s.backgroundChecks.Busy()
}

// CheckDiagnostic is one compiler or linter diagnostic from a Session's background checks.
type CheckDiagnostic struct {
	Checker  string `json:"checker"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Severity string `json:"severity"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message"`
}

// ChecksSnapshot is a serializable point-in-time snapshot of a Session's background checks.
type ChecksSnapshot struct {
	Enabled     bool              `json:"enabled"`
	Busy        bool              `json:"busy"`
	UpdatedAt   string            `json:"updatedAt,omitempty"`
	Diagnostics []CheckDiagnostic `json:"diagnostics"`
}

func checksSnapshotFrom(snap checks.CheckSnapshot) ChecksSnapshot {
	out := ChecksSnapshot{
		Enabled:     snap.Enabled,
		Busy:        snap.Busy,
		Diagnostics: make([]CheckDiagnostic, len(snap.Diagnostics)),
	}
	if !snap.UpdatedAt.IsZero() {
		out.UpdatedAt = snap.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	for i, d := range snap.Diagnostics {
		out.Diagnostics[i] = CheckDiagnostic{
			Checker:  d.Checker,
			File:     d.File,
			Line:     d.Line,
			Column:   d.Column,
			Severity: string(d.Severity),
			Code:     d.Code,
			Message:  d.Message,
		}
	}
	return out
}

// ChecksSnapshot returns the latest background checks state and diagnostics for this session.
func (s *Session) ChecksSnapshot() ChecksSnapshot {
	if s == nil || s.backgroundChecks == nil || s.remoteActive() {
		return ChecksSnapshot{Diagnostics: []CheckDiagnostic{}}
	}
	return checksSnapshotFrom(s.backgroundChecks.Snapshot())
}

// CompactionThreshold returns the effective context token limit at which automatic
// compaction triggers for the active model, or 0 when auto-compaction is disabled
// or no model context window is known.
func (s *Session) CompactionThreshold() int {
	if s == nil {
		return 0
	}
	model := s.limitsModel()
	if model == nil || model.Capabilities.ContextWindow <= 0 {
		return 0
	}
	settings, err := s.compactionSettings()
	if err != nil || !settings.Enabled {
		return 0
	}
	threshold := compaction.GetCompactionThreshold(model.Capabilities.ContextWindow, settings)
	if threshold <= 0 {
		return 0
	}
	return threshold
}

// SubscribeChecks registers a listener for background checks state and diagnostic updates.
func (s *Session) SubscribeChecks(fn func(ChecksSnapshot)) func() {
	if s == nil || s.backgroundChecks == nil || fn == nil {
		return func() {}
	}
	return s.backgroundChecks.Subscribe(func() {
		fn(s.ChecksSnapshot())
	})
}

func findRetryableFailedAssistant(messages []agent.AgentMessage) (*agent.AssistantMessage, error) {
	if len(messages) == 0 {
		return nil, errors.New("no messages to retry")
	}
	idx := len(messages) - 1
	for idx >= 0 && messages[idx].ToolResult != nil {
		idx--
	}
	if idx < 0 || messages[idx].Assistant == nil {
		return nil, errors.New("no failed assistant response to retry")
	}
	last := messages[idx].Assistant
	if last.StopReason != ai.StopReasonError && last.StopReason != ai.StopReasonAborted {
		return nil, errors.New("last assistant response did not fail")
	}
	hasContinuable := false
	for _, m := range messages[:idx] {
		if m.System == nil {
			hasContinuable = true
			break
		}
	}
	if !hasContinuable {
		return nil, agent.ErrNoMessagesToContinue
	}
	return last, nil
}

// RetryLast omits a failed or aborted final assistant turn from model context and replays it.
func (s *Session) RetryLast(ctx context.Context) error {
	if s == nil || s.agent == nil {
		return errors.New("session is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closeDone != nil {
		select {
		case <-s.closeDone:
			return errors.New("coding: session is closed")
		default:
		}
	}
	if s.backgroundJobs != nil {
		s.backgroundJobs.Wake()
	}
	if s.isManualCompacting() {
		return errPromptDuringCompaction
	}
	if s.IsStreaming() {
		return errAgentAlreadyProcessing
	}
	if err := s.ValidatePromptModelAuth(ctx); err != nil {
		return err
	}
	start, err := s.BeginRunStart()
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.isManualCompacting() {
		s.mu.Unlock()
		start.Abandon()
		return errPromptDuringCompaction
	}
	failed, err := findRetryableFailedAssistant(s.agent.Messages())
	if err != nil {
		s.mu.Unlock()
		start.Abandon()
		return err
	}
	if err := s.omitRecoveryAttempt(failed); err != nil {
		s.mu.Unlock()
		start.Abandon()
		return err
	}
	s.mu.Unlock()

	_, runErr := s.RunAgentPrompt(ctx, func(ctx context.Context) ([]agent.AgentMessage, error) {
		return s.agent.ContinueMessages(ctx)
	})
	s.emitAgentSettled()
	s.runDeferredSettledActions()
	return runErr
}

// ProjectSearchHit is one ranked code or documentation hit returned by SearchProject.
type ProjectSearchHit struct {
	Path      string  `json:"path"`
	LineStart uint32  `json:"lineStart"`
	LineEnd   uint32  `json:"lineEnd"`
	Heading   string  `json:"heading,omitempty"`
	Text      string  `json:"text,omitempty"`
	Score     float64 `json:"score"`
	Truncated bool    `json:"truncated,omitempty"`
}

// SearchProject queries µPi's local docsearch index for cwd and returns ranked hits.
// The bool reports whether the index was ready within wait.
func SearchProject(ctx context.Context, cwd, query string, limit int, wait time.Duration) ([]ProjectSearchHit, bool) {
	if docsearch.IsDisabled() || cwd == "" || query == "" {
		return nil, false
	}
	if limit <= 0 {
		limit = 10
	}
	if wait <= 0 {
		wait = 2 * time.Second
	}
	proj := docsearch.OpenProject(cwd)
	if proj.Engine == nil {
		return nil, false
	}
	res, ready := proj.Engine.Search(ctx, query, docsearch.SearchOpts{K: limit, MaxChars: 800}, wait)
	if !ready {
		return nil, false
	}
	hits := make([]ProjectSearchHit, len(res.Hits))
	for i, h := range res.Hits {
		path := h.Path
		if h.AbsPath != "" {
			path = proj.Show(h.AbsPath)
		}
		hits[i] = ProjectSearchHit{
			Path:      path,
			LineStart: h.LineStart,
			LineEnd:   h.LineEnd,
			Heading:   h.Heading,
			Text:      h.Text,
			Score:     h.Score,
			Truncated: h.Truncated,
		}
	}
	return hits, true
}

// WarmProjectSearch ensures µPi's background docsearch index for cwd is started without blocking.
// µPi: lets microPi-Desktop warm the index as soon as a workspace is opened.
func WarmProjectSearch(cwd string) {
	if docsearch.IsDisabled() || cwd == "" {
		return
	}
	_ = docsearch.OpenProject(cwd)
}
