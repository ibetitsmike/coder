package chatd

import (
	"context"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/agent/agentproc"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// isDiscoveryCall reports whether call is a bash call that the turn answers
// on the server as literal help, list or whoami, inside the step beside its
// siblings.
func (t *forkCLITurn) isDiscoveryCall(call fantasy.ToolCallContent) bool {
	if call.ToolName != forkCLIBashToolName {
		return false
	}
	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	return err == nil && t.snap.admitShell(t.shell, input).Kind == forkCLIForegroundDiscovery
}

// runDiscovery answers one literal help, list or whoami bash call of the
// step from the turn's snapshot, with the CLI's own code, so the output and
// the exit code are the ones the CLI gives through the bridge. The call is
// decided again on the current tools and policy, without hooks. It reads
// the catalog the turn bound, so it lists only the tools the turn may call.
// It claims nothing in the journal and bills nothing, and its bash post
// tool use hook runs as a script's does.
func (st *forkCLIScriptStep) runDiscovery(ctx context.Context, call fantasy.ToolCall) fantasy.ToolResponse {
	chatloop.ForkUnbillCall(ctx)
	clock := st.s.opts.Clock
	start := clock.Now()
	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	if err != nil {
		return fantasy.NewTextErrorResponse("invalid input: " + err.Error())
	}
	decision := st.turn.snap.admitShell(st.turn.shell, input)
	if decision.Kind != forkCLIForegroundDiscovery {
		return fantasy.NewTextErrorResponse("bash is not available in this chat yet")
	}
	buf := agentproc.NewHeadTailBuffer()
	code, handled := forktoolcli.Discover(ctx, buf, buf, decision.Invocation, forkCLIServerDiscovery{st: st, parentCallID: call.ID})
	if !handled {
		return fantasy.NewTextErrorResponse("the command is not help, list or whoami")
	}
	content := fantasy.ToolCallContent{ToolCallID: call.ID, ToolName: forkCLIBashToolName, Input: call.Input}
	switch r := forkCLIExitedResult(content, buf, code, clock.Since(start)).Result.(type) {
	case fantasy.ToolResultOutputContentText:
		return fantasy.NewTextResponse(r.Text)
	case fantasy.ToolResultOutputContentError:
		return fantasy.NewTextErrorResponse(r.Error.Error())
	default:
		return fantasy.NewTextErrorResponse("the call returned no result")
	}
}

// forkCLIServerDiscovery answers the CLI's read methods from the turn's
// snapshot, as the bridge answers them from the dispatcher's.
type forkCLIServerDiscovery struct {
	st           *forkCLIScriptStep
	parentCallID string
}

// Whoami reports the chat and the catalog digest. A call on the server runs
// in no process and has no grant that expires, so the grant names no
// process and no expiry, and the call has no capability: no process can
// cancel it.
func (d forkCLIServerDiscovery) Whoami(context.Context, forkclitool.WhoamiRequest) (forkclitool.Whoami, error) {
	chat := d.st.prepared.Chat
	return forkclitool.Whoami{
		Version: forkclitool.Version,
		Grant: forkclitool.Grant{
			ActorID:        chat.OwnerID,
			OrganizationID: chat.OrganizationID,
			ChatID:         chat.ID,
			AgentID:        chat.AgentID.UUID,
			WorkspaceID:    chat.WorkspaceID.UUID,
			PolicyDigest:   d.st.turn.snap.digest,
			ParentCallID:   d.parentCallID,
		},
		Capabilities: []forkclitool.Capability{},
	}, nil
}

func (d forkCLIServerDiscovery) List(context.Context, forkclitool.ListRequest) (forkclitool.ListResult, error) {
	return forkCLIListResult(d.st.turn.snap), nil
}

func (d forkCLIServerDiscovery) Describe(_ context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
	result, refusal := forkCLIDescribeResult(d.st.turn.snap, req.Name)
	if refusal != nil {
		return result, refusal
	}
	return result, nil
}
