package agent_test

// This file is fork code: it tests that a replayed process_signal call that
// carries its tool call ID gets the saved response instead of a second
// signal (fork-tool-ordering).

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/agentsdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// TestAgent_ForkSignalReplay signals a process that exits on the signal, so
// a signal the agent runs again fails with 409 and a replay that the agent
// answers from its record succeeds.
func TestAgent_ForkSignalReplay(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	//nolint:dogsled // Only the agent connection is needed.
	conn, _, _, _, _ := setupAgent(t, agentsdk.Manifest{}, 0)
	conn.SetExtraHeaders(http.Header{workspacesdk.CoderChatIDHeader: {uuid.NewString()}})

	startID := uuid.New()
	started, err := conn.StartProcess(workspacesdk.WithToolCallID(ctx, startID), workspacesdk.StartProcessRequest{
		Command:    "sleep 300",
		Background: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := conn.CancelToolCall(workspacesdk.WithToolCallID(context.Background(), startID), startID)
		assert.NoError(t, err)
	})

	signalID := uuid.New()
	signalCtx := workspacesdk.WithForkSignalToolCall(workspacesdk.WithToolCallID(ctx, signalID))
	require.NoError(t, conn.SignalProcess(signalCtx, started.ID, "kill"))
	out, err := conn.ProcessOutput(ctx, started.ID, &workspacesdk.ProcessOutputOptions{Wait: true})
	require.NoError(t, err)
	require.False(t, out.Running)

	// The replay of the same call gets the saved success: the agent did
	// not signal the exited process again.
	require.NoError(t, conn.SignalProcess(signalCtx, started.ID, "kill"))

	requireNotRunning := func(t *testing.T, err error) {
		t.Helper()
		var sdkErr *codersdk.Error
		require.ErrorAs(t, err, &sdkErr)
		require.Equal(t, http.StatusConflict, sdkErr.StatusCode())
	}
	// A distinct call is a new signal.
	requireNotRunning(t, conn.SignalProcess(workspacesdk.WithForkSignalToolCall(workspacesdk.WithToolCallID(ctx, uuid.New())), started.ID, "kill"))
	// Without the fork flag SignalProcess sends no tool call ID, as
	// upstream does, so the agent signals again.
	requireNotRunning(t, conn.SignalProcess(workspacesdk.WithToolCallID(ctx, signalID), started.ID, "kill"))
	// A call without a tool call ID runs every time.
	requireNotRunning(t, conn.SignalProcess(workspacesdk.WithForkSignalToolCall(ctx), started.ID, "kill"))

	// The saved response outlives the process and the requests above.
	require.NoError(t, conn.SignalProcess(signalCtx, started.ID, "kill"))
	saved, err := conn.CancelToolCall(signalCtx, signalID)
	require.NoError(t, err)
	require.True(t, saved.Received)
	require.Equal(t, http.StatusOK, saved.Status)
}
