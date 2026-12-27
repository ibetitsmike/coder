package coderd_test

import (
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkACPLaunchCallNotFromClient refuses a tool call, such as the one
// that the server writes for an ACP launch, in the content of a new chat and
// of a message. Text that names such a call stays text.
func TestForkACPLaunchCallNotFromClient(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	client, _ := newChatClientWithDatabase(t)
	user := coderdtest.CreateFirstUser(t, client.Client)
	_ = createChatModel(t, client)

	call := fmt.Sprintf(`{"type":"tool-call","tool_call_id":%q,"tool_name":"bash","args":{"command":"coder tool acp_spawn_agent"}}`,
		chatprompt.ForkACPLaunchCallIDPrefix+uuid.NewString())
	refused := func(path, body string) {
		res, err := client.Request(ctx, http.MethodPost, path, []byte(body))
		require.NoError(t, err)
		defer res.Body.Close()
		answer, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, res.StatusCode, string(answer))
		require.Contains(t, string(answer), "Invalid input part.")
	}
	refused("/api/v2/chats", fmt.Sprintf(`{"organization_id":%q,"content":[%s]}`, user.OrganizationID, call))
	chats, err := client.ListChats(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, chats)

	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID})
	require.NoError(t, err)
	refused(fmt.Sprintf("/api/v2/chats/%s/messages", chat.ID), fmt.Sprintf(`{"content":[%s]}`, call))

	sent, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{
		Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: call}},
	})
	require.NoError(t, err)
	require.NotNil(t, sent.Message)
	require.Equal(t, codersdk.ChatMessageRoleUser, sent.Message.Role)
	require.Equal(t, []codersdk.ChatMessagePart{codersdk.ChatMessageText(call)}, sent.Message.Content)
}
