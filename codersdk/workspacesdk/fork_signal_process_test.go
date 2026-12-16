package workspacesdk_test

// This file is fork code: it tests that SignalProcess sends the tool call ID
// only when chatd asks for it (fork-tool-ordering).

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/tailnet"
	"github.com/coder/coder/v2/tailnet/tailnettest"
	"github.com/coder/coder/v2/testutil"
)

func TestAgentConnForkSignalToolCall(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	derpMap, _ := tailnettest.RunDERPAndSTUN(t)
	clientID := uuid.New()
	agentID := uuid.New()
	clientConn, _ := newTailnetConn(t, derpMap, clientID, "client")
	agentTailnetConn, agentIP := newTailnetConn(t, derpMap, agentID, "agent")
	stitchTailnet(t, map[uuid.UUID]*tailnet.Conn{
		clientID: clientConn,
		agentID:  agentTailnetConn,
	})

	headers := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v0/processes/{id}/signal", func(w http.ResponseWriter, r *http.Request) {
		var req workspacesdk.SignalProcessRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "proc", r.PathValue("id"))
		assert.Equal(t, "terminate", req.Signal)
		headers <- r.Header.Get(workspacesdk.CoderToolCallIDHeader)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(codersdk.Response{Message: "ok"})
	})
	serveTailnetHTTP(t, agentTailnetConn, mux)

	conn := workspacesdk.NewAgentConn(clientConn, workspacesdk.AgentConnOptions{AgentID: agentID})
	require.True(t, clientConn.AwaitReachable(ctx, agentIP))

	id := uuid.New()
	tests := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{name: "ToolCallAndFlag", ctx: workspacesdk.WithForkSignalToolCall(workspacesdk.WithToolCallID(ctx, id)), want: id.String()},
		// Upstream behavior: the agent signals on every request.
		{name: "ToolCallOnly", ctx: workspacesdk.WithToolCallID(ctx, id)},
		// A call without a provider ID runs at least once.
		{name: "FlagOnly", ctx: workspacesdk.WithForkSignalToolCall(ctx)},
	}
	for _, tc := range tests {
		require.NoError(t, conn.SignalProcess(tc.ctx, "proc", "terminate"), tc.name)
		require.Equal(t, tc.want, testutil.RequireReceive(ctx, t, headers), tc.name)
	}
}
