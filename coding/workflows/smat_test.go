package workflows

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

func TestSMATCuratedBoardPostSearchEditDeleteAndClaimRelease(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	ctrl.startSwarm("Build an SMT solver")
	defer ctrl.stopSwarm("done")

	// Post claim, finding, and duplicate warning.
	n1, err := ctrl.postBoardNote("claim", "Parser module", "Owning parser.go and lexer.go", "sub1")
	if err != nil || n1.Kind != "claim" {
		t.Fatalf("post claim: %+v err=%v", n1, err)
	}
	n2, err := ctrl.postBoardNote("finding", "Failing test", "TestParseClause fails on nested NOT", "sub1")
	if err != nil {
		t.Fatalf("post finding: %v", err)
	}
	n3, err := ctrl.postBoardNote("warning", "Duplicate failure", "TestParseClause fails on nested NOT (dup)", "sub2")
	if err != nil {
		t.Fatalf("post warning: %v", err)
	}

	// Search by multi-term keyword + kind filter.
	hits := ctrl.searchBoardNotes("nested not", "finding", 10)
	if len(hits) != 1 || hits[0].ID != n2.ID {
		t.Fatalf("searchBoardNotes = %+v, want only %s", hits, n2.ID)
	}

	// Any peer (sub2) can edit sub1's note in-place to keep shared context current.
	edited, err := ctrl.editBoardNote(n2.ID, "", "", "Root cause found: missing precedence check in parseUnary", "sub2")
	if err != nil || !strings.Contains(edited.Body, "parseUnary") {
		t.Fatalf("editBoardNote = %+v err=%v", edited, err)
	}

	// Delete duplicate note n3.
	if _, err := ctrl.deleteBoardNote(n3.ID); err != nil {
		t.Fatalf("deleteBoardNote: %v", err)
	}
	if afterDel := ctrl.searchBoardNotes("dup", "", 10); len(afterDel) != 0 {
		t.Fatalf("expected deleted note gone from search, got %+v", afterDel)
	}

	// Releasing sub1's claims removes n1 (claim) but preserves n2 (finding).
	released := ctrl.releaseBoardClaimsByAuthor("sub1")
	if released != 1 {
		t.Fatalf("releaseBoardClaimsByAuthor = %d, want 1", released)
	}
	remaining := ctrl.readBoardNotes("", "", 20)
	if len(remaining) != 1 || remaining[0].ID != n2.ID {
		t.Fatalf("expected only finding %s remaining after claim release, got %+v", n2.ID, remaining)
	}
}

