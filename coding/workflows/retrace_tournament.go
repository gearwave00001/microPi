package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

const (
	retraceMaxDiffBytes       = 16 * 1024
	tournamentVerifyTimeout   = 2 * time.Minute
	tournamentMaxVerifyOutput = 4000
	tournamentMaxJudgeDiff    = 10 * 1024
)

var tournamentStrategyLenses = []string{
	"Minimal surgical root-cause fix: touch as few lines and files as possible while cleanly fixing the underlying bug and adding a focused regression test.",
	"Invariant & edge-case defensive fix: analyze state transitions, boundary conditions, and concurrency/error paths first, then enforce the invariant cleanly with targeted tests.",
	"Clean structural decomposition: if the root cause stems from tangled responsibilities or missing helper boundaries, introduce a small clean seam and cover it with tests.",
	"Repro-first debugging: write a failing reproduction test first, verify it fails on the unfixed code, then implement the cleanest fix that turns it green.",
	"Independent alternative approach: explore a different valid implementation strategy than the most obvious patch and verify zero regressions.",
}

var (
	winnerLineRe     = regexp.MustCompile(`(?im)\bWINNER\s*[:=]\s*#?(\d+)\b`)
	synthesizeLineRe = regexp.MustCompile(`(?im)\bSYNTHESIZE\s*[:=]\s*(yes|no|true|false)\b`)
)

func clampTournamentCandidates(requested, cfgCap int) int {
	if cfgCap < MinTournamentCandidates {
		cfgCap = DefaultTournamentCandidates
	}
	if cfgCap > MaxTournamentCandidates {
		cfgCap = MaxTournamentCandidates
	}
	if requested <= 0 {
		return cfgCap
	}
	if requested < MinTournamentCandidates {
		return MinTournamentCandidates
	}
	if requested > cfgCap {
		return cfgCap
	}
	return requested
}

func parseTournamentWinnerIndex(text string, count int) int {
	if count <= 1 {
		return 1
	}
	matches := winnerLineRe.FindAllStringSubmatch(text, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		if len(matches[i]) == 2 {
			if idx, err := strconv.Atoi(matches[i][1]); err == nil && idx >= 1 && idx <= count {
				return idx
			}
		}
	}
	return 1
}

