package micropiext

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// µPi: guards BuiltInExtensions (stock PiG + microPi) and `-builtin:<name>` opt-out resolution for DesktopResourceLoaderOptions.
func TestDesktopResourceLoaderOptionsHonorsDisablePatterns(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()

	opts := DesktopResourceLoaderOptions(cwd, agentDir)
	for _, want := range []string{"builtin:mcp", "builtin:subagents", "builtin:workflows", "builtin:ollama-cloud", "builtin:websearch"} {
		if !slices.Contains(opts.AdditionalExtensionPaths, want) {
			t.Fatalf("default paths %v missing %q", opts.AdditionalExtensionPaths, want)
		}
	}
	if len(opts.ExtensionFactories) != len(opts.AdditionalExtensionPaths) {
		t.Fatalf("factories=%d != paths=%d", len(opts.ExtensionFactories), len(opts.AdditionalExtensionPaths))
	}

	// Disable builtin:workflows via settings.json exclusion pattern.
	settings := `{"extensions": ["-builtin:workflows"]}`
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	opts2 := DesktopResourceLoaderOptions(cwd, agentDir)
	if slices.Contains(opts2.AdditionalExtensionPaths, "builtin:workflows") {
		t.Fatalf("expected builtin:workflows to be filtered out, got %v", opts2.AdditionalExtensionPaths)
	}
	if !slices.Contains(opts2.AdditionalExtensionPaths, "builtin:subagents") || !slices.Contains(opts2.AdditionalExtensionPaths, "builtin:mcp") {
		t.Fatalf("expected remaining builtins to stay enabled, got %v", opts2.AdditionalExtensionPaths)
	}
}
