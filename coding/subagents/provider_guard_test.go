package subagents

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
)

type countingSubagentProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *countingSubagentProvider) ID() string   { return "faux-guard" }
func (p *countingSubagentProvider) Close() error { return nil }
func (p *countingSubagentProvider) Stream(ctx context.Context, _ ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	model := &ai.Model{
		ID:       "faux-child-1",
		Provider: p,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: p.ID(),
			API:        ai.APIAnthropicMessages,
		},
	}
	if options.OnPayload != nil {
		if _, err := options.OnPayload(map[string]any{"model": model.ID}, model); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	msg := &ai.AssistantMessage{
		Provider:   p.ID(),
		Model:      model.ID,
		StopReason: ai.StopReasonStop,
		Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "ok"}},
	}
	stream := ai.NewAssistantMessageEventStream()
	_ = stream.Push(ai.StartEvent{Partial: msg})
	_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: msg})
	return stream, nil
}

func newGuardedRootSession(t *testing.T, cwd, agentDir string, prov ai.Provider, handlers map[string][]extension.HandlerFn) (*coding.Session, *coding.AgentSessionServices) {
	t.Helper()
	model := &ai.Model{
		ID:          "faux-child-1",
		DisplayName: "Faux Child 1",
		Provider:    prov,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: prov.ID(),
			API:        ai.APIAnthropicMessages,
		},
		Capabilities: ai.ModelCapabilities{ContextWindow: 64000},
	}
	svcs, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      cwd,
		AgentDir: agentDir,
		ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
			NoExtensions:             true,
			NoThemes:                 true,
			ExtensionFactories:       []extension.InlineExtension{InlineExtension()},
			AdditionalExtensionPaths: []string{"builtin:" + ExtensionName},
		},
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionServices: %v", err)
	}
	ext := extension.Extension{Path: "/ext/root-guard", Handlers: handlers}
	runner := inproc.NewRunner([]extension.Extension{ext}, cwd)
	res, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{
		Services:          svcs,
		Model:             model,
		SkipDocsearchWarm: true,
	})
	if err != nil {
		svcs.Close()
		t.Fatalf("CreateAgentSessionFromServices: %v", err)
	}
	res.Session.ReplaceRunner(runner)
	if err := res.Session.BindExtensions(context.Background(), coding.ExtensionBindings{Mode: extension.ModePrint}); err != nil {
		_ = res.Session.Close()
		svcs.Close()
		t.Fatalf("BindExtensions: %v", err)
	}
	t.Cleanup(func() {
		ReleaseSession(res.Session)
		_ = res.Session.Close()
		svcs.Close()
	})
	return res.Session, svcs
}

func TestSubagentProviderGuard(t *testing.T) {
	t.Run("root before_provider_request vetoes child using child model and worktree CWD", func(t *testing.T) {
		rootDir := initTestGitRepo(t)
		agentDir := t.TempDir()
		prov := &countingSubagentProvider{}
		var (
			mu   sync.Mutex
			seen extension.BeforeProviderRequestEvent
			hits int
		)
		rootSess, _ := newGuardedRootSession(t, rootDir, agentDir, prov, map[string][]extension.HandlerFn{
			"before_provider_request": {func(args ...any) (any, error) {
				mu.Lock()
				seen = args[0].(extension.BeforeProviderRequestEvent)
				hits++
				mu.Unlock()
				return extension.BeforeProviderRequestResult{Block: true, Reason: "subagent request blocked"}, nil
			}},
		})
		mgr := ForSession(rootSess)
		res, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
			TypeName:  "implementer",
			Prompt:    "hello",
			Workspace: "worktree",
			OneShot:   true,
		})
		if err != nil {
			t.Fatalf("InvokeAndWait error: %v", err)
		}
		if res.Error == "" || !strings.Contains(res.Error, "subagent request blocked") {
			if !strings.Contains(res.Output, "subagent request blocked") {
				t.Fatalf("expected child run to record veto error, got result=%+v", res)
			}
		}
		mu.Lock()
		gotHits, gotSeen := hits, seen
		mu.Unlock()
		if gotHits == 0 {
			t.Fatal("root before_provider_request hook was never invoked for child subagent")
		}
		if gotSeen.Provider != "faux-guard" || gotSeen.API != string(ai.APIAnthropicMessages) || gotSeen.Model != "faux-child-1" {
			t.Fatalf("child model metadata = %+v", gotSeen)
		}
		if gotSeen.CWD == "" || gotSeen.CWD == rootDir {
			t.Fatalf("expected worktree child CWD != rootDir (%q), got %q", rootDir, gotSeen.CWD)
		}
		prov.mu.Lock()
		calls := prov.calls
		prov.mu.Unlock()
		if calls != 0 {
			t.Fatalf("child provider received %d calls despite root veto", calls)
		}
	})

	t.Run("root before_provider_headers vetoes child using child model and worktree CWD", func(t *testing.T) {
		rootDir := initTestGitRepo(t)
		agentDir := t.TempDir()
		prov := &countingSubagentProvider{}
		var (
			mu   sync.Mutex
			seen extension.BeforeProviderHeadersEvent
			hits int
		)
		rootSess, _ := newGuardedRootSession(t, rootDir, agentDir, prov, map[string][]extension.HandlerFn{
			"before_provider_headers": {func(args ...any) (any, error) {
				mu.Lock()
				seen = args[0].(extension.BeforeProviderHeadersEvent)
				hits++
				mu.Unlock()
				return extension.BeforeProviderHeadersResult{Block: true, Reason: "subagent headers blocked"}, nil
			}},
		})
		mgr := ForSession(rootSess)
		res, err := mgr.InvokeAndWait(context.Background(), InvokeSpec{
			TypeName:  "implementer",
			Prompt:    "hello",
			Workspace: "worktree",
			OneShot:   true,
		})
		if err != nil {
			t.Fatalf("InvokeAndWait error: %v", err)
		}
		if !strings.Contains(res.Error, "subagent headers blocked") && !strings.Contains(res.Output, "subagent headers blocked") {
			t.Fatalf("expected child run to record header veto error, got result=%+v", res)
		}
		mu.Lock()
		gotHits, gotSeen := hits, seen
		mu.Unlock()
		if gotHits == 0 {
			t.Fatal("root before_provider_headers hook was never invoked for child subagent")
		}
		if gotSeen.Provider != "faux-guard" || gotSeen.API != string(ai.APIAnthropicMessages) || gotSeen.Model != "faux-child-1" {
			t.Fatalf("child model metadata = %+v", gotSeen)
		}
		if gotSeen.CWD == "" || gotSeen.CWD == rootDir {
			t.Fatalf("expected worktree child CWD != rootDir (%q), got %q", rootDir, gotSeen.CWD)
		}
		prov.mu.Lock()
		calls := prov.calls
		prov.mu.Unlock()
		if calls != 0 {
			t.Fatalf("child provider received %d calls despite root header veto", calls)
		}
	})
}
