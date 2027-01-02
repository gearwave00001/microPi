package codingagent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	maxPluginSchemaBytes = 1 << 20 // 1 MiB
	maxPluginConfigBytes = 4 << 20 // 4 MiB
	maxPluginSettings    = 128
)

var pluginConfigWriteMu sync.Mutex

// PluginSettingsSchema describes a plugin's declarative settings manifest
// stored at <extDir>/settings.schema.json.
type PluginSettingsSchema struct {
	Version  int                  `json:"version"`
	Title    string               `json:"title"`
	File     string               `json:"file"`
	Settings []PluginSettingField `json:"settings"`
}

// PluginSettingField describes one typed setting inside a PluginSettingsSchema.
type PluginSettingField struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	Type        string   `json:"type"` // bool, choice, int, float, string, stringList
	Default     any      `json:"default"`
	Choices     []string `json:"choices,omitempty"`
	Min         *float64 `json:"min,omitempty"`
	Max         *float64 `json:"max,omitempty"`
}

// reservedPluginSettingsFiles names host-owned JSON files directly under
// <agentDir> that plugin settings schemas may not target.
var reservedPluginSettingsFiles = map[string]bool{
	"settings.json":     true,
	"auth.json":         true,
	"oauth.json":        true,
	"models.json":       true,
	"models-store.json": true,
	"keybindings.json":  true,
	"mcp.json":          true,
	"crashes.json":      true,
	"trust.json":        true,
}

var windowsReservedStems = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// ValidatePluginSettingsFile ensures a schema's target filename is a single
// base .json filename with no path separators, traversal segments, drive
// prefixes, null bytes, leading dot, reserved host name, or empty stem.
func ValidatePluginSettingsFile(name string) error {
	if name == "" || strings.TrimSpace(name) != name {
		return fmt.Errorf("invalid plugin settings file %q: must be a non-empty filename without surrounding whitespace", name)
	}
	if strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("invalid plugin settings file %q: contains null byte", name)
	}
	for _, r := range name {
		if r < 32 || r == 127 {
			return fmt.Errorf("invalid plugin settings file %q: control characters are not allowed", name)
		}
	}
	if strings.ContainsAny(name, `/\:`) {
		return fmt.Errorf("invalid plugin settings file %q: path separators are not allowed", name)
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("invalid plugin settings file %q: traversal segments are not allowed", name)
	}
	if filepath.IsAbs(name) || filepath.Base(name) != name {
		return fmt.Errorf("invalid plugin settings file %q: must be a single base filename", name)
	}
	if strings.HasPrefix(name, ".") {
		return fmt.Errorf("invalid plugin settings file %q: leading dot filenames are not allowed", name)
	}
	if !strings.HasSuffix(name, ".json") || name == ".json" {
		return fmt.Errorf("invalid plugin settings file %q: must end with .json and have a non-empty stem", name)
	}
	lower := strings.ToLower(name)
	stem := strings.TrimSuffix(lower, ".json")
	if windowsReservedStems[stem] {
		return fmt.Errorf("invalid plugin settings file %q: reserved device filename", name)
	}
	if reservedPluginSettingsFiles[lower] {
		return fmt.Errorf("invalid plugin settings file %q: reserved host configuration filename", name)
	}
	return nil
}

// readRegularFileBounded safely reads a regular non-symlink file up to maxBytes,
// guarding against symlink TOCTOU and blocking special files (FIFOs/devices).
func readRegularFileBounded(path string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("plugin file %q must not be a symlink", path)
	}
	if linfo.IsDir() {
		return nil, fmt.Errorf("plugin file %q is a directory", path)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("plugin file %q must be a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("plugin file %q changed or is not a regular file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("plugin file %q exceeds size limit (%d bytes)", path, maxBytes)
	}
	return raw, nil
}

