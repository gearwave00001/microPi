package inproc_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/inproc"
)

func TestEmitBeforeProviderRequestVetoAndMeta(t *testing.T) {
	t.Run("typed struct veto short-circuits later handlers", func(t *testing.T) {
		secondRan := false
		exts := []extension.Extension{
			{Path: "/ext/a", Handlers: map[string][]extension.HandlerFn{
				"before_provider_request": {func(...any) (any, error) {
					return extension.BeforeProviderRequestResult{Block: true, Reason: "blocked struct"}, nil
				}},
			}},
			{Path: "/ext/b", Handlers: map[string][]extension.HandlerFn{
				"before_provider_request": {func(...any) (any, error) {
					secondRan = true
					return map[string]any{"model": "after"}, nil
				}},
			}},
		}
		r := inproc.NewRunner(exts, t.TempDir())
		_, err := r.EmitBeforeProviderRequest(context.Background(), map[string]any{"model": "init"})
		var blocked *inproc.ProviderRequestBlockedError
		if !errors.As(err, &blocked) {
			t.Fatalf("err = %T (%v), want *ProviderRequestBlockedError", err, err)
		}
		if blocked.Event != "before_provider_request" || blocked.Reason != "blocked struct" {
			t.Fatalf("blocked = %+v", blocked)
		}
		if secondRan {
			t.Fatal("second handler should not run after veto")
		}
	})

	t.Run("map and raw JSON veto forms", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			result any
			want   string
		}{
			{"map", map[string]any{"block": true, "reason": "map veto"}, "map veto"},
			{"raw json", json.RawMessage(`{"block":true,"reason":"json veto"}`), "json veto"},
			{"raw json without reason", json.RawMessage(`{"block":true}`), ""},
			{"pointer typed struct", &extension.BeforeProviderRequestResult{Block: true, Reason: "ptr veto"}, "ptr veto"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := inproc.NewRunner([]extension.Extension{{
					Path: "/ext/veto",
					Handlers: map[string][]extension.HandlerFn{
						"before_provider_request": {func(...any) (any, error) { return tc.result, nil }},
					},
				}}, t.TempDir())
				_, err := r.EmitBeforeProviderRequest(context.Background(), map[string]any{"model": "m"})
				var blocked *extension.ProviderRequestBlockedError
				if !errors.As(err, &blocked) {
					t.Fatalf("err = %T (%v), want *ProviderRequestBlockedError", err, err)
				}
				if blocked.Reason != tc.want {
					t.Fatalf("reason = %q, want %q", blocked.Reason, tc.want)
				}
			})
		}
	})

	t.Run("block false envelope leaves payload unchanged and payload with extra keys is not veto", func(t *testing.T) {
		exts := []extension.Extension{
			{Path: "/ext/allow", Handlers: map[string][]extension.HandlerFn{
				"before_provider_request": {func(...any) (any, error) {
					return map[string]any{"block": false, "reason": "allowed"}, nil
				}},
			}},
			{Path: "/ext/replace", Handlers: map[string][]extension.HandlerFn{
				"before_provider_request": {func(args ...any) (any, error) {
					ev := args[0].(extension.BeforeProviderRequestEvent)
					if got := ev.Payload.(map[string]any)["model"]; got != "orig" {
						t.Errorf("second handler saw model = %v, want orig", got)
					}
					return map[string]any{"model": "orig", "block": true}, nil
				}},
			}},
		}
		r := inproc.NewRunner(exts, t.TempDir())
		got, err := r.EmitBeforeProviderRequest(context.Background(), map[string]any{"model": "orig"})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if want := map[string]any{"model": "orig", "block": true}; !reflect.DeepEqual(got, want) {
			t.Fatalf("got = %#v, want %#v", got, want)
		}
	})

	t.Run("ordinary error remains non-fatal and forwards meta", func(t *testing.T) {
		var seen extension.BeforeProviderRequestEvent
		exts := []extension.Extension{
			{Path: "/ext/err", Handlers: map[string][]extension.HandlerFn{
				"before_provider_request": {func(...any) (any, error) {
					return json.RawMessage(`{"block":true,"reason":"ignored on error"}`), errors.New("boom")
				}},
			}},
			{Path: "/ext/ok", Handlers: map[string][]extension.HandlerFn{
				"before_provider_request": {func(args ...any) (any, error) {
					seen = args[0].(extension.BeforeProviderRequestEvent)
					return map[string]any{"model": "ok"}, nil
				}},
			}},
		}
		r := inproc.NewRunner(exts, "/runner/cwd")
		var reported []*extension.ExtensionError
		r.AddErrorListener(func(e *extension.ExtensionError) { reported = append(reported, e) })
		ctx := extension.WithProviderHookMeta(context.Background(), extension.ProviderHookMeta{
			Provider: "anthropic",
			API:      "anthropic-messages",
			Model:    "claude-test",
			CWD:      "/work/dir",
		})
		got, err := r.EmitBeforeProviderRequest(ctx, map[string]any{"model": "init"})
		if err != nil {
			t.Fatalf("ordinary handler error should be non-fatal, got: %v", err)
		}
		if len(reported) != 1 || !strings.Contains(reported[0].Error, "boom") {
			t.Fatalf("reported = %+v", reported)
		}
		if seen.Provider != "anthropic" || seen.API != "anthropic-messages" || seen.Model != "claude-test" || seen.CWD != "/work/dir" {
			t.Fatalf("seen meta = %+v", seen)
		}
		if want := map[string]any{"model": "ok"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("got = %#v, want %#v", got, want)
		}
	})
}

