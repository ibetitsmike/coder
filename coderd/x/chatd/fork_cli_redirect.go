package chatd

import (
	"slices"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
)

// forkCLIRedirectNative answers the calls of a CLI turn that name a tool by
// its native name instead of through bash. A call to execute on a turn with
// a shell, or to a tool that `coder tool list` shows on this turn, gets an
// error result that says how to run it. It never runs and no hook sees it.
// Every other call keeps its path, including calls to names the turn does
// not list, which keep the not active answer and their hooks. It appends
// the error results to denied.
func forkCLIRedirectNative(prepared turnEnvironment, calls []fantasy.ToolCallContent, denied []fantasy.ToolResultContent) (kept []fantasy.ToolCallContent, _ []fantasy.ToolResultContent) {
	turn := prepared.forkCLI
	if turn == nil || turn.snap == nil || !forkCLITurnHasBash(prepared) {
		return calls, denied
	}
	runners := make(map[string]bool, len(prepared.ProviderTools))
	for _, provider := range prepared.ProviderTools {
		if provider.Runner != nil {
			runners[provider.Runner.Info().Name] = true
		}
	}
	listed := make(map[string]bool)
	for _, tool := range forkCLIBridgeListed(turn.snap) {
		listed[tool.Name] = true
	}
	shell := turn.shell == forkCLIShellReady && turn.snap.permitsShell()

	kept = make([]fantasy.ToolCallContent, 0, len(calls))
	for _, call := range calls {
		name := call.ToolName
		var message string
		switch {
		case len(prepared.ActiveTools) == 0 || slices.Contains(prepared.ActiveTools, name),
			prepared.AllowInactiveTools[name], runners[name]:
		case name == chattool.ExecuteToolName && shell:
			message = "This chat runs commands with bash. Call bash with command and description."
		case listed[name]:
			message = forkCLIListedRedirect(name)
		}
		if message == "" {
			kept = append(kept, call)
			continue
		}
		denied = append(denied, *forkCLIShellRefusal(call, message))
	}
	return kept, denied
}

// forkCLIListedRedirect is the answer to a native call of a listed tool,
// with the example of the guidance when it has one.
func forkCLIListedRedirect(name string) string {
	message := name + " is a command here, not a tool. Run it with bash: `coder tool " + name + " --help` shows its flags."
	example := forkCLICommonCommands(map[string]bool{name: true})
	if name == "read_file" {
		example = []string{"`coder tool read_file --path <file>` reads a file"}
	}
	if len(example) > 0 {
		message += " Example: " + example[0] + "."
	}
	return message
}
