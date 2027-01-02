package workflows

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// ExtensionName is the built-in extension identifier (`builtin:workflows`).
const ExtensionName = "workflows"

// Factory returns the in-process ExtensionFactory for `builtin:workflows`.
func Factory() extension.ExtensionFactory {
	return func(pi extension.API) error {
		pi.OnSessionStart(func(ctx context.Context, _ extension.SessionStartEvent) error {
			sess := coding.SessionFromContext(ctx)
			if sess == nil {
				return nil
			}
			ctrl := forSession(sess, pi)
			ctrl.uiContext(ctx)
			ctrl.syncActiveWorkflowTools()
			ctrl.notify()
			return nil
		})

		pi.OnSessionShutdown(func(ctx context.Context, _ extension.SessionShutdownEvent) error {
			if sess := coding.SessionFromContext(ctx); sess != nil {
				releaseSession(sess)
			}
			return nil
		})

		pi.OnBeforeAgentStart(func(ctx context.Context, _ extension.BeforeAgentStartEvent) (extension.BeforeAgentStartEventResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.BeforeAgentStartEventResult{}, nil
			}
			ctrl.uiContext(ctx)
			ctrl.syncActiveWorkflowTools()
			var parts []string
			ctrl.mu.Lock()
			mode := ctrl.activeMode
			topic := ctrl.grillTopic
			ctrl.mu.Unlock()

			switch mode {
			case "grill":
				msg := grillMePromptInstructions
				if topic != "" {
					msg += "\nInterview topic: " + topic
				}
				parts = append(parts, msg)
			case "plan":
				if pm := ctrl.planContextMessage(); pm != "" {
					parts = append(parts, pm)
				}
			case "sketchpad":
				if sm := ctrl.sketchpadContextMessage(); sm != "" {
					parts = append(parts, sm)
				}
			case "formal-design":
				if fm := ctrl.formalDesignContextMessage(); fm != "" {
					parts = append(parts, fm)
				}
			case "verify":
				if vm := ctrl.verifyContextMessage(); vm != "" {
					parts = append(parts, vm)
				}
			case "goal":
				if gm := ctrl.goalPinnedPrompt(); gm != "" {
					parts = append(parts, gm)
				}
			case "teamwork":
				if tm := ctrl.teamworkContextMessage(); tm != "" {
					parts = append(parts, tm)
				}
			case "swarm":
				if sm := ctrl.swarmContextMessage(); sm != "" {
					parts = append(parts, sm)
				}
			case "hydra":
				if hm := ctrl.hydraContextMessage(); hm != "" {
					parts = append(parts, hm)
				}
			}
			if vm := ctrl.onVibecodeUserTurnStart(); vm != "" {
				parts = append(parts, vm)
			}
			if len(parts) == 0 {
				return extension.BeforeAgentStartEventResult{}, nil
			}
			return extension.BeforeAgentStartEventResult{
				Message: &extension.CustomMessageRef{
					CustomType: "micropi-workflow-context",
					Content:    strings.Join(parts, "\n\n"),
					Display:    false,
				},
			}, nil
		})

		extension.OnReadOnlyTransparentToolCall(pi, func(ctx context.Context, rawEvt extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.ToolCallEventResult{}, nil
			}
			evt, ok := rawEvt.(extension.CustomToolCallEvent)
			if !ok {
				return extension.ToolCallEventResult{}, nil
			}
			if block, reason := ctrl.checkPlanToolCall(evt.ToolName, evt.Input); block {
				return extension.ToolCallEventResult{Block: true, Reason: reason}, nil
			}
			if block, reason := ctrl.checkFormalDesignToolCall(evt.ToolName); block {
				return extension.ToolCallEventResult{Block: true, Reason: reason}, nil
			}
			if block, reason := ctrl.checkTeamworkSentinelToolCall(evt.ToolName, evt.Input); block {
				return extension.ToolCallEventResult{Block: true, Reason: reason}, nil
			}
			// µPi G4: ask_question is blocked while /autoresearch runs — a
			// blocking question would stall the unattended loop.
			if block, reason := ctrl.checkAutoresearchAskQuestionToolCall(evt.ToolName); block {
				return extension.ToolCallEventResult{Block: true, Reason: reason}, nil
			}
			// µPi Vibecode: ask_question is blocked fail-closed in `auto` mode (`formal/Vibecode.lean`).
			if block, reason := ctrl.checkVibecodeAskQuestionToolCall(evt.ToolName); block {
				return extension.ToolCallEventResult{Block: true, Reason: reason}, nil
			}
			return extension.ToolCallEventResult{}, nil
		})

		pi.OnAgentBeforeSettle(func(ctx context.Context, evt *extension.AgentBeforeSettleEvent) (extension.AgentBeforeSettleEventResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentBeforeSettleEventResult{}, nil
			}
			if res, handled := ctrl.onGoalBeforeSettle(ctx, evt); handled {
				return res, nil
			}
			if res, handled := ctrl.onSwarmBeforeSettle(ctx, evt); handled {
				return res, nil
			}
			if res, handled := ctrl.onTeamworkBeforeSettle(ctx, evt); handled {
				return res, nil
			}
			if res, handled := ctrl.onAutoresearchBeforeSettle(ctx, evt); handled {
				return res, nil
			}
			if res, handled := ctrl.onVerifyBeforeSettle(ctx, evt); handled {
				return res, nil
			}
			return extension.AgentBeforeSettleEventResult{}, nil
		})

		pi.OnAgentSettled(func(ctx context.Context, evt extension.AgentSettledEvent) error {
			if evt.Aborted {
				return nil
			}
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return nil
			}
			ctrl.onPlanAgentSettled(ctx)
			ctrl.onAutoresearchPlanAgentSettled(ctx)
			return nil
		})

		// Register workflow tools. Mode-specific tools default to inactive and are enabled while their workflow is active.
		pi.RegisterTool(askQuestionTool(pi))
		pi.RegisterTool(updateStepsTool(pi))
		pi.RegisterTool(planUpdateTool(pi))
		// µPi: mode-gated formal design and roundtrip verification tools (DefaultActive: false).
		pi.RegisterTool(specGraphTool(pi))
		pi.RegisterTool(smtCheckTool(pi))
		pi.RegisterTool(formalClarifyTool(pi))
		pi.RegisterTool(formalDiscussTool(pi))
		pi.RegisterTool(formalRoundtripTool(pi))
		pi.RegisterTool(verifyRoundtripTool(pi))
		pi.RegisterTool(goalUpdateTool(pi))
		pi.RegisterTool(goalCompleteTool(pi))
		// Also register team board & victory audit tools on root so the Sentinel can inspect the board and audit completion.
		taskListDef := (&Controller{}).makeTeamTaskListTool()
		taskListDef.DefaultActive = new(false)
		taskListDef.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return ctrl.makeTeamTaskListTool().Execute(ctx, id, args, upd)
		}
		pi.RegisterTool(taskListDef)
		victoryAuditDef := (&Controller{}).makeTeamVictoryAuditTool()
		victoryAuditDef.DefaultActive = new(false)
		victoryAuditDef.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return ctrl.makeTeamVictoryAuditTool().Execute(ctx, id, args, upd)
		}
		pi.RegisterTool(victoryAuditDef)
		pi.RegisterTool(swarmDispatchTool(pi))
		pi.RegisterTool(swarmStatusTool(pi))
		pi.RegisterTool(swarmCollectTool(pi))
		pi.RegisterTool(boardPostRootTool(pi))
		pi.RegisterTool(boardReadRootTool(pi))
		pi.RegisterTool(boardSearchRootTool(pi))
		pi.RegisterTool(boardEditRootTool(pi))
		pi.RegisterTool(boardDeleteRootTool(pi))
		pi.RegisterTool(teamRecruitRootTool(pi))
		pi.RegisterTool(teamWakeRootTool(pi))
		pi.RegisterTool(teamPeersRootTool(pi))
		pi.RegisterTool(bashChainRootTool(pi))
		// µPi autoresearch experiment tools (B2, OMP init/run/log/update_notes
		// mirror); activated only while the autoresearch mode is active.
		pi.RegisterTool(initExperimentTool(pi))
		pi.RegisterTool(runExperimentTool(pi))
		pi.RegisterTool(logExperimentTool(pi))
		pi.RegisterTool(escalateTool(pi))
		pi.RegisterTool(updateNotesTool(pi))
		pi.RegisterTool(tournamentSolveRootTool(pi))
		pi.RegisterTool(vibecodeDispatchTool(pi))

		// Register workflow slash commands.
		registerGrillCommand(pi)
		registerPlanCommand(pi)
		registerSketchpadCommand(pi)
		registerFormalDesignCommand(pi)
		registerVerifyCommand(pi)
		registerGoalCommand(pi)
		registerTeamworkCommand(pi)
		registerSwarmCommand(pi)
		registerHydraCommand(pi)
		registerAutoresearchCommand(pi)
		registerVibeCommand(pi)
		return nil
	}
}

// InlineExtension returns the NamedInlineExtension descriptor for `builtin:workflows`.
func InlineExtension() extension.NamedInlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Factory(),
		Replaceable: true,
		Builtin:     true,
	}
}
