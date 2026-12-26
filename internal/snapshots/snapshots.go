// SPDX-License-Identifier: MIT

// Package snapshots implements per-turn shadow-git workspace checkpoints for /undo.
//
// Each workspace gets a private git directory under <agentDir>/snapshots/<hash>.git
// whose work tree is the workspace. When the workspace is inside a real git repository,
// the shadow repo borrows its object store via objects/info/alternates so committed
// objects are never duplicated. Nothing is ever written to the project's own .git,
// index, or branches. Files matching .gitignore, built-in build/cache exclusions, or
// larger than MaxFileBytes (1 MiB) are skipped and never touched by /undo.
package snapshots

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// MaxFileBytes is the largest file size (1 MiB) included in shadow snapshots.
	// Larger files (models, archives, media) are left out so snapshots stay fast
	// and /undo never deletes or overwrites them.
	MaxFileBytes = 1024 * 1024

	// DefaultGitTimeout bounds each shadow-git subprocess invocation.
	DefaultGitTimeout = 30 * time.Second

	// maxCheckpointsPerSession caps the persisted checkpoint stack per session.
	maxCheckpointsPerSession = 200

	// checkoutBatchSize bounds the number of pathspecs per git checkout invocation.
	checkoutBatchSize = 200
)

var (
	// ErrUnsupportedWorkdir is returned when workdir is empty, missing, "/", or $HOME.
	ErrUnsupportedWorkdir = errors.New("snapshots: unsupported workspace directory")
	// ErrNothingToUndo is returned when there are no checkpoints to revert.
	ErrNothingToUndo = errors.New("snapshots: nothing to undo")
	// ErrGitUnavailable is returned when git is not installed in PATH.
	ErrGitUnavailable = errors.New("snapshots: git executable not found")
)

var alwaysExcluded = []string{
	".git/",
	"node_modules/",
	".venv/",
	"venv/",
	"__pycache__/",
	"*.pyc",
	".mypy_cache/",
	".pytest_cache/",
	".ruff_cache/",
	".tox/",
	".DS_Store",
	"/target/",
	"/dist/",
	".next/",
	".cache/",
}

// ConflictError is returned by Undo when files modified by the agent turn(s)
// were subsequently edited by the user and force is false.
type ConflictError struct {
	Paths []string
}

func (e *ConflictError) Error() string {
	shown := e.Paths
	extra := 0
	if len(shown) > 10 {
		extra = len(shown) - 10
		shown = shown[:10]
	}
	suffix := ""
	if extra > 0 {
		suffix = fmt.Sprintf(" and %d more", extra)
	}
	return fmt.Sprintf("conflict: %s%s changed after the agent turn; nothing was restored (use /undo --force to overwrite)", strings.Join(shown, ", "), suffix)
}

