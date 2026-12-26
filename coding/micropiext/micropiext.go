// Package micropiext bundles microPi's native built-in Go extensions (builtin:subagents,
// builtin:workflows) for embedding by cmd/upi and microPi-Desktop (upi-daemon), while keeping
// PiG's stock coding/cli built-in list untouched for Pi parity tests.
package micropiext

import (
	"os"
	"path/filepath"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/chatrecallext"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/builtin"
	"github.com/MichaelKinsy/PiG/coding/fastxivext"
	"github.com/MichaelKinsy/PiG/coding/memoryext"
	"github.com/MichaelKinsy/PiG/coding/ollamacloudext"
	"github.com/MichaelKinsy/PiG/coding/radianceext"
	"github.com/MichaelKinsy/PiG/coding/snapshotext"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/coding/websearchext"
	"github.com/MichaelKinsy/PiG/coding/workflows"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/packagemanager"
)

// BuiltInNames lists microPi's native built-in extension identifiers in load order.
var BuiltInNames = []string{
	subagents.ExtensionName,
	workflows.ExtensionName,
	memoryext.ExtensionName,
	radianceext.ExtensionName,
	fastxivext.ExtensionName,
	ollamacloudext.ExtensionName,
	websearchext.ExtensionName,
	chatrecallext.ExtensionName,
	snapshotext.ExtensionName,
}

// BuiltInExtensions returns microPi's native built-in extension factories for cli.MainOptions
// and DefaultResourceLoaderOptions.
func BuiltInExtensions() []extension.InlineExtension {
	return []extension.InlineExtension{
		subagents.InlineExtension(),
		workflows.InlineExtension(),
		memoryext.InlineExtension(),
		radianceext.InlineExtension(),
		fastxivext.InlineExtension(),
		ollamacloudext.InlineExtension(),
		websearchext.InlineExtension(),
		chatrecallext.InlineExtension(),
		snapshotext.InlineExtension(),
	}
}

// DesktopResourceLoaderOptions returns DefaultResourceLoaderOptions enabling both PiG's stock
// built-in extensions (codemode, tool-search, mcp) and microPi's native built-ins (subagents,
// workflows) in microPi-Desktop while honoring `-builtin:*` exclusions in global or project settings.json.
func DesktopResourceLoaderOptions(cwd, agentDir string) *coding.DefaultResourceLoaderOptions {
	if agentDir == "" {
		agentDir = coding.DefaultAgentDir()
	}
	var opts builtin.Options
	if cacheDir, err := os.UserCacheDir(); err == nil {
		opts.ConfigureCodemode(filepath.Join(cacheDir, "micropi", "wazero"))
	}
	opts.ConfigureMcp(agentDir, codingagent.ConfigDirName(), nil, nil)

	stockEntries := builtin.All(opts)
	allNames := make([]string, 0, len(stockEntries)+len(BuiltInNames))
	allFactories := make([]extension.InlineExtension, 0, len(stockEntries)+len(BuiltInNames))
	for _, entry := range stockEntries {
		allNames = append(allNames, entry.Name)
		allFactories = append(allFactories, extension.NamedInlineExtension{
			Name:        entry.Name,
			Factory:     entry.Factory,
			Replaceable: entry.Replaceable,
			Builtin:     true,
		})
	}
	allNames = append(allNames, BuiltInNames...)
	allFactories = append(allFactories, BuiltInExtensions()...)

	sm := codingagent.NewSettingsManager(cwd, agentDir)
	items, _ := packagemanager.ResolveBuiltinExtensions(sm, allNames)
	paths := make([]string, 0, len(allNames))
	for _, item := range items {
		if item.Enabled {
			paths = append(paths, item.Path)
		}
	}
	return &coding.DefaultResourceLoaderOptions{
		ExtensionFactories:       allFactories,
		AdditionalExtensionPaths: paths,
	}
}
