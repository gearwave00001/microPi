package workflows

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

func TestTournamentCandidateClampingAndWinnerParsing(t *testing.T) {
	if got := clampTournamentCandidates(0, 3); got != 3 {
		t.Fatalf("clamp(0, 3) = %d, want 3", got)
	}
	if got := clampTournamentCandidates(1, 3); got != 2 {
		t.Fatalf("clamp(1, 3) = %d, want 2", got)
	}
	if got := clampTournamentCandidates(9, 4); got != 4 {
		t.Fatalf("clamp(9, 4) = %d, want 4", got)
	}
	if got := clampTournamentCandidates(9, 99); got != MaxTournamentCandidates {
		t.Fatalf("clamp(9, 99) = %d, want %d", got, MaxTournamentCandidates)
	}
	if got := parseTournamentWinnerIndex("Candidate 2 is cleaner.\nWINNER: 2", 3); got != 2 {
		t.Fatalf("parseTournamentWinnerIndex = %d, want 2", got)
	}
	if got := parseTournamentWinnerIndex("Earlier thought WINNER: 3, final choice:\nWINNER: 1", 3); got != 1 {
		t.Fatalf("parseTournamentWinnerIndex last-match = %d, want 1", got)
	}
	if got := parseTournamentWinnerIndex("WINNER=3", 3); got != 3 {
		t.Fatalf("parseTournamentWinnerIndex = %d, want 3", got)
	}
	if got := parseTournamentWinnerIndex("no winner line", 3); got != 1 {
		t.Fatalf("parseTournamentWinnerIndex fallback = %d, want 1", got)
	}
	if !parseTournamentSynthesizeFlag("WINNER: 1\nSYNTHESIZE: yes") {
		t.Fatal("expected SYNTHESIZE: yes -> true")
	}
	if parseTournamentSynthesizeFlag("SYNTHESIZE: yes\nActually no:\nSYNTHESIZE: no") {
		t.Fatal("expected last SYNTHESIZE: no -> false")
	}
}

func TestTournamentOptInGatingAndOrchestratorExposure(t *testing.T) {
	// Default: tournament disabled, RETRACE enabled.
	defCfg := DefaultConfig()
	if defCfg.Tournament.Enabled {
		t.Fatal("Tournament.Enabled must default to false (explicit opt-in)")
	}
	if !defCfg.RetraceAuditEnabled() {
		t.Fatal("RetraceAuditEnabled must default to true")
	}
	if defCfg.Tournament.EffectiveCandidates() != DefaultTournamentCandidates {
		t.Fatalf("EffectiveCandidates = %d, want %d", defCfg.Tournament.EffectiveCandidates(), DefaultTournamentCandidates)
	}

	// Disabled session: orchestrator does NOT receive tournament_solve, prompt has no note, direct call fails closed.
	sessOff, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrlOff := forSession(sessOff, extensiontest.NewFake())
	defer releaseSession(sessOff)
	ctrlOff.mu.Lock()
	ctrlOff.activeMode = "teamwork"
	ctrlOff.teamwork = &teamworkState{snap: coding.TeamworkSnapshot{Active: true}}
	ctrlOff.mu.Unlock()

	mgrOff := subagents.ForSession(sessOff)
	orchToolsOff := ctrlOff.teamworkExtraChildTools(mgrOff, "sub1", "Orchestrator", "orchestrator")
	for _, td := range orchToolsOff {
		if td.Name == "tournament_solve" {
			t.Fatal("tournament_solve must NOT be exposed to orchestrator when workflows.tournament.enabled is false")
		}
	}
	if note := appendTournamentOrchestratorNote("base", ctrlOff.config()); note != "base" {
		t.Fatalf("expected no tournament prompt note when disabled, got %q", note)
	}
	if _, err := ctrlOff.executeTournamentSolve(context.Background(), mgrOff, "sub1", json.RawMessage(`{"task":"fix","verify_command":"true"}`)); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected fail-closed disabled error, got %v", err)
	}

	// Enabled session: orchestrator receives tournament_solve and prompt includes escalation guidance.
	sessOn, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), map[string]any{
		"workflows": map[string]any{
			"tournament": map[string]any{"enabled": true, "candidates": 4},
		},
	})
	ctrlOn := forSession(sessOn, extensiontest.NewFake())
	defer releaseSession(sessOn)
	ctrlOn.mu.Lock()
	ctrlOn.activeMode = "teamwork"
	ctrlOn.teamwork = &teamworkState{snap: coding.TeamworkSnapshot{Active: true}}
	ctrlOn.mu.Unlock()

	mgrOn := subagents.ForSession(sessOn)
	orchToolsOn := ctrlOn.teamworkExtraChildTools(mgrOn, "sub1", "Orchestrator", "orchestrator")
	found := false
	for _, td := range orchToolsOn {
		if td.Name == "tournament_solve" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected tournament_solve exposed to orchestrator when workflows.tournament.enabled is true")
	}
	if note := appendTournamentOrchestratorNote("base", ctrlOn.config()); !strings.Contains(note, "tournament_solve") || !strings.Contains(note, "4 candidates") {
		t.Fatalf("expected tournament escalation guidance in orchestrator prompt, got %q", note)
	}
}

func initTempGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "answer.txt"), []byte("WRONG\n"), 0o644); err != nil {
		t.Fatalf("write answer.txt: %v", err)
	}
	run("add", "answer.txt")
	run("commit", "-m", "initial")
}

func TestTournamentSolveEndToEndWithRealWorktreesExecutionFilterAndRetraceJudge(t *testing.T) {
	const secretTaskToken = "SECRET_ORIGINAL_TASK_TOKEN_9942"

	var (
		mu              sync.Mutex
		retraceSawToken bool
		retraceCalls    int
		judgeCalls      int
	)

	handler := func(tr ai.TranscriptContext, callNum int) []ai.AssistantContentBlock {
		rawMsgs, _ := json.Marshal(tr.Messages())
		text := string(rawMsgs)

		// 1. RETRACE Blind Diff Reader: must NEVER see the original task!
		if strings.Contains(text, "BLIND BACKWARD DIFF RECONSTRUCTION") {
			mu.Lock()
			retraceCalls++
			if strings.Contains(text, secretTaskToken) {
				retraceSawToken = true
			}
			mu.Unlock()
			if strings.Contains(text, "bloat.txt") {
				return []ai.AssistantContentBlock{ai.TextContent{Text: "- Reconstructed: changes answer.txt to FIXED and adds extra bloat.txt."}}
			}
			return []ai.AssistantContentBlock{ai.TextContent{Text: "- Reconstructed: minimally changes answer.txt from WRONG to FIXED."}}
		}

		// 2. Tournament Judge: compares passing candidates (Candidate 2 vs Candidate 3) and picks Candidate 1 of passing (= minimal fix).
		if strings.Contains(text, "RETRACE Tournament Judge") {
			mu.Lock()
			judgeCalls++
			mu.Unlock()
			return []ai.AssistantContentBlock{ai.TextContent{Text: "Passing candidate 1 is minimal and clean without bloat.txt.\nWINNER: 1"}}
		}

		// 3. Implementer candidates: read answer.txt first (read-before-edit guard), then write fix, then finish.
		switch {
		case strings.Contains(text, "Tournament Candidate 1 of 3") && !strings.Contains(text, "c1-r"):
			return []ai.AssistantContentBlock{
				ai.ToolCall{ID: "c1-r", Name: "read", Arguments: map[string]any{"path": "answer.txt"}},
			}
		case strings.Contains(text, "Tournament Candidate 1 of 3") && !strings.Contains(text, "c1-w"):
			return []ai.AssistantContentBlock{
				ai.ToolCall{ID: "c1-w", Name: "write", Arguments: map[string]any{"path": "answer.txt", "content": "STILL_BROKEN\n"}},
			}
		case strings.Contains(text, "Tournament Candidate 2 of 3") && !strings.Contains(text, "c2-r"):
			return []ai.AssistantContentBlock{
				ai.ToolCall{ID: "c2-r", Name: "read", Arguments: map[string]any{"path": "answer.txt"}},
			}
		case strings.Contains(text, "Tournament Candidate 2 of 3") && !strings.Contains(text, "c2-w"):
			return []ai.AssistantContentBlock{
				ai.ToolCall{ID: "c2-w", Name: "write", Arguments: map[string]any{"path": "answer.txt", "content": "FIXED\n"}},
			}
		case strings.Contains(text, "Tournament Candidate 3 of 3") && !strings.Contains(text, "c3-r"):
			return []ai.AssistantContentBlock{
				ai.ToolCall{ID: "c3-r", Name: "read", Arguments: map[string]any{"path": "answer.txt"}},
			}
		case strings.Contains(text, "Tournament Candidate 3 of 3") && !strings.Contains(text, "c3-w1"):
			return []ai.AssistantContentBlock{
				ai.ToolCall{ID: "c3-w1", Name: "write", Arguments: map[string]any{"path": "answer.txt", "content": "FIXED\n"}},
				ai.ToolCall{ID: "c3-w2", Name: "write", Arguments: map[string]any{"path": "bloat.txt", "content": "extra\n"}},
			}
		}
		return []ai.AssistantContentBlock{ai.TextContent{Text: "done"}}
	}

	sess, svcs := newWorkflowTestSession(t, handler, newFakeAskUI(), map[string]any{
		"workflows": map[string]any{
			"retraceAudit": true,
			"tournament": map[string]any{
				"enabled":    true,
				"candidates": 3,
			},
		},
	})
	defer svcs.Close()
	initTempGitRepo(t, sess.CWD())

	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)
	mgr := subagents.ForSession(sess)

	args, _ := json.Marshal(map[string]any{
		"task":           "Fix answer.txt so it says FIXED (" + secretTaskToken + ")",
		"verify_command": "grep -qx FIXED answer.txt",
		"candidates":     3,
		"fork":           false,
	})
	res, err := ctrl.executeTournamentSolve(context.Background(), mgr, "root", args)
	if err != nil {
		t.Fatalf("executeTournamentSolve failed: %v", err)
	}
	details, ok := res.Details.(map[string]any)
	if !ok {
		t.Fatalf("expected map details, got %T", res.Details)
	}
	if won, _ := details["won"].(bool); !won {
		t.Fatalf("expected tournament to win, got details=%+v", details)
	}
	if winnerIdx, _ := details["winnerIndex"].(int); winnerIdx != 2 {
		t.Fatalf("winnerIndex = %d, want 2 (minimal passing fix)", winnerIdx)
	}
	if passingCount, _ := details["passingCount"].(int); passingCount != 2 {
		t.Fatalf("passingCount = %d, want 2", passingCount)
	}

	// Verify RETRACE ran blind (never saw the secret task token) and Tournament Judge ran once.
	mu.Lock()
	sawTok := retraceSawToken
	rCalls := retraceCalls
	jCalls := judgeCalls
	mu.Unlock()
	if sawTok {
		t.Fatal("RETRACE blind diff reader must NEVER receive the original task/objective!")
	}
	if rCalls != 2 {
		t.Fatalf("expected RETRACE called for 2 passing candidates, got %d", rCalls)
	}
	if jCalls != 1 {
		t.Fatalf("expected Tournament Judge called once, got %d", jCalls)
	}

	// Verify winner worktree still exists with FIXED, and all losing worktrees were cleaned up!
	winnerWT, _ := details["worktreePath"].(string)
	if winnerWT == "" {
		t.Fatal("expected non-empty winner worktreePath")
	}
	content, err := os.ReadFile(filepath.Join(winnerWT, "answer.txt"))
	if err != nil || strings.TrimSpace(string(content)) != "FIXED" {
		t.Fatalf("winner worktree answer.txt = %q (err=%v), want FIXED", string(content), err)
	}
	cands, _ := details["candidates"].([]tournamentCandidateOutcome)
	for _, c := range cands {
		if c.Index == 2 {
			continue
		}
		if c.WorktreePath != "" {
			if _, statErr := os.Stat(c.WorktreePath); !os.IsNotExist(statErr) {
				t.Fatalf("losing candidate %d worktree %q was not cleaned up", c.Index, c.WorktreePath)
			}
		}
	}
	// Clean up winner worktree at end of test.
	subagents.RemoveWorktree(context.Background(), sess.CWD(), winnerWT, details["worktreeBranch"].(string))
}

