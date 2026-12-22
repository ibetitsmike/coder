package chatd

import (
	"encoding/json"
	"time"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/agent/agentproc"
	"github.com/coder/coder/v2/codersdk/toolsdk/workspacetools"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// forkCLILiteralResult is the bash result of a literal server call: the
// execute result the shell gives when `coder tool` prints result and exits.
// The CLI's own writer renders the output, stdout then stderr in the order
// it writes them, into the buffer a workspace process keeps, so the size
// limit and the truncation are the shell's. A write that fails ends as the
// CLI ends: its message on stderr and the tool error exit code.
func forkCLILiteralResult(call fantasy.ToolCallContent, output forktoolcli.Output, result forkclitool.CallResult, wall time.Duration) fantasy.ToolResultContent {
	buf := agentproc.NewHeadTailBuffer()
	exitCode := forktoolcli.ResultExitCode(result)
	if err := forktoolcli.WriteResult(buf, buf, output, result); err != nil {
		_, _ = buf.Write([]byte("coder tool: write the output: " + err.Error() + "\n"))
		exitCode = forkclitool.ExitToolError
	}
	text, truncated := buf.Output()
	execute := workspacetools.ExitedResult(workspacesdk.ProcessOutputResponse{
		Output:    text,
		ExitCode:  &exitCode,
		Truncated: truncated,
	})
	execute.WallDurationMs = wall.Milliseconds()
	settled := fantasy.ToolResultContent{ToolCallID: call.ToolCallID, ToolName: call.ToolName}
	data, err := json.Marshal(execute)
	if err != nil {
		settled.Result = fantasy.ToolResultOutputContentError{Error: err}
		return settled
	}
	settled.Result = fantasy.ToolResultOutputContentText{Text: string(data)}
	return settled
}
