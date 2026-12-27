package chatprompt

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk"
)

func TestForkACPCallText(t *testing.T) {
	t.Parallel()
	id := ForkACPLaunchCallIDPrefix + "1"
	call := codersdk.ChatMessageToolCall(id, "bash", json.RawMessage(`{"command":"c","description":"Start codex"}`))
	result := codersdk.ChatMessageToolResult(id, "bash", json.RawMessage(`{"session_id":"s"}`), false, false)
	failed := codersdk.ChatMessageToolResult(id, "bash", json.RawMessage(`{"error":"e"}`), true, false)
	for _, tc := range []struct {
		role codersdk.ChatMessageRole
		part codersdk.ChatMessagePart
		want string
	}{
		{codersdk.ChatMessageRoleAssistant, call, "Coder made this call for the user, before your first step: Start codex. The agent got the message of the user as its prompt."},
		{codersdk.ChatMessageRoleTool, result, "Result of that call:\n{\"session_id\":\"s\"}"},
		{codersdk.ChatMessageRoleTool, failed, "That call failed:\n{\"error\":\"e\"}"},
	} {
		role, parts := forkACPCallText(tc.role, []codersdk.ChatMessagePart{tc.part})
		require.Equal(t, codersdk.ChatMessageRoleUser, role)
		require.Len(t, parts, 1)
		require.Equal(t, codersdk.ChatMessagePartTypeText, parts[0].Type)
		require.Equal(t, tc.want, parts[0].Text)
		require.Equal(t, codersdk.ChatPartOriginExternal, parts[0].Origin)
	}

	// A model's call and a user text that names the ID stay as they are.
	other := codersdk.ChatMessageToolCall("toolu_1", "bash", json.RawMessage(`{}`))
	for role, part := range map[codersdk.ChatMessageRole]codersdk.ChatMessagePart{
		codersdk.ChatMessageRoleAssistant: other,
		codersdk.ChatMessageRoleUser:      codersdk.ChatMessageText(id),
	} {
		gotRole, parts := forkACPCallText(role, []codersdk.ChatMessagePart{part})
		require.Equal(t, role, gotRole)
		require.Equal(t, []codersdk.ChatMessagePart{part}, parts)
	}
}

func TestForkACPCallTextWait(t *testing.T) {
	t.Parallel()
	id := ForkACPWaitCallIDPrefix + "1"
	role, parts := forkACPCallText(codersdk.ChatMessageRoleAssistant, []codersdk.ChatMessagePart{
		codersdk.ChatMessageToolCall(id, "bash", json.RawMessage(`{"command":"c","description":"Wait for codex"}`)),
	})
	require.Equal(t, codersdk.ChatMessageRoleUser, role)
	require.Len(t, parts, 1)
	require.Equal(t, "Coder made this call for the user, after the launch: Wait for codex.", parts[0].Text)

	role, parts = forkACPCallText(codersdk.ChatMessageRoleTool, []codersdk.ChatMessagePart{
		codersdk.ChatMessageToolResult(id, "bash", json.RawMessage(`{"response":"r"}`), false, false),
	})
	require.Equal(t, codersdk.ChatMessageRoleUser, role)
	require.Len(t, parts, 2)
	require.Equal(t, "Result of that call:\n{\"response\":\"r\"}", parts[0].Text)
	require.Equal(t, codersdk.ChatPartOriginExternal, parts[0].Origin)
	require.Equal(t, forkACPWaitHint, parts[1].Text)
	require.Empty(t, parts[1].Origin, "the server wrote the hint")
}
