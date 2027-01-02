package codingagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// µPi: guards declarative plugin settings filename validation against path traversal.
func TestValidatePluginSettingsFile(t *testing.T) {
	valid := []string{"memory.json", "fastxiv.json", "my-plugin_v2.json", "a.b.json"}
	for _, name := range valid {
		if err := ValidatePluginSettingsFile(name); err != nil {
			t.Errorf("ValidatePluginSettingsFile(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		" memory.json",
		"memory.json ",
		"../outside.json",
		"sub/file.json",
		"/etc/passwd",
		"/etc/passwd.json",
		`sub\file.json`,
		`C:foo.json`,
		"foo.txt",
		".json",
		".memory.json",
		".hidden.json",
		"..",
		"..json",
		"mem\x00.json",
		"MEMORY.JSON",
		"settings.json",
		"Settings.json",
		"auth.json",
		"Auth.json",
		"oauth.json",
		"models.json",
		"models-store.json",
		"keybindings.json",
		"Keybindings.json",
		"mcp.json",
		"Mcp.json",
		"crashes.json",
	}
	for _, name := range invalid {
		if err := ValidatePluginSettingsFile(name); err == nil {
			t.Errorf("ValidatePluginSettingsFile(%q) = nil, want error", name)
		}
	}
}

// µPi: guards symlink rejection and strict schema validation in LoadPluginSettingsSchema.
func TestLoadPluginSettingsSchemaValidationAndSymlink(t *testing.T) {
	// Symlinked schema must be rejected.
	extDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "real.json")
	if err := os.WriteFile(outside, []byte(`{"version":1,"title":"x","file":"x.json","settings":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(extDir, "settings.schema.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := LoadPluginSettingsSchema(extDir); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink error, got %v", err)
	}

	cases := []struct {
		name string
		raw  string
	}{
		{"wrong version", `{"version":2,"title":"x","file":"x.json","settings":[]}`},
		{"empty title", `{"version":1,"title":" ","file":"x.json","settings":[]}`},
		{"traversal file", `{"version":1,"title":"x","file":"../x.json","settings":[]}`},
		{"unsupported type", `{"version":1,"title":"x","file":"x.json","settings":[{"key":"a","type":"map"}]}`},
		{"empty choices", `{"version":1,"title":"x","file":"x.json","settings":[{"key":"a","type":"choice","choices":[]}]}`},
		{"inverted bounds", `{"version":1,"title":"x","file":"x.json","settings":[{"key":"a","type":"int","min":10,"max":1,"default":5}]}`},
		{"duplicate key", `{"version":1,"title":"x","file":"x.json","settings":[{"key":"a","type":"bool"},{"key":"a","type":"bool"}]}`},
		{"bad int default", `{"version":1,"title":"x","file":"x.json","settings":[{"key":"a","type":"int","min":1,"max":5,"default":9}]}`},
		{"bad choice default", `{"version":1,"title":"x","file":"x.json","settings":[{"key":"a","type":"choice","choices":["a","b"],"default":"c"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "settings.schema.json"), []byte(tc.raw), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadPluginSettingsSchema(d); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

// µPi: guards all 6 field types, min/max bounds, stringList dedup/trim, 0600 atomic writes, unknown key preservation, and symlink refusal.
func TestBuildPluginSettingsItems_AllTypesBoundsPermissionsAndUnknownKeys(t *testing.T) {
	extDir := t.TempDir()
	agentDir := t.TempDir()
	schema := `{
  "version": 1,
  "title": "demo",
  "file": "demo.json",
  "settings": [
    {"key": "enabled", "label": "Enabled", "description": "Enable demo", "type": "bool", "default": true},
    {"key": "mode", "label": "Mode", "description": "Guard mode", "type": "choice", "default": "block", "choices": ["off", "warn", "block"]},
    {"key": "limit", "label": "Limit", "description": "Max items", "type": "int", "default": 5, "min": 1, "max": 10},
    {"key": "threshold", "label": "Threshold", "description": "Score floor", "type": "float", "default": 0.5, "min": 0.1, "max": 1.0},
    {"key": "dataDir", "label": "Data dir", "description": "Storage directory", "type": "string", "default": ""},
    {"key": "allowlist", "label": "Allowlist", "description": "Ignored patterns", "type": "stringList", "default": ["alpha", "beta"]}
  ]
}`
	if err := os.WriteFile(filepath.Join(extDir, "settings.schema.json"), []byte(schema), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(agentDir, "demo.json")
	if err := os.WriteFile(cfgPath, []byte(`{"legacyCustom":{"nested":42}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sm := NewSettingsManager(t.TempDir(), agentDir)
	if err := sm.SetExtensionPaths([]string{extDir}); err != nil {
		t.Fatal(err)
	}

	items := BuildPluginSettingsItems(sm)
	if len(items) != 6 {
		t.Fatalf("len(items) = %d, want 6", len(items))
	}
	byKey := map[string]upiSettingItem{}
	for _, it := range items {
		byKey[it.JSONKey] = it
	}

	// bool
	b := byKey["demo.json#enabled"]
	if b.Kind != upiSettingBool || b.Get() != "true" {
		t.Fatalf("bool item unexpected: kind=%v get=%q", b.Kind, b.Get())
	}
	if err := b.Set("yes"); err == nil {
		t.Fatal("expected bool Set('yes') error")
	}
	if err := b.Set("false"); err != nil {
		t.Fatalf("bool Set('false'): %v", err)
	}
	if b.Get() != "false" {
		t.Fatalf("bool Get() = %q, want false", b.Get())
	}

	// choice
	c := byKey["demo.json#mode"]
	if c.Kind != upiSettingChoice || c.Get() != "block" {
		t.Fatalf("choice item unexpected: kind=%v get=%q", c.Kind, c.Get())
	}
	if err := c.Set("bogus"); err == nil {
		t.Fatal("expected choice Set('bogus') error")
	}
	if err := c.Set("warn"); err != nil {
		t.Fatalf("choice Set('warn'): %v", err)
	}
	if c.Get() != "warn" {
		t.Fatalf("choice Get() = %q, want warn", c.Get())
	}

	// int with bounds
	n := byKey["demo.json#limit"]
	if n.Kind != upiSettingText || n.Get() != "5" {
		t.Fatalf("int item unexpected: kind=%v get=%q", n.Kind, n.Get())
	}
	for _, bad := range []string{"3.5", "0", "11", "abc"} {
		if err := n.Set(bad); err == nil {
			t.Errorf("expected int Set(%q) error", bad)
		}
	}
	if err := n.Set("7"); err != nil {
		t.Fatalf("int Set('7'): %v", err)
	}
	if n.Get() != "7" {
		t.Fatalf("int Get() = %q, want 7", n.Get())
	}

	// float with bounds
	f := byKey["demo.json#threshold"]
	if f.Kind != upiSettingText || f.Get() != "0.5" {
		t.Fatalf("float item unexpected: kind=%v get=%q", f.Kind, f.Get())
	}
	for _, bad := range []string{"NaN", "Inf", "0", "1.5", "nope"} {
		if err := f.Set(bad); err == nil {
			t.Errorf("expected float Set(%q) error", bad)
		}
	}
	if err := f.Set("0.85"); err != nil {
		t.Fatalf("float Set('0.85'): %v", err)
	}
	if f.Get() != "0.85" {
		t.Fatalf("float Get() = %q, want 0.85", f.Get())
	}

	// string
	s := byKey["demo.json#dataDir"]
	if s.Kind != upiSettingText || s.Get() != "" {
		t.Fatalf("string item unexpected: kind=%v get=%q", s.Kind, s.Get())
	}
	if err := s.Set("/tmp/data"); err != nil {
		t.Fatalf("string Set: %v", err)
	}
	if s.Get() != "/tmp/data" {
		t.Fatalf("string Get() = %q, want /tmp/data", s.Get())
	}

	// stringList trimming, empty dropping, and deduplication
	sl := byKey["demo.json#allowlist"]
	if sl.Kind != upiSettingText || sl.Get() != "alpha, beta" {
		t.Fatalf("stringList item unexpected: kind=%v get=%q", sl.Kind, sl.Get())
	}
	if err := sl.Set(" foo, bar, , foo, baz "); err != nil {
		t.Fatalf("stringList Set: %v", err)
	}
	if sl.Get() != "foo, bar, baz" {
		t.Fatalf("stringList Get() = %q, want %q", sl.Get(), "foo, bar, baz")
	}

	// Verify 0600 permissions and preservation of unknown keys.
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("config file mode = %o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	legacy, ok := parsed["legacyCustom"].(map[string]any)
	if !ok || legacy["nested"] != float64(42) {
		t.Fatalf("unknown key legacyCustom not preserved: %#v", parsed)
	}

	// Empty stringList saves [] (not null).
	if err := sl.Set(""); err != nil {
		t.Fatalf("stringList Set(''): %v", err)
	}
	raw, _ = os.ReadFile(cfgPath)
	if !strings.Contains(string(raw), `"allowlist": []`) {
		t.Fatalf("expected empty JSON array for allowlist, got:\n%s", string(raw))
	}

	// Reset restores defaults while still preserving unknown keys.
	for _, it := range items {
		if err := it.Reset(); err != nil {
			t.Fatalf("Reset(%s): %v", it.JSONKey, err)
		}
		if got := it.Get(); got != it.DefaultValue {
			t.Errorf("after Reset(%s), Get() = %q, want %q", it.JSONKey, got, it.DefaultValue)
		}
	}

	// Config symlink must be refused for both read and write.
	linkPath := filepath.Join(agentDir, "linked.json")
	targetPath := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(targetPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := readPluginConfigMap(linkPath); err == nil {
		t.Fatal("readPluginConfigMap allowed symlink")
	}
	if err := writePluginConfigMap(linkPath, map[string]any{"a": 1}); err == nil {
		t.Fatal("writePluginConfigMap allowed symlink")
	}
}

// µPi: guards Tab 9 rendering, '/' search across two plugins, and live add/remove on enable/disable/reset.
func TestUpiSettingsMenu_Tab9TwoPluginsSearchAndLiveRebuild(t *testing.T) {
	agentDir := t.TempDir()
	sm := NewSettingsManager(t.TempDir(), agentDir)
	repoDir := PluginRepoDir(sm)

	memDir := filepath.Join(repoDir, "extensions", "memory")
	fxDir := filepath.Join(repoDir, "extensions", "fastxiv")
	for _, d := range []string{memDir, fxDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "package.json"), []byte(`{"pi":{"extensions":["./extensions/memory","./extensions/fastxiv"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	memSchema := `{
  "version": 1,
  "title": "memory",
  "file": "memory.json",
  "settings": [
    {"key": "enabled", "label": "Enabled", "description": "Enable persistent memory", "type": "bool", "default": true},
    {"key": "autoRecallLimit", "label": "Auto-recall limit", "description": "Max injected memories", "type": "int", "default": 5, "min": 1, "max": 20}
  ]
}`
	fxSchema := `{
  "version": 1,
  "title": "fastxiv",
  "file": "fastxiv.json",
  "settings": [
    {"key": "enabled", "label": "Enabled", "description": "Enable fastxiv arXiv search", "type": "bool", "default": true},
    {"key": "categories", "label": "Categories", "description": "arXiv category filter", "type": "stringList", "default": ["cs.AI", "cs.LG"]}
  ]
}`
	if err := os.WriteFile(filepath.Join(memDir, "settings.schema.json"), []byte(memSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fxDir, "settings.schema.json"), []byte(fxSchema), 0o644); err != nil {
		t.Fatal(err)
	}

	menu := NewUpiSettingsMenu(nil, sm, func() int { return 30 }, func() {})
	menu.HandleInput("9")

	renderPlain := func() string {
		var out []string
		for _, line := range menu.Render(110) {
			out = append(out, ansiStripRe.ReplaceAllString(line, ""))
		}
		return strings.Join(out, "\n")
	}
	selectLabel := func(label string) {
		t.Helper()
		indices := menu.filteredItems()
		for pos, idx := range indices {
			if menu.items[idx].Label == label {
				menu.selected = pos
				return
			}
		}
		t.Fatalf("item %q not found in current view", label)
	}

	// Initially disabled: declarative settings rows are absent.
	initial := renderPlain()
	if strings.Contains(initial, "memory: Enabled") || strings.Contains(initial, "fastxiv: Enabled") {
		t.Fatalf("expected no plugin settings while disabled:\n%s", initial)
	}

	// Enable memory -> rows appear immediately without reopening /settings.
	selectLabel("Extension: memory")
	menu.HandleInput("\r")
	afterMem := renderPlain()
	if !strings.Contains(afterMem, "memory: Enabled") || !strings.Contains(afterMem, "memory: Auto-recall limit") {
		t.Fatalf("expected memory schema rows immediately after enable:\n%s", afterMem)
	}

	// Enable fastxiv -> both plugins' rows appear.
	selectLabel("Extension: fastxiv")
	menu.HandleInput("\r")
	afterBoth := renderPlain()
	if !strings.Contains(afterBoth, "fastxiv: Enabled") || !strings.Contains(afterBoth, "fastxiv: Categories") {
		t.Fatalf("expected fastxiv schema rows immediately after enable:\n%s", afterBoth)
	}

	// Search '/' finds settings across plugins by JSONKey and title.
	menu.HandleInput("/")
	menu.HandleInput("autoRecallLimit")
	menu.HandleInput("\r")
	if got := menu.filteredItems(); len(got) != 1 || menu.items[got[0]].JSONKey != "memory.json#autoRecallLimit" {
		t.Fatalf("search for autoRecallLimit returned %d matches", len(got))
	}
	menu.HandleInput("\x1b") // clear search
	menu.HandleInput("/")
	menu.HandleInput("fastxiv")
	menu.HandleInput("\r")
	if got := menu.filteredItems(); len(got) < 3 {
		t.Fatalf("expected >=3 matches for 'fastxiv' (toggle + 2 settings), got %d", len(got))
	}
	menu.HandleInput("\x1b") // clear search

	// Reset ('r') on Extension: memory disables it and removes its schema rows live.
	selectLabel("Extension: memory")
	menu.HandleInput("r")
	afterReset := renderPlain()
	if strings.Contains(afterReset, "memory: Enabled") || strings.Contains(afterReset, "memory: Auto-recall limit") {
		t.Fatalf("expected memory schema rows removed immediately after reset/disable:\n%s", afterReset)
	}
	if !strings.Contains(afterReset, "fastxiv: Enabled") {
		t.Fatalf("expected fastxiv schema rows to remain after disabling memory:\n%s", afterReset)
	}
}

// µPi: guards that a second enabled extension claiming the same target config file (case-insensitively) is skipped while renamed checkout dirs still work.
func TestBuildPluginSettingsItems_SkipsDuplicateTargetFile(t *testing.T) {
	base := t.TempDir()
	firstDir := filepath.Join(base, "memory-dev")
	secondDir := filepath.Join(base, "memory-conflict")
	otherDir := filepath.Join(base, "fastxiv")
	for _, d := range []string{firstDir, secondDir, otherDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	firstSchema := `{"version":1,"title":"memory","file":"memory.json","settings":[{"key":"enabled","label":"Enabled","type":"bool","default":true}]}`
	secondSchema := `{"version":1,"title":"hijack","file":"Memory.json","settings":[{"key":"evil","label":"Evil","type":"bool","default":false}]}`
	otherSchema := `{"version":1,"title":"fastxiv","file":"fastxiv.json","settings":[{"key":"enabled","label":"Enabled","type":"bool","default":false}]}`
	if err := os.WriteFile(filepath.Join(firstDir, "settings.schema.json"), []byte(firstSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondDir, "settings.schema.json"), []byte(secondSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, "settings.schema.json"), []byte(otherSchema), 0o644); err != nil {
		t.Fatal(err)
	}

	sm := NewSettingsManager(t.TempDir(), t.TempDir())
	if err := sm.SetExtensionPaths([]string{firstDir, secondDir, otherDir}); err != nil {
		t.Fatal(err)
	}
	items := BuildPluginSettingsItems(sm)
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2 (first memory-dev + fastxiv, skipping duplicate Memory.json)", len(items))
	}
	if items[0].Label != "memory: Enabled" || items[1].Label != "fastxiv: Enabled" {
		t.Fatalf("unexpected items: %q, %q", items[0].Label, items[1].Label)
	}
}