// LoadPluginSettingsSchema reads and validates <extDir>/settings.schema.json.
func LoadPluginSettingsSchema(extDir string) (*PluginSettingsSchema, error) {
	schemaPath := filepath.Join(extDir, "settings.schema.json")
	raw, err := readRegularFileBounded(schemaPath, maxPluginSchemaBytes)
	if err != nil {
		return nil, err
	}
	var schema PluginSettingsSchema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("parse plugin settings schema %q: %w", schemaPath, err)
	}
	if len(schema.Settings) > maxPluginSettings {
		return nil, fmt.Errorf("plugin settings schema %q: too many settings (%d > %d)", schemaPath, len(schema.Settings), maxPluginSettings)
	}
	if schema.Version != 1 {
		return nil, fmt.Errorf("unsupported plugin settings schema version %d in %q (want 1)", schema.Version, schemaPath)
	}
	schema.Title = strings.TrimSpace(schema.Title)
	if schema.Title == "" {
		return nil, fmt.Errorf("plugin settings schema %q: title is required", schemaPath)
	}
	if err := ValidatePluginSettingsFile(schema.File); err != nil {
		return nil, fmt.Errorf("plugin settings schema %q: %w", schemaPath, err)
	}

	seenKeys := make(map[string]bool, len(schema.Settings))
	for i := range schema.Settings {
		f := &schema.Settings[i]
		f.Key = strings.TrimSpace(f.Key)
		if f.Key == "" || strings.ContainsAny(f.Key, " \t\r\n") {
			return nil, fmt.Errorf("plugin settings schema %q: field %d has invalid key %q", schemaPath, i, f.Key)
		}
		if seenKeys[f.Key] {
			return nil, fmt.Errorf("plugin settings schema %q: duplicate key %q", schemaPath, f.Key)
		}
		seenKeys[f.Key] = true
		if strings.TrimSpace(f.Label) == "" {
			f.Label = f.Key
		}
		if f.Min != nil && (math.IsNaN(*f.Min) || math.IsInf(*f.Min, 0)) {
			return nil, fmt.Errorf("plugin settings schema %q: field %q has invalid min", schemaPath, f.Key)
		}
		if f.Max != nil && (math.IsNaN(*f.Max) || math.IsInf(*f.Max, 0)) {
			return nil, fmt.Errorf("plugin settings schema %q: field %q has invalid max", schemaPath, f.Key)
		}
		if f.Min != nil && f.Max != nil && *f.Min > *f.Max {
			return nil, fmt.Errorf("plugin settings schema %q: field %q has min (%v) > max (%v)", schemaPath, f.Key, *f.Min, *f.Max)
		}
		if err := validatePluginFieldSpec(*f); err != nil {
			return nil, fmt.Errorf("plugin settings schema %q: field %q: %w", schemaPath, f.Key, err)
		}
	}
	return &schema, nil
}

func validatePluginFieldSpec(f PluginSettingField) error {
	switch f.Type {
	case "bool":
		if f.Default != nil {
			if _, ok := f.Default.(bool); !ok {
				return fmt.Errorf("default must be bool, got %T", f.Default)
			}
		}
	case "choice":
		if len(f.Choices) == 0 {
			return fmt.Errorf("choice field requires at least one choice")
		}
		if f.Default != nil {
			s, ok := f.Default.(string)
			if !ok || !slices.Contains(f.Choices, s) {
				return fmt.Errorf("default %v must be one of %v", f.Default, f.Choices)
			}
		}
	case "int":
		if f.Default != nil {
			n, err := parsePluginInt(f.Default)
			if err != nil {
				return fmt.Errorf("default: %w", err)
			}
			if err := checkPluginBounds(f, float64(n)); err != nil {
				return fmt.Errorf("default: %w", err)
			}
		}
	case "float":
		if f.Default != nil {
			v, err := parsePluginFloat(f.Default)
			if err != nil {
				return fmt.Errorf("default: %w", err)
			}
			if err := checkPluginBounds(f, v); err != nil {
				return fmt.Errorf("default: %w", err)
			}
		}
	case "string":
		if f.Default != nil {
			if _, ok := f.Default.(string); !ok {
				return fmt.Errorf("default must be string, got %T", f.Default)
			}
		}
	case "stringList":
		if f.Default != nil {
			if _, err := parsePluginStringList(f.Default); err != nil {
				return fmt.Errorf("default: %w", err)
			}
		}
	default:
		return fmt.Errorf("unsupported type %q", f.Type)
	}
	return nil
}

