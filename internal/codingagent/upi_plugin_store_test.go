package codingagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpiPluginStore_CloneDiscoverToggleAndPreserveOtherPaths(t *testing.T) {
	// Create a local fixture git repo mimicking Code000-211/microPi-Plugins.
	srcRepo := t.TempDir()
	for _, rel := range []string{"extensions/memory", "extensions/fastxiv", "extensions/custom-extra", "skills/lean-tdd"} {
		dir := filepath.Join(srcRepo, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# "+rel+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	manifest := `{"name":"micropi-plugins","pi":{"extensions":["./extensions/memory","./extensions/fastxiv"],"skills":["./skills"]}}`
	if err := os.WriteFile(filepath.Join(srcRepo, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"add", "."},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = srcRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}

	agentDir := t.TempDir()
	sm := NewSettingsManager(t.TempDir(), agentDir)
	if err := sm.SetExtraPath(srcRepo, "upi", "pluginRepoUrl"); err != nil {
		t.Fatal(err)
	}
	// Pre-populate an unrelated user extension that must survive toggling.
	if err := sm.SetExtensionPaths([]string{"/custom/my-ext"}); err != nil {
		t.Fatal(err)
	}

	// Before cloning: builtin catalog is shown and status is "not installed".
	before := DiscoverPluginCatalog(sm)
	if len(before) < 3 {
		t.Fatalf("expected >=3 builtin entries before clone, got %d", len(before))
	}
	if got := PluginEntryStatus(sm, before[0]); got != "not installed" {
		t.Fatalf("status before clone = %q, want not installed", got)
	}

	// Enabling memory automatically clones the repo and adds extensions/memory to settings.json.
	msg, err := SetPluginEntryEnabled(context.Background(), sm, before[0], true)
	if err != nil {
		t.Fatalf("SetPluginEntryEnabled(memory, true): %v", err)
	}
	if !strings.Contains(msg, "Enabled") || !IsPluginRepoInstalled(sm) {
		t.Fatalf("unexpected enable result: msg=%q installed=%v", msg, IsPluginRepoInstalled(sm))
	}
	if got := PluginEntryStatus(sm, before[0]); got != "enabled" {
		t.Fatalf("status after enable = %q, want enabled", got)
	}
	exts := sm.GetExtensionPaths()
	if len(exts) != 2 || exts[0] != "/custom/my-ext" {
		t.Fatalf("expected custom extension preserved + memory added, got %v", exts)
	}

	// After cloning, DiscoverPluginCatalog automatically discovers custom-extra too!
	after := DiscoverPluginCatalog(sm)
	foundExtra := false
	for _, e := range after {
		if e.RelPath == "extensions/custom-extra" {
			foundExtra = true
		}
	}
	if !foundExtra {
		t.Fatalf("expected dynamically discovered extensions/custom-extra in catalog: %+v", after)
	}

	// Disabling memory removes only memory, keeping /custom/my-ext intact.
	if _, err := SetPluginEntryEnabled(context.Background(), sm, before[0], false); err != nil {
		t.Fatalf("SetPluginEntryEnabled(memory, false): %v", err)
	}
	if got := PluginEntryStatus(sm, before[0]); got != "disabled" {
		t.Fatalf("status after disable = %q, want disabled", got)
	}
	exts = sm.GetExtensionPaths()
	if len(exts) != 1 || exts[0] != "/custom/my-ext" {
		t.Fatalf("expected only /custom/my-ext remaining, got %v", exts)
	}

	// Render Tab 9 (Extensions) in UpiSettingsMenu without panic and verify entries appear.
	menu := NewUpiSettingsMenu(nil, sm, func() int { return 24 }, func() {})
	menu.HandleInput("9")
	if menu.activeCat != 8 {
		t.Fatalf("expected activeCat=8 (Extensions) after pressing '9', got %d", menu.activeCat)
	}
	var plain []string
	for _, line := range menu.Render(108) {
		plain = append(plain, ansiStripRe.ReplaceAllString(line, ""))
	}
	rendered := strings.Join(plain, "\n")
	if !strings.Contains(rendered, "Sync / Update plugin repo") || !strings.Contains(rendered, "Extension: memory") || !strings.Contains(rendered, "Extension: custom-extra") {
		t.Fatalf("expected Extensions tab entries in render:\n%s", rendered)
	}
	t.Logf("=== /settings TAB 9: EXTENSIONS ===\n%s", rendered)
}

// µPi: guards immediate missing-Go warning when enabling a go.mod extension in Tab 9.
func TestUpiPluginStore_MissingGoToolchainWarning(t *testing.T) {
	agentDir := t.TempDir()
	sm := NewSettingsManager(t.TempDir(), agentDir)
	repoDir := PluginRepoDir(sm)

	for _, rel := range []string{"extensions/go-ext", "extensions/plain-ext", "skills/go-skill"} {
		if err := os.MkdirAll(filepath.Join(repoDir, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "package.json"), []byte(`{"name":"micropi-plugins"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, goModRel := range []string{"extensions/go-ext/go.mod", "skills/go-skill/go.mod"} {
		if err := os.WriteFile(filepath.Join(repoDir, goModRel), []byte("module example.com/test\n\ngo 1.26\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	origHook := resolveGoToolchain
	t.Cleanup(func() { resolveGoToolchain = origHook })

	goExt := UpiPluginEntry{ID: "go-ext", Name: "Extension: go-ext", Kind: UpiPluginKindExtension, RelPath: "extensions/go-ext"}
	plainExt := UpiPluginEntry{ID: "plain-ext", Name: "Extension: plain-ext", Kind: UpiPluginKindExtension, RelPath: "extensions/plain-ext"}
	goSkill := UpiPluginEntry{ID: "go-skill", Name: "Skills: go-skill", Kind: UpiPluginKindSkillPack, RelPath: "skills/go-skill"}

	// Missing Go toolchain warns non-fatally for go.mod extensions only.
	resolveGoToolchain = func() error { return exec.ErrNotFound }

	msg, err := SetPluginEntryEnabled(context.Background(), sm, goExt, true)
	if err != nil {
		t.Fatalf("SetPluginEntryEnabled(go-ext, true): %v", err)
	}
	wantWarn := "Enabled Extension: go-ext — Go toolchain missing/outdated; run 'upi setup go' before /reload"
	if msg != wantWarn {
		t.Fatalf("msg = %q, want %q", msg, wantWarn)
	}
	if got := PluginEntryStatus(sm, goExt); got != "enabled" {
		t.Fatalf("go-ext status = %q, want enabled (warning must be non-fatal)", got)
	}

	msg, err = SetPluginEntryEnabled(context.Background(), sm, plainExt, true)
	if err != nil {
		t.Fatalf("SetPluginEntryEnabled(plain-ext, true): %v", err)
	}
	if msg != "Enabled Extension: plain-ext — run /reload to apply live" {
		t.Fatalf("plain-ext msg = %q, want no Go warning", msg)
	}

	msg, err = SetPluginEntryEnabled(context.Background(), sm, goSkill, true)
	if err != nil {
		t.Fatalf("SetPluginEntryEnabled(go-skill, true): %v", err)
	}
	if msg != "Enabled Skills: go-skill — run /reload to apply live" {
		t.Fatalf("go-skill msg = %q, want no Go warning", msg)
	}

	// Present Go toolchain emits the normal enabled message even for go.mod extensions.
	resolveGoToolchain = func() error { return nil }
	msg, err = SetPluginEntryEnabled(context.Background(), sm, goExt, true)
	if err != nil {
		t.Fatalf("SetPluginEntryEnabled(go-ext, true) with Go: %v", err)
	}
	if msg != "Enabled Extension: go-ext — run /reload to apply live" {
		t.Fatalf("go-ext with Go msg = %q, want no warning", msg)
	}
}
