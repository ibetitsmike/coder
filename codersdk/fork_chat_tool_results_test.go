package codersdk_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk"
)

func TestForkToolResultsAssistantMessageIDJSON(t *testing.T) {
	t.Parallel()

	t.Run("OldRequestDecodes", func(t *testing.T) {
		t.Parallel()

		const old = `{"results":[{"tool_call_id":"call_1","output":{"ok":true},"is_error":false}]}`
		var req codersdk.SubmitToolResultsRequest
		require.NoError(t, json.Unmarshal([]byte(old), &req))
		require.Nil(t, req.AssistantMessageID)
		require.Len(t, req.Results, 1)
		require.Equal(t, "call_1", req.Results[0].ToolCallID)

		data, err := json.Marshal(req)
		require.NoError(t, err)
		require.NotContains(t, string(data), `"assistant_message_id"`)
	})

	t.Run("NewRequestRoundTrips", func(t *testing.T) {
		t.Parallel()

		id := int64(42)
		data, err := json.Marshal(codersdk.SubmitToolResultsRequest{
			Results:            []codersdk.ToolResult{{ToolCallID: "call_1", Output: json.RawMessage(`{}`)}},
			AssistantMessageID: &id,
		})
		require.NoError(t, err)
		require.Contains(t, string(data), `"assistant_message_id":42`)

		var req codersdk.SubmitToolResultsRequest
		require.NoError(t, json.Unmarshal(data, &req))
		require.NotNil(t, req.AssistantMessageID)
		require.Equal(t, id, *req.AssistantMessageID)
	})

	t.Run("OldEventDecodes", func(t *testing.T) {
		t.Parallel()

		const old = `{"tool_calls":[{"tool_call_id":"call_1","tool_name":"browser","args":"{}"}]}`
		var event codersdk.ChatStreamActionRequired
		require.NoError(t, json.Unmarshal([]byte(old), &event))
		require.Zero(t, event.AssistantMessageID)
		require.Len(t, event.ToolCalls, 1)
	})

	t.Run("NewEventRoundTrips", func(t *testing.T) {
		t.Parallel()

		data, err := json.Marshal(codersdk.ChatStreamActionRequired{
			ToolCalls:          []codersdk.ChatStreamToolCall{{ToolCallID: "call_1", ToolName: "browser", Args: "{}"}},
			AssistantMessageID: 7,
		})
		require.NoError(t, err)
		require.Contains(t, string(data), `"assistant_message_id":7`)

		var event codersdk.ChatStreamActionRequired
		require.NoError(t, json.Unmarshal(data, &event))
		require.Equal(t, int64(7), event.AssistantMessageID)
	})
}
