package chatd

import "github.com/coder/coder/v2/codersdk"

// forkActionRequiredWithMessage builds the action_required payload and names
// the assistant message whose calls it lists, so a client can send that ID
// back with its tool results. An event without calls names no message and
// lists an empty array, never null, so a client reads it as nothing to
// answer now.
func forkActionRequiredWithMessage(toolCalls []codersdk.ChatStreamToolCall, messageID int64) *codersdk.ChatStreamActionRequired {
	if toolCalls == nil {
		toolCalls = []codersdk.ChatStreamToolCall{}
	}
	event := &codersdk.ChatStreamActionRequired{ToolCalls: toolCalls}
	if len(toolCalls) > 0 {
		event.AssistantMessageID = messageID
	}
	return event
}