func TestSMATEqualAuthorityRecruitWakeRetireAndPeerCap(t *testing.T) {
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "peer ready"}}
	}, newFakeAskUI(), nil)
	defer svcs.Close()
	initTempGitRepo(t, sess.CWD())

	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)
	mgr := subagents.ForSession(sess)

	ctrl.startSwarm("Parallel compiler pass")
	defer ctrl.stopSwarm("done")

	// Lower maxPeers to 1 to verify cap enforcement + recovery after retire.
	ctrl.mu.Lock()
	ctrl.swarm.maxPeers = 1
	ctrl.mu.Unlock()

	// Verify recruited peers receive all equal-authority SMAT tools.
	peerTools := ctrl.teamworkExtraChildTools(mgr, "sub1", "Optimizer", "implementer")
	wantTools := map[string]bool{
		"team_recruit": false,
		"team_wake":    false,
		"team_retire":  false,
		"team_peers":   false,
		"board_post":   false,
		"board_search": false,
		"board_edit":   false,
		"board_delete": false,
	}
	for _, td := range peerTools {
		if _, ok := wantTools[td.Name]; ok {
			wantTools[td.Name] = true
		}
	}
	for name, seen := range wantTools {
		if !seen {
			t.Fatalf("SMAT child peer missing equal-authority tool %q", name)
		}
	}

	// Recruit peer 1 via team_recruit.
	recruitTool := ctrl.makeTeamRecruitTool(mgr, "root")
	recRes, err := recruitTool.Execute(context.Background(), "call-1", json.RawMessage(`{
		"role": "Lexer Engineer",
		"handoff": "Own lexer tokenization",
		"workspace": "inherit"
	}`), nil)
	if err != nil {
		t.Fatalf("team_recruit failed: %v", err)
	}
	peerInfo, ok := recRes.Details.(smatPeerInfo)
	if !ok || peerInfo.ID == "" {
		t.Fatalf("expected smatPeerInfo details, got %#v", recRes.Details)
	}

	// 2nd recruit while cap=1 must be rejected.
	if _, err := recruitTool.Execute(context.Background(), "call-2", json.RawMessage(`{
		"role": "Extra Peer",
		"handoff": "Should hit cap",
		"workspace": "inherit"
	}`), nil); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("expected peer cap error, got %v", err)
	}

	// Peer 1 posts a claim, gets woken via team_wake, then retires via team_retire.
	if _, err := ctrl.postBoardNote("claim", "lexer.go", "Editing lexer.go", peerInfo.ID); err != nil {
		t.Fatalf("post claim: %v", err)
	}
	wakeTool := ctrl.makeTeamWakeTool(mgr, "root")
	if _, err := wakeTool.Execute(context.Background(), "call-3", json.RawMessage(`{
		"peer_id": "`+peerInfo.ID+`",
		"message": "Parser contract is ready"
	}`), nil); err != nil {
		t.Fatalf("team_wake failed: %v", err)
	}

	retireTool := ctrl.makeTeamRetireTool(mgr, peerInfo.ID, peerInfo.Role)
	if _, err := retireTool.Execute(context.Background(), "call-4", json.RawMessage(`{
		"summary": "Lexer complete and verified"
	}`), nil); err != nil {
		t.Fatalf("team_retire failed: %v", err)
	}

	// Claim must be released, handoff posted, and peer moved to retiredPeers (freeing cap!).
	if claims := ctrl.readBoardNotes("claim", "", 10); len(claims) != 0 {
		t.Fatalf("expected all claims released on retire, got %+v", claims)
	}
	if handoffs := ctrl.readBoardNotes("handoff", "", 10); len(handoffs) != 1 {
		t.Fatalf("expected 1 handoff note on retire, got %+v", handoffs)
	}

	// Recruiting a replacement peer now succeeds because the cap slot was freed.
	if _, err := recruitTool.Execute(context.Background(), "call-5", json.RawMessage(`{
		"role": "Verifier",
		"handoff": "Verify lexer output",
		"workspace": "inherit"
	}`), nil); err != nil {
		t.Fatalf("expected recruit after retire to succeed, got %v", err)
	}

	// Retired peer cannot recruit, wake, or retire again; waking a retired target is also rejected.
	retiredRecruit := ctrl.makeTeamRecruitTool(mgr, peerInfo.ID)
	if _, err := retiredRecruit.Execute(context.Background(), "call-6", json.RawMessage(`{"role":"X","handoff":"Y"}`), nil); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("expected retired peer recruit rejected, got %v", err)
	}
	if _, err := wakeTool.Execute(context.Background(), "call-6b", json.RawMessage(`{"peer_id":"`+peerInfo.ID+`","message":"ping"}`), nil); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("expected waking retired target peer rejected, got %v", err)
	}
	if _, err := retireTool.Execute(context.Background(), "call-7", json.RawMessage(`{"summary":"again"}`), nil); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("expected duplicate retire rejected, got %v", err)
	}

	// Pause clears activePeers and releases their claims while preserving persisted retiredPeers.
	if err := ctrl.pauseSwarm("pause test"); err != nil {
		t.Fatalf("pauseSwarm: %v", err)
	}
	ctrl.mu.Lock()
	activeAfterPause := len(ctrl.swarm.activePeers)
	persistedRetired := len(ctrl.swarm.board.RetiredPeers)
	ctrl.mu.Unlock()
	if activeAfterPause != 0 {
		t.Fatalf("expected activePeers cleared on pauseSwarm, got %d", activeAfterPause)
	}
	if persistedRetired != 1 {
		t.Fatalf("expected 1 persisted RetiredPeer on SwarmBoard, got %d", persistedRetired)
	}
}

