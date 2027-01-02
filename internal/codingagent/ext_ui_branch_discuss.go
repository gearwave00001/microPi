// µPi: native TUI overlay for extension.BranchDiscussUIContext — opens a /btw-style
// read-only side-conversation modal to explore an ambiguity openly with the user,
// then summarizes the agreed requirements back as the calling tool's response.

package codingagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/tui"
)

var _ extension.BranchDiscussUIContext = (*ExtUIContext)(nil)

// BranchDiscuss opens an interactive /btw-style read-only branch conversation overlay.
// When the user finishes (/done or configured Ctrl+D on empty input), the side agent
// summarizes the agreed requirements and returns them as BranchDiscussResponse.Summary.
func (u *ExtUIContext) BranchDiscuss(ctx context.Context, req extension.BranchDiscussRequest) (extension.BranchDiscussResponse, error) {
	if u.m == nil || u.m.tuiInst == nil {
		return extension.BranchDiscussResponse{Cancelled: true}, errors.New("branch discuss: no TUI available")
	}
	parentAgent := u.m.agent
	if parentAgent == nil && u.m.opts.SessionHandle != nil {
		parentAgent = u.m.opts.SessionHandle.Agent()
	}
	if parentAgent == nil {
		return extension.BranchDiscussResponse{Cancelled: true}, errors.New("branch discuss: active session agent unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if u.m.runCtx != nil {
		stop := context.AfterFunc(u.m.runCtx, cancel)
		defer stop()
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Branch Discussion"
	}

	var contextBuf strings.Builder
	if topic := strings.TrimSpace(req.Topic); topic != "" {
		fmt.Fprintf(&contextBuf, "Ambiguity / Topic: %s\n", topic)
	}
	if extra := strings.TrimSpace(req.Context); extra != "" {
		fmt.Fprintf(&contextBuf, "\n%s\n", extra)
	}
	if initMsg := strings.TrimSpace(req.InitialMessage); initMsg != "" {
		fmt.Fprintf(&contextBuf, "\nOpening notes:\n%s\n", initMsg)
	}
	branchContext := strings.TrimSpace(contextBuf.String())

	var bannerBuf strings.Builder
	if topic := strings.TrimSpace(req.Topic); topic != "" {
		fmt.Fprintf(&bannerBuf, "Topic: %s", topic)
	}
	if extra := strings.TrimSpace(req.Context); extra != "" {
		if bannerBuf.Len() > 0 {
			bannerBuf.WriteString("\n\n")
		}
		bannerBuf.WriteString(extra)
	}
	if initMsg := strings.TrimSpace(req.InitialMessage); initMsg != "" {
		if bannerBuf.Len() > 0 {
			bannerBuf.WriteString("\n\n")
		}
		bannerBuf.WriteString(initMsg)
	}
	if bannerBuf.Len() > 0 {
		bannerBuf.WriteString("\n\n")
	}
	bannerBuf.WriteString("Explore this openly (read-only codebase tools available). Type /done (or press Ctrl+D on empty input) when ready to summarize the agreed requirements.")

	var (
		runner       *BtwRunner
		modal        *BtwModalComponent
		overlayClean atomic.Pointer[func()]
		finishOnce   sync.Once
		resolveOnce  sync.Once
		resultCh     = make(chan struct {
			resp extension.BranchDiscussResponse
			err  error
		}, 1)
	)

	cleanupOverlay := func() {
		if ptr := overlayClean.Swap(nil); ptr != nil && *ptr != nil {
			fn := *ptr
			if u.m.tuiInst != nil {
				cleanupCtx := u.m.runCtx
				if cleanupCtx == nil {
					cleanupCtx = context.Background()
				}
				u.m.runOnMain(cleanupCtx, func() {
					fn()
					u.m.requestRender()
				})
			}
		}
	}

	resolve := func(resp extension.BranchDiscussResponse, err error) {
		resolveOnce.Do(func() {
			cancel()
			cleanupOverlay()
			if runner != nil {
				runner.Close()
			}
			resultCh <- struct {
				resp extension.BranchDiscussResponse
				err  error
			}{resp: resp, err: err}
		})
	}

	var err error
	runner, err = NewBtwRunnerWithContext(parentAgent, branchContext, BtwCallbacks{
		OnDelta: func(delta string) {
			if modal != nil {
				modal.AppendDelta(delta)
			}
		},
		OnToolStart: func(toolCallID, toolName, argsSummary string) {
			if modal != nil {
				modal.OnToolStart(toolCallID, toolName, argsSummary)
			}
		},
		OnToolEnd: func(toolCallID, toolName string, isError bool) {
			if modal != nil {
				modal.OnToolEnd(toolCallID, toolName, isError)
			}
		},
		OnDone: func() {
			if modal != nil {
				modal.OnDone()
			}
		},
		OnError: func(turnErr error) {
			if modal != nil {
				modal.OnError(turnErr)
			}
		},
	})
	if err != nil {
		return extension.BranchDiscussResponse{Cancelled: true}, err
	}
	u.m.applyBtwRoleModel(runner)

	modal = NewBtwModalComponent(BtwModalOptions{
		ModelName:     runner.ModelLabel(),
		InitialBanner: bannerBuf.String(),
		FinishEnabled: true,
		Rows: func() int {
			if t := u.m.currentTuiInst(); t != nil {
				return max(1, int(float64(t.Height())*0.75)-2)
			}
			return 22
		},
		OnSubmit: func(q string) {
			if sendErr := runner.Send(q); sendErr != nil {
				modal.OnError(sendErr)
			}
		},
		OnFinish: func() {
			if modal.Turns() == 0 {
				modal.OnError(errors.New("send at least one message to explore the decision first, or press Esc to cancel"))
				return
			}
			finishOnce.Do(func() {
				modal.SetSummarizing(true)
				go func() {
					summary, sumErr := runner.Summarize(runCtx, req.SummarizePrompt)
					if sumErr != nil {
						if runCtx.Err() != nil {
							resolve(extension.BranchDiscussResponse{Cancelled: true}, runCtx.Err())
							return
						}
						resolve(extension.BranchDiscussResponse{Cancelled: true}, sumErr)
						return
					}
					resolve(extension.BranchDiscussResponse{
						Cancelled:  false,
						Turns:      modal.Turns(),
						Summary:    summary,
						Transcript: runner.Transcript(),
					}, nil)
				}()
			})
		},
		OnClose: func() {
			go resolve(extension.BranchDiscussResponse{Cancelled: true}, nil)
		},
		RequestRender: u.m.requestRender,
	})

	mounted := make(chan struct{})
	u.m.runOnMain(runCtx, func() {
		defer close(mounted)
		if runCtx.Err() != nil {
			return
		}
		h := u.m.tuiInst.ShowOverlay(modal, tui.OverlayOptions{
			Title:          title,
			WidthFraction:  0.85,
			HeightFraction: 0.75,
		})
		source := u.m.nextBlockingOverlaySource()
		remove := func() {
			if !u.m.deleteExtensionOverlay(h) {
				return
			}
			h.Hide()
			u.m.programStatusReporter().SetBlocked(source, nil)
		}
		u.m.addExtensionOverlay(h, remove)
		u.m.programStatusReporter().SetBlocked(source, &BlockedStatus{
			Kind:    tui.ProgramStatusKindQuestion,
			Message: title,
		})
		overlayClean.Store(&remove)
		u.m.requestRender()
	})
	<-mounted

	stopCancel := context.AfterFunc(runCtx, func() {
		resolve(extension.BranchDiscussResponse{Cancelled: true}, runCtx.Err())
	})
	defer stopCancel()

	out := <-resultCh
	return out.resp, out.err
}
