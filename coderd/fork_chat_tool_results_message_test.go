package coderd_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkSubmitToolResultsAssistantMessageID covers the status codes and
// the JSON of the optional assistant_message_id of a tool results request.
func TestForkSubmitToolResultsAssistantMessageID(t *testing.T) {
	t.Parallel()

	const toolName = "my_dynamic_tool"

	// setup parks a chat on two steps that both call callID: the first step
	// is answered and the second waits for its result.
	setup := func(ctx context.Context, t *testing.T, callID string) (*codersdk.ExperimentalClient, database.Store, database.Chat, int64, int64) {
		t.Helper()
		client, db := newChatClientWithDatabase(t, withChatWorkerDisabled)
		user := coderdtest.CreateFirstUser(t, client.Client)
		modelConfig := createChatModel(t, client)
		tools, err := json.Marshal([]mcp.Tool{{Name: toolName, InputSchema: map[string]any{"type": "object"}}})
		require.NoError(t, err)
		chat := dbgen.Chat(t, db, database.Chat{
			OrganizationID:    user.OrganizationID,
			OwnerID:           user.UserID,
			LastModelConfigID: modelConfig.ID,
			DynamicTools:      pqtype.NullRawMessage{RawMessage: tools, Valid: true},
		})
		message := func(role database.ChatMessageRole, part codersdk.ChatMessagePart) int64 {
			content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{part})
			require.NoError(t, err)
			return dbgen.ChatMessage(t, db, database.ChatMessage{
				ChatID:        chat.ID,
				ModelConfigID: uuid.NullUUID{UUID: modelConfig.ID, Valid: true},
				Role:          role,
				Content:       content,
			}).ID
		}
		call := codersdk.ChatMessageToolCall(callID, toolName, json.RawMessage(`{"key":"value"}`))
		stale := message(database.ChatMessageRoleAssistant, call)
		message(database.ChatMessageRoleTool, codersdk.ChatMessageToolResult(callID, toolName, json.RawMessage(`"first"`), false, false))
		current := message(database.ChatMessageRoleAssistant, call)
		chat, err = db.UpdateChatStatus(dbauthz.AsSystemRestricted(ctx), database.UpdateChatStatusParams{
			ID:     chat.ID,
			Status: database.ChatStatusRequiresAction,
		})
		require.NoError(t, err)
		return client, db, chat, stale, current
	}
	request := func(callID string, messageID *int64) codersdk.SubmitToolResultsRequest {
		return codersdk.SubmitToolResultsRequest{
			Results:            []codersdk.ToolResult{{ToolCallID: callID, Output: json.RawMessage(`"result"`)}},
			AssistantMessageID: messageID,
		}
	}
	requireStatus := func(ctx context.Context, t *testing.T, client *codersdk.ExperimentalClient, chatID uuid.UUID, want codersdk.ChatStatus) {
		t.Helper()
		chat, err := client.GetChat(ctx, chatID)
		require.NoError(t, err)
		require.Equal(t, want, chat.Status)
	}

	t.Run("Match", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, chat, _, current := setup(ctx, t, "call_reused")

		require.NoError(t, client.SubmitToolResults(ctx, chat.ID, request("call_reused", &current)))
		requireStatus(ctx, t, client, chat.ID, codersdk.ChatStatusRunning)
	})

	t.Run("StaleConflict", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, chat, stale, current := setup(ctx, t, "call_reused")

		err := client.SubmitToolResults(ctx, chat.ID, request("call_reused", &stale))
		sdkErr := requireSDKError(t, err, http.StatusConflict)
		require.Equal(t, "Tool results answer another assistant message.", sdkErr.Message)
		require.NotContains(t, sdkErr.Detail, fmt.Sprint(current))
		requireStatus(ctx, t, client, chat.ID, codersdk.ChatStatusRequiresAction)

		require.NoError(t, client.SubmitToolResults(ctx, chat.ID, request("call_reused", &current)))
		requireStatus(ctx, t, client, chat.ID, codersdk.ChatStatusRunning)
	})

	// Absent keeps the old payload: the stale submission of a reused
	// provider call ID still answers the newer step.
	t.Run("Absent", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, chat, _, _ := setup(ctx, t, "call_reused")

		res, err := client.Request(ctx, http.MethodPost, fmt.Sprintf("/api/v2/chats/%s/tool-results", chat.ID),
			json.RawMessage(`{"results":[{"tool_call_id":"call_reused","output":"result"}]}`))
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusNoContent, res.StatusCode)
		requireStatus(ctx, t, client, chat.ID, codersdk.ChatStatusRunning)
	})

	t.Run("Invalid", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, chat, _, _ := setup(ctx, t, "call_reused")

		for _, id := range []int64{0, -1} {
			err := client.SubmitToolResults(ctx, chat.ID, request("call_reused", &id))
			sdkErr := requireSDKError(t, err, http.StatusBadRequest)
			require.Equal(t, "Invalid assistant_message_id.", sdkErr.Message)
		}
		for _, body := range []string{
			`{"results":[{"tool_call_id":"call_reused","output":"result"}],"assistant_message_id":0}`,
			`{"results":[{"tool_call_id":"call_reused","output":"result"}],"assistant_message_id":"1"}`,
		} {
			res, err := client.Request(ctx, http.MethodPost, fmt.Sprintf("/api/v2/chats/%s/tool-results", chat.ID), json.RawMessage(body))
			require.NoError(t, err)
			_ = res.Body.Close()
			require.Equal(t, http.StatusBadRequest, res.StatusCode, body)
		}
		requireStatus(ctx, t, client, chat.ID, codersdk.ChatStatusRequiresAction)
	})
}