func TestSMATPureSMATReapDeadPeerCollectAndNoResumeAfterSynthesis(t *testing.T) {
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "peer done"}}
	}, newFakeAskUI(), map[string]any{
		"workflows": map[string]any{
			"swarm": map[string]any{"runAuditorAgent": false},
		},
	})
	defer svcs.Close()
	initTempGitRepo(t, sess.CWD())

	pi := extensiontest.NewFake()
	ctrl := forSession(sess, pi)
	defer releaseSession(sess)
	mgr := subagents.ForSession(sess)

	ctrl.startSwarm("Pure SMAT refactor")
	defer ctrl.stopSwarm("cleanup")

	// Peer 1 recruits and retires cleanly.
	recruitTool := ctrl.makeTeamRecruitTool(mgr, "root")
	rec1, err := recruitTool.Execute(context.Background(), "c1", json.RawMessage(`{
		"role": "Core Dev",
		"handoff": "Implement core",
		"workspace": "inherit"
	}`), nil)
	if err != nil {
		t.Fatalf("recruit peer 1: %v", err)
	}
	p1 := rec1.Details.(smatPeerInfo)
	if _, err := ctrl.makeTeamRetireTool(mgr, p1.ID, p1.Role).Execute(context.Background(), "c2", json.RawMessage(`{"summary":"core done"}`), nil); err != nil {
		t.Fatalf("retire peer 1: %v", err)
	}

	// Peer 2 recruits, posts a claim, and is killed without calling team_retire (simulates crash/TTL expiry).
	rec2, err := recruitTool.Execute(context.Background(), "c3", json.RawMessage(`{
		"role": "Flaky Peer",
		"handoff": "Run extra checks",
		"workspace": "inherit"
	}`), nil)
	if err != nil {
		t.Fatalf("recruit peer 2: %v", err)
	}
	p2 := rec2.Details.(smatPeerInfo)
	if _, err := ctrl.postBoardNote("claim", "flaky.go", "Editing flaky.go", p2.ID); err != nil {
		t.Fatalf("post claim: %v", err)
	}
	if err := mgr.KillSilent(p2.ID); err != nil {
		t.Fatalf("KillSilent peer 2: %v", err)
	}

	// team_peers must reap dead peer 2 and release its open claim even with 0 swarm_dispatch units.
	peersRes, err := ctrl.makeTeamPeersTool().Execute(context.Background(), "c4", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("team_peers: %v", err)
	}
	peersMap := peersRes.Details.(map[string]any)
	if active := peersMap["activePeers"].([]smatPeerInfo); len(active) != 0 {
		t.Fatalf("expected 0 activePeers after reaping dead peer 2, got %+v", active)
	}
	if claims := ctrl.readBoardNotes("claim", "", 10); len(claims) != 0 {
		t.Fatalf("expected dead peer 2's claim released, got %+v", claims)
	}

	// Pure-SMAT swarm_collect(synthesis) must succeed, include retiredPeers, and keep retiredPeers in memory.
	ctx := sessionTestCtx(sess)
	collectRes, err := swarmCollectTool(pi).Execute(ctx, "c5", json.RawMessage(`{"synthesis":"# Final Pure-SMAT Synthesis\nAll done."}`), nil)
	if err != nil {
		t.Fatalf("swarm_collect failed: %v", err)
	}
	payload := collectRes.Details.(map[string]any)
	if rp, ok := payload["retiredPeers"].([]smatRetiredPeer); !ok || len(rp) != 1 || rp[0].ID != p1.ID {
		t.Fatalf("expected retiredPeers=[%s] in swarm_collect payload, got %#v", p1.ID, payload["retiredPeers"])
	}

	// Resuming an already completed & synthesized pure-SMAT swarm must be rejected.
	if err := ctrl.resumeSwarm(); err == nil || !strings.Contains(err.Error(), "already completed") {
		t.Fatalf("expected resumeSwarm rejected for completed pure-SMAT swarm, got %v", err)
	}
}

func TestSMATTransitiveForkedDescendantProtection(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	ctrl.startSwarm("Transitive fork test")
	defer ctrl.stopSwarm("done")

	ctrl.mu.Lock()
	ctrl.swarm.retiredPeers["sub2"] = smatRetiredPeer{
		ID:          "sub2",
		Role:        "Mid",
		RecruitedBy: "sub1",
		Forked:      true,
		RetiredAt:   time.Now().UTC(),
	}
	ctrl.swarm.activePeers["sub3"] = smatPeerInfo{
		ID:          "sub3",
		Role:        "Leaf",
		RecruitedBy: "sub2",
		Forked:      true,
		JoinedAt:    time.Now().UTC(),
	}
	ctrl.mu.Unlock()

	if !ctrl.hasLiveForkedPeer("sub1") {
		t.Fatalf("expected hasLiveForkedPeer(sub1)=true for transitive forked grandchild sub3 via retired sub2")
	}

	// Retire sub3 and verify sub1 is no longer protected, unless an inflight fork from sub1 exists.
	ctrl.mu.Lock()
	delete(ctrl.swarm.activePeers, "sub3")
	ctrl.mu.Unlock()
	if ctrl.hasLiveForkedPeer("sub1") {
		t.Fatalf("expected hasLiveForkedPeer(sub1)=false once sub3 is gone")
	}

	ctrl.mu.Lock()
	ctrl.swarm.inflightForkRecruiters = map[string]int{"sub1": 1}
	ctrl.mu.Unlock()
	if !ctrl.hasLiveForkedPeer("sub1") {
		t.Fatalf("expected hasLiveForkedPeer(sub1)=true while forked recruit from sub1 is inflight")
	}
}

