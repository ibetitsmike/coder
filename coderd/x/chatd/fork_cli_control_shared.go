package chatd

import (
	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
)

// forkCLIStepControlTools are the server control actions that may run
// inside the step beside the step's other calls, as a native call of the
// same tool runs beside its siblings. The step's coordinator orders them as
// the chat loop orders native calls: a serial tool waits for the calls
// before it, and calls with the same order key run in call order.
//
// The list is explicit, so a new standalone builtin runs alone until it is
// added here. The tools that stay alone are the pause names, which end or
// redirect the turn, the workspace lifecycle tools, which change the turn's
// binding, and advisor, which must be the only call of its step.
var forkCLIStepControlTools = map[string]struct{}{
	waitAgentToolName:                  {},
	"acp_wait_agent":                   {},
	"wait_for_events":                  {},
	awaitWorkflowToolName:              {},
	spawnAgentToolName:                 {},
	taskToolName:                       {},
	messageAgentToolName:               {},
	"interrupt_agent":                  {},
	"archive_agent":                    {},
	"list_agents":                      {},
	"acp_spawn_agent":                  {},
	"acp_message_agent":                {},
	"acp_interrupt_agent":              {},
	"manage_automations":               {},
	"schedule_wakeup":                  {},
	"notify_user":                      {},
	"message_family_chat":              {},
	"list_family_chats":                {},
	"search_chats":                     {},
	"read_chat_transcript":             {},
	recallToolName:                     {},
	runWorkflowToolName:                {},
	"list_workflows":                   {},
	listWorkspacesToolName:             {},
	chattool.ReadMemoryToolName:        {},
	chattool.SaveMemoryToolName:        {},
	chattool.EditMemoryToolName:        {},
	chattool.DeleteMemoryToolName:      {},
	chattool.ConsolidateMemoryToolName: {},
}

// steppedControl reports whether decision is a server control action that
// runs inside the step beside its siblings. A tool that ends the turn after
// it runs or must be the only call of its step stays alone, whatever the
// list says.
func (s *forkCLISnapshot) steppedControl(decision forkCLIForegroundDecision) bool {
	if decision.Kind != forkCLIForegroundControl || decision.Route != forkCLIControlServer {
		return false
	}
	name := decision.Entry.Name
	if _, ok := forkCLIStepControlTools[name]; !ok || decision.Entry.ID != forkCLIControlPauseToolID(name) {
		return false
	}
	_, stopAfter := s.env.StopAfterTools[name]
	return !stopAfter && !s.env.ExclusiveToolNames[name]
}

// isStepCall reports whether call is a bash call that runs on the server
// inside the step beside its siblings: a literal or bootstrap call, or a
// server control action that steppedControl admits.
func (t *forkCLITurn) isStepCall(call fantasy.ToolCallContent) bool {
	if t.isLiteralCall(call) {
		return true
	}
	if t.control == nil || call.ToolName != forkCLIBashToolName {
		return false
	}
	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	if err != nil {
		return false
	}
	return t.snap.steppedControl(t.snap.admitShell(t.shell, input))
}
