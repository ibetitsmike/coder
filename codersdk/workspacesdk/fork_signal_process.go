package workspacesdk

// This file is fork code: it lets chatd send the tool call ID of a
// process_signal call with its signal request, behind the fork-tool-ordering
// experiment. The agent then runs the signal once per chat and tool call ID
// and answers a replay of the call with the saved response, as it does for
// execute, write_file and edit_files.

import (
	"context"
	"net/http"
)

type forkSignalToolCallKey struct{}

// WithForkSignalToolCall makes SignalProcess send the tool call ID of ctx, if
// ctx has one, so that the agent runs the signal once per tool call ID.
func WithForkSignalToolCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, forkSignalToolCallKey{}, true)
}

// ForkSignalToolCall reports whether ctx came from WithForkSignalToolCall.
func ForkSignalToolCall(ctx context.Context) bool {
	on, _ := ctx.Value(forkSignalToolCallKey{}).(bool)
	return on
}

// forkSignalRequest is the request of SignalProcess. Without
// WithForkSignalToolCall it sends no tool call ID, so the agent signals on
// every request.
func (c *agentConn) forkSignalRequest(ctx context.Context, path string, body interface{}) (*http.Response, error) {
	if ForkSignalToolCall(ctx) {
		return c.toolCallRequest(ctx, http.MethodPost, path, body)
	}
	return c.apiRequest(ctx, http.MethodPost, path, body)
}
