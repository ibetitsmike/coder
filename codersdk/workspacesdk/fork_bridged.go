package workspacesdk

// This file is fork code: it adds the client for the bridged process route
// of the agent, which bash in the fork-cli-tools experiment uses to start a
// process whose `coder tool` calls come back to coderd. Upstream does not
// have it.

import (
	"context"
	"net"
	"strconv"

	"github.com/coder/coder/v2/coderd/tracing"
	"github.com/coder/websocket"
)

// ForkBridgedProcessPath is the agent route of the bridged process stream.
// The stream protocol is forkclitool.BridgedVersion.
const ForkBridgedProcessPath = "/api/v0/processes/fork-bridged"

// ForkBridgedConn opens the bridged process stream of an agent.
type ForkBridgedConn interface {
	// ForkDialBridgedProcess opens the bridged process stream for the chat
	// in the extra headers of the connection. It never sends
	// CoderToolCallIDHeader: the tool call ID goes in the first message.
	ForkDialBridgedProcess(ctx context.Context) (*websocket.Conn, error)
}

var _ ForkBridgedConn = (*agentConn)(nil)

func (c *agentConn) ForkDialBridgedProcess(ctx context.Context) (*websocket.Conn, error) {
	ctx, span := tracing.StartSpan(ctx)
	defer span.End()

	host := net.JoinHostPort(c.agentAddress().String(), strconv.Itoa(AgentHTTPAPIServerPort))
	dialOpts := &websocket.DialOptions{
		HTTPClient:      c.apiClient(ctx),
		CompressionMode: websocket.CompressionNoContextTakeover,
	}
	c.headersMu.RLock()
	if len(c.extraHeaders) > 0 {
		dialOpts.HTTPHeader = c.extraHeaders.Clone()
		dialOpts.HTTPHeader.Del(CoderToolCallIDHeader)
	}
	c.headersMu.RUnlock()

	conn, res, err := websocket.Dial(ctx, "http://"+host+ForkBridgedProcessPath, dialOpts)
	if err != nil {
		if res == nil {
			return nil, err
		}
		return nil, readAgentError(res)
	}
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	return conn, nil
}
