// SPDX-License-Identifier: MIT

package snapshots

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available in PATH")
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSnapshotsBasicUndoAndCreateDelete(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	agentDir := t.TempDir()
	workDir := t.TempDir()

	writeFile(t, filepath.Join(workDir, "main.go"), "package main\n// v1\n")
	writeFile(t, filepath.Join(workDir, "keep.txt"), "keep me\n")

	store, err := NewStore(agentDir, workDir, "sess-1")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Turn 1: edit main.go, delete keep.txt, create sub/new.txt
	if _, err := store.BeforeTurn(ctx, "refactor main"); err != nil {
		t.Fatalf("BeforeTurn: %v", err)
	}
	writeFile(t, filepath.Join(workDir, "main.go"), "package main\n// v2\n")
	if err := os.Remove(filepath.Join(workDir, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "sub", "new.txt"), "created by agent\n")

	cp, err := store.AfterTurn(ctx)
	if err != nil {
		t.Fatalf("AfterTurn: %v", err)
	}
	if cp == nil || len(cp.ChangedFiles) != 3 {
		t.Fatalf("expected 3 changed files, got %+v", cp)
	}

	// Undo Turn 1
	res, err := store.Undo(ctx, 1, false)
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if res.StepsUndone != 1 || res.Remaining != 0 {
		t.Fatalf("unexpected UndoResult: %+v", res)
	}
	if got := readFile(t, filepath.Join(workDir, "main.go")); got != "package main\n// v1\n" {
		t.Fatalf("main.go not restored: %q", got)
	}
	if got := readFile(t, filepath.Join(workDir, "keep.txt")); got != "keep me\n" {
		t.Fatalf("keep.txt not restored: %q", got)
	}
	if _, err := os.Stat(filepath.Join(workDir, "sub", "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sub/new.txt should have been deleted, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty sub/ dir should have been pruned, err=%v", err)
	}
}

func TestSnapshotsPreservesUntouchedUserEditsAndDetectsConflicts(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	agentDir := t.TempDir()
	workDir := t.TempDir()

	writeFile(t, filepath.Join(workDir, "agent.txt"), "orig agent\n")
	writeFile(t, filepath.Join(workDir, "user.txt"), "orig user\n")

	store, err := NewStore(agentDir, workDir, "sess-2")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.BeforeTurn(ctx, "edit agent.txt"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "agent.txt"), "agent v2\n")
	if _, err := store.AfterTurn(ctx); err != nil {
		t.Fatal(err)
	}

	// User edits user.txt (non-overlapping) and agent.txt (overlapping).
	writeFile(t, filepath.Join(workDir, "user.txt"), "user custom edit\n")
	writeFile(t, filepath.Join(workDir, "agent.txt"), "user conflicting edit\n")

	// Without force: must fail with ConflictError and leave both files untouched.
	_, err = store.Undo(ctx, 1, false)
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("expected ConflictError, got %v", err)
	}
	if len(ce.Paths) != 1 || ce.Paths[0] != "agent.txt" {
		t.Fatalf("unexpected conflict paths: %v", ce.Paths)
	}
	if got := readFile(t, filepath.Join(workDir, "agent.txt")); got != "user conflicting edit\n" {
		t.Fatalf("agent.txt should be untouched on conflict, got %q", got)
	}
	if got := readFile(t, filepath.Join(workDir, "user.txt")); got != "user custom edit\n" {
		t.Fatalf("user.txt should be untouched on conflict, got %q", got)
	}

	// With force: restores agent.txt, still preserves user.txt!
	if _, err := store.Undo(ctx, 1, true); err != nil {
		t.Fatalf("force Undo: %v", err)
	}
	if got := readFile(t, filepath.Join(workDir, "agent.txt")); got != "orig agent\n" {
		t.Fatalf("agent.txt not restored on force undo: %q", got)
	}
	if got := readFile(t, filepath.Join(workDir, "user.txt")); got != "user custom edit\n" {
		t.Fatalf("user.txt should be preserved on force undo, got %q", got)
	}
}