func parseTournamentSynthesizeFlag(text string) bool {
	matches := synthesizeLineRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return false
	}
	last := strings.ToLower(strings.TrimSpace(matches[len(matches)-1][1]))
	return last == "yes" || last == "true"
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func truncateUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// collectGitDiffSnapshot returns (hasChanges, diffStat, diffText) for dir against HEAD.
func collectGitDiffSnapshot(ctx context.Context, dir string) (bool, string, string) {
	if strings.TrimSpace(dir) == "" {
		return false, "", ""
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	statusOut, err := exec.CommandContext(cmdCtx, "git", "-C", dir, "status", "--porcelain").Output()
	if err != nil {
		return false, "", ""
	}
	statusText := strings.TrimSpace(string(statusOut))
	if statusText == "" {
		return false, "", ""
	}
	statOut, _ := exec.CommandContext(cmdCtx, "git", "-C", dir, "diff", "HEAD", "--stat").Output()
	diffOut, _ := exec.CommandContext(cmdCtx, "git", "-C", dir, "diff", "HEAD").Output()

	var untracked []string
	for _, line := range strings.Split(statusText, "\n") {
		if strings.HasPrefix(line, "?? ") {
			untracked = append(untracked, line)
		}
	}

	diffStr := strings.TrimSpace(string(diffOut))
	if len(untracked) > 0 {
		untrackedBlock := "Untracked/new files:\n" + strings.Join(untracked, "\n")
		if diffStr == "" {
			diffStr = untrackedBlock
		} else {
			diffStr += "\n\n" + untrackedBlock
		}
	} else if diffStr == "" {
		diffStr = statusText
	}
	if len(diffStr) > retraceMaxDiffBytes {
		diffStr = truncateUTF8Prefix(diffStr, retraceMaxDiffBytes) + "\n... [diff truncated for RETRACE]"
	}
	statStr := strings.TrimSpace(string(statOut))
	if len(untracked) > 0 {
		if statStr == "" {
			statStr = strings.Join(untracked, "\n")
		} else {
			statStr += "\n" + strings.Join(untracked, "\n")
		}
	} else if statStr == "" {
		statStr = statusText
	}
	return true, statStr, diffStr
}

// runBlindDiffReconstruction implements the shared RETRACE (arXiv:2608.08950) blind
// backward diff reconstruction step used by /goal, /swarm, /teamwork, tournament_solve,
// and /verify: a zero-history, non-forked read-only subagent inspects ONLY the raw git diff
// (original user prompt/objective/spec strictly withheld) and reconstructs what the change
// actually implements, its side effects, and visible risks/gaps.
func runBlindDiffReconstruction(ctx context.Context, mgr *subagents.Manager, dir, diffStat, diffText, role, thinkingLevel string) (string, error) {
	if mgr == nil {
		return "", errors.New("subagents manager unavailable; cannot run blind diff reconstruction")
	}
	if strings.TrimSpace(role) == "" {
		role = "RETRACE Blind Diff Reader"
	}
	var p strings.Builder
	p.WriteString("You are performing a BLIND BACKWARD DIFF RECONSTRUCTION (RETRACE, arXiv:2608.08950).\n")
	p.WriteString("You are intentionally NOT given the original task, design plan, or user request so your analysis has zero confirmation bias.\n")
	p.WriteString("Inspect ONLY the diff below (do not edit files or speculate about intent) and answer concisely:\n")
	p.WriteString("1. Reconstructed Behavior: What exact bug, feature, inputs, flags, endpoints, or state transitions does this diff actually implement?\n")
	p.WriteString("2. Scope & Side Effects: What defaults, error codes, security/authorization rules, or files outside the core change are affected?\n")
	p.WriteString("3. Risks & Gaps: Any edge cases, race conditions, TODOs/stubs, missing tests, weakened checks, or shortcuts visible in the diff?\n\n")
	if strings.TrimSpace(diffStat) != "" {
		fmt.Fprintf(&p, "Diff stat:\n%s\n\n", diffStat)
	}
	fmt.Fprintf(&p, "Raw diff:\n```diff\n%s\n```\n", diffText)

	res, err := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
		TypeName:      "research",
		Role:          role,
		ThinkingLevel: thinkingLevel,
		Prompt:        p.String(),
		Fork:          false,
		OneShot:       true,
		SilentParent:  true,
		CWD:           dir,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Output), nil
}

// runRetraceBlindDiffSummary collects the workspace diff and runs the shared RETRACE
// blind backward diff reconstruction step for /goal, /swarm, /teamwork, and tournament_solve.
func runRetraceBlindDiffSummary(ctx context.Context, mgr *subagents.Manager, dir string) string {
	if mgr == nil || strings.TrimSpace(dir) == "" {
		return ""
	}
	hasChanges, diffStat, diffText := collectGitDiffSnapshot(ctx, dir)
	if !hasChanges || strings.TrimSpace(diffText) == "" {
		return ""
	}
	out, err := runBlindDiffReconstruction(ctx, mgr, dir, diffStat, diffText, "RETRACE Blind Diff Reader", "")
	if err != nil {
		return ""
	}
	return out
}

func runWorktreeVerifyCommand(ctx context.Context, dir, command string) (bool, int, string) {
	cmdCtx, cancel := context.WithTimeout(ctx, tournamentVerifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "sh", "-c", command)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := strings.TrimSpace(buf.String())
	if len(out) > tournamentMaxVerifyOutput {
		out = "...[truncated]\n" + truncateUTF8Suffix(out, tournamentMaxVerifyOutput)
	}
	if err == nil {
		return true, 0, out
	}
	exitCode := 1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	if out == "" {
		out = err.Error()
	}
	return false, exitCode, out
}