func TestSMATBoardInvariantsAndRetiredPeerRejection(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	ctrl.startSwarm("Board invariants")
	defer ctrl.stopSwarm("done")

	// sub1 posts a finding; sub2 cannot convert sub1's finding into a claim (would misattribute claim to sub1).
	n1, err := ctrl.postBoardNote("finding", "API", "Initial finding", "sub1")
	if err != nil {
		t.Fatalf("post finding: %v", err)
	}
	if _, err := ctrl.editBoardNote(n1.ID, "claim", "", "Hijacked claim", "sub2"); err == nil || !strings.Contains(err.Error(), "cannot convert") {
		t.Fatalf("expected converting another author's non-claim into claim rejected, got %v", err)
	}
	// Editing body while keeping kind="finding" is still allowed and preserves Author.
	edited, err := ctrl.editBoardNote(n1.ID, "", "", "Refined finding", "sub2")
	if err != nil || edited.Author != "sub1" || edited.Body != "Refined finding" {
		t.Fatalf("editBoardNote = %+v err=%v", edited, err)
	}

	// Mark sub1 as retired and verify board_post, board_edit, board_delete tools are rejected for sub1.
	ctrl.mu.Lock()
	ctrl.swarm.retiredPeers["sub1"] = smatRetiredPeer{ID: "sub1", Role: "Dev", RetiredAt: time.Now().UTC()}
	ctrl.mu.Unlock()
	if _, err := ctrl.makeBoardPostTool("sub1").Execute(context.Background(), "b1", json.RawMessage(`{"kind":"claim","topic":"x","body":"y"}`), nil); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("expected retired peer board_post rejected, got %v", err)
	}
	if _, err := ctrl.makeBoardEditTool("sub1").Execute(context.Background(), "b2", json.RawMessage(`{"id":"`+n1.ID+`","body":"z"}`), nil); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("expected retired peer board_edit rejected, got %v", err)
	}
	if _, err := ctrl.makeBoardDeleteTool("sub1").Execute(context.Background(), "b3", json.RawMessage(`{"id":"`+n1.ID+`"}`), nil); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("expected retired peer board_delete rejected, got %v", err)
	}

	// Fill board with maxBoardNotes claims, then post a brand-new finding: the new finding must NOT be evicted.
	ctrl.mu.Lock()
	ctrl.swarm.board.BoardNotes = nil
	for i := 0; i < maxBoardNotes; i++ {
		ctrl.swarm.board.BoardNotes = append(ctrl.swarm.board.BoardNotes, coding.BoardNote{
			ID:     "C" + string(rune('0'+i%10)),
			Kind:   "claim",
			Topic:  "Owned",
			Body:   "Claim",
			Author: "sub2",
		})
	}
	ctrl.mu.Unlock()
	fresh, err := ctrl.postBoardNote("finding", "Critical", "Must survive eviction", "sub2")
	if err != nil {
		t.Fatalf("post fresh finding: %v", err)
	}
	hits := ctrl.searchBoardNotes("Must survive eviction", "finding", 5)
	if len(hits) != 1 || hits[0].ID != fresh.ID {
		t.Fatalf("expected newly posted note %s to survive eviction, got %+v", fresh.ID, hits)
	}
}

func TestSMATReadOnlyAuditorAndRetraceToolGating(t *testing.T) {
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	defer svcs.Close()
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)
	mgr := subagents.ForSession(sess)

	ctrl.startSwarm("Gating test")
	defer ctrl.stopSwarm("done")

	// RETRACE Blind Diff Reader must receive zero board/team tools.
	if tools := ctrl.teamworkExtraChildTools(mgr, "sub-r", "RETRACE Blind Diff Reader", "research"); len(tools) != 0 {
		t.Fatalf("expected RETRACE Blind Diff Reader to receive 0 tools, got %d", len(tools))
	}

	// Swarm Auditor must receive only read-only tools (no team_recruit/wake/retire, no board_post/edit/delete).
	auditorTools := ctrl.teamworkExtraChildTools(mgr, "sub-a", "Swarm Auditor", "auditor")
	forbidden := map[string]bool{
		"team_recruit": true, "team_wake": true, "team_retire": true,
		"board_post": true, "board_edit": true, "board_delete": true, "bash_chain": true,
	}
	allowed := map[string]bool{"board_read": false, "board_search": false, "team_peers": false}
	for _, td := range auditorTools {
		if forbidden[td.Name] {
			t.Fatalf("Swarm Auditor must not receive mutating tool %q", td.Name)
		}
		if _, ok := allowed[td.Name]; ok {
			allowed[td.Name] = true
		}
	}
	for name, seen := range allowed {
		if !seen {
			t.Fatalf("Swarm Auditor missing read-only tool %q", name)
		}
	}
}

