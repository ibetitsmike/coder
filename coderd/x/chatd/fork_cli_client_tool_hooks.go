package chatd

import (
	"context"
	"encoding/json"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/x/agenthooks/dispatch"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
)

// preClientTool runs the pre tool use hooks of the client tool that a bash
// call admitted by preflightShell names, after the hooks of the bash call.
// Hooks see the client tool under its own name, with the bash call's ID and
// the input the command parsed to, as they see a dynamic tool call the
// model makes. A denial answers the bash call. A rewrite replaces
// Decision.Input, which becomes the args of the row, and clientPendingPlan
// refuses one that is not a JSON object. The input has no schema check,
// because upstream checks only builtin tools. A plan that does not run is
// returned unchanged.
func (h forkCLIShellHooks) preClientTool(ctx context.Context, plan forkCLIShellPlan) forkCLIShellPlan {
	if plan.Preflight.Result != nil || plan.Preflight.Err != nil {
		return plan
	}
	call := plan.Preflight.Call
	canceled := func() forkCLIShellPlan {
		plan.Preflight.Result = forkCLIShellRefusal(call, "the call was canceled before it started")
		plan.Decision = forkCLIForegroundDecision{}
		return plan
	}
	preflight, err := h.Hooks.PreflightPendingToolCalls(ctx, h.Chat, []fantasy.ToolCallContent{{
		ToolCallID: call.ToolCallID,
		ToolName:   plan.Decision.Entry.Name,
		Input:      string(plan.Decision.Input),
	}})
	if err != nil && ctx.Err() != nil {
		return canceled()
	}
	if err != nil {
		plan.Preflight.Err = chathooks.GenerationDispatchError(agenthooks.EventPreToolUse, err)
		plan.Decision = forkCLIForegroundDecision{}
		return plan
	}
	plan.Preflight.HookResults = append(plan.Preflight.HookResults, preflight.Results...)
	if len(preflight.Denied) > 0 {
		denied := preflight.Denied[0]
		denied.ToolName = call.ToolName
		plan.Preflight.Result = &denied
		plan.Decision = forkCLIForegroundDecision{}
		return plan
	}
	if ctx.Err() != nil {
		return canceled()
	}
	if override, overridden := preflight.Overrides[call.ToolCallID]; overridden {
		plan.Decision.Input = append(json.RawMessage(nil), override...)
		plan.clientRewritten = true
	}
	return plan
}

// postClientTool runs the post tool use hooks of a client tool result under
// the client tool's name, as upstream runs them for a dynamic tool result.
func (h forkCLIShellHooks) postClientTool(ctx context.Context, pending forkCLIClientPendingCall, result chatstate.ToolResultInput) ([]*chathooks.Result, error) {
	response, err := h.Hooks.Trigger(ctx, h.Chat, chathooks.DynamicPostToolUseMessage(codersdk.ToolResult{
		ToolCallID: pending.Client.ToolCallID,
		Output:     result.Output,
		IsError:    result.IsError,
	}, pending.Client.ToolName), agenthooks.EventPostToolUse, dispatch.CapacityClassGeneration)
	if err != nil {
		return nil, chathooks.GenerationDispatchError(agenthooks.EventPostToolUse, err)
	}
	return []*chathooks.Result{response}, nil
}