func TestSnapshotsMultiStepNoOpAndAbortedTurn(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	agentDir := t.TempDir()
	workDir := t.TempDir()

	writeFile(t, filepath.Join(workDir, "a.txt"), "v0\n")
	store, err := NewStore(agentDir, workDir, "sess-3")
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1: v0 -> v1
	if _, err := store.BeforeTurn(ctx, "turn 1"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "a.txt"), "v1\n")
	if _, err := store.AfterTurn(ctx); err != nil {
		t.Fatal(err)
	}

	// Turn 2: no-op Q&A turn (should be dropped by AfterTurn)
	if _, err := store.BeforeTurn(ctx, "question only"); err != nil {
		t.Fatal(err)
	}
	cpNoOp, err := store.AfterTurn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cpNoOp != nil {
		t.Fatalf("expected nil checkpoint for no-op turn, got %+v", cpNoOp)
	}

	// Turn 3: v1 -> v2
	if _, err := store.BeforeTurn(ctx, "turn 3"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "a.txt"), "v2\n")
	if _, err := store.AfterTurn(ctx); err != nil {
		t.Fatal(err)
	}

	cps, err := store.List()
	if err != nil || len(cps) != 2 {
		t.Fatalf("expected 2 checkpoints, got %d (err=%v)", len(cps), err)
	}

	// Undo 2 turns at once -> back to v0
	res, err := store.Undo(ctx, 2, false)
	if err != nil {
		t.Fatalf("Undo 2: %v", err)
	}
	if res.StepsUndone != 2 || res.Remaining != 0 {
		t.Fatalf("unexpected UndoResult: %+v", res)
	}
	if got := readFile(t, filepath.Join(workDir, "a.txt")); got != "v0\n" {
		t.Fatalf("expected v0, got %q", got)
	}

	// Aborted turn (AfterTurn never called) still reverts cleanly!
	if _, err := store.BeforeTurn(ctx, "aborted turn"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "a.txt"), "partial garbage\n")
	writeFile(t, filepath.Join(workDir, "temp.txt"), "partial file\n")
	if _, err := store.Undo(ctx, 1, false); err != nil {
		t.Fatalf("Undo aborted turn: %v", err)
	}
	if got := readFile(t, filepath.Join(workDir, "a.txt")); got != "v0\n" {
		t.Fatalf("expected v0 after aborted turn undo, got %q", got)
	}
	if _, err := os.Stat(filepath.Join(workDir, "temp.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp.txt should have been removed on aborted turn undo")
	}
}

func TestSnapshotsSkipsLargeFilesAndNeverTouchesProjectGit(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	agentDir := t.TempDir()
	workDir := t.TempDir()

	// Initialize a real git repo in workDir.
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		cmd.Env = append(cleanGitEnv(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s (%v)", args, string(out), err)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	writeFile(t, filepath.Join(workDir, "app.go"), "package app\n")
	run("add", "app.go")
	run("commit", "-q", "-m", "initial")
	headBefore := run("rev-parse", "HEAD")

	// Create a >1MiB file that should be excluded from snapshots.
	bigPath := filepath.Join(workDir, "big.bin")
	if err := os.WriteFile(bigPath, make([]byte, MaxFileBytes+1024), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(agentDir, workDir, "sess-git")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeforeTurn(ctx, "edit app.go"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "app.go"), "package app\n// edited\n")
	if _, err := store.AfterTurn(ctx); err != nil {
		t.Fatal(err)
	}

	// Verify alternates points to project's .git/objects.
	altBytes, err := os.ReadFile(filepath.Join(store.ShadowDir(), "objects", "info", "alternates"))
	if err != nil {
		t.Fatalf("expected alternates file: %v", err)
	}
	if !strings.Contains(string(altBytes), filepath.Join(workDir, ".git", "objects")) {
		t.Fatalf("unexpected alternates content: %q", string(altBytes))
	}

	if _, err := store.Undo(ctx, 1, false); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if got := readFile(t, filepath.Join(workDir, "app.go")); got != "package app\n" {
		t.Fatalf("app.go not restored: %q", got)
	}
	// Large file must still exist untouched.
	if st, err := os.Stat(bigPath); err != nil || st.Size() != MaxFileBytes+1024 {
		t.Fatalf("big.bin should remain untouched, err=%v", err)
	}
	// Project git HEAD and log must be completely untouched.
	if headAfter := run("rev-parse", "HEAD"); headAfter != headBefore {
		t.Fatalf("project git HEAD changed: %s -> %s", headBefore, headAfter)
	}
}

func TestSnapshotsRefusesRootAndHome(t *testing.T) {
	agentDir := t.TempDir()
	if _, err := NewStore(agentDir, string(filepath.Separator), "s1"); !errors.Is(err, ErrUnsupportedWorkdir) {
		t.Fatalf("expected ErrUnsupportedWorkdir for /, got %v", err)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if _, err := NewStore(agentDir, home, "s1"); !errors.Is(err, ErrUnsupportedWorkdir) {
			t.Fatalf("expected ErrUnsupportedWorkdir for $HOME, got %v", err)
		}
	}
}

func TestSnapshotsAbortedTurnFollowedByCompletedTurnMultiStepUndo(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	agentDir := t.TempDir()
	workDir := t.TempDir()

	writeFile(t, filepath.Join(workDir, "first.txt"), "orig1\n")
	writeFile(t, filepath.Join(workDir, "second.txt"), "orig2\n")

	store, err := NewStore(agentDir, workDir, "sess-aborted-multi")
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1: edits first.txt and aborts before AfterTurn.
	if _, err := store.BeforeTurn(ctx, "aborted turn 1"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "first.txt"), "edited-in-aborted-turn-1\n")

	// Turn 2: runs BeforeTurn + edits second.txt + AfterTurn.
	if _, err := store.BeforeTurn(ctx, "completed turn 2"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "second.txt"), "edited-in-turn-2\n")
	if _, err := store.AfterTurn(ctx); err != nil {
		t.Fatal(err)
	}

	// /undo 2 must revert BOTH turn 2 and aborted turn 1!
	res, err := store.Undo(ctx, 2, false)
	if err != nil {
		t.Fatalf("Undo 2: %v", err)
	}
	if res.StepsUndone != 2 || res.Remaining != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got := readFile(t, filepath.Join(workDir, "first.txt")); got != "orig1\n" {
		t.Fatalf("first.txt not reverted from aborted turn 1: %q", got)
	}
	if got := readFile(t, filepath.Join(workDir, "second.txt")); got != "orig2\n" {
		t.Fatalf("second.txt not reverted from turn 2: %q", got)
	}
}

