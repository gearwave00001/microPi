// SPDX-License-Identifier: MIT

// Package snapshotext implements µPi's built-in per-turn workspace snapshot
// extension (`builtin:snapshots`) providing automatic shadow-git checkpoints
// before/after each agent turn and the `/undo` slash command.
package snapshotext

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/snapshots"
)

const (
	// ExtensionName is the built-in extension identifier (`builtin:snapshots`).
	ExtensionName = "snapshots"
)

// InlineExtension returns the named inline extension descriptor for micropiext.
func InlineExtension() extension.InlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Register,
		Replaceable: true,
		Builtin:     true,
	}
}

type pendingBeforeTurn struct {
	done chan struct{}
}

type extState struct {
	mu      sync.Mutex
	stores  map[string]*snapshots.Store
	lastErr map[string]string
	pending map[string]*pendingBeforeTurn
}

const beforeTurnAsyncTimeout = 30 * time.Second

func isReadOnlySnapshotTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read", "grep", "find", "ls", "project_search", "web_search", "web_fetch",
		"ask_question", "update_steps":
		return true
	default:
		return false
	}
}

func (st *extState) startBeforeTurnAsync(sess *coding.Session, prompt string) {
	if sess == nil {
		return
	}
	cwd := sess.CWD()
	agentDir := resolveAgentDir()
	sessID := sess.ID()
	key := sessionStoreKey(agentDir, cwd, sessID)

	cur := &pendingBeforeTurn{done: make(chan struct{})}
	st.mu.Lock()
	if st.pending == nil {
		st.pending = map[string]*pendingBeforeTurn{}
	}
	prev := st.pending[key]
	st.pending[key] = cur
	st.mu.Unlock()

	go func() {
		defer func() {
			close(cur.done)
			st.mu.Lock()
			if st.pending[key] == cur {
				delete(st.pending, key)
			}
			st.mu.Unlock()
		}()
		if prev != nil {
			<-prev.done
		}
		bgCtx, cancel := context.WithTimeout(context.Background(), beforeTurnAsyncTimeout)
		defer cancel()
		store, err := st.storeForKey(agentDir, cwd, sessID, key)
		if err != nil {
			return
		}
		_, err = store.BeforeTurn(bgCtx, prompt)
		st.setLastErr(key, err)
	}()
}

func (st *extState) waitPending(ctx context.Context, sess *coding.Session) error {
	if sess == nil {
		return nil
	}
	return st.waitPendingKey(ctx, sessionStoreKey(resolveAgentDir(), sess.CWD(), sess.ID()))
}