type tournamentCandidateOutcome struct {
	Index          int    `json:"index"`
	SubagentID     string `json:"subagentId,omitempty"`
	Strategy       string `json:"strategy"`
	WorktreePath   string `json:"worktreePath,omitempty"`
	WorktreeBranch string `json:"worktreeBranch,omitempty"`
	HasChanges     bool   `json:"hasChanges"`
	VerifyPassed   bool   `json:"verifyPassed"`
	ExitCode       int    `json:"exitCode"`
	VerifyOutput   string `json:"verifyOutput,omitempty"`
	DiffStat       string `json:"diffStat,omitempty"`
	RetraceSummary string `json:"retraceSummary,omitempty"`
	Error          string `json:"error,omitempty"`
	diffText       string
}

type tournamentSolveArgs struct {
	Task          string `json:"task"`
	VerifyCommand string `json:"verify_command"`
	Candidates    int    `json:"candidates,omitempty"`
	Fork          *bool  `json:"fork,omitempty"`
	Model         string `json:"model,omitempty"`
}

var tournamentSolveParamsSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"task": {
			"type": "string",
			"description": "Concrete problem statement or hard bug to solve across parallel forked worktree candidates."
		},
		"verify_command": {
			"type": "string",
			"description": "Shell command executed inside each candidate worktree to filter passing solutions (e.g. 'go test ./...')."
		},
		"candidates": {
			"type": "integer",
			"description": "Optional number of parallel candidates (clamped to [2, workflows.tournament.candidates])."
		},
		"fork": {
			"type": "boolean",
			"description": "Use KV-cache fork mode for candidates (default true)."
		},
		"model": {
			"type": "string",
			"description": "Optional model override for candidate workers."
		}
	},
	"required": ["task", "verify_command"],
	"additionalProperties": false
}`)

func tournamentSolveRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeTournamentSolveTool(nil, jobs.RootAgentID)
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		mgr := subagents.ForSession(ctrl.sess)
		return ctrl.makeTournamentSolveTool(mgr, jobs.RootAgentID).Execute(ctx, id, args, upd)
	}
	return def
}

func (c *Controller) makeTournamentSolveTool(mgr *subagents.Manager, callerAgentID string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "tournament_solve",
		Label:         "Tournament solve (Best-of-N)",
		Description:   "Opt-in test-time scaling for hard/ambiguous bugs: launches N parallel forked worktree candidates with diverse strategies, filters them with verify_command, runs RETRACE blind-diff tournament selection, cleans up losing worktrees, and returns the winning subagent_id & branch.",
		PromptSnippet: "Solve a hard bug via N parallel forked worktree candidates + test filter + RETRACE winner selection (opt-in).",
		Parameters:    tournamentSolveParamsSchema,
		ExecutionMode: "sequential",
		Execute: func(ctx context.Context, _ string, raw json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			return c.executeTournamentSolve(ctx, mgr, callerAgentID, raw)
		},
	}
}

func (c *Controller) executeTournamentSolve(ctx context.Context, mgr *subagents.Manager, callerAgentID string, raw json.RawMessage) (extension.AgentToolResult, error) {
	cfg := c.config()
	if !cfg.Tournament.Enabled {
		return extension.AgentToolResult{}, errors.New("tournament_solve is disabled (opt-in only). Enable 'Tournament Best-of-N (opt-in)' in /settings -> 4: Workflows (workflows.tournament.enabled: true).")
	}
	if mgr == nil && c.sess != nil {
		mgr = subagents.ForSession(c.sess)
	}
	if mgr == nil {
		return extension.AgentToolResult{}, errors.New("tournament_solve: subagent manager unavailable")
	}

	var args tournamentSolveArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("tournament_solve: invalid arguments: %w", err)
	}
	task := strings.TrimSpace(args.Task)
	verifyCmd := strings.TrimSpace(args.VerifyCommand)
	if task == "" {
		return extension.AgentToolResult{}, errors.New("tournament_solve: task is required")
	}
	if verifyCmd == "" {
		return extension.AgentToolResult{}, errors.New("tournament_solve: verify_command is required")
	}

	n := clampTournamentCandidates(args.Candidates, cfg.Tournament.EffectiveCandidates())
	useFork := true
	if args.Fork != nil {
		useFork = *args.Fork
	}
	parentID := callerAgentID
	if parentID == jobs.RootAgentID {
		parentID = ""
	}
	repoCWD := ""
	if c.sess != nil {
		repoCWD = c.sess.CWD()
	}

	// Phase 1: Spawn N parallel forked worktree candidates with distinct strategy lenses.
	outcomes := make([]tournamentCandidateOutcome, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		lens := tournamentStrategyLenses[i%len(tournamentStrategyLenses)]
		outcomes[i] = tournamentCandidateOutcome{
			Index:    i + 1,
			Strategy: lens,
		}
		wg.Add(1)
		go func(idx int, strategy string) {
			defer wg.Done()
			prompt := fmt.Sprintf(
				"You are Tournament Candidate %d of %d working in an isolated git worktree.\n"+
					"Strategy lens: %s\n\n"+
					"Task:\n%s\n\n"+
					"Verification command that will judge your worktree: %s\n"+
					"Implement your fix cleanly, run the verification command to confirm it passes, and leave your changes in this worktree.",
				idx+1, n, strategy, task, verifyCmd,
			)
			res, err := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
				TypeName:     "implementer",
				Role:         fmt.Sprintf("Tournament Candidate %d", idx+1),
				Prompt:       prompt,
				Model:        strings.TrimSpace(args.Model),
				Workspace:    "worktree",
				Fork:         useFork,
				ParentID:     parentID,
				KeepWorktree: true,
				OneShot:      true,
				SilentParent: true,
			})
			// Always record subagent/worktree metadata even on error (e.g. ctx cancel) so
			// cleanupCandidate never leaks a worktree or temporary branch.
			outcomes[idx].SubagentID = res.ID
			outcomes[idx].WorktreePath = res.WorktreePath
			outcomes[idx].WorktreeBranch = res.WorktreeBranch
			if err != nil {
				outcomes[idx].Error = err.Error()
				return
			}
			if strings.TrimSpace(res.WorktreePath) == "" {
				outcomes[idx].Error = "candidate did not produce an isolated git worktree"
				return
			}
			hasChanges, diffStat, diffText := collectGitDiffSnapshot(ctx, res.WorktreePath)
			outcomes[idx].HasChanges = hasChanges
			outcomes[idx].DiffStat = diffStat
			outcomes[idx].diffText = diffText
			if !hasChanges {
				outcomes[idx].Error = "candidate made no workspace edits"
				return
			}
			passed, code, out := runWorktreeVerifyCommand(ctx, res.WorktreePath, verifyCmd)
			outcomes[idx].VerifyPassed = passed
			outcomes[idx].ExitCode = code
			outcomes[idx].VerifyOutput = out
		}(i, lens)
	}
	wg.Wait()

	// Helper to clean up a losing candidate's worktree safely.
	cleanupCandidate := func(o tournamentCandidateOutcome) {
		if o.SubagentID != "" {
			mgr.PreserveWorktree(o.SubagentID, false)
		}
		if repoCWD != "" && (o.WorktreePath != "" || o.WorktreeBranch != "") {
			subagents.RemoveWorktree(context.Background(), repoCWD, o.WorktreePath, o.WorktreeBranch)
		}
	}
	cleanupAll := func() {
		for i := range outcomes {
			cleanupCandidate(outcomes[i])
		}
	}

	if ctx.Err() != nil {
		cleanupAll()
		return extension.AgentToolResult{}, ctx.Err()
	}

	var passing []int
	for i := range outcomes {
		if outcomes[i].VerifyPassed && outcomes[i].HasChanges {
			passing = append(passing, i)
		} else {
			cleanupCandidate(outcomes[i])
		}
	}

	if len(passing) == 0 {
		summary := map[string]any{
			"won":        false,
			"candidates": outcomes,
		}
		return textResult(
			fmt.Sprintf("tournament_solve: 0 of %d candidates passed verify_command (%s). All candidate worktrees were cleaned up.\n%s",
				n, verifyCmd, marshalTournamentJSON(outcomes)),
			summary,
		), nil
	}

	// Phase 2: RETRACE blind-backward diff reconstruction on each passing candidate (in parallel).
	if cfg.RetraceAuditEnabled() {
		var rwg sync.WaitGroup
		for _, idx := range passing {
			rwg.Add(1)
			go func(i int) {
				defer rwg.Done()
				outcomes[i].RetraceSummary = runRetraceBlindDiffSummary(ctx, mgr, outcomes[i].WorktreePath)
			}(idx)
		}
		rwg.Wait()
		if ctx.Err() != nil {
			cleanupAll()
			return extension.AgentToolResult{}, ctx.Err()
		}
	}

	// Phase 3: Select base winner (sole survivor or RETRACE Tournament Judge when >=2 pass)
	// and optionally run a fail-safe Verified Synthesis pass to combine the best elements.
	winnerIdx := passing[0]
	judgeRationale := "Sole candidate passing verify_command."
	shouldSynthesize := false
	if len(passing) >= 2 {
		judgeRationale = fmt.Sprintf("Tournament Judge did not return a decision; fell back to first passing candidate (Candidate %d).", outcomes[passing[0]].Index)
		var jp strings.Builder
		jp.WriteString("You are the RETRACE Tournament Judge selecting the best verified patch (and optionally recommending a targeted synthesis).\n")
		jp.WriteString("Every candidate below ALREADY passed the verification command. Compare their diffs and blind RETRACE reconstructions against the original task.\n")
		jp.WriteString("Prefer: (1) exact alignment between RETRACE blind reconstruction and the task, (2) cleanest/smallest root-cause fix without over-engineering or unintended side effects, (3) strongest regression test coverage.\n")
		fmt.Fprintf(&jp, "\nOriginal Task:\n%s\n\nVerification Command: %s\n", task, verifyCmd)
		for pos, idx := range passing {
			cnd := outcomes[idx]
			diffSnippet := cnd.diffText
			if len(diffSnippet) > tournamentMaxJudgeDiff {
				diffSnippet = truncateUTF8Prefix(diffSnippet, tournamentMaxJudgeDiff) + "\n... [diff truncated]"
			}
			fmt.Fprintf(&jp, "\n=== Candidate %d (subagent %s) ===\nStrategy: %s\nDiff stat:\n%s\n",
				pos+1, cnd.SubagentID, cnd.Strategy, cnd.DiffStat)
			if cnd.RetraceSummary != "" {
				fmt.Fprintf(&jp, "RETRACE Blind Backward Reconstruction (computed without seeing the task):\n%s\n", cnd.RetraceSummary)
			}
			fmt.Fprintf(&jp, "Diff:\n```diff\n%s\n```\n", diffSnippet)
		}
		fmt.Fprintf(&jp, "\nRespond with a concise comparison. If another passing candidate has a concrete, valuable improvement missing from the base winner (e.g., stronger edge-case tests or a missing guard), briefly list the 1-3 specific items to port and end with:\nWINNER: <number from 1 to %d>\nSYNTHESIZE: yes\nOtherwise end with:\nWINNER: <number from 1 to %d>\nSYNTHESIZE: no\n", len(passing), len(passing))

		jRes, jErr := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
			TypeName:      "auditor",
			Role:         "Tournament Judge",
			Prompt:       jp.String(),
			OneShot:      true,
			SilentParent: true,
		})
		if ctx.Err() != nil {
			cleanupAll()
			return extension.AgentToolResult{}, ctx.Err()
		}
		if jErr == nil && strings.TrimSpace(jRes.Output) != "" {
			chosenPos := parseTournamentWinnerIndex(jRes.Output, len(passing))
			winnerIdx = passing[chosenPos-1]
			judgeRationale = strings.TrimSpace(jRes.Output)
			shouldSynthesize = parseTournamentSynthesizeFlag(jRes.Output)
		} else if jErr != nil {
			judgeRationale = fmt.Sprintf("Tournament Judge failed (%v); fell back to first passing candidate (Candidate %d).", jErr, outcomes[passing[0]].Index)
		}
	}

	winner := outcomes[winnerIdx]
	synthesized := false
	synthesisFallback := false
	synthesisNote := ""

	// Phase 4 (optional fail-safe Verified Synthesis): run in a fresh worktree so the
	// already-verified base winner worktree is never corrupted if synthesis fails.
	if len(passing) >= 2 && shouldSynthesize && ctx.Err() == nil {
		var sp strings.Builder
		sp.WriteString("You are the Tournament Synthesizer producing one clean, verified patch in a fresh git worktree.\n")
		sp.WriteString("Start from the Base Winner's approach and port ONLY the concrete improvements identified by the Tournament Judge from the other passing candidates (e.g. stronger edge-case tests or a missing guard). Do NOT over-engineer.\n")
		fmt.Fprintf(&sp, "\nOriginal Task:\n%s\n\nVerification Command (must pass): %s\n\nJudge Synthesis Instructions:\n%s\n",
			task, verifyCmd, judgeRationale)
		baseDiff := winner.diffText
		if len(baseDiff) > tournamentMaxJudgeDiff {
			baseDiff = truncateUTF8Prefix(baseDiff, tournamentMaxJudgeDiff) + "\n... [diff truncated]"
		}
		fmt.Fprintf(&sp, "\n=== Base Winner (Candidate %d) ===\nDiff stat:\n%s\nDiff:\n```diff\n%s\n```\n",
			winner.Index, winner.DiffStat, baseDiff)
		for _, idx := range passing {
			if idx == winnerIdx {
				continue
			}
			other := outcomes[idx]
			otherDiff := other.diffText
			if len(otherDiff) > tournamentMaxJudgeDiff {
				otherDiff = truncateUTF8Prefix(otherDiff, tournamentMaxJudgeDiff) + "\n... [diff truncated]"
			}
			fmt.Fprintf(&sp, "\n=== Other Passing Candidate %d ===\nDiff stat:\n%s\nDiff:\n```diff\n%s\n```\n",
				other.Index, other.DiffStat, otherDiff)
		}
		sp.WriteString("\nApply the synthesized solution in this worktree, run the verification command to confirm it passes, and leave your clean changes in this worktree.")

		synthRes, synthErr := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
			TypeName:     "implementer",
			Role:         "Tournament Synthesizer",
			Prompt:       sp.String(),
			Model:        strings.TrimSpace(args.Model),
			Workspace:    "worktree",
			Fork:         false,
			ParentID:     parentID,
			KeepWorktree: true,
			OneShot:      true,
			SilentParent: true,
		})
		synthOutcome := tournamentCandidateOutcome{
			Index:          0,
			SubagentID:     synthRes.ID,
			Strategy:       "Verified Synthesis (base winner + best elements from passing candidates)",
			WorktreePath:   synthRes.WorktreePath,
			WorktreeBranch: synthRes.WorktreeBranch,
		}
		if ctx.Err() != nil {
			cleanupCandidate(synthOutcome)
			cleanupAll()
			return extension.AgentToolResult{}, ctx.Err()
		}
		if synthErr == nil && strings.TrimSpace(synthRes.WorktreePath) != "" {
			hasChanges, diffStat, diffText := collectGitDiffSnapshot(ctx, synthRes.WorktreePath)
			synthOutcome.HasChanges = hasChanges
			synthOutcome.DiffStat = diffStat
			synthOutcome.diffText = diffText
			if hasChanges {
				passed, code, out := runWorktreeVerifyCommand(ctx, synthRes.WorktreePath, verifyCmd)
				synthOutcome.VerifyPassed = passed
				synthOutcome.ExitCode = code
				synthOutcome.VerifyOutput = out
			}
		}
		if synthOutcome.HasChanges && synthOutcome.VerifyPassed {
			if cfg.RetraceAuditEnabled() {
				synthOutcome.RetraceSummary = runRetraceBlindDiffSummary(ctx, mgr, synthOutcome.WorktreePath)
				if ctx.Err() != nil {
					cleanupCandidate(synthOutcome)
					cleanupAll()
					return extension.AgentToolResult{}, ctx.Err()
				}
			}
			// Synthesis passed verification! Clean up ALL original candidates (including base winner)
			// and promote the synthesized worktree as the final winner.
			cleanupAll()
			winner = synthOutcome
			synthesized = true
			synthesisNote = "Verified Synthesis succeeded and passed verify_command; promoted over base winner."
		} else {
			// Fail-safe fallback: discard failed synthesis worktree and keep verified base winner!
			cleanupCandidate(synthOutcome)
			synthesisFallback = true
			if synthErr != nil {
				synthesisNote = fmt.Sprintf("Synthesis failed (%v); automatically fell back to verified base winner (Candidate %d).", synthErr, winner.Index)
			} else {
				synthesisNote = fmt.Sprintf("Synthesis did not pass verify_command (exit %d); automatically fell back to verified base winner (Candidate %d).", synthOutcome.ExitCode, winner.Index)
			}
		}
	}

	// Clean up losing passing candidates if we did not already clean all on synthesis win.
	if !synthesized {
		for _, idx := range passing {
			if idx != winnerIdx {
				cleanupCandidate(outcomes[idx])
			}
		}
	}
	if winner.SubagentID != "" {
		mgr.PreserveWorktree(winner.SubagentID, true)
	}

	details := map[string]any{
		"won":               true,
		"synthesized":       synthesized,
		"synthesisFallback": synthesisFallback,
		"synthesisNote":     synthesisNote,
		"winnerIndex":       winner.Index,
		"winnerSubagent":    winner.SubagentID,
		"worktreePath":      winner.WorktreePath,
		"worktreeBranch":    winner.WorktreeBranch,
		"passingCount":      len(passing),
		"totalCount":        n,
		"judgeRationale":    judgeRationale,
		"candidates":        outcomes,
	}
	winnerLabel := fmt.Sprintf("Candidate %d", winner.Index)
	if synthesized {
		winnerLabel = "Verified Synthesis"
	}
	msg := fmt.Sprintf(
		"tournament_solve WINNER: %s (subagent_id=%s, branch=%s, worktree=%s) — %d/%d candidates passed verify_command.\n"+
			"Losing worktrees have been cleaned up; the winner's worktree is preserved for integration (e.g. team_merge_worktree).\n\n"+
			"Diff stat:\n%s\n\nJudge rationale:\n%s",
		winnerLabel, winner.SubagentID, winner.WorktreeBranch, winner.WorktreePath,
		len(passing), n, winner.DiffStat, judgeRationale,
	)
	if synthesisNote != "" {
		msg += "\n\nSynthesis status: " + synthesisNote
	}
	if winner.RetraceSummary != "" {
		msg += "\n\nRETRACE Blind Backward Reconstruction:\n" + winner.RetraceSummary
	}
	return textResult(msg, details), nil
}

func marshalTournamentJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(b)
}