func TestSMATColdReloadAndDisposeReconcilesPureSMATClaims(t *testing.T) {
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	defer svcs.Close()

	ctrl := forSession(sess, extensiontest.NewFake())
	ctrl.startSwarm("Pure SMAT dispose test")
	ctrl.mu.Lock()
	ctrl.swarm.activePeers["sub1"] = smatPeerInfo{ID: "sub1", Role: "Dev", JoinedAt: time.Now().UTC()}
	ctrl.mu.Unlock()
	if _, err := ctrl.postBoardNote("claim", "main.go", "Editing main.go", "sub1"); err != nil {
		t.Fatalf("post claim: %v", err)
	}
	if _, err := ctrl.postBoardNote("finding", "Notes", "Keep this finding", "sub1"); err != nil {
		t.Fatalf("post finding: %v", err)
	}
	boardPath := filepath.Join(ctrl.swarmRunDir(), "board.json")

	// Dispose must release activePeers' claims and persist active=false even with 0 units.
	ctrl.Dispose()
	raw, err := os.ReadFile(boardPath)
	if err != nil {
		t.Fatalf("read board.json after Dispose: %v", err)
	}
	var persisted SwarmBoard
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("unmarshal board.json: %v", err)
	}
	if persisted.Active {
		t.Fatalf("expected board.json active=false after Dispose")
	}
	if len(persisted.BoardNotes) != 1 || persisted.BoardNotes[0].Kind != "finding" {
		t.Fatalf("expected only finding note after Dispose claim cleanup, got %+v", persisted.BoardNotes)
	}

	// Simulate an unclean crash (active=true with a stale claim + finding + retiredPeer on disk) and cold reload.
	persisted.Active = true
	persisted.RetiredPeers = []smatRetiredPeer{{ID: "sub0", Role: "Init", Summary: "done", RetiredAt: time.Now().UTC()}}
	persisted.BoardNotes = append(persisted.BoardNotes, coding.BoardNote{
		ID: "N9", Kind: "claim", Topic: "crash.go", Body: "Stale pre-crash claim", Author: "sub-crashed",
	})
	crashBytes, _ := json.MarshalIndent(persisted, "", "  ")
	if err := os.WriteFile(boardPath, crashBytes, 0o644); err != nil {
		t.Fatalf("write crash board.json: %v", err)
	}

	reloaded := newController(sess, extensiontest.NewFake())
	defer reloaded.Dispose()
	if reloaded.swarm == nil || reloaded.swarm.board.Active {
		t.Fatalf("expected reloaded swarm inactive")
	}
	if len(reloaded.swarm.retiredPeers) != 1 {
		t.Fatalf("expected 1 retiredPeer restored on cold reload, got %d", len(reloaded.swarm.retiredPeers))
	}
	for _, n := range reloaded.swarm.board.BoardNotes {
		if n.Kind == "claim" {
			t.Fatalf("expected stale pre-crash claim dropped on cold reload, got %+v", n)
		}
	}
}

func TestSMATConcurrentBoardAndPeerOperationsRace(t *testing.T) {
	sess, svcs := newWorkflowTestSession(t, func(_ ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		return []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}}
	}, newFakeAskUI(), nil)
	defer svcs.Close()
	ctrl := forSession(sess, extensiontest.NewFake())
	defer releaseSession(sess)

	ctrl.startSwarm("Concurrency race test")
	defer ctrl.stopSwarm("done")

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				n, err := ctrl.postBoardNote("finding", "Race", "body", "root")
				if err == nil {
					_, _ = ctrl.editBoardNote(n.ID, "", "", "updated", "root")
					_ = ctrl.searchBoardNotes("updated", "finding", 5)
				}
				ctrl.reapDeadActivePeers()
				_ = ctrl.hasLiveForkedPeer("sub1")
				_, _ = ctrl.makeTeamPeersTool().Execute(context.Background(), "p", json.RawMessage(`{}`), nil)
			}
		}(g)
	}
	wg.Wait()
}
