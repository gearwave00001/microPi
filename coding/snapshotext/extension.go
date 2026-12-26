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

type extState struct {
	mu      sync.Mutex
	stores  map[string]*snapshots.Store
	lastErr map[string]string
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

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.stores == nil {
		st.stores = map[string]*snapshots.Store{}
	}
	if s, ok := st.stores[key]; ok {
		return s, key, nil
	}
	s, err := snapshots.NewStore(agentDir, cwd, sessID)
	if err != nil {
		return nil, key, err
	}
	st.stores[key] = s
	return s, key, nil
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
	key := sessionStoreKey(resolveAgentDir(), sess.CWD(), sess.ID())
	st.mu.Lock()
	delete(st.stores, key)
	delete(st.lastErr, key)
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
		store, key, err := st.storeFor(sess)
		if err != nil {
			// Gracefully skip unsupported directories (e.g. / or $HOME) or missing git.
			return extension.BeforeAgentStartEventResult{}, nil
		}
		_, err = store.BeforeTurn(ctx, ev.Prompt)
		st.setLastErr(key, err)
		return extension.BeforeAgentStartEventResult{}, nil
	})

	pi.OnAgentEnd(func(ctx context.Context, _ extension.AgentEndEvent) error {
		sess := coding.SessionFromContext(ctx)
		if sess == nil || !snapshotsEnabled(sess) {
			return nil
		}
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
