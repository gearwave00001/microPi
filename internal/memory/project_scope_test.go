package memory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func TestNormalizeGitRemoteURL(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"git@github.com:Code000-211/microPi.git", "github.com/code000-211/micropi"},
		{"https://github.com/code000-211/micropi", "github.com/code000-211/micropi"},
		{"https://user:ghp_secretToken@github.com/Code000-211/microPi.git/", "github.com/code000-211/micropi"},
		{"ssh://git@github.com:22/Code000-211/microPi.git", "github.com/code000-211/micropi"},
		{"https://github.com:443/Code000-211/microPi.git", "github.com/code000-211/micropi"},
		{"ssh://git@git.example.com:2222/Team/Proj.git", "git.example.com:2222/Team/Proj"},
		{"git@[::1]:Org/Repo.git", "[::1]/Org/Repo"},
		{"file://hostA/srv/repo.git", "file://hosta/srv/repo"},
		{"file://hostB/srv/repo.git", "file://hostb/srv/repo"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeGitRemoteURL(tc.raw, ""); got != tc.want {
			t.Errorf("normalizeGitRemoteURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	// Relative local remotes resolve against baseDir, not process CWD.
	a := normalizeGitRemoteURL("../bare.git", "/tmp/dirA/repo")
	b := normalizeGitRemoteURL("../bare.git", "/tmp/dirB/repo")
	if a == b {
		t.Fatalf("relative local remotes in different baseDirs must not collide: %q", a)
	}
}

func TestScopeForCWD_WorktreesShareProjectWithoutOrigin(t *testing.T) {
	base := t.TempDir()
	mainRepo := filepath.Join(base, "main-repo")
	wtDir := filepath.Join(base, "wt-feature")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, mainRepo, "init")
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, mainRepo, "add", ".")
	runGit(t, mainRepo, "commit", "-m", "init")
	runGit(t, mainRepo, "worktree", "add", "-b", "feat", wtDir)

	sMain := ScopeForCWD(mainRepo)
	sWT := ScopeForCWD(wtDir)
	if sMain != sWT {
		t.Fatalf("worktree scope mismatch: main=%q wt=%q", sMain, sWT)
	}

	// Subdirectory inside worktree also resolves to the exact same scope.
	sub := filepath.Join(wtDir, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ScopeForCWD(sub); got != sMain {
		t.Fatalf("worktree subdir scope = %q, want %q", got, sMain)
	}
}

func TestScopeForCWD_SeparateClonesWithSameOriginShareProject(t *testing.T) {
	base := t.TempDir()
	cloneA := filepath.Join(base, "clone-ssh")
	cloneB := filepath.Join(base, "clone-https")
	other := filepath.Join(base, "other-repo")
	for _, d := range []string{cloneA, cloneB, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		runGit(t, d, "init")
	}
	runGit(t, cloneA, "remote", "add", "origin", "git@github.com:Code000-211/microPi.git")
	runGit(t, cloneB, "remote", "add", "origin", "https://oauth2:secret@github.com/code000-211/micropi")
	runGit(t, other, "remote", "add", "origin", "https://github.com/Code000-211/otherRepo.git")

	sA := ScopeForCWD(cloneA)
	sB := ScopeForCWD(cloneB)
	sOther := ScopeForCWD(other)
	if sA != sB {
		t.Fatalf("SSH and HTTPS clones of same origin got different scopes: %q vs %q", sA, sB)
	}
	if sA == sOther {
		t.Fatalf("different repos collided on scope %q", sA)
	}
}

func TestScopeForCWD_SubmoduleStaysIsolated(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "parent")
	sub := filepath.Join(parent, "vendor", "sub")
	subGitDir := filepath.Join(parent, ".git", "modules", "vendor", "sub")
	for _, d := range []string{filepath.Join(parent, ".git"), sub, subGitDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(parent, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/org/parent.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subGitDir, "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/org/submodule.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Submodule .git file has gitdir: pointing into parent/.git/modules/..., with NO commondir file.
	if err := os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: ../../.git/modules/vendor/sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sParent := ScopeForCWD(parent)
	sSub := ScopeForCWD(sub)
	if sParent == sSub {
		t.Fatalf("submodule should stay isolated from superproject, both got %q", sParent)
	}
}

func TestStoreForCWD_AutoMigratesLegacyPathScopeToCanonicalOrigin(t *testing.T) {
	base := t.TempDir()
	mainRepo := filepath.Join(base, "main")
	wtDir := filepath.Join(base, "wt")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, mainRepo, "init")
	if err := os.WriteFile(filepath.Join(mainRepo, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, mainRepo, "add", ".")
	runGit(t, mainRepo, "commit", "-m", "init")
	runGit(t, mainRepo, "remote", "add", "origin", "https://github.com/Code000-211/microPi.git")
	runGit(t, mainRepo, "worktree", "add", "-b", "wt-branch", wtDir)

	store, err := Open(filepath.Join(base, "memory.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Seed a verified memory under the OLD path-hashed scope of mainRepo.
	legacyScope := scopeFromHashInput(canonicalPath(mainRepo))
	legacyHandle, err := store.Scope(legacyScope)
	if err != nil {
		t.Fatalf("Scope(legacy): %v", err)
	}
	ctx := context.Background()
	mustAddHuman(t, legacyHandle, "build", "toolchain", "go1.27.4 static binary", "go.mod pins Go 1.27.4")

	// Opening from the linked worktree must transparently migrate legacy rows to canonical origin scope
	// and recall them via FTS5 immediately.
	wtHandle, err := store.ForCWD(wtDir)
	if err != nil {
		t.Fatalf("ForCWD(wt): %v", err)
	}
	if wtHandle.ScopeKey() == legacyScope {
		t.Fatalf("expected canonical origin scope to differ from legacy path scope %q", legacyScope)
	}
	rec, err := wtHandle.Recall(ctx, RecallQuery{Query: "build toolchain"})
	if err != nil {
		t.Fatalf("Recall from worktree: %v", err)
	}
	if !strings.Contains(rec.FencedBlock, "go1.27.4 static binary") {
		t.Fatalf("expected migrated memory recalled from worktree, got:\n%s", rec.FencedBlock)
	}

	// Opening again from mainRepo uses the exact same canonical scope and sees the same memory.
	mainHandle, err := store.ForCWD(mainRepo)
	if err != nil {
		t.Fatalf("ForCWD(main): %v", err)
	}
	if mainHandle.ScopeKey() != wtHandle.ScopeKey() {
		t.Fatalf("main scope %q != wt scope %q", mainHandle.ScopeKey(), wtHandle.ScopeKey())
	}
}

func TestReadOriginRemoteURL_LastWinsAndInlineSection(t *testing.T) {
	dir := t.TempDir()
	cfg := `
[remote "origin"]
	url = https://github.com/org/first.git
[remote "origin"] url = https://github.com/org/second.git
`
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readOriginRemoteURL(dir); got != "https://github.com/org/second.git" {
		t.Fatalf("readOriginRemoteURL = %q, want second.git", got)
	}
}

func TestResolveCommonGitDir_RejectsUntrustedPointer(t *testing.T) {
	base := t.TempDir()
	victimGit := filepath.Join(base, "victim", ".git")
	evilCheckout := filepath.Join(base, "evil")
	evilGitDir := filepath.Join(base, "evil-gitdir")
	for _, d := range []string{victimGit, evilCheckout, evilGitDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(victimGit, "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/victim/secret.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Crafted commondir pointing outside evilGitDir's own `<common>/worktrees/<name>` parent.
	if err := os.WriteFile(filepath.Join(evilGitDir, "commondir"), []byte(victimGit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilCheckout, ".git"), []byte("gitdir: "+evilGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if ScopeForCWD(evilCheckout) == ScopeForCWD(filepath.Join(base, "victim")) {
		t.Fatalf("untrusted commondir pointer must not alias victim repository's scope")
	}
}
