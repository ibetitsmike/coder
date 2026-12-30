package chatd

import (
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
)

const (
	forkCLIRedirectExecute = "This chat runs commands with bash. Call bash with command and description."
	forkCLIRedirectRead    = "read_file is a command here, not a tool. Run it with bash: `coder tool read_file --help` shows its flags." +
		" Example: `coder tool read_file --path <file>` reads a file."
	forkCLIRedirectMCP = "mcp_tool is a command here, not a tool. Run it with bash: `coder tool mcp_tool --help` shows its flags."
)

// TestForkCLIRedirectNative sends native calls on a CLI turn. execute with
// a shell and the listed tools get the redirect. Active, deferred, provider,
// unlisted and unknown names keep their path, and so does every call of a
// turn without the bash tool or without a CLI runtime.
func TestForkCLIRedirectNative(t *testing.T) {
	t.Parallel()
	d, _ := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
	snap, err := d.snapshot()
	require.NoError(t, err)
	call := func(name string) fantasy.ToolCallContent {
		return fantasy.ToolCallContent{ToolCallID: "call-" + name, ToolName: name, Input: "{}"}
	}
	prepared := func(shell forkCLIShellState) turnEnvironment {
		return turnEnvironment{
			Tools:              []fantasy.AgentTool{&forkCLIBashTool{}, newForkCLITestTool("attach_file")},
			ActiveTools:        []string{forkCLIBashToolName, "attach_file"},
			AllowInactiveTools: map[string]bool{"deferred_tool": true},
			ProviderTools:      d.Env.ProviderTools,
			forkCLI:            &forkCLITurn{snap: snap, shell: shell},
		}
	}
	earlier := fantasy.ToolResultContent{ToolCallID: "call-bad", ToolName: "bad"}
	names := []string{
		chattool.ExecuteToolName, "read_file", "mcp_tool", "client_tool", askUserQuestionToolName,
		forkCLIBashToolName, "attach_file", "deferred_tool", "computer", chattool.FindToolsName, "nope",
	}
	calls := make([]fantasy.ToolCallContent, 0, len(names))
	for _, name := range names {
		calls = append(calls, call(name))
	}
	keptNames := []string{forkCLIBashToolName, "attach_file", "deferred_tool", "computer", chattool.FindToolsName, "nope"}

	t.Run("ShellReady", func(t *testing.T) {
		t.Parallel()
		kept, denied := forkCLIRedirectNative(prepared(forkCLIShellReady), calls, []fantasy.ToolResultContent{earlier})
		require.Equal(t, keptNames, forkCLIRedirectCallNames(kept))
		require.Equal(t, earlier, denied[0])
		got := forkCLIRedirectTexts(t, denied[1:])
		require.Equal(t, []string{chattool.ExecuteToolName, "read_file", "mcp_tool", "client_tool", askUserQuestionToolName}, forkCLIRedirectResultNames(denied[1:]))
		require.Equal(t, forkCLIRedirectExecute, got[chattool.ExecuteToolName])
		require.Equal(t, forkCLIRedirectRead, got["read_file"])
		require.Equal(t, forkCLIRedirectMCP, got["mcp_tool"])
		require.Equal(t, "client_tool is a command here, not a tool. Run it with bash: `coder tool client_tool --help` shows its flags.", got["client_tool"])
		require.True(t, strings.HasPrefix(got[askUserQuestionToolName],
			"ask_user_question is a command here, not a tool. Run it with bash: `coder tool ask_user_question --help` shows its flags. Example: `coder tool ask_user_question --json "),
			got[askUserQuestionToolName])
	})

	t.Run("ShellBuilding", func(t *testing.T) {
		t.Parallel()
		// Without a shell, execute keeps the not active answer, and the
		// listed tools still get the redirect.
		kept, denied := forkCLIRedirectNative(prepared(forkCLIShellBuilding), calls, nil)
		require.Equal(t, append([]string{chattool.ExecuteToolName}, keptNames...), forkCLIRedirectCallNames(kept))
		require.Equal(t, []string{"read_file", "mcp_tool", "client_tool", askUserQuestionToolName}, forkCLIRedirectResultNames(denied))
	})

	t.Run("NoCLITurn", func(t *testing.T) {
		t.Parallel()
		env := prepared(forkCLIShellReady)
		env.forkCLI = nil
		kept, denied := forkCLIRedirectNative(env, calls, []fantasy.ToolResultContent{earlier})
		require.Equal(t, calls, kept)
		require.Equal(t, []fantasy.ToolResultContent{earlier}, denied)
	})

	t.Run("NoBash", func(t *testing.T) {
		t.Parallel()
		env := prepared(forkCLIShellReady)
		env.Tools = env.Tools[1:]
		kept, denied := forkCLIRedirectNative(env, calls, nil)
		require.Equal(t, calls, kept)
		require.Empty(t, denied)
	})
}

