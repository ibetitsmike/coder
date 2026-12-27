package workspacetools_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/coder/coder/v2/agent/agentproc"
	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/codersdk/toolsdk/workspacetools"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk/agentconnmock"
	"github.com/coder/coder/v2/testutil"
)

// TestForkOutputKeepsTail sends long outputs through the buffer of the agent,
// the JSON of its API and the limit of the server. The last line survives.
func TestForkOutputKeepsTail(t *testing.T) {
	t.Parallel()
	const last = "FAIL: 1 test failed"

	for name, line := range map[string]string{
		"ASCII": "ok",
		// The cuts of the agent split characters, which JSON makes longer.
		"MultiByte": strings.Repeat("☃", 25),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			buf := agentproc.NewHeadTailBuffer()
			for i := range 20000 {
				_, _ = fmt.Fprintln(buf, i, line)
			}
			_, _ = fmt.Fprintln(buf, last)
			output, truncated := buf.Output()
			data, err := json.Marshal(workspacesdk.ProcessOutputResponse{Output: output, Truncated: truncated, ExitCode: ptr.Ref(1)})
			require.NoError(t, err)
			var resp workspacesdk.ProcessOutputResponse
			require.NoError(t, json.Unmarshal(data, &resp))

			conn := agentconnmock.NewMockAgentConn(gomock.NewController(t))
			conn.EXPECT().ProcessOutput(gomock.Any(), "p", gomock.Any()).Return(resp, nil)
			read, err := workspacetools.ProcessOutput(ctx, conn, workspacetools.ProcessOutputRequest{ProcessID: "p"})
			require.NoError(t, err)
			for _, result := range []workspacetools.ExecuteResult{workspacetools.ExitedResult(resp), read} {
				require.Equal(t, resp.Output, result.Output)
				require.True(t, strings.HasSuffix(result.Output, "\n"+last+"\n"))
				// The counts of the agent describe the output of the result.
				require.LessOrEqual(t, result.Truncated.RetainedBytes, len(result.Output))
				require.Contains(t, result.Output, fmt.Sprintf("[omitted %d bytes]", result.Truncated.OmittedBytes))
			}
		})
	}
}

// TestForkOutputLimit bounds what an agent can pass by calling its output
// truncated.
func TestForkOutputLimit(t *testing.T) {
	t.Parallel()
	const slack = 256

	for _, tc := range []struct {
		name      string
		truncated *workspacesdk.ProcessTruncation
		size      int
		want      int
	}{
		{"AtSlack", &workspacesdk.ProcessTruncation{}, workspacetools.MaxOutputBytes + slack, workspacetools.MaxOutputBytes + slack},
		{"OverSlack", &workspacesdk.ProcessTruncation{}, workspacetools.MaxOutputBytes + slack + 1, workspacetools.MaxOutputBytes},
		{"NotTruncated", nil, workspacetools.MaxOutputBytes + 1, workspacetools.MaxOutputBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := workspacetools.ExitedResult(workspacesdk.ProcessOutputResponse{
				Output: strings.Repeat("x", tc.size), Truncated: tc.truncated,
			})
			require.Len(t, result.Output, tc.want)
			require.Equal(t, tc.truncated, result.Truncated)
		})
	}
}