// Checkpoint records the shadow-git commits bounding one agent turn.
type Checkpoint struct {
	ID            string    `json:"id"`
	BeforeCommit  string    `json:"beforeCommit"`
	AfterCommit   string    `json:"afterCommit,omitempty"`
	PromptPreview string    `json:"promptPreview,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	ChangedFiles  []string  `json:"changedFiles,omitempty"`
}

// UndoResult summarizes what Undo reverted.
type UndoResult struct {
	StepsUndone   int
	RestoredFiles []string
	DeletedFiles  []string
	Remaining     int
	PromptPreview string
}

// Store manages per-turn checkpoints for one (agentDir, workdir, sessionID).
type Store struct {
	agentDir  string
	workdir   string
	shadowDir string
	sessionID string
	timeout   time.Duration

	mu sync.Mutex
}

// Fixed striped mutex array prevents unbounded map growth across long-lived daemons.
var repoLocks [64]sync.Mutex

func lockForShadowRepo(shadowDir string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(shadowDir))
	return &repoLocks[h.Sum32()%uint32(len(repoLocks))]
}

// StoreDir returns the private shadow-git directory path for workdir under agentDir.
func StoreDir(agentDir, workdir string) string {
	clean := canonicalWorkdir(workdir)
	sum := sha256.Sum256([]byte(clean))
	return filepath.Join(agentDir, "snapshots", hex.EncodeToString(sum[:8])+".git")
}

func canonicalWorkdir(workdir string) string {
	if strings.TrimSpace(workdir) == "" {
		return ""
	}
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return filepath.Clean(workdir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func isUnsupportedWorkdir(canon string) bool {
	if canon == "" || canon == string(filepath.Separator) {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if canon == canonicalWorkdir(home) {
			return true
		}
	}
	// Also guard against volume roots like "C:\".
	if filepath.Dir(canon) == canon {
		return true
	}
	return false
}

// NewStore creates a Store for the given agentDir, workdir, and sessionID.
func NewStore(agentDir, workdir, sessionID string) (*Store, error) {
	if strings.TrimSpace(agentDir) == "" {
		return nil, fmt.Errorf("snapshots: empty agentDir")
	}
	canon := canonicalWorkdir(workdir)
	if isUnsupportedWorkdir(canon) {
		return nil, ErrUnsupportedWorkdir
	}
	st, err := os.Stat(canon)
	if err != nil || !st.IsDir() {
		return nil, ErrUnsupportedWorkdir
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = "default"
	}
	return &Store{
		agentDir:  agentDir,
		workdir:   canon,
		shadowDir: StoreDir(agentDir, canon),
		sessionID: sanitizeSessionID(sessionID),
		timeout:   DefaultGitTimeout,
	}, nil
}

// ShadowDir returns the path to the private shadow-git repository.
func (s *Store) ShadowDir() string {
	if s == nil {
		return ""
	}
	return s.shadowDir
}

// Workdir returns the canonical workspace directory.
func (s *Store) Workdir() string {
	if s == nil {
		return ""
	}
	return s.workdir
}

func sanitizeSessionID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "default"
	}
	if len(out) > 96 {
		sum := sha256.Sum256([]byte(id))
		out = out[:64] + "_" + hex.EncodeToString(sum[:8])
	}
	return out
}

func (s *Store) sessionFile() string {
	return filepath.Join(s.shadowDir, "sessions", s.sessionID+".json")
}

func (s *Store) excludedLargeFilePath() string {
	return filepath.Join(s.shadowDir, "sessions", s.sessionID+".large.json")
}

// List returns the recorded checkpoints for this session (oldest first).
func (s *Store) List() ([]Checkpoint, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadCheckpointsLocked()
}

func (s *Store) loadCheckpointsLocked() ([]Checkpoint, error) {
	data, err := os.ReadFile(s.sessionFile())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var cps []Checkpoint
	if err := json.Unmarshal(data, &cps); err != nil {
		return nil, err
	}
	return cps, nil
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}

func (s *Store) saveCheckpointsLocked(cps []Checkpoint) error {
	start := int(capCheckpointRetentionStartU32(uint32(len(cps)), uint32(maxCheckpointsPerSession)))
	cps = cps[start:]
	raw, err := json.MarshalIndent(cps, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.sessionFile(), raw, 0o600)
}

func (s *Store) saveLargeExcludesLocked(paths []string) {
	if len(paths) == 0 {
		_ = os.Remove(s.excludedLargeFilePath())
		return
	}
	if raw, err := json.Marshal(paths); err == nil {
		_ = atomicWriteFile(s.excludedLargeFilePath(), raw, 0o600)
	}
}

func escapeGitignorePath(relSlash string) string {
	var b strings.Builder
	b.Grow(len(relSlash) + 4)
	b.WriteByte('/')
	for i := 0; i < len(relSlash); i++ {
		c := relSlash[i]
		switch c {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
			b.WriteByte(c)
		case ' ':
			if i == len(relSlash)-1 {
				b.WriteByte('\\')
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (s *Store) runGit(ctx context.Context, extraArgs ...string) (string, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", ErrGitUnavailable
	}
	tctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	args := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.quotePath=false",
		"-c", "commit.gpgsign=false",
		"-c", "gc.auto=0",
		"-c", "user.name=micropi",
		"-c", "user.email=micropi@localhost",
		"--git-dir=" + s.shadowDir,
		"--work-tree=" + s.workdir,
	}
	args = append(args, extraArgs...)

	cmd := exec.CommandContext(tctx, "git", args...)
	cmd.Dir = s.workdir
	// Isolate from ambient GIT_DIR/GIT_WORK_TREE/GIT_INDEX_FILE.
	cmd.Env = cleanGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(extraArgs, " "), msg)
	}
	return stdout.String(), nil
}

func cleanGitEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_DIR=") ||
			strings.HasPrefix(kv, "GIT_WORK_TREE=") ||
			strings.HasPrefix(kv, "GIT_INDEX_FILE=") ||
			strings.HasPrefix(kv, "GIT_OBJECT_DIRECTORY=") ||
			strings.HasPrefix(kv, "GIT_ALTERNATE_OBJECT_DIRECTORIES=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func (s *Store) ensureRepoLocked(ctx context.Context) error {
	headPath := filepath.Join(s.shadowDir, "HEAD")
	if _, err := os.Stat(headPath); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(s.shadowDir), 0o700); err != nil {
			return err
		}
		if _, err := exec.LookPath("git"); err != nil {
			return ErrGitUnavailable
		}
		tctx, cancel := context.WithTimeout(ctx, s.timeout)
		defer cancel()
		cmd := exec.CommandContext(tctx, "git", "init", "--bare", "--quiet", s.shadowDir)
		cmd.Env = cleanGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git init shadow repo: %s (%w)", strings.TrimSpace(string(out)), err)
		}
		// Mark non-bare so --work-tree operations work cleanly.
		if _, err := s.runGit(ctx, "config", "core.bare", "false"); err != nil {
			return err
		}
	}

	// Wire objects/info/alternates to the project's own git object store if present.
	s.wireAlternatesLocked(ctx)
	return s.refreshExcludesLocked()
}

func (s *Store) wireAlternatesLocked(ctx context.Context) {
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, "git", "-c", "core.fsmonitor=false", "rev-parse", "--git-common-dir")
	cmd.Dir = s.workdir
	cmd.Env = cleanGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return
	}
	commonDir := strings.TrimSpace(string(out))
	if commonDir == "" {
		return
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(s.workdir, commonDir)
	}
	objectsDir := filepath.Clean(filepath.Join(commonDir, "objects"))
	if st, err := os.Stat(objectsDir); err != nil || !st.IsDir() {
		return
	}
	altPath := filepath.Join(s.shadowDir, "objects", "info", "alternates")
	_ = os.MkdirAll(filepath.Dir(altPath), 0o700)
	existing, _ := os.ReadFile(altPath)
	want := objectsDir + "\n"
	if string(existing) != want {
		_ = atomicWriteFile(altPath, []byte(want), 0o600)
	}
}

func (s *Store) refreshExcludesLocked() error {
	// Discover currently large files (> MaxFileBytes) in the workdir while skipping excluded dirs.
	skipAnyDepth := map[string]struct{}{
		".git":          {},
		"node_modules":  {},
		".venv":         {},
		"venv":          {},
		"__pycache__":   {},
		".mypy_cache":   {},
		".pytest_cache": {},
		".ruff_cache":   {},
		".tox":          {},
		".next":         {},
		".cache":        {},
	}
	skipRootOnly := map[string]struct{}{
		"target": {},
		"dist":   {},
	}

	var large []string
	_ = filepath.WalkDir(s.workdir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != s.workdir {
				if _, skip := skipAnyDepth[d.Name()]; skip {
					return filepath.SkipDir
				}
				if filepath.Dir(path) == s.workdir {
					if _, skip := skipRootOnly[d.Name()]; skip {
						return filepath.SkipDir
					}
				}
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.Size() > 0 && isLargeSnapshotFileU64(uint64(info.Size()), uint64(MaxFileBytes)) {
			if rel, err := filepath.Rel(s.workdir, path); err == nil {
				large = append(large, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	sort.Strings(large)
	s.saveLargeExcludesLocked(large)

	var b strings.Builder
	for _, pat := range alwaysExcluded {
		b.WriteString(pat)
		b.WriteByte('\n')
	}
	for _, p := range large {
		b.WriteString(escapeGitignorePath(p))
		b.WriteByte('\n')
	}

	excludePath := filepath.Join(s.shadowDir, "info", "exclude")
	return atomicWriteFile(excludePath, []byte(b.String()), 0o600)
}

func (s *Store) commitWorktreeLocked(ctx context.Context, message string) (string, error) {
	if err := s.ensureRepoLocked(ctx); err != nil {
		return "", err
	}
	if _, err := s.runGit(ctx, "add", "-A", "--", "."); err != nil {
		return "", err
	}
	// Check if HEAD exists and whether the index differs from HEAD.
	headOut, headErr := s.runGit(ctx, "rev-parse", "--verify", "HEAD")
	headSHA := strings.TrimSpace(headOut)
	if headErr == nil && headSHA != "" {
		// git diff --cached --quiet exits 0 if no staged changes.
		if _, diffErr := s.runGit(ctx, "diff", "--cached", "--quiet"); diffErr == nil {
			return headSHA, nil
		}
	}
	if _, err := s.runGit(ctx, "commit", "--allow-empty", "--no-verify", "-q", "-m", message); err != nil {
		return "", err
	}
	out, err := s.runGit(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

// BeforeTurn snapshots the workspace before an agent turn starts and pushes a checkpoint.
func (s *Store) BeforeTurn(ctx context.Context, promptPreview string) (*Checkpoint, error) {
	if s == nil {
		return nil, ErrUnsupportedWorkdir
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	repoMu := lockForShadowRepo(s.shadowDir)
	repoMu.Lock()
	defer repoMu.Unlock()
	unlock, err := acquireFileLock(s.shadowDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	sha, err := s.commitWorktreeLocked(ctx, "before-turn")
	if err != nil {
		return nil, err
	}

	preview := truncateRunes(strings.Join(strings.Fields(strings.TrimSpace(promptPreview)), " "), 120)

	cps, err := s.loadCheckpointsLocked()
	if err != nil {
		cps = nil
	}

	// If the previous turn aborted/crashed before AfterTurn ran, finalize it against sha
	// so multi-step /undo never silently skips its edits.
	if len(cps) > 0 && cps[len(cps)-1].AfterCommit == "" {
		prevIdx := len(cps) - 1
		changed, diffErr := s.diffNameOnlyLocked(ctx, cps[prevIdx].BeforeCommit, sha)
		if diffErr == nil {
			if len(changed) == 0 {
				cps = cps[:prevIdx]
			} else {
				cps[prevIdx].AfterCommit = sha
				cps[prevIdx].ChangedFiles = changed
			}
		}
	}

	cp := Checkpoint{
		ID:            fmt.Sprintf("cp-%d", time.Now().UnixNano()),
		BeforeCommit:  sha,
		PromptPreview: preview,
		CreatedAt:     time.Now().UTC(),
	}
	cps = append(cps, cp)
	if err := s.saveCheckpointsLocked(cps); err != nil {
		return nil, err
	}
	return &cp, nil
}

// AfterTurn snapshots the workspace after an agent turn ends and records which files
// the turn changed. If the turn made no file changes, the no-op checkpoint is popped
// so /undo continues to target the most recent turn that actually edited files.
func (s *Store) AfterTurn(ctx context.Context) (*Checkpoint, error) {
	if s == nil {
		return nil, ErrUnsupportedWorkdir
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	repoMu := lockForShadowRepo(s.shadowDir)
	repoMu.Lock()
	defer repoMu.Unlock()
	unlock, err := acquireFileLock(s.shadowDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	cps, err := s.loadCheckpointsLocked()
	if err != nil || len(cps) == 0 {
		return nil, err
	}
	lastIdx := len(cps) - 1
	if cps[lastIdx].AfterCommit != "" {
		// Already finalized.
		cp := cps[lastIdx]
		return &cp, nil
	}

	sha, err := s.commitWorktreeLocked(ctx, "after-turn")
	if err != nil {
		return nil, err
	}

	changed, err := s.diffNameOnlyLocked(ctx, cps[lastIdx].BeforeCommit, sha)
	if err != nil {
		return nil, err
	}
	if len(changed) == 0 {
		// No files changed in this turn; drop the no-op checkpoint.
		cps = cps[:lastIdx]
		_ = s.saveCheckpointsLocked(cps)
		return nil, nil
	}

	cps[lastIdx].AfterCommit = sha
	cps[lastIdx].ChangedFiles = changed
	if err := s.saveCheckpointsLocked(cps); err != nil {
		return nil, err
	}
	cp := cps[lastIdx]
	return &cp, nil
}

func (s *Store) diffNameOnlyLocked(ctx context.Context, fromCommit, toCommit string) ([]string, error) {
	if fromCommit == toCommit {
		return nil, nil
	}
	out, err := s.runGit(ctx, "diff", "--name-only", "-z", fromCommit, toCommit)
	if err != nil {
		return nil, err
	}
	return parseNulPaths(out), nil
}

func parseNulPaths(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// workingTreeChangedSinceLocked returns all non-ignored files currently differing
// in the worktree from commit (both modified/deleted tracked files and untracked files).
func (s *Store) workingTreeChangedSinceLocked(ctx context.Context, commit string) ([]string, error) {
	if err := s.refreshExcludesLocked(); err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}

	// 1. Diff commit against working tree (covers modified and deleted files).
	diffOut, err := s.runGit(ctx, "diff", "--name-only", "-z", commit)
	if err != nil {
		return nil, err
	}
	for _, p := range parseNulPaths(diffOut) {
		seen[p] = struct{}{}
	}

	// 2. Untracked non-ignored files in working tree.
	untrackedOut, err := s.runGit(ctx, "ls-files", "--others", "--exclude-standard", "-z")
	if err == nil {
		for _, p := range parseNulPaths(untrackedOut) {
			seen[p] = struct{}{}
		}
	}

	// 3. Index vs commit differences.
	idxDiff, err := s.runGit(ctx, "diff", "--cached", "--name-only", "-z", commit)
	if err == nil {
		for _, p := range parseNulPaths(idxDiff) {
			seen[p] = struct{}{}
		}
	}

	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func (s *Store) commitPathsLocked(ctx context.Context, commit string) (map[string]struct{}, error) {
	out, err := s.runGit(ctx, "ls-tree", "-r", "--name-only", "-z", commit)
	if err != nil {
		return nil, err
	}
	paths := map[string]struct{}{}
	for _, p := range parseNulPaths(out) {
		paths[p] = struct{}{}
	}
	return paths, nil
}

// Undo reverts the last `steps` agent turns (default 1).
// When force is false, if any file touched by the undone turn(s) was also modified
// after the last completed turn, Undo returns *ConflictError without modifying any files.
func (s *Store) Undo(ctx context.Context, steps int, force bool) (*UndoResult, error) {
	if s == nil {
		return nil, ErrUnsupportedWorkdir
	}
	if steps <= 0 {
		steps = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	repoMu := lockForShadowRepo(s.shadowDir)
	repoMu.Lock()
	defer repoMu.Unlock()
	unlock, err := acquireFileLock(s.shadowDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := s.ensureRepoLocked(ctx); err != nil {
		return nil, err
	}
	cps, err := s.loadCheckpointsLocked()
	if err != nil {
		return nil, err
	}
	if len(cps) == 0 {
		return nil, ErrNothingToUndo
	}
	var reqSteps uint32
	if steps > len(cps) {
		reqSteps = uint32(len(cps))
	} else if steps > 0 {
		reqSteps = uint32(steps)
	}
	clamped := clampUndoStepsU32(reqSteps, uint32(len(cps)))
	steps = int(clamped)
	startIdx := int(undoStartIndexU32(uint32(len(cps)), clamped))
	target := cps[startIdx]
	latest := cps[len(cps)-1]

	// Determine the set of files touched by the turn(s) being undone.
	touchedSet := map[string]struct{}{}
	if latest.AfterCommit != "" {
		for i := startIdx; i < len(cps); i++ {
			if len(cps[i].ChangedFiles) > 0 {
				for _, p := range cps[i].ChangedFiles {
					touchedSet[p] = struct{}{}
				}
			} else {
				endCommit := cps[i].AfterCommit
				if endCommit == "" && i+1 < len(cps) {
					endCommit = cps[i+1].BeforeCommit
				}
				if endCommit != "" {
					diff, err := s.diffNameOnlyLocked(ctx, cps[i].BeforeCommit, endCommit)
					if err != nil {
						return nil, err
					}
					for _, p := range diff {
						touchedSet[p] = struct{}{}
					}
				}
			}
		}
		// Conflict check against user edits made after latest.AfterCommit.
		if !force && len(touchedSet) > 0 {
			userChanged, err := s.workingTreeChangedSinceLocked(ctx, latest.AfterCommit)
			if err != nil {
				return nil, err
			}
			var conflicts []string
			for _, p := range userChanged {
				if _, ok := touchedSet[p]; ok {
					conflicts = append(conflicts, p)
				}
			}
			if len(conflicts) > 0 {
				sort.Strings(conflicts)
				return nil, &ConflictError{Paths: conflicts}
			}
		}
	} else {
		// Latest turn was aborted/interrupted before AfterTurn ran:
		// compute everything changed in the worktree since target.BeforeCommit.
		curChanged, err := s.workingTreeChangedSinceLocked(ctx, target.BeforeCommit)
		if err != nil {
			return nil, err
		}
		for _, p := range curChanged {
			touchedSet[p] = struct{}{}
		}
	}

	touched := make([]string, 0, len(touchedSet))
	for p := range touchedSet {
		touched = append(touched, p)
	}
	sort.Strings(touched)

	beforePaths, err := s.commitPathsLocked(ctx, target.BeforeCommit)
	if err != nil {
		return nil, err
	}

	var toRestore []string
	var toDelete []string
	for _, rel := range touched {
		if _, exists := beforePaths[rel]; exists {
			toRestore = append(toRestore, rel)
		} else {
			toDelete = append(toDelete, rel)
		}
	}

	// Delete agent-created files (and prune newly emptied dirs) BEFORE restoring,
	// so file <-> directory replacements never collide with git checkout.
	for _, rel := range toDelete {
		if err := s.safeRemoveWorktreeFile(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}

	// Restore in bounded batches to stay safely below OS ARG_MAX.
	for start := 0; start < len(toRestore); start += checkoutBatchSize {
		end := min(start+checkoutBatchSize, len(toRestore))
		args := append([]string{"checkout", target.BeforeCommit, "--"}, toRestore[start:end]...)
		if _, err := s.runGit(ctx, args...); err != nil {
			return nil, err
		}
	}

	remaining := cps[:startIdx]
	if err := s.saveCheckpointsLocked(remaining); err != nil {
		return nil, err
	}

	// Sync shadow repo index to current state so subsequent diffs stay accurate.
	_, _ = s.commitWorktreeLocked(ctx, "after-undo")

	slices.Sort(toRestore)
	slices.Sort(toDelete)
	return &UndoResult{
		StepsUndone:   steps,
		RestoredFiles: toRestore,
		DeletedFiles:  toDelete,
		Remaining:     len(remaining),
		PromptPreview: target.PromptPreview,
	}, nil
}

func (s *Store) safeRemoveWorktreeFile(rel string) error {
	cleanRel := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") || cleanRel == "." {
		return fmt.Errorf("snapshots: refusing unsafe path %q", rel)
	}
	full := filepath.Join(s.workdir, cleanRel)
	// Lexical containment check.
	relCheck, err := filepath.Rel(s.workdir, full)
	if err != nil || strings.HasPrefix(relCheck, "..") || relCheck == "." {
		return fmt.Errorf("snapshots: refusing path outside workdir %q", rel)
	}
	// Symlink traversal guard: walk every parent directory component from s.workdir
	// downward with Lstat and refuse if any parent component is a symlink.
	parts := strings.Split(relCheck, string(filepath.Separator))
	cur := s.workdir
	for i := 0; i < len(parts)-1; i++ {
		cur = filepath.Join(cur, parts[i])
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return os.ErrNotExist
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("snapshots: refusing to traverse symlink parent %q", cur)
		}
	}
	if err := os.Remove(full); err != nil {
		return err
	}
	// Prune newly empty parent directories up to (but never including) s.workdir.
	for dir := filepath.Dir(full); dir != s.workdir && strings.HasPrefix(dir, s.workdir+string(filepath.Separator)); dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			break
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			break
		}
		if err := os.Remove(dir); err != nil {
			break
		}
	}
	return nil
}
