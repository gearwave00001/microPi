package codingagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/internal/toolchain"
)

const DefaultPluginRepoURL = "https://github.com/Code000-211/microPi-Plugins.git"

// UpiPluginKind distinguishes extensions (loaded via settings.extensions) from
// skill packs (loaded via settings.skills).
type UpiPluginKind string

const (
	UpiPluginKindExtension UpiPluginKind = "extension"
	UpiPluginKindSkillPack UpiPluginKind = "skills"
)

// UpiPluginEntry describes one installable/toggleable entry from the microPi-Plugins repository.
type UpiPluginEntry struct {
	ID          string
	Name        string
	Kind        UpiPluginKind
	RelPath     string // relative path inside the plugin repo (e.g. "extensions/memory", "skills")
	Description string
}

// builtinPluginCatalog is shown before the plugin repo has been cloned locally so users
// can install and enable official plugins with a single Enter press.
var builtinPluginCatalog = []UpiPluginEntry{
	{
		ID:          "memory",
		Name:        "Extension: memory",
		Kind:        UpiPluginKindExtension,
		RelPath:     "extensions/memory",
		Description: "Persistent SQLite FTS5 cross-session memory extension from microPi-Plugins.",
	},
	{
		ID:          "fastxiv",
		Name:        "Extension: fastxiv",
		Kind:        UpiPluginKindExtension,
		RelPath:     "extensions/fastxiv",
		Description: "Fast local arXiv paper search and retrieval extension from microPi-Plugins.",
	},
	{
		ID:          "skills-lean",
		Name:        "Skills: lean-* (pack)",
		Kind:        UpiPluginKindSkillPack,
		RelPath:     "skills",
		Description: "Lean-driven development skills pack (lean-arch, lean-debug, lean-grill, lean-implement, lean-review, lean-tdd, lean-tickets).",
	},
}

// PluginRepoURL returns the configured plugin repository URL (or DefaultPluginRepoURL).
func PluginRepoURL(sm *SettingsManager) string {
	if sm != nil {
		if u := strings.TrimSpace(sm.GetExtraString("", "upi", "pluginRepoUrl")); u != "" {
			return u
		}
	}
	return DefaultPluginRepoURL
}

// PluginRepoDir returns the local directory where the plugin repository is cloned
// (<agentDir>/plugins/microPi-Plugins).
func PluginRepoDir(sm *SettingsManager) string {
	base := ""
	if sm != nil {
		base = strings.TrimSpace(sm.AgentDir())
	}
	if base == "" {
		base = DefaultAgentDir()
	}
	return filepath.Join(base, "plugins", "microPi-Plugins")
}

// IsPluginRepoInstalled reports whether the plugin repository exists locally.
func IsPluginRepoInstalled(sm *SettingsManager) bool {
	repoDir := PluginRepoDir(sm)
	if info, err := os.Stat(repoDir); err != nil || !info.IsDir() {
		return false
	}
	// Require either .git or package.json to consider it a valid checkout.
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(repoDir, "package.json")); err == nil {
		return true
	}
	return false
}

// SyncPluginRepo clones the plugin repository if missing, or fast-forward pulls updates if present.
func SyncPluginRepo(ctx context.Context, sm *SettingsManager) (string, error) {
	repoDir := PluginRepoDir(sm)
	repoURL := PluginRepoURL(sm)

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err == nil {
		cmd := exec.CommandContext(runCtx, "git", "-C", repoDir, "pull", "--ff-only")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git pull failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		summary := strings.TrimSpace(string(out))
		if strings.Contains(summary, "Already up to date") {
			return "Plugin repo already up to date", nil
		}
		return "Updated plugin repo from " + repoURL, nil
	}

	if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
		return "", fmt.Errorf("create plugins dir: %w", err)
	}
	cmd := exec.CommandContext(runCtx, "git", "clone", "--depth", "1", repoURL, repoDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git clone failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return "Installed plugin repo into " + repoDir, nil
}

type pluginPackageManifest struct {
	Pi struct {
		Extensions []string `json:"extensions"`
		Skills     []string `json:"skills"`
	} `json:"pi"`
}