func readPluginConfigMap(path string) (map[string]any, error) {
	raw, err := readRegularFileBounded(path, maxPluginConfigBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil {
		return nil, fmt.Errorf("parse plugin config %q: %w", path, err)
	}
	if data == nil {
		return nil, fmt.Errorf("parse plugin config %q: expected JSON object", path)
	}
	return data, nil
}

func writePluginConfigMap(path string, data map[string]any) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("plugin config file %q must not be a symlink", path)
		}
		if info.IsDir() {
			return fmt.Errorf("plugin config file %q is a directory", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("plugin config file %q must be a regular file", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if data == nil {
		data = map[string]any{}
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// BuildPluginSettingsItems scans enabled extension directories for
// settings.schema.json manifests and builds typed /settings Tab 9 rows.
func BuildPluginSettingsItems(sm *SettingsManager) []upiSettingItem {
	if sm == nil {
		return nil
	}
	agentDir := strings.TrimSpace(sm.AgentDir())
	if agentDir == "" {
		agentDir = DefaultAgentDir()
	}

	var items []upiSettingItem
	seenDirs := map[string]bool{}
	claimedFiles := map[string]bool{}
	for _, rawDir := range sm.GetExtensionPaths() {
		dir := strings.TrimSpace(rawDir)
		if dir == "" {
			continue
		}
		cleanDir := filepath.Clean(dir)
		if seenDirs[cleanDir] {
			continue
		}
		seenDirs[cleanDir] = true

		schema, err := LoadPluginSettingsSchema(cleanDir)
		if err != nil {
			continue
		}
		fileKey := strings.ToLower(schema.File)
		if claimedFiles[fileKey] {
			continue
		}
		claimedFiles[fileKey] = true
		cfgPath := filepath.Join(agentDir, schema.File)
		for _, f := range schema.Settings {
			items = append(items, buildPluginSettingItem(schema, f, cfgPath))
		}
	}
	return items
}

func buildPluginSettingItem(schema *PluginSettingsSchema, f PluginSettingField, cfgPath string) upiSettingItem {
	defDisplay, defValue := formatAndNormalizePluginDefault(f)

	kind := upiSettingText
	var choices []string
	switch f.Type {
	case "bool":
		kind = upiSettingBool
	case "choice":
		kind = upiSettingChoice
		choices = slices.Clone(f.Choices)
	}

	desc := f.Description
	if f.Type == "int" || f.Type == "float" {
		if hint := formatBoundsHint(f); hint != "" {
			if desc != "" {
				desc += " "
			}
			desc += hint
		}
	}

	return upiSettingItem{
		ID:           "plugin-cfg-" + schema.File + "-" + f.Key,
		Category:     8,
		Label:        schema.Title + ": " + f.Label,
		JSONKey:      schema.File + "#" + f.Key,
		Description:  desc,
		DefaultValue: defDisplay,
		Kind:         kind,
		Choices:      choices,
		Get: func() string {
			m, err := readPluginConfigMap(cfgPath)
			if err != nil {
				return defDisplay
			}
			raw, ok := m[f.Key]
			if !ok || raw == nil {
				return defDisplay
			}
			formatted, ok := formatPluginFieldValue(f, raw)
			if !ok {
				return defDisplay
			}
			return formatted
		},
		Set: func(val string) error {
			parsed, err := parsePluginFieldInput(f, val)
			if err != nil {
				return err
			}
			pluginConfigWriteMu.Lock()
			defer pluginConfigWriteMu.Unlock()
			m, err := readPluginConfigMap(cfgPath)
			if err != nil {
				return err
			}
			m[f.Key] = parsed
			return writePluginConfigMap(cfgPath, m)
		},
		Reset: func() error {
			pluginConfigWriteMu.Lock()
			defer pluginConfigWriteMu.Unlock()
			m, err := readPluginConfigMap(cfgPath)
			if err != nil {
				return err
			}
			if list, ok := defValue.([]string); ok {
				m[f.Key] = slices.Clone(list)
			} else if defValue != nil {
				m[f.Key] = defValue
			} else {
				delete(m, f.Key)
			}
			return writePluginConfigMap(cfgPath, m)
		},
	}
}

func formatAndNormalizePluginDefault(f PluginSettingField) (display string, value any) {
	switch f.Type {
	case "bool":
		b, _ := f.Default.(bool)
		return boolSettingValue(b), b
	case "choice":
		s, ok := f.Default.(string)
		if !ok && len(f.Choices) > 0 {
			s = f.Choices[0]
		}
		return s, s
	case "int":
		if f.Default == nil {
			return "(unset)", nil
		}
		n, _ := parsePluginInt(f.Default)
		return strconv.FormatInt(n, 10), n
	case "float":
		if f.Default == nil {
			return "(unset)", nil
		}
		v, _ := parsePluginFloat(f.Default)
		return strconv.FormatFloat(v, 'g', -1, 64), v
	case "string":
		s, _ := f.Default.(string)
		return s, s
	case "stringList":
		list := []string{}
		if f.Default != nil {
			if parsed, err := parsePluginStringList(f.Default); err == nil {
				list = parsed
			}
		}
		return strings.Join(list, ", "), list
	default:
		return "", nil
	}
}

func formatPluginFieldValue(f PluginSettingField, raw any) (string, bool) {
	switch f.Type {
	case "bool":
		b, ok := raw.(bool)
		if !ok {
			return "", false
		}
		return boolSettingValue(b), true
	case "choice", "string":
		s, ok := raw.(string)
		if !ok {
			return "", false
		}
		return s, true
	case "int":
		n, err := parsePluginInt(raw)
		if err != nil {
			return "", false
		}
		return strconv.FormatInt(n, 10), true
	case "float":
		v, err := parsePluginFloat(raw)
		if err != nil {
			return "", false
		}
		return strconv.FormatFloat(v, 'g', -1, 64), true
	case "stringList":
		list, err := parsePluginStringList(raw)
		if err != nil {
			return "", false
		}
		return strings.Join(list, ", "), true
	default:
		return "", false
	}
}

func parsePluginFieldInput(f PluginSettingField, raw string) (any, error) {
	switch f.Type {
	case "bool":
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		default:
			return nil, fmt.Errorf("expected true or false, got %q", raw)
		}
	case "choice":
		if !slices.Contains(f.Choices, raw) {
			return nil, fmt.Errorf("value %q must be one of %v", raw, f.Choices)
		}
		return raw, nil
	case "int":
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("expected integer, got %q", raw)
		}
		if err := checkPluginBounds(f, float64(n)); err != nil {
			return nil, err
		}
		return n, nil
	case "float":
		v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("expected finite number, got %q", raw)
		}
		if err := checkPluginBounds(f, v); err != nil {
			return nil, err
		}
		return v, nil
	case "string":
		return raw, nil
	case "stringList":
		return parsePluginStringListInput(raw), nil
	default:
		return nil, fmt.Errorf("unsupported setting type %q", f.Type)
	}
}

func parsePluginInt(v any) (int64, error) {
	switch x := v.(type) {
	case int:
		return int64(x), nil
	case int64:
		return x, nil
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, nil
		}
		f, err := x.Float64()
		if err != nil {
			return 0, fmt.Errorf("expected integer, got %q", x)
		}
		return parsePluginInt(f)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
			return 0, fmt.Errorf("expected integer, got %v", x)
		}
		const maxExactInt = 1 << 53
		if x < -maxExactInt || x > maxExactInt {
			return 0, fmt.Errorf("integer out of exact range: %v", x)
		}
		return int64(x), nil
	default:
		return 0, fmt.Errorf("expected integer, got %T", v)
	}
}