func TestTournamentSolveVerifiedSynthesisPassAndFailSafeFallback(t *testing.T) {
	runCase := func(t *testing.T, synthBreaksCode bool) {
		t.Helper()
		handler := func(tr ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
			rawMsgs, _ := json.Marshal(tr.Messages())
			text := string(rawMsgs)

			if strings.Contains(text, "BLIND BACKWARD DIFF RECONSTRUCTION") {
				return []ai.AssistantContentBlock{ai.TextContent{Text: "- Reconstructed: fixes answer.txt to FIXED."}}
			}
			if strings.Contains(text, "RETRACE Tournament Judge") {
				return []ai.AssistantContentBlock{ai.TextContent{Text: "Base winner is Candidate 1; port edge_test.txt from Candidate 2.\nWINNER: 1\nSYNTHESIZE: yes"}}
			}
			if strings.Contains(text, "Tournament Synthesizer") {
				if !strings.Contains(text, "syn-r") {
					return []ai.AssistantContentBlock{ai.ToolCall{ID: "syn-r", Name: "read", Arguments: map[string]any{"path": "answer.txt"}}}
				}
				if !strings.Contains(text, "syn-w1") {
					val := "FIXED\n"
					if synthBreaksCode {
						val = "BROKEN_BY_SYNTH\n"
					}
					return []ai.AssistantContentBlock{
						ai.ToolCall{ID: "syn-w1", Name: "write", Arguments: map[string]any{"path": "answer.txt", "content": val}},
						ai.ToolCall{ID: "syn-w2", Name: "write", Arguments: map[string]any{"path": "edge_test.txt", "content": "edge-case-ok\n"}},
					}
				}
				return []ai.AssistantContentBlock{ai.TextContent{Text: "synthesized"}}
			}
			switch {
			case strings.Contains(text, "Tournament Candidate 1 of 2") && !strings.Contains(text, "s1-r"):
				return []ai.AssistantContentBlock{ai.ToolCall{ID: "s1-r", Name: "read", Arguments: map[string]any{"path": "answer.txt"}}}
			case strings.Contains(text, "Tournament Candidate 1 of 2") && !strings.Contains(text, "s1-w"):
				return []ai.AssistantContentBlock{ai.ToolCall{ID: "s1-w", Name: "write", Arguments: map[string]any{"path": "answer.txt", "content": "FIXED\n"}}}
			case strings.Contains(text, "Tournament Candidate 2 of 2") && !strings.Contains(text, "s2-r"):
				return []ai.AssistantContentBlock{ai.ToolCall{ID: "s2-r", Name: "read", Arguments: map[string]any{"path": "answer.txt"}}}
			case strings.Contains(text, "Tournament Candidate 2 of 2") && !strings.Contains(text, "s2-w1"):
				return []ai.AssistantContentBlock{
					ai.ToolCall{ID: "s2-w1", Name: "write", Arguments: map[string]any{"path": "answer.txt", "content": "FIXED\n"}},
					ai.ToolCall{ID: "s2-w2", Name: "write", Arguments: map[string]any{"path": "edge_test.txt", "content": "edge-case-ok\n"}},
				}
			}
			return []ai.AssistantContentBlock{ai.TextContent{Text: "done"}}
		}

		sess, svcs := newWorkflowTestSession(t, handler, newFakeAskUI(), map[string]any{
			"workflows": map[string]any{
				"retraceAudit": true,
				"tournament":   map[string]any{"enabled": true, "candidates": 2},
			},
		})
		defer svcs.Close()
		initTempGitRepo(t, sess.CWD())

		ctrl := forSession(sess, extensiontest.NewFake())
		defer releaseSession(sess)
		mgr := subagents.ForSession(sess)

		args, _ := json.Marshal(map[string]any{
			"task":           "Fix answer.txt to FIXED with edge case coverage",
			"verify_command": "grep -qx FIXED answer.txt",
			"candidates":     2,
			"fork":           false,
		})
		res, err := ctrl.executeTournamentSolve(context.Background(), mgr, "root", args)
		if err != nil {
			t.Fatalf("executeTournamentSolve: %v", err)
		}
		details := res.Details.(map[string]any)
		winnerWT := details["worktreePath"].(string)
		defer subagents.RemoveWorktree(context.Background(), sess.CWD(), winnerWT, details["worktreeBranch"].(string))

		if !synthBreaksCode {
			if !details["synthesized"].(bool) || details["synthesisFallback"].(bool) {
				t.Fatalf("expected synthesized=true, fallback=false; got %+v", details)
			}
			// Winner worktree must have BOTH FIXED and edge_test.txt!
			if b, err := os.ReadFile(filepath.Join(winnerWT, "answer.txt")); err != nil || strings.TrimSpace(string(b)) != "FIXED" {
				t.Fatalf("synthesized answer.txt = %q (err=%v), want FIXED", string(b), err)
			}
			if b, err := os.ReadFile(filepath.Join(winnerWT, "edge_test.txt")); err != nil || strings.TrimSpace(string(b)) != "edge-case-ok" {
				t.Fatalf("synthesized edge_test.txt = %q (err=%v), want edge-case-ok", string(b), err)
			}
			// All original candidate worktrees (including base winner) must be cleaned up.
			for _, c := range details["candidates"].([]tournamentCandidateOutcome) {
				if c.WorktreePath != "" {
					if _, statErr := os.Stat(c.WorktreePath); !os.IsNotExist(statErr) {
						t.Fatalf("original candidate %d worktree %q not cleaned up after synthesis win", c.Index, c.WorktreePath)
					}
				}
			}
		} else {
			if details["synthesized"].(bool) || !details["synthesisFallback"].(bool) {
				t.Fatalf("expected synthesized=false, fallback=true; got %+v", details)
			}
			// Base winner worktree must survive intact with FIXED!
			if b, err := os.ReadFile(filepath.Join(winnerWT, "answer.txt")); err != nil || strings.TrimSpace(string(b)) != "FIXED" {
				t.Fatalf("fallback base winner answer.txt = %q (err=%v), want FIXED", string(b), err)
			}
		}
	}

	t.Run("SynthesisPassesAndPromotes", func(t *testing.T) { runCase(t, false) })
	t.Run("SynthesisFailsAndFallsBackToBaseWinner", func(t *testing.T) { runCase(t, true) })
}
