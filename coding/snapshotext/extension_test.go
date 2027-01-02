// SPDX-License-Identifier: MIT

package snapshotext

import (
	"context"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

func TestRegisterSnapshotExtension(t *testing.T) {
	ext := InlineExtension()
	named, ok := ext.(extension.NamedInlineExtension)
	if !ok {
		t.Fatalf("expected NamedInlineExtension, got %T", ext)
	}
	if named.Name != ExtensionName || !named.Builtin {
		t.Fatalf("unexpected extension metadata: %+v", named)
	}
	rec := extensiontest.NewFake()
	if err := Register(rec); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if len(rec.RegisterCommandCalls) != 1 || rec.RegisterCommandCalls[0].Name != "undo" {
		t.Fatalf("expected /undo command registration, got %+v", rec.RegisterCommandCalls)
	}
}

func TestSnapshotsEnabledEnvOverride(t *testing.T) {
	t.Setenv("MICROPI_TURN_SNAPSHOTS", "0")
	if snapshotsEnabled(nil) {
		t.Fatalf("expected snapshotsEnabled == false when MICROPI_TURN_SNAPSHOTS=0")
	}
	t.Setenv("MICROPI_TURN_SNAPSHOTS", "")
	t.Setenv("PI_TURN_SNAPSHOTS", "")
	if !snapshotsEnabled(nil) {
		t.Fatalf("expected snapshotsEnabled == true by default")
	}
}

func TestResolveAgentDirHonorsEnv(t *testing.T) {
	custom := t.TempDir()
	t.Setenv(codingagent.ENV_AGENT_DIR, custom)
	if got := resolveAgentDir(); got != custom {
		t.Fatalf("resolveAgentDir() = %q, want %q", got, custom)
	}
}

func TestIsReadOnlySnapshotTool(t *testing.T) {
	for _, ro := range []string{"read", "grep", "find", "ls", "project_search", "web_search", "web_fetch"} {
		if !isReadOnlySnapshotTool(ro) {
			t.Fatalf("expected %q to be read-only", ro)
		}
	}
	for _, rw := range []string{"edit", "write", "bash", "apply_patch"} {
		if isReadOnlySnapshotTool(rw) {
			t.Fatalf("expected %q not to be read-only", rw)
		}
	}
}

func TestWaitPendingRespectsCancelAndCompletion(t *testing.T) {
	st := &extState{pending: map[string]*pendingBeforeTurn{}}
	// Nil session is a no-op.
	if err := st.waitPending(context.Background(), nil); err != nil {
		t.Fatalf("waitPending(nil) = %v, want nil", err)
	}

	// Canceled context returns ctx.Err() without blocking.
	key := sessionStoreKey(resolveAgentDir(), "/tmp/test-cwd", "sess-1")
	done := make(chan struct{})
	st.pending[key] = &pendingBeforeTurn{done: done}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := st.waitPendingKey(ctx, key); err == nil {
		t.Fatal("expected waitPendingKey to return context error on timeout")
	}

	// Closing done unblocks waitPendingKey with nil error.
	close(done)
	if err := st.waitPendingKey(context.Background(), key); err != nil {
		t.Fatalf("waitPendingKey after close = %v, want nil", err)
	}
}