func TestEmitBeforeProviderHeadersVetoAndMeta(t *testing.T) {
	t.Run("typed, map, raw JSON, and error veto forms short-circuit", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			result any
			err    error
			want   string
		}{
			{"struct", extension.BeforeProviderHeadersResult{Block: true, Reason: "hdr struct"}, nil, "hdr struct"},
			{"ptr struct", &extension.BeforeProviderHeadersResult{Block: true, Reason: "hdr ptr"}, nil, "hdr ptr"},
			{"map", map[string]any{"block": true, "reason": "hdr map"}, nil, "hdr map"},
			{"raw json", json.RawMessage(`{"block":true,"reason":"hdr raw"}`), nil, "hdr raw"},
			{"typed err", nil, &extension.ProviderRequestBlockedError{Event: "before_provider_headers", Reason: "hdr err"}, "hdr err"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				secondRan := false
				exts := []extension.Extension{
					{Path: "/ext/veto", Handlers: map[string][]extension.HandlerFn{
						"before_provider_headers": {func(...any) (any, error) { return tc.result, tc.err }},
					}},
					{Path: "/ext/second", Handlers: map[string][]extension.HandlerFn{
						"before_provider_headers": {func(...any) (any, error) { secondRan = true; return nil, nil }},
					}},
				}
				r := inproc.NewRunner(exts, t.TempDir())
				_, err := r.EmitBeforeProviderHeaders(context.Background(), extension.ProviderHeaders{"X-A": new("1")})
				var blocked *inproc.ProviderRequestBlockedError
				if !errors.As(err, &blocked) {
					t.Fatalf("err = %T (%v), want *ProviderRequestBlockedError", err, err)
				}
				if blocked.Event != "before_provider_headers" || blocked.Reason != tc.want {
					t.Fatalf("blocked = %+v, want reason %q", blocked, tc.want)
				}
				if secondRan {
					t.Fatal("second handler should not run after veto")
				}
			})
		}
	})

	t.Run("ordinary error remains non-fatal and forwards meta", func(t *testing.T) {
		var seen extension.BeforeProviderHeadersEvent
		exts := []extension.Extension{
			{Path: "/ext/err", Handlers: map[string][]extension.HandlerFn{
				"before_provider_headers": {func(...any) (any, error) {
					return json.RawMessage(`{"block":true,"reason":"ignored on err"}`), errors.New("hdr boom")
				}},
			}},
			{Path: "/ext/ok", Handlers: map[string][]extension.HandlerFn{
				"before_provider_headers": {func(args ...any) (any, error) {
					seen = args[0].(extension.BeforeProviderHeadersEvent)
					seen.Headers["X-Ok"] = new("yes")
					return nil, nil
				}},
			}},
		}
		r := inproc.NewRunner(exts, "/runner/cwd")
		var reported []*extension.ExtensionError
		r.AddErrorListener(func(e *extension.ExtensionError) { reported = append(reported, e) })
		ctx := extension.WithProviderHookMeta(context.Background(), extension.ProviderHookMeta{
			Provider: "openai",
			API:      "openai-responses",
			Model:    "gpt-test",
			CWD:      "/proj/wt",
		})
		headers, err := r.EmitBeforeProviderHeaders(ctx, extension.ProviderHeaders{"X-Base": new("1")})
		if err != nil {
			t.Fatalf("ordinary handler error should be non-fatal, got: %v", err)
		}
		if len(reported) != 1 || !strings.Contains(reported[0].Error, "hdr boom") {
			t.Fatalf("reported = %+v (expected single boom error, no bogus header coercion error)", reported)
		}
		if seen.Provider != "openai" || seen.API != "openai-responses" || seen.Model != "gpt-test" || seen.CWD != "/proj/wt" {
			t.Fatalf("seen meta = %+v", seen)
		}
		if headers["X-Ok"] == nil || *headers["X-Ok"] != "yes" {
			t.Fatalf("headers = %v", headers)
		}
	})
}
