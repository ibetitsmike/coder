package chatd

import (
	"context"
	"slices"
	"strconv"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkCLIControlNamespace names the request IDs of server control actions,
// so a retry of the same bash call claims the same journal row.
var forkCLIControlNamespace = uuid.MustParse("6f0c2a52-8a43-4c1e-9d7b-3c1f5e2a9b40")

// forkCLIControlRequestID is the request ID of the control action that the
// bash call bashCallID of the assistant message runs. It is the same on
// every attempt of the call.
func forkCLIControlRequestID(chatID uuid.UUID, assistantMessageID int64, bashCallID string) uuid.UUID {
	return uuid.NewSHA1(forkCLIControlNamespace, []byte(chatID.String()+"/"+strconv.FormatInt(assistantMessageID, 10)+"/"+bashCallID))
}

// forkCLIControlCall is one persisted bash call that the server runs as a
// control action.
type forkCLIControlCall struct {
	// Shell is the server's record of the turn's workspace shell now.
	Shell forkCLIShellState
	// Call is the bash call as the step committed it, with the input that
	// its pre tool use hooks left.
	Call fantasy.ToolCallContent
	// Journal is the scope of the bash call. Its key names Call.
	Journal *forkCLIJournalScope
	// Publish receives the parts the tool streams, addressed to the bash
	// call.
	Publish func(codersdk.ChatMessageRole, codersdk.ChatMessagePart)
	// Billing receives the run under BillingIndex, the place of the bash
	// call in its step.
	Billing      chatloop.ToolBillingRecorder
	BillingIndex int
	// Schedule, when set, places the inner call among the other calls of
	// the step, as a script's coordinator places its calls.
	Schedule forkCLIScheduler
	// StepResult is set when the step commits the bash call's result and
	// the chat loop publishes it, so the inner call's result is not
	// published as the bash call's result a second time.
	StepResult bool
	// ReplaySafe reports whether a lost run of the bound tool may run again
	// under the same tool call ID. Nil reports false for every tool, so a
	// lost call ends uncertain.
	ReplaySafe func(forkCLICatalogEntry) bool
}

// control runs one bash call that admitShell routes to a server control
// action. No grant authorizes it: the server decides the persisted call
// again on the current tools and policy, without hooks, and refuses it when
// the decision no longer names a server control action. A script never
// reaches this path, and it runs without a workspace. After that decision
// it is a dispatched call: the journal claim, the pre tool use hooks under
// the bound tool's name, the run, the post tool use hooks and the record of
// the outcome. The request ID is forkCLIControlRequestID of the bash call,
// so a retry replays the recorded outcome and runs no hook.
//
// Two limits hold. A replay, such as after a crash between the finish and
// the step's commit, returns the journal's copy of the result, which is
// redacted and bounded, not the result the run returned. The bash result
// carries no client metadata of the inner tool, so a card such as a child
// chat link must come from the nested call journal (#727).
func (d *forkCLIDispatcher) control(ctx context.Context, c forkCLIControlCall) forkCLIOutcome {
	result := forkclitool.CallResult{Version: forkclitool.Version}
	refuse := func(code forkclitool.ErrorCode, message string) forkCLIOutcome {
		result.Status = forkclitool.CallError
		result.Error = forkclitool.NewError(code, message)
		return forkCLIOutcome{Result: result}
	}
	if c.Call.ToolName != forkCLIBashToolName || c.Call.ToolCallID == "" {
		return refuse(forkclitool.ErrorInvalidInput, "the call is not a bash call")
	}
	journal, err := c.Journal.bind()
	if err == nil {
		err = d.controlScopeError(journal, c.Call.ToolCallID)
	}
	if err != nil {
		d.Logger.Warn(ctx, "bind control action journal", slog.Error(err))
		return refuse(forkclitool.ErrorInternal, "the call cannot be journaled")
	}
	result.RequestID = forkCLIControlRequestID(journal.Key.ChatID, journal.Key.AssistantMessageID, c.Call.ToolCallID)
	input, err := forkCLIDecodeShellInput([]byte(c.Call.Input))
	if err != nil {
		return refuse(forkclitool.ErrorInvalidInput, "the bash input is not valid")
	}
	snap, err := d.snapshot()
	if err != nil {
		d.Logger.Warn(ctx, "read script tool catalog", slog.Error(err))
		return refuse(forkclitool.ErrorInternal, "the tool catalog could not be read")
	}
	decision := snap.admitShell(c.Shell, input)
	if decision.Kind == forkCLIForegroundRejected {
		result.Status = forkclitool.CallError
		result.Error = decision.Refusal
		return forkCLIOutcome{Result: result}
	}
	result.ToolID = decision.Entry.ID
	if !decision.Kind.serverKind() || decision.Route != forkCLIControlServer {
		return refuse(forkclitool.ErrorUnavailable, "the command is not a server control action")
	}
	inv := forkCLIInvocation{RequestID: result.RequestID, ToolID: decision.Entry.ID, Input: decision.Input, NoAttach: decision.Options.NoAttach}
	journal.replaySafe = c.ReplaySafe != nil && c.ReplaySafe(decision.Entry)
	literal := decision.Kind == forkCLIForegroundLiteral || decision.Kind == forkCLIForegroundBootstrap
	publish := forkCLIReaddressParts(c.Publish, inv.RequestID.String(), c.Call)
	if literal || c.StepResult {
		publish = forkCLIDropToolResult(c.Publish, inv.RequestID.String(), c.Call)
	}
	ctx = withForkCLIControlBash(ctx, inv.RequestID.String(), c.Call.ToolCallID)
	out := d.run(ctx, snap, decision.Entry, inv, c.Schedule, journal, forkCLIRunOptions{
		Publish:      publish,
		Billing:      c.Billing,
		BillingIndex: c.BillingIndex,
	})
	if literal {
		output := decision.Options.Output
		out.literal = &output
		forkCLILiteralImage(ctx, &out)
	} else {
		out.media = nil
	}
	return out
}

// controlScopeError reports a journal scope that is not the bash call
// callID of this dispatcher's chat, organization and actor, so a wiring
// mistake never claims or runs a call under another chat's key.
func (d *forkCLIDispatcher) controlScopeError(journal *forkCLIJournalScope, callID string) error {
	key := journal.Key
	switch {
	case key.ProviderCallID != callID:
		return xerrors.New("the journal scope names another bash call")
	case d.Env.Chat.ID == uuid.Nil || key.ChatID != d.Env.Chat.ID ||
		d.Scope.ChatID != uuid.Nil && key.ChatID != d.Scope.ChatID:
		return xerrors.New("the journal scope names another chat")
	case d.Env.Chat.OrganizationID != uuid.Nil && key.OrganizationID != d.Env.Chat.OrganizationID ||
		d.Scope.OrganizationID != uuid.Nil && key.OrganizationID != d.Scope.OrganizationID:
		return xerrors.New("the journal scope names another organization")
	case d.Scope.ActorID != uuid.Nil && journal.ActorID != d.Scope.ActorID:
		return xerrors.New("the journal scope names another actor")
	}
	return nil
}

// forkCLIReplaySafe returns the ReplaySafe test of a control or literal
// call in chat. It follows the declaration of a built-in tool: a read_only
// or idempotent tool, and a call_id tool, which records its effect under
// the tool call ID that the step derives from the bash call. A rerun of a
// call_id tool returns that first effect. spawn_agent and message_agent
// key their effect by that ID only when their replay safe wrapper applies,
// so without it they stay uncertain. Every other tool, and any tool that
// is not built in, ends uncertain when it is lost.
func (p *Server) forkCLIReplaySafe(chat database.Chat) func(forkCLICatalogEntry) bool {
	subagents := p.nestedSubagentsEnabled() || p.forkTaskToolActive(chat)
	return func(entry forkCLICatalogEntry) bool {
		if entry.Source != forkCLISourceBuiltin {
			return false
		}
		decl, ok := forkToolDeclarations[entry.Name]
		switch {
		case !ok:
			return false
		case decl.replay == forkReplayReadOnly, decl.replay == forkReplayIdempotent:
			return true
		case decl.replay != forkReplayCallID:
			return false
		case entry.Name == spawnAgentToolName, entry.Name == messageAgentToolName:
			return subagents
		}
		return true
	}
}

// forkCLIReaddressParts publishes the parts of the inner call, which carry
// its request ID, as parts of the bash call that ran it. Other parts pass
// as they are.
//
// A part that only the user reads keeps the inner tool's name, so every
// reader treats it as the inner tool's part: a live delta or reset, which
// the tool's card renders, and the result of a tool in
// userOnlyResultToolNames, which is the user projection, not the model
// result. The interrupted step's conversion then stores that result for the
// user only, as for a native call. Any other result takes the bash name.
func forkCLIReaddressParts(publish func(codersdk.ChatMessageRole, codersdk.ChatMessagePart), innerID string, bash fantasy.ToolCallContent) func(codersdk.ChatMessageRole, codersdk.ChatMessagePart) {
	if publish == nil {
		return nil
	}
	return func(role codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
		if part.ToolCallID == innerID {
			part.ToolCallID = bash.ToolCallID
			if !forkCLIUserOnlyPart(part) {
				part.ToolName = bash.ToolName
			}
		}
		publish(role, part)
	}
}

// forkCLIUserOnlyPart reports whether part of an inner call reaches only
// the user: a live tool result delta or reset, or the result of a tool
// whose published result is its user projection.
func forkCLIUserOnlyPart(part codersdk.ChatMessagePart) bool {
	if part.Type != codersdk.ChatMessagePartTypeToolResult {
		return false
	}
	return part.ResultDelta != "" || part.ReasoningDelta != "" || part.ResultReset ||
		slices.Contains(userOnlyResultToolNames, part.ToolName)
}

// forkCLIDropToolResult is forkCLIReaddressParts without the inner call's
// tool result. A literal server call answers the bash call with the output
// `coder tool` prints, which the step commits, not the inner result. A
// control action that runs inside the step has its result committed and
// published by the step too. A part that forkCLIUserOnlyPart takes still
// passes: the step's result carries no user projection, and an interrupted
// step must keep the inner one for the user, not the model.
func forkCLIDropToolResult(publish func(codersdk.ChatMessageRole, codersdk.ChatMessagePart), innerID string, bash fantasy.ToolCallContent) func(codersdk.ChatMessageRole, codersdk.ChatMessagePart) {
	readdress := forkCLIReaddressParts(publish, innerID, bash)
	if readdress == nil {
		return nil
	}
	return func(role codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
		if part.ToolCallID == innerID && part.Type == codersdk.ChatMessagePartTypeToolResult && !forkCLIUserOnlyPart(part) {
			return
		}
		readdress(role, part)
	}
}