// DiscoverPluginCatalog returns all extensions and skill packs in the local plugin repo
// (reading package.json and scanning extensions/*), or falls back to builtinPluginCatalog
// when the repo has not been cloned yet.
func DiscoverPluginCatalog(sm *SettingsManager) []UpiPluginEntry {
	repoDir := PluginRepoDir(sm)
	if !IsPluginRepoInstalled(sm) {
		return slices.Clone(builtinPluginCatalog)
	}

	knownDesc := make(map[string]string, len(builtinPluginCatalog))
	knownName := make(map[string]string, len(builtinPluginCatalog))
	for _, b := range builtinPluginCatalog {
		knownDesc[filepath.Clean(b.RelPath)] = b.Description
		knownName[filepath.Clean(b.RelPath)] = b.Name
	}

	var entries []UpiPluginEntry
	seen := map[string]bool{}
	addEntry := func(kind UpiPluginKind, rel string) {
		rel = filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			return
		}
		key := string(kind) + ":" + rel
		if seen[key] {
			return
		}
		abs := filepath.Join(repoDir, filepath.FromSlash(rel))
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			return
		}
		seen[key] = true
		base := filepath.Base(rel)
		name := knownName[rel]
		if name == "" {
			if kind == UpiPluginKindSkillPack {
				name = "Skills: " + base
			} else {
				name = "Extension: " + base
			}
		}
		desc := knownDesc[rel]
		if desc == "" {
			if kind == UpiPluginKindSkillPack {
				desc = fmt.Sprintf("Skill pack from microPi-Plugins (%s).", rel)
			} else {
				desc = fmt.Sprintf("Extension from microPi-Plugins (%s).", rel)
			}
		}
		entries = append(entries, UpiPluginEntry{
			ID:          strings.ReplaceAll(rel, "/", "-"),
			Name:        name,
			Kind:        kind,
			RelPath:     rel,
			Description: desc,
		})
	}

	// 1. Read package.json pi.extensions & pi.skills if present.
	if raw, err := os.ReadFile(filepath.Join(repoDir, "package.json")); err == nil {
		var manifest pluginPackageManifest
		if json.Unmarshal(raw, &manifest) == nil {
			for _, ext := range manifest.Pi.Extensions {
				addEntry(UpiPluginKindExtension, ext)
			}
			for _, sk := range manifest.Pi.Skills {
				addEntry(UpiPluginKindSkillPack, sk)
			}
		}
	}

	// 2. Also scan extensions/* so newly added extensions appear automatically.
	if dirs, err := os.ReadDir(filepath.Join(repoDir, "extensions")); err == nil {
		for _, d := range dirs {
			if d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
				addEntry(UpiPluginKindExtension, filepath.Join("extensions", d.Name()))
			}
		}
	}
	if len(entries) == 0 {
		return slices.Clone(builtinPluginCatalog)
	}
	return entries
}

// PluginEntryAbsPath returns the absolute local path for a plugin entry.
func PluginEntryAbsPath(sm *SettingsManager, entry UpiPluginEntry) string {
	return filepath.Join(PluginRepoDir(sm), filepath.FromSlash(entry.RelPath))
}

func pathListContains(paths []string, target string) bool {
	cleanTarget := filepath.Clean(target)
	for _, p := range paths {
		if filepath.Clean(strings.TrimSpace(p)) == cleanTarget {
			return true
		}
	}
	return false
}

// PluginEntryStatus returns "enabled", "disabled", or "not installed".
func PluginEntryStatus(sm *SettingsManager, entry UpiPluginEntry) string {
	abs := PluginEntryAbsPath(sm, entry)
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return "not installed"
	}
	if sm == nil {
		return "disabled"
	}
	var configured []string
	if entry.Kind == UpiPluginKindSkillPack {
		configured = sm.GetSkillPaths()
	} else {
		configured = sm.GetExtensionPaths()
	}
	if pathListContains(configured, abs) {
		return "enabled"
	}
	return "disabled"
}

// SetPluginEntryEnabled enables or disables entry in global settings.json (preserving
// all other user-configured extension/skill paths). When enabling a not-yet-installed
// entry, it clones the plugin repo automatically first.
func SetPluginEntryEnabled(ctx context.Context, sm *SettingsManager, entry UpiPluginEntry, enable bool) (string, error) {
	if sm == nil {
		return "", fmt.Errorf("settings manager unavailable")
	}
	abs := PluginEntryAbsPath(sm, entry)
	if enable {
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			if _, syncErr := SyncPluginRepo(ctx, sm); syncErr != nil {
				return "", syncErr
			}
			if info, err := os.Stat(abs); err != nil || !info.IsDir() {
				return "", fmt.Errorf("plugin path %q not found in repository", entry.RelPath)
			}
		}
	}

	var current []string
	if entry.Kind == UpiPluginKindSkillPack {
		current = sm.GetGlobalSettings().Skills
	} else {
		current = sm.GetGlobalSettings().Extensions
	}

	cleanTarget := filepath.Clean(abs)
	next := make([]string, 0, len(current)+1)
	already := false
	for _, p := range current {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if filepath.Clean(trimmed) == cleanTarget {
			already = true
			if enable {
				next = append(next, cleanTarget)
			}
			continue
		}
		next = append(next, trimmed)
	}
	if enable && !already {
		next = append(next, cleanTarget)
	}
	if len(next) == 0 {
		next = nil
	}

	var err error
	if entry.Kind == UpiPluginKindSkillPack {
		err = sm.SetSkillPaths(next)
	} else {
		err = sm.SetExtensionPaths(next)
	}
	if err != nil {
		return "", err
	}
	if enable {
		// µPi: warn immediately when enabling a Go extension on a machine without a usable Go toolchain.
		if entry.Kind == UpiPluginKindExtension {
			if info, statErr := os.Stat(filepath.Join(abs, "go.mod")); statErr == nil && !info.IsDir() {
				if err := resolveGoToolchain(); err != nil {
					remedy := "run 'upi setup go'"
					if runtime.GOOS == "android" {
						remedy = "run 'pkg install golang'"
					}
					return fmt.Sprintf("Enabled %s — Go toolchain missing/outdated; %s before /reload", entry.Name, remedy), nil
				}
			}
		}
		return fmt.Sprintf("Enabled %s — run /reload to apply live", entry.Name), nil
	}
	return fmt.Sprintf("Disabled %s — run /reload to apply live", entry.Name), nil
}

// µPi: injectable Go toolchain check hook for deterministic unit testing.
var resolveGoToolchain = func() error {
	tc, err := toolchain.ResolveGo()
	if err != nil {
		return err
	}
	if tc.BelowFloor() {
		return fmt.Errorf("%s", tc.FloorRemedy())
	}
	return nil
}
