package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/agent/agentproc"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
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
	settled := fantasy.ToolResultContent{ToolCallID: call.ToolCallID, ToolName: call.ToolName}
	exitCode := forktoolcli.ResultExitCode(result)
	if err := forktoolcli.WriteResult(buf, buf, output, result); err != nil {
		if _, werr := buf.Write([]byte("coder tool: write the output: " + err.Error() + "\n")); werr != nil {
			settled.Result = fantasy.ToolResultOutputContentError{Error: werr}
			return settled
		}
		exitCode = forkclitool.ExitToolError
	}
	return forkCLIExitedResult(call, buf, exitCode, wall)
}

// forkCLIExitedResult is the bash result of a server command that wrote
// buf and exited with exitCode: the execute result the shell gives for a
// process that did the same.
func forkCLIExitedResult(call fantasy.ToolCallContent, buf *agentproc.HeadTailBuffer, exitCode int, wall time.Duration) fantasy.ToolResultContent {
	settled := fantasy.ToolResultContent{ToolCallID: call.ToolCallID, ToolName: call.ToolName}
	text, truncated := buf.Output()
	execute := workspacetools.ExitedResult(workspacesdk.ProcessOutputResponse{
		Output:    text,
		ExitCode:  &exitCode,
		Truncated: truncated,
	})
	execute.WallDurationMs = wall.Milliseconds()
	data, err := json.Marshal(execute)
	if err != nil {
		settled.Result = fantasy.ToolResultOutputContentError{Error: err}
		return settled
	}
	settled.Result = fantasy.ToolResultOutputContentText{Text: string(data)}
	return settled
}

// errForkCLILiteralNoCancel is the error of the cancel of a literal call
// whose tool cannot be canceled on the agent. Such a call gets the default
// interrupt result, as designed.
var errForkCLILiteralNoCancel = xerrors.New("the literal call cannot be canceled on the agent")

// forkCLIQuietCancelError logs err of the cancel of call at debug level
// and reports true when err is errForkCLILiteralNoCancel, which is not a
// failure. The caller logs any other error as a warning.
func forkCLIQuietCancelError(ctx context.Context, logger slog.Logger, call fantasy.ToolCallContent, err error) bool {
	if !errors.Is(err, errForkCLILiteralNoCancel) {
		return false
	}
	logger.Debug(ctx, "literal call gets the default interrupt result",
		slog.F("tool_call_id", call.ToolCallID), slog.F("reason", err.Error()))
	return true
}

// forkCLICancelLiteral cancels an interrupted bash call that ran as a
// literal server call. ok is false when the call has no journal row, so it
// is not one. A literal write_file or edit_files call is canceled on the
// agent as that tool, under the bash call's ID, and its result is the bash
// result the literal call gives. Any other literal returns an error, so the
// call gets the default interrupt result. A cancel the agent did not
// receive for a finished row also returns an error, so the result never
// says that a call which ran made no changes.
func (s *taskStarter) forkCLICancelLiteral(
	ctx context.Context,
	conn workspacesdk.AgentConn,
	chatID uuid.UUID,
	messageID int64,
	call fantasy.ToolCallContent,
	id uuid.UUID,
) (fantasy.ToolResponse, bool, error) {
	fdb, err := forkdb.From(s.opts.Store)
	if err != nil {
		return fantasy.ToolResponse{}, false, xerrors.Errorf("fork queries: %w", err)
	}
	row, err := fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{
		RequestID: forkCLIControlRequestID(chatID, messageID, call.ToolCallID),
		ChatID:    chatID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return fantasy.ToolResponse{}, false, nil
	}
	if err != nil {
		return fantasy.ToolResponse{}, false, xerrors.Errorf("get the literal call: %w", err)
	}
	var tool fantasy.AgentTool
	switch row.ToolID {
	case string(forkCLISourceBuiltin) + ":" + chattool.WriteFileToolName:
		tool = chattool.WriteFile(chattool.WriteFileOptions{})
	case string(forkCLISourceBuiltin) + ":" + chattool.EditFilesToolName:
		tool = chattool.EditFiles(chattool.EditFilesOptions{})
	default:
		return fantasy.ToolResponse{}, true, xerrors.Errorf("%q: %w", row.ToolID, errForkCLILiteralNoCancel)
	}
	name := tool.Info().Name
	canceled, err := conn.CancelToolCall(ctx, id)
	if err != nil {
		return fantasy.ToolResponse{}, true, xerrors.Errorf("cancel tool call: %w", err)
	}
	if !canceled.Received && forkclitool.EventState(row.State).Terminal() {
		return fantasy.ToolResponse{}, true, xerrors.New("the agent has no record of the finished literal call")
	}
	resp, err := chattool.CancelToolCall(ctx, forkCLICancelConn{AgentConn: conn, canceled: canceled}, id, name)
	if err != nil {
		return fantasy.ToolResponse{}, true, err
	}
	var output fantasy.ToolResultOutputContent = fantasy.ToolResultOutputContentText{Text: resp.Content}
	if resp.IsError {
		output = fantasy.ToolResultOutputContentError{Error: xerrors.New(resp.Content)}
	}
	result := forkCLICallResult(
		forkclitool.CallResult{Version: forkclitool.Version, RequestID: row.RequestID, ToolID: row.ToolID},
		[]fantasy.Content{fantasy.ToolResultContent{ToolCallID: call.ToolCallID, ToolName: name, Result: output}},
	)
	settled := forkCLILiteralResult(call, forkCLICancelOutput(call, name, tool), result, 0)
	text, ok := settled.Result.(fantasy.ToolResultOutputContentText)
	if !ok {
		return fantasy.ToolResponse{}, true, xerrors.Errorf("render the literal result: %s", forkCLIResultText(settled.Result))
	}
	return fantasy.NewTextResponse(text.Text), true, nil
}

// forkCLICancelOutput is the output format the bash call's command asks
// tool for, or text when the command does not parse as a call of it.
func forkCLICancelOutput(call fantasy.ToolCallContent, name string, tool fantasy.AgentTool) forktoolcli.Output {
	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	if err != nil {
		return forktoolcli.OutputText
	}
	invocation, err := forkclicommand.ParseInvocation(input.Command)
	if err != nil || invocation.Kind != forktoolcli.KindTool || invocation.Tool != name {
		return forktoolcli.OutputText
	}
	schema, err := forkCLIInputSchema(tool)
	if err != nil {
		return forktoolcli.OutputText
	}
	parsed, err := forkclicommand.ParseCall(schema, invocation)
	if err != nil {
		return forktoolcli.OutputText
	}
	return parsed.Output
}
