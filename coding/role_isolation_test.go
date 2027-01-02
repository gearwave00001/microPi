package coding

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
)

// Issue #108(b) & (c): DefaultResourceLoaderOptions.NoProjectContextFiles keeps global
// <agentDir>/AGENTS.md while stripping project AGENTS.md, disables fileTracker nested
// instructions, suppresses <project> snapshot, and skips docsearch warm & recall.
func TestResourceLoaderNoProjectContextFilesAndDocsearchSuppression(t *testing.T) {
	t.Setenv("PI_CHECKS", "off")
	cacheDir := isolateDocsearchEnv(t)

	repo := t.TempDir()
	cwd := filepath.Join(repo, "sub")
	agentDir := t.TempDir()
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(agentDir, "AGENTS.md")
	repoFile := filepath.Join(repo, "AGENTS.md")
	cwdFile := filepath.Join(cwd, "AGENTS.md")
	if err := os.WriteFile(userFile, []byte("global user rule"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repoFile, []byte("repo project rule"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cwdFile, []byte("cwd project rule"), 0o600); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(cwd, "main.go")
	if err := os.WriteFile(targetFile, []byte("package main\nfunc UniqueNoProjectCtxMarker() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Control: NoProjectContextFiles=false loads both global and project context files and produces a snapshot.
	ctrlLoader := NewDefaultResourceLoader(DefaultResourceLoaderOptions{CWD: cwd, AgentDir: agentDir})
	if err := ctrlLoader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got, want := contextPaths(ctrlLoader.GetAgentsFiles().AgentsFiles), []string{userFile, repoFile, cwdFile}; !slices.Equal(got, want) {
		t.Fatalf("control context files = %v, want %v", got, want)
	}

	// Isolated: NoProjectContextFiles=true keeps global <agentDir>/AGENTS.md and strips project context files.
	isoSvcs, err := CreateAgentSessionServices(CreateAgentSessionServicesOptions{
		CWD:      cwd,
		AgentDir: agentDir,
		ResourceLoaderOptions: &DefaultResourceLoaderOptions{
			NoExtensions:          true,
			NoThemes:              true,
			NoPromptTemplates:     true,
			NoProjectContextFiles: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer isoSvcs.Close()

	gotFiles := contextPaths(isoSvcs.ResourceLoader().GetAgentsFiles().AgentsFiles)
	if !slices.Equal(gotFiles, []string{userFile}) {
		t.Fatalf("NoProjectContextFiles context files = %v, want [%s]", gotFiles, userFile)
	}

	sess, err := NewSession(isoSvcs, SessionOptions{
		NoSession: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()

	if !sess.noProjectContext {
		t.Fatal("expected sess.noProjectContext=true")
	}
	if !sess.skipDocsearch {
		t.Fatal("expected sess.skipDocsearch=true when NoProjectContextFiles is set")
	}
	if snap := sess.projectSnapshot(); snap != "" {
		t.Fatalf("expected empty projectSnapshot() with NoProjectContextFiles=true, got %q", snap)
	}
	if rem := sess.fileTracker.OnFileRead(targetFile, "package main\n", 1000, cwd, []byte("package main\n"), true); rem != "" {
		t.Fatalf("expected nested project instructions disabled with NoProjectContextFiles=true, got %q", rem)
	}

	// PreparePrompt must not trigger docsearch recall / cache creation.
	prep, err := sess.PreparePrompt(context.Background(), []ai.UserContentBlock{ai.TextContent{Text: "UniqueNoProjectCtxMarker"}})
	if err != nil {
		t.Fatalf("PreparePrompt: %v", err)
	}
	if len(prep.messages) != 0 {
		t.Fatalf("expected zero docsearch recall messages with NoProjectContextFiles=true, got %+v", prep.messages)
	}
	time.Sleep(150 * time.Millisecond)
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero docsearch cache entries with NoProjectContextFiles=true, got %d", len(entries))
	}
}
