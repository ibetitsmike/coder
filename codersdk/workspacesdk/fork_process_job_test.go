package workspacesdk_test

// This file is fork code: it tests the client for the fork-only job log
// API.

import (
	"encoding/json"
	"errors"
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

// The client sends the range in the query, omits a zero limit, decodes a
// range and returns an agent error as a *codersdk.Error.
func TestAgentConnForkReadJobLog(t *testing.T) {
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

	const id = "0b6f7a43-0a6d-4bb1-8d5b-4a3c8f1f6e2a"
	want := workspacesdk.ForkReadJobLogResponse{
		Data:       "héllo",
		Offset:     4,
		NextOffset: 10,
		Size:       12,
		Growing:    true,
		Cut:        workspacesdk.ForkJobLogCutJobBytes,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v0/processes/{id}/fork-log", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.PathValue("id") {
		case id:
			assert.Equal(t, "4", q.Get("offset"))
			assert.Equal(t, "6", q.Get("limit"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(want)
		case "nolimit":
			assert.Equal(t, "0", q.Get("offset"))
			assert.False(t, q.Has("limit"), "a zero limit is not sent")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(workspacesdk.ForkReadJobLogResponse{})
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(codersdk.Response{
				Message: "The log was evicted.",
				Detail:  workspacesdk.ForkJobLogCutEvicted,
			})
		}
	})
	serveTailnetHTTP(t, agentTailnetConn, mux)

	conn := workspacesdk.NewAgentConn(clientConn, workspacesdk.AgentConnOptions{
		AgentID: agentID,
	})
	require.True(t, clientConn.AwaitReachable(ctx, agentIP))
	logConn, ok := conn.(workspacesdk.ForkJobLogConn)
	require.True(t, ok, "AgentConn must implement ForkJobLogConn")

	got, err := logConn.ForkReadJobLog(ctx, id, 4, 6)
	require.NoError(t, err)
	require.Equal(t, want, got)

	got, err = logConn.ForkReadJobLog(ctx, "nolimit", 0, 0)
	require.NoError(t, err)
	require.Equal(t, workspacesdk.ForkReadJobLogResponse{}, got)

	_, err = logConn.ForkReadJobLog(ctx, "gone", 0, 1)
	var sdkErr *codersdk.Error
	require.True(t, errors.As(err, &sdkErr), "error %v", err)
	require.Equal(t, http.StatusNotFound, sdkErr.StatusCode())
	require.Equal(t, workspacesdk.ForkJobLogCutEvicted, sdkErr.Detail)
}
