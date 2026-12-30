package chatd

import (
	"context"
	"encoding/json"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chaterror"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
)

// forkCLITurn is the CLI runtime of one generation step: the snapshot of
// the turn's tools, the server's shell state and the turn's shell policy.
// A turn without it runs every tool call, bash included, on the upstream
// path. Only forkCLITurnSource sets it. In production the source is
// forkCLIProductionTurn, which leaves computer-use chats and legacy flat
// steps without it.
type forkCLITurn struct {
	snap  *forkCLISnapshot
	shell forkCLIShellState
	// admit is the turn's shell policy, forkCLIShellHooks.Admit.
	admit func(forkCLIShellInput) error
	// control runs the bash calls that admitShell routes to a server
	// control action. Without it such a call is refused.
	control *forkCLIControlRuntime
	// script runs the bash calls that admitShell admits as a script.
	// Without it such a call is refused.
	script *forkCLIScriptRuntime
	// agentOS is the operating_system of the workspace agent row, or ""
	// when the turn did not load the row. It picks the guidance of an
	// agent whose platform has no tool bridge.
	agentOS string
	// note is text that follows the guidance of the turn, or "".
	note string
}

// forkWithCLITurn sets the CLI runtime of the step on env. Without a source
// it returns env as it is, so the step costs no query and no hook. The
// shell state of a turn is always the server's, from forkCLIShell, so a
// source cannot claim a shell the server has not seen.
func (p *Server) forkWithCLITurn(ctx context.Context, workspace *turnWorkspaceContext, env turnEnvironment) (turnEnvironment, error) {
	if p.forkCLITurnSource == nil {
		return env, nil
	}
	turn, err := p.forkCLITurnSource(ctx, &env)
	if err != nil {
		if env.cleanup != nil {
			env.cleanup()
		}
		return turnEnvironment{}, err
	}
	if turn != nil {
		shell, err := p.forkCLIShell(ctx, workspace)
		if err != nil {
			if env.cleanup != nil {
				env.cleanup()
			}
			return turnEnvironment{}, err
		}
		turn.shell = shell
		turn.agentOS = workspace.forkCLIAgentOS()
		turn.note = p.forkCommandModelEnvGuidance(turn)
		env = forkCLIWithGuidance(env, turn)
		// The source took its snapshot, so script calls keep the unmarked
		// tool.
		env.Tools = forkWithModelMediaTool(env, p.db.GetChatFileByID)
		env = forkCLICompactionTools(env)
	}
	env.forkCLI = turn
	return env, nil
}

// forkCLIPark is the one bash call of a step that preflightShell admitted
// as a client control action and that the step parks in requires_action.
// call is the call as the model sent it, and plan its preflight.
type forkCLIPark struct {
	call fantasy.ToolCallContent
	plan forkCLIShellPlan
}

