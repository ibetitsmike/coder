package chatd

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/agentproc"
	"github.com/coder/coder/v2/codersdk/toolsdk/workspacetools"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli/forktoolclitest"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCLILiteralResultParity runs each command through the real
// `coder tool` against a bridge that answers with the case's result, into
// the buffer a workspace process keeps, as a shell would run it. The
// literal server route admits the same command and renders the same result.
// Both give the same execute result: the same output, exit code and
// truncation.
func TestForkCLILiteralResultParity(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 3*agentproc.MaxLineLength)
	big := strings.Repeat("line of output\n", 4000)
	cases := []struct {
		name    string
		command string
		// args are the CLI's arguments, or empty for the command's words.
		args   []string
		result forkclitool.CallResult
	}{
		{
			name:    "Success",
			command: "coder tool read_file --path a.txt",
			result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: "hello"}}},
		},
		{
			name:    "JSONContent",
			command: "coder tool read_file --path a.txt",
			result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "json", JSON: json.RawMessage(`{ "a" : 1 }`)}}},
		},
		{
			name:    "ToolError",
			command: "coder tool read_file --path a.txt",
			result: forkclitool.CallResult{
				Status: forkclitool.CallError,
				Error:  &forkclitool.Error{Code: forkclitool.ErrorToolFailed, Message: "no such file"},
			},
		},
		{
			name:    "Uncertain",
			command: "coder tool read_file --path a.txt",
			result: forkclitool.CallResult{
				Status: forkclitool.CallUncertain,
				Error:  &forkclitool.Error{Code: forkclitool.ErrorInternal, Message: "the worker was lost"},
			},
		},
		{
			name:    "Notice",
			command: "coder tool read_file --path a.txt",
			result: forkclitool.CallResult{
				Status:  forkclitool.CallCompleted,
				Notices: []string{"the file is large"},
				Content: []forkclitool.Content{{Type: "text", Text: "hello\n"}},
			},
		},
		{
			name:    "JSON",
			command: `coder tool read_file --json '{"path":"a.txt"}' --output json`,
			args:    []string{"read_file", "--json", `{"path":"a.txt"}`, "--output", "json"},
			result: forkclitool.CallResult{
				Status:  forkclitool.CallCompleted,
				Notices: []string{"the file is large"},
				Content: []forkclitool.Content{{Type: "text", Text: "hello"}},
			},
		},
		{
			name:    "JSONToolError",
			command: "coder tool read_file --path a.txt --output json",
			result: forkclitool.CallResult{
				Status: forkclitool.CallError,
				Error:  &forkclitool.Error{Code: forkclitool.ErrorToolFailed, Message: "no such file"},
			},
		},
		{
			name:    "LongLine",
			command: "coder tool read_file --path a.txt",
			result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: long}}},
		},
		{
			name:    "Truncated",
			command: "coder tool read_file --path a.txt",
			result:  forkclitool.CallResult{Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: big}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			d, _ := newForkCLIForegroundDispatcher(t)
			decision := forkCLITestAdmit(t, d, forkCLIShellStopped, tc.command, nil)
			require.Equal(t, forkCLIForegroundLiteral, decision.Kind)

			args := tc.args
			if len(args) == 0 {
				args = strings.Fields(tc.command)[2:]
			}
			shell, sent := forkCLIRunRealCLI(ctx, t, args, tc.result)
			literal := forkCLILiteralResult(fantasy.ToolCallContent{ToolCallID: "call_1", ToolName: forkCLIBashToolName}, decision.Options.Output, sent, 1500*time.Millisecond)
			require.Equal(t, "call_1", literal.ToolCallID)
			text, ok := literal.Result.(fantasy.ToolResultOutputContentText)
			require.True(t, ok, "literal result is %T", literal.Result)
			var got workspacetools.ExecuteResult
			require.NoError(t, json.Unmarshal([]byte(text.Text), &got))
			require.Equal(t, int64(1500), got.WallDurationMs)
			got.WallDurationMs = 0
			require.Equal(t, shell, got)
			switch tc.name {
			case "LongLine":
				require.Nil(t, got.Truncated)
				require.Less(t, len(got.Output), len(long))
			case "Truncated":
				require.NotNil(t, got.Truncated)
				require.Less(t, len(got.Output), len(big))
			}
		})
	}
}

// forkCLIRunRealCLI runs args with the real `coder tool` against a
// bridge that answers its call with result, with stdout and stderr in the
// buffer a workspace process keeps. It returns the execute result a shell
// gives and the result the bridge sent.
func forkCLIRunRealCLI(ctx context.Context, t *testing.T, args []string, result forkclitool.CallResult) (workspacetools.ExecuteResult, forkclitool.CallResult) {
	t.Helper()
	var sent forkclitool.CallResult
	bridge := &forktoolclitest.Bridge{
		Capabilities: []forkclitool.Capability{forkclitool.CapabilityCancel},
		Describe: func(_ context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
			return forkclitool.DescribeResult{
				Version:     forkclitool.Version,
				Tool:        forkclitool.ToolSummary{ID: "builtin:" + req.Name, Name: req.Name, Source: forkclitool.SourceBuiltin, Disposition: forkclitool.DispositionWorkspaceCLI},
				InputSchema: json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`),
			}, nil
		},
		Call: func(_ context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			sent = result
			sent.Version, sent.RequestID, sent.ToolID = forkclitool.Version, req.RequestID, req.ToolID
			return sent, nil
		},
	}
	buf := agentproc.NewHeadTailBuffer()
	code := forktoolcli.Run(ctx, forktoolcli.Env{
		Stdout: buf,
		Stderr: buf,
		Client: forkclitool.ClientInfo{Name: "coder", Version: "test"},
		Dial: func(context.Context) (io.ReadWriteCloser, error) {
			client, server := net.Pipe()
			serveCtx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = bridge.Serve(serveCtx, server)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			return client, nil
		},
	}, args)
	require.NotEmpty(t, sent.RequestID, "the CLI never sent the call")
	output, truncated := buf.Output()
	return workspacetools.ExitedResult(workspacesdk.ProcessOutputResponse{Output: output, ExitCode: &code, Truncated: truncated}), sent
}