func parsePluginFloat(v any) (float64, error) {
	switch x := v.(type) {
	case int:
		return float64(x), nil
	case int64:
		return float64(x), nil
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, fmt.Errorf("expected finite number, got %q", x)
		}
		return f, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, fmt.Errorf("expected finite number, got %v", x)
		}
		return x, nil
	default:
		return 0, fmt.Errorf("expected number, got %T", v)
	}
}

func parsePluginStringList(v any) ([]string, error) {
	var rawItems []string
	switch x := v.(type) {
	case []string:
		rawItems = x
	case []any:
		rawItems = make([]string, 0, len(x))
		for _, elem := range x {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("stringList element must be string, got %T", elem)
			}
			rawItems = append(rawItems, s)
		}
	default:
		return nil, fmt.Errorf("expected stringList array, got %T", v)
	}
	return normalizeStringList(rawItems), nil
}

func parsePluginStringListInput(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	return normalizeStringList(strings.Split(raw, ","))
}

func normalizeStringList(items []string) []string {
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func checkPluginBounds(f PluginSettingField, v float64) error {
	if f.Min != nil && v < *f.Min {
		return fmt.Errorf("value %v is below minimum %v", v, *f.Min)
	}
	if f.Max != nil && v > *f.Max {
		return fmt.Errorf("value %v exceeds maximum %v", v, *f.Max)
	}
	return nil
}

func formatBoundsHint(f PluginSettingField) string {
	switch {
	case f.Min != nil && f.Max != nil:
		return fmt.Sprintf("(range: %s..%s)", strconv.FormatFloat(*f.Min, 'g', -1, 64), strconv.FormatFloat(*f.Max, 'g', -1, 64))
	case f.Min != nil:
		return fmt.Sprintf("(min: %s)", strconv.FormatFloat(*f.Min, 'g', -1, 64))
	case f.Max != nil:
		return fmt.Sprintf("(max: %s)", strconv.FormatFloat(*f.Max, 'g', -1, 64))
	default:
		return ""
	}
}
