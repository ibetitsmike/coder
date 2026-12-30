package chatd

import (
	"bytes"
	"encoding/json"

	"charm.land/fantasy"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
)

// clientPending projects one bash call that preflightShell admitted as a
// client control action onto the pending dynamic tool call a client runs.
// The pending call takes the ID of the bash call, so a result correlates to
// it, and the name and parsed input of the effective dynamic tool, never the
// bash input. messages is the history the call came from. The call must be
// the only tool call of the last assistant message, checked before answered
// calls are dropped, and must still be unanswered. The plan must come from
// preflightShell of this snapshot for this call with the same original
// input, so a plan for another command or turn under the same ID projects
// nothing. Nothing runs, nothing is written and the history is not
// changed, so a result for the pending call has nowhere to go yet. It has
// no caller yet.
func (s *forkCLISnapshot) clientPending(messages []database.ChatMessage, call fantasy.ToolCallContent, plan forkCLIShellPlan) (pendingDynamicToolCall, error) {
	if call.ToolName != forkCLIBashToolName || call.ToolCallID == "" {
		return pendingDynamicToolCall{}, xerrors.New("the call is not a bash call")
	}
	stepCalls, answered, _, err := lastStepToolCalls(messages)
	if err != nil {
		return pendingDynamicToolCall{}, err
	}
	if len(stepCalls) != 1 {
		return pendingDynamicToolCall{}, xerrors.Errorf("the last step has %d tool calls, not only the bash call", len(stepCalls))
	}
	if last := stepCalls[0]; last.ToolCallID != call.ToolCallID || last.ToolName != call.ToolName || last.Input != call.Input {
		return pendingDynamicToolCall{}, xerrors.New("the call is not the last step's tool call")
	}
	if answered[call.ToolCallID] {
		return pendingDynamicToolCall{}, xerrors.New("the call is already answered")
	}
	return s.clientPendingPlan(call, plan)
}

// clientPendingPlan is the part of clientPending that checks the plan
// against the call as the model sent it, without the history.
func (s *forkCLISnapshot) clientPendingPlan(call fantasy.ToolCallContent, plan forkCLIShellPlan) (pendingDynamicToolCall, error) {
	if call.ToolName != forkCLIBashToolName || call.ToolCallID == "" {
		return pendingDynamicToolCall{}, xerrors.New("the call is not a bash call")
	}
	if plan.Preflight.Result != nil || plan.Preflight.Err != nil {
		return pendingDynamicToolCall{}, xerrors.New("the call's preflight did not admit it")
	}
	if plan.origin != s {
		return pendingDynamicToolCall{}, xerrors.New("the plan is from another snapshot")
	}
	if original := plan.original; original.ToolCallID != call.ToolCallID || original.ToolName != call.ToolName || original.Input != call.Input ||
		plan.Preflight.Call.ToolCallID != call.ToolCallID || plan.Preflight.Call.ToolName != call.ToolName {
		return pendingDynamicToolCall{}, xerrors.New("the plan is for another call")
	}
	decision := plan.Decision
	if decision.Kind != forkCLIForegroundControl || decision.Route != forkCLIControlClient || decision.Refusal != nil {
		return pendingDynamicToolCall{}, xerrors.New("the call is not a client control action")
	}
	// The plan comes from this snapshot, but its entry is checked again so
	// a plan from another turn cannot name a tool this turn's client lacks.
	i, refusal := s.bind(decision.Entry.ID)
	if refusal != nil {
		return pendingDynamicToolCall{}, refusal
	}
	entry := s.catalog.Entries[i]
	if route, ok := s.controlRoute(i); !ok || route != forkCLIControlClient || entry.Name != decision.Entry.Name {
		return pendingDynamicToolCall{}, xerrors.New("the plan's tool is not a client tool of this turn")
	}
	input := bytes.TrimSpace(decision.Input)
	if len(input) == 0 || input[0] != '{' || !json.Valid(input) {
		return pendingDynamicToolCall{}, xerrors.New("the plan's input is not a JSON object")
	}
	return pendingDynamicToolCall{
		ToolCallID: call.ToolCallID,
		ToolName:   entry.Name,
		Args:       string(input),
	}, nil
}