// TestForkCLIRedirectNativeStep runs the redirect in a real turn. A step of
// native execute and read_file calls gets the redirects, and the next step
// runs a script beside a native client tool call and an unknown name. Only
// the script runs, and only the script and the unknown name reach the hooks.
func TestForkCLIRedirectNativeStep(t *testing.T) {
	t.Parallel()
	conn := forkCLIScriptParityConn{&forkCLIParityConn{}}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		script:  true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{
			forkCLITwoCallStep(
				chattest.AnthropicToolCallChunks(chattool.ExecuteToolName, `{"command":"ls"}`),
				chattest.AnthropicToolCallChunks("read_file", `{"path":"/tmp/a.txt"}`),
			),
			forkCLICallsStep(
				forkCLIBashStep(t, forkCLIScriptCommand),
				chattest.AnthropicToolCallChunks("sdk_tool", `{}`),
				chattest.AnthropicToolCallChunks("nope", `{}`),
			),
		},
	})
	f.wait(t, database.ChatStatusWaiting)

	got := make(map[string]string)
	for _, part := range f.toolParts(t, codersdk.ChatMessagePartTypeToolResult) {
		require.True(t, part.IsError || part.ToolName == forkCLIBashToolName, "%s: %s", part.ToolName, part.Result)
		got[part.ToolName] = string(part.Result)
	}
	require.Len(t, got, 5)
	require.Contains(t, got[chattool.ExecuteToolName], forkCLIRedirectExecute)
	require.Contains(t, got["read_file"], forkCLIRedirectRead)
	require.Contains(t, got["sdk_tool"], "sdk_tool is a command here, not a tool.")
	require.Contains(t, got["nope"], "Tool not active in this turn: nope")
	require.Contains(t, got[forkCLIBashToolName], "ok")
	for _, part := range f.toolParts(t, codersdk.ChatMessagePartTypeToolCall) {
		require.False(t, part.HookRewritten, part.ToolName)
	}
	require.Equal(t, []string{
		forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
		forkCLIToolEvent(agenthooks.EventPreToolUse, "nope"),
		forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
		forkCLIToolEvent(agenthooks.EventPostToolUse, "nope"),
	}, f.toolEvents())
	require.Equal(t, []string{"start " + forkCLIScriptCommand}, conn.recorded())
}

func forkCLIRedirectCallNames(calls []fantasy.ToolCallContent) []string {
	out := make([]string, 0, len(calls))
	for _, call := range calls {
		out = append(out, call.ToolName)
	}
	return out
}

func forkCLIRedirectResultNames(results []fantasy.ToolResultContent) []string {
	out := make([]string, 0, len(results))
	for _, result := range results {
		out = append(out, result.ToolName)
	}
	return out
}

// forkCLIRedirectTexts is the error text of each result by tool name. Each
// answers its own call.
func forkCLIRedirectTexts(t *testing.T, results []fantasy.ToolResultContent) map[string]string {
	t.Helper()
	out := make(map[string]string, len(results))
	for _, result := range results {
		require.Equal(t, "call-"+result.ToolName, result.ToolCallID)
		output, ok := result.Result.(fantasy.ToolResultOutputContentError)
		require.True(t, ok, "result is %T", result.Result)
		out[result.ToolName] = output.Error.Error()
	}
	return out
}
