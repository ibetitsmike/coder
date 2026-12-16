package chatd

// This file is fork code: it tests that process_signal asks SignalProcess
// for the tool call ID only with fork-tool-ordering on.

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk/agentconnmock"
	"github.com/coder/coder/v2/testutil"
)

func TestForkReplaySafeSignal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		experiments codersdk.Experiments
		want        bool
	}{
		{name: "On", experiments: codersdk.Experiments{codersdk.ExperimentForkToolOrdering}, want: true},
		{name: "Off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			conn := agentconnmock.NewMockAgentConn(gomock.NewController(t))
			flags := make(chan bool, 1)
			conn.EXPECT().SignalProcess(gomock.Any(), "proc", "terminate").DoAndReturn(func(ctx context.Context, _, _ string) error {
				flags <- workspacesdk.ForkSignalToolCall(ctx)
				return nil
			})
			signal := chattool.ProcessSignal(chattool.ProcessToolOptions{
				GetWorkspaceConn: func(context.Context) (workspacesdk.AgentConn, error) { return conn, nil },
			})
			server := &Server{experiments: tc.experiments}
			tools, err := server.appendForkTools(ctx, []fantasy.AgentTool{signal}, database.Chat{ID: uuid.New()}, uuid.Nil)
			require.NoError(t, err)
			tool := findToolByName(tools, processSignalToolName)
			require.NotNil(t, tool)

			resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call", Name: processSignalToolName, Input: `{"process_id":"proc","signal":"terminate"}`})
			require.NoError(t, err)
			require.False(t, resp.IsError, resp.Content)
			require.Equal(t, tc.want, testutil.RequireReceive(ctx, t, flags))
		})
	}
}