// forkAdmitCLIStep is admitStepToolCalls for a step of a turn with the CLI
// runtime. It handles the step only when the turn has the runtime and the
// projected bash tool, and the step has an unanswered bash call, no
// duplicate call IDs and no rejected exclusive batch. Otherwise handled is
// false and the caller admits the step as upstream does.
//
// Each unanswered bash call runs its pre tool use hooks once, through
// forkCLIShellHooks, never through the generic hooks. A client control
// action that they admit then runs the hooks of its client tool once,
// under that tool's name, through preClientTool. Only a control action or
// a script may run: a client control action, a server one when the turn
// has the control runtime, or a script when the turn has the script
// runtime. Any other bash call is refused before its hooks, and so is a
// control action that shares its step with another call, answered or not,
// because it runs alone. A client control action whose hooks admit it and
// whose row would bind becomes the park. A server control action whose
// hooks admit it stays unanswered, and executeLocalTools runs it through
// forkExecuteCLIControl. A script whose hooks admit it stays unanswered
// too, and runs as the bash tool on the upstream path, beside the step's
// other calls. The other calls are admitted by admitStepToolCalls. The bash
// calls run their hooks before the other calls do.
//
// The messages of a client control action keep the model's bash input, and
// the effective input, after the rewrites of both hooks, goes only into the
// row of the park. A rewrite by the hooks of either the bash call or the
// client tool marks the call hook rewritten in the messages of the park. A
// server control action or a script whose hooks rewrote it is committed
// with the effective input as an override, so the call that runs is the
// call the hooks admitted.
func (s *taskStarter) forkAdmitCLIStep(
	ctx context.Context,
	input chatWorkerTaskStartInput,
	prepared turnEnvironment,
	content []fantasy.Content,
) (chathooks.PreToolUseExecutionResult, *forkCLIPark, bool, error) {
	turn := prepared.forkCLI
	if turn == nil || !forkCLITurnHasBash(prepared) {
		return chathooks.PreToolUseExecutionResult{}, nil, false, nil
	}
	pending := chathooks.PendingToolCalls(content)
	toolCalls := withoutResolvedToolCalls(content, pending)
	if len(pending) == 0 || exclusiveBatchRejected(toolCalls, prepared.ExclusiveToolNames) ||
		chathooks.RejectDuplicateToolUseIDs(pending) != nil {
		return chathooks.PreToolUseExecutionResult{}, nil, false, nil
	}
	bash := make(map[string]bool)
	for _, call := range toolCalls {
		if call.ToolName == forkCLIBashToolName {
			bash[call.ToolCallID] = true
		}
	}
	if len(bash) == 0 {
		return chathooks.PreToolUseExecutionResult{}, nil, false, nil
	}

	var out chathooks.PreToolUseExecutionResult
	var park *forkCLIPark
	refuse := func(call fantasy.ToolCallContent, message string) {
		out.Denied = append(out.Denied, *forkCLIShellRefusal(call, message))
	}
	hooks := forkCLIShellHooks{
		Hooks: s.server.hooks,
		Chat:  chathooks.ChatFor(prepared.Chat, input.hookTurnID()),
		Admit: turn.admit,
	}
	for _, call := range toolCalls {
		if !bash[call.ToolCallID] {
			continue
		}
		shellInput, err := forkCLIDecodeShellInput([]byte(call.Input))
		if err != nil {
			refuse(call, "invalid input: "+err.Error())
			continue
		}
		decision := turn.snap.admitShell(turn.shell, shellInput)
		if decision.Kind == forkCLIForegroundRejected {
			refuse(call, decision.Refusal.Error())
			continue
		}
		client := decision.Kind == forkCLIForegroundControl && decision.Route == forkCLIControlClient
		server := turn.control != nil && decision.Route == forkCLIControlServer && decision.Kind.serverKind()
		script := turn.script != nil && decision.Kind == forkCLIForegroundScript
		// Discovery reads the turn's snapshot and claims nothing, so it
		// needs neither a control nor a script runtime.
		discovery := decision.Kind == forkCLIForegroundDiscovery
		if !client && !server && !script && !discovery {
			refuse(call, "bash is not available in this chat yet")
			continue
		}
		if server {
			if message := forkCLIControlUnsupported(prepared, decision.Entry.Name); message != "" {
				refuse(call, message)
				continue
			}
		}
		// A literal, bootstrap or discovery call runs inside the step beside
		// its siblings, and so does a control action that steppedControl
		// admits. Any other control action ends or changes the turn, so it
		// runs alone, and only that call is refused.
		stepped := discovery || server && (decision.Kind == forkCLIForegroundLiteral ||
			decision.Kind == forkCLIForegroundBootstrap || turn.snap.steppedControl(decision))
		if len(pending) > 1 && !script && !stepped {
			side := "client"
			if server {
				side = "server"
			}
			refuse(call, decision.Entry.Name+" runs on the "+side+", so it must be the only tool call of its step. Call it again alone.")
			continue
		}
		plan := turn.snap.preflightShell(ctx, hooks, turn.shell, call)
		if client {
			plan = hooks.preClientTool(ctx, plan)
		}
		out.Results = append(out.Results, plan.Preflight.HookResults...)
		if err := plan.Preflight.Err; err != nil {
			s.forkCountFindTools(prepared, toolCalls)
			if chaterror.Classify(err).Kind != codersdk.ChatErrorKindHookDispatchFailed {
				err = chathooks.GenerationDispatchError(agenthooks.EventPreToolUse, err)
			}
			return chathooks.PreToolUseExecutionResult{}, nil, true, err
		}
		if plan.Preflight.Result != nil {
			out.Denied = append(out.Denied, *plan.Preflight.Result)
			continue
		}
		if server || script || discovery {
			if plan.Preflight.Call.Input != call.Input {
				if out.Overrides == nil {
					out.Overrides = make(map[string]json.RawMessage)
				}
				out.Overrides[call.ToolCallID] = json.RawMessage(plan.Preflight.Call.Input)
			}
			continue
		}
		pendingCall, err := turn.snap.clientPendingPlan(call, plan)
		if err == nil {
			err = forkdb.ValidateChatClientPendingCallArgs(pendingCall.Args)
		}
		if err != nil {
			refuse(call, forkCLICannotHand(err))
			continue
		}
		park = &forkCLIPark{call: call, plan: plan}
	}

	rest := make([]fantasy.Content, 0, len(content))
	for _, block := range content {
		if call, ok := fantasy.AsContentType[fantasy.ToolCallContent](block); ok && bash[call.ToolCallID] {
			continue
		}
		rest = append(rest, block)
	}
	others, err := s.admitStepToolCalls(ctx, input, prepared, rest)
	if err != nil {
		return chathooks.PreToolUseExecutionResult{}, nil, true, err
	}
	out.Denied = append(out.Denied, others.Denied...)
	out.Results = append(out.Results, others.Results...)
	for id, override := range others.Overrides {
		if out.Overrides == nil {
			out.Overrides = make(map[string]json.RawMessage)
		}
		out.Overrides[id] = override
	}
	return out, park, true, nil
}

// forkCLICannotHand is the result of a client control action that the
// hooks admitted but that the server could not park.
func forkCLICannotHand(err error) string {
	return "bash could not hand the call to the client: " + err.Error()
}

// forkCLITurnHasBash reports whether the turn's bash tool is the projected
// bash tool, so a bash call of the step is a call of the CLI runtime.
func forkCLITurnHasBash(prepared turnEnvironment) bool {
	for _, tool := range prepared.Tools {
		if _, ok := tool.(*forkCLIBashTool); ok && tool.Info().Name == forkCLIBashToolName {
			return true
		}
	}
	return false
}

// forkCountFindTools counts the find_tools calls of a batch that a hook
// dispatch failure discards, as admitStepToolCalls does.
func (s *taskStarter) forkCountFindTools(prepared turnEnvironment, toolCalls []fantasy.ToolCallContent) {
	if !prepared.BuiltinToolNames[chattool.FindToolsName] {
		return
	}
	for _, call := range toolCalls {
		if call.ToolName == chattool.FindToolsName {
			s.server.metrics.FindToolsCallsTotal.Inc()
		}
	}
}