func (st *extState) waitPendingKey(ctx context.Context, key string) error {
	st.mu.Lock()
	p := st.pending[key]
	st.mu.Unlock()
	if p == nil {
		return nil
	}
	if ctx == nil {
		<-p.done
		return nil
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func resolveAgentDir() string {
	if dir, err := codingagent.ResolveAgentDir(); err == nil && strings.TrimSpace(dir) != "" {
		return dir
	}
	return coding.DefaultAgentDir()
}

func sessionStoreKey(agentDir, cwd, sessID string) string {
	return agentDir + "\x00" + cwd + "\x00" + sessID
}

func (st *extState) storeFor(sess *coding.Session) (*snapshots.Store, string, error) {
	if sess == nil {
		return nil, "", fmt.Errorf("snapshots: no active session")
	}
	cwd := sess.CWD()
	agentDir := resolveAgentDir()
	sessID := sess.ID()
	key := sessionStoreKey(agentDir, cwd, sessID)
	s, err := st.storeForKey(agentDir, cwd, sessID, key)
	return s, key, err
}

func (st *extState) storeForKey(agentDir, cwd, sessID, key string) (*snapshots.Store, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.stores == nil {
		st.stores = map[string]*snapshots.Store{}
	}
	if s, ok := st.stores[key]; ok {
		return s, nil
	}
	s, err := snapshots.NewStore(agentDir, cwd, sessID)
	if err != nil {
		return nil, err
	}
	st.stores[key] = s
	return s, nil
}

func (st *extState) setLastErr(key string, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastErr == nil {
		st.lastErr = map[string]string{}
	}
	if err == nil {
		delete(st.lastErr, key)
	} else {
		st.lastErr[key] = err.Error()
	}
}

func (st *extState) getLastErr(key string) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.lastErr[key]
}

func (st *extState) evictSession(sess *coding.Session) {
	if sess == nil {
		return
	}
	st.waitPending(context.Background(), sess)
	key := sessionStoreKey(resolveAgentDir(), sess.CWD(), sess.ID())
	st.mu.Lock()
	delete(st.stores, key)
	delete(st.lastErr, key)
	delete(st.pending, key)
	st.mu.Unlock()
}

func snapshotsEnabled(sess *coding.Session) bool {
	if os.Getenv("MICROPI_TURN_SNAPSHOTS") == "0" || os.Getenv("PI_TURN_SNAPSHOTS") == "0" {
		return false
	}
	if sess != nil {
		if sm := sess.SettingsManager(); sm != nil {
			return sm.GetTurnSnapshotsEnabled()
		}
	}
	return true
}

// Register wires per-turn shadow-git checkpoints and the /undo slash command.
func Register(pi extension.API) error {
	st := &extState{}

	pi.OnBeforeAgentStart(func(ctx context.Context, ev extension.BeforeAgentStartEvent) (extension.BeforeAgentStartEventResult, error) {
		sess := coding.SessionFromContext(ctx)
		if sess == nil || !snapshotsEnabled(sess) {
			return extension.BeforeAgentStartEventResult{}, nil
		}
		// Run shadow-git checkpointing asynchronously so pressing Enter never stalls
		// rendering the user prompt or dispatching the LLM request. Any mutating tool
		// call, AgentEnd, or /undo waits on this barrier before touching files.
		st.startBeforeTurnAsync(sess, ev.Prompt)
		return extension.BeforeAgentStartEventResult{}, nil
	})

	extension.OnReadOnlyTransparentToolCall(pi, func(ctx context.Context, ev extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
		if custom, ok := ev.(extension.CustomToolCallEvent); ok && isReadOnlySnapshotTool(custom.ToolName) {
			return extension.ToolCallEventResult{}, nil
		}
		sess := coding.SessionFromContext(ctx)
		if sess != nil && snapshotsEnabled(sess) {
			if err := st.waitPending(ctx, sess); err != nil {
				return extension.ToolCallEventResult{}, err
			}
		}
		return extension.ToolCallEventResult{}, nil
	})

	pi.OnAgentEnd(func(ctx context.Context, _ extension.AgentEndEvent) error {
		sess := coding.SessionFromContext(ctx)
		if sess == nil || !snapshotsEnabled(sess) {
			return nil
		}
		st.waitPending(ctx, sess)
		store, key, err := st.storeFor(sess)
		if err != nil {
			return nil
		}
		_, err = store.AfterTurn(ctx)
		if err != nil {
			st.setLastErr(key, err)
		}
		return nil
	})

	pi.OnSessionShutdown(func(ctx context.Context, _ extension.SessionShutdownEvent) error {
		st.evictSession(coding.SessionFromContext(ctx))
		return nil
	})

	pi.RegisterCommand("undo", extension.CommandOptions{
		Description: "Revert workspace file changes from the last agent turn (/undo [n] [--force] | list | status)",
		Group:       "Workflow",
		Handler: func(ctx context.Context, rawArgs string) error {
			sess := coding.SessionFromContext(ctx)
			if sess == nil {
				return fmt.Errorf("undo: no active session")
			}
			if err := st.waitPending(ctx, sess); err != nil {
				return err
			}
			notify := func(msg, level string) {
				if cc := extension.CommandContextFromContext(ctx); cc != nil {
					if has, err := cc.HasUI(); err == nil && has {
						if u, err := cc.UI(); err == nil && u != nil {
							u.Notify(msg, level)
						}
					}
				}
			}

			fields := strings.Fields(strings.TrimSpace(rawArgs))
			if len(fields) > 0 {
				switch strings.ToLower(fields[0]) {
				case "status":
					enabled := snapshotsEnabled(sess)
					store, key, err := st.storeFor(sess)
					if err != nil {
						notify(fmt.Sprintf("Turn snapshots: enabled=%v (unavailable for %s: %v)", enabled, sess.CWD(), err), "info")
						return nil
					}
					cps, _ := store.List()
					msg := fmt.Sprintf("Turn snapshots: enabled=%v | %d checkpoint(s) | shadow repo: %s", enabled, len(cps), store.ShadowDir())
					if last := st.getLastErr(key); last != "" {
						msg += fmt.Sprintf(" | last warning: %s", last)
					}
					notify(msg, "info")
					return nil

				case "list":
					store, _, err := st.storeFor(sess)
					if err != nil {
						notify(fmt.Sprintf("Turn snapshots unavailable: %v", err), "warning")
						return nil
					}
					cps, err := store.List()
					if err != nil {
						return err
					}
					if len(cps) == 0 {
						notify("No turn checkpoints recorded in this session yet.", "info")
						return nil
					}
					var b strings.Builder
					fmt.Fprintf(&b, "Turn checkpoints (%d, newest first):\n", len(cps))
					for i := len(cps) - 1; i >= 0; i-- {
						cp := cps[i]
						step := len(cps) - i
						preview := cp.PromptPreview
						if preview == "" {
							preview = "(no prompt preview)"
						}
						fmt.Fprintf(&b, "  %d. [%s] %d file(s) — %s\n",
							step, cp.CreatedAt.Local().Format("15:04:05"), len(cp.ChangedFiles), preview)
					}
					notify(strings.TrimRight(b.String(), "\n"), "info")
					return nil
				}
			}

			steps := 1
			force := false
			for _, f := range fields {
				switch strings.ToLower(f) {
				case "--force", "-f", "force":
					force = true
				default:
					n, err := strconv.Atoi(f)
					if err != nil || n < 1 {
						return fmt.Errorf("undo: invalid argument %q (usage: /undo [n] [--force] | list | status)", f)
					}
					steps = n
				}
			}

			store, _, err := st.storeFor(sess)
			if err != nil {
				return fmt.Errorf("undo: %w", err)
			}
			res, err := store.Undo(ctx, steps, force)
			if err != nil {
				var ce *snapshots.ConflictError
				if errors.As(err, &ce) {
					notify(ce.Error(), "warning")
					return nil
				}
				if errors.Is(err, snapshots.ErrNothingToUndo) {
					notify("Nothing to undo in this session.", "info")
					return nil
				}
				return fmt.Errorf("undo: %w", err)
			}

			var parts []string
			if len(res.RestoredFiles) > 0 {
				parts = append(parts, fmt.Sprintf("restored %d file(s)", len(res.RestoredFiles)))
			}
			if len(res.DeletedFiles) > 0 {
				parts = append(parts, fmt.Sprintf("removed %d new file(s)", len(res.DeletedFiles)))
			}
			if len(parts) == 0 {
				parts = append(parts, "no files changed")
			}
			turnWord := "turn"
			if res.StepsUndone != 1 {
				turnWord = "turns"
			}
			msg := fmt.Sprintf("Undid %d %s (%s; %d checkpoint(s) remaining).",
				res.StepsUndone, turnWord, strings.Join(parts, ", "), res.Remaining)
			notify(msg, "info")
			return nil
		},
	})

	return nil
}