func TestSnapshotsFileDirectoryReplacementAndSpecialFilenames(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	agentDir := t.TempDir()
	workDir := t.TempDir()

	writeFile(t, filepath.Join(workDir, "foo"), "original file\n")
	// Large file with glob metacharacters in path (e.g. Next.js [id]).
	bigGlob := filepath.Join(workDir, "app", "[id]", "data.bin")
	if err := os.MkdirAll(filepath.Dir(bigGlob), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bigGlob, make([]byte, MaxFileBytes+128), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested pkg/dist/ should NOT be ignored (only root /dist/ is ignored).
	writeFile(t, filepath.Join(workDir, "pkg", "dist", "calc.go"), "package dist\n// v1\n")

	store, err := NewStore(agentDir, workDir, "sess-special")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.BeforeTurn(ctx, "replace file with dir & edit special files"); err != nil {
		t.Fatal(err)
	}
	// Replace file `foo` with directory `foo/bar.txt`.
	if err := os.Remove(filepath.Join(workDir, "foo")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(workDir, "foo", "bar.txt"), "inside dir\n")
	// Create file with spaces and leading dash.
	writeFile(t, filepath.Join(workDir, "-weird name [1].txt"), "temp\n")
	// Edit pkg/dist/calc.go.
	writeFile(t, filepath.Join(workDir, "pkg", "dist", "calc.go"), "package dist\n// v2\n")
	if _, err := store.AfterTurn(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Undo(ctx, 1, false); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if got := readFile(t, filepath.Join(workDir, "foo")); got != "original file\n" {
		t.Fatalf("foo file not restored after dir replacement: %q", got)
	}
	if _, err := os.Stat(filepath.Join(workDir, "-weird name [1].txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("special filename should have been removed")
	}
	if got := readFile(t, filepath.Join(workDir, "pkg", "dist", "calc.go")); got != "package dist\n// v1\n" {
		t.Fatalf("pkg/dist/calc.go should have been tracked and restored, got %q", got)
	}
	// Large glob-named file must remain untouched.
	if st, err := os.Stat(bigGlob); err != nil || st.Size() != MaxFileBytes+128 {
		t.Fatalf("large glob-named file should remain untouched, err=%v", err)
	}
}

func TestSafeRemoveRefusesSymlinkParentEscape(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	writeFile(t, victim, "do not delete\n")

	agentDir := t.TempDir()
	workDir := t.TempDir()
	linkDir := filepath.Join(workDir, "escape")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	store, err := NewStore(agentDir, workDir, "sess-symlink")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.safeRemoveWorktreeFile("escape/victim.txt"); err == nil {
		t.Fatalf("expected error refusing symlink parent traversal")
	}
	if got := readFile(t, victim); got != "do not delete\n" {
		t.Fatalf("victim file outside workdir was modified/deleted!")
	}
}

func TestTruncateRunesUTF8(t *testing.T) {
	s := strings.Repeat("ü", 150)
	got := truncateRunes(s, 120)
	if len([]rune(got)) != 120 || !strings.HasSuffix(got, "...") {
		t.Fatalf("unexpected truncated runes len=%d got=%q", len([]rune(got)), got)
	}
}
