package chatd_test

import (
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// TestForkMCPServerDeletedNoticeInTurn deletes a server while the chat waits
// for the model. The notice must not restart the model request, comes after
// the turn, and stays out of the next request.
func TestForkMCPServerDeletedNoticeInTurn(t *testing.T) {
	t.Parallel()

	const deleted = "An administrator deleted the MCP server `Docs`"
	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	clock := quartz.NewMock(t).WithLogger(quartz.NoOpLogger)
	retryTrap := clock.Trap().NewTimer("chatd", "mcp-deletion-notice")
	defer retryTrap.Close()
	started, released := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	defer release()
	var requests forkCLITwinRecorder
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		if requests.record(req) == 1 {
			close(started)
			<-released
		}
		return chattest.OpenAIStreamingResponse(openAITextChunksWithStop("done")...)
	})
	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.Clock = clock
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
	})
	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		Title:              "mcp deletion",
		ModelConfigID:      model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hi")},
	})
	require.NoError(t, err)
	testutil.TryReceive(ctx, t, started)
	before, err := db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)

	// A deleted chat fails and a chat archived since the delete is skipped.
	// Neither stops the notice of the next chat.
	archived := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID})
	_, err = db.ArchiveChatByID(ctx, archived.ID)
	require.NoError(t, err)
	server.ForkNotifyMCPServerDeleted(ctx, database.MCPServerConfig{ID: uuid.New(), DisplayName: "Docs"}, []uuid.UUID{uuid.New(), archived.ID, chat.ID})
	timer := retryTrap.MustWait(ctx)
	during, err := db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)
	require.Equal(t, before.HistoryVersion, during.HistoryVersion, "the turn keeps its history version")
	release()
	waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	require.Len(t, requests.all(), 1, "the model request ran once")

	timer.MustRelease(ctx)
	advanceMockClockBy(ctx, t, clock, timer.Duration)
	require.NoError(t, chatd.WaitUntilIdleForTest(ctx, server))
	messages := chatMessages(ctx, t, db, chat.ID)
	require.Contains(t, messageText(t, messages[len(messages)-1]), deleted)
	require.Empty(t, chatMessages(ctx, t, db, archived.ID))

	_, err = server.SendMessage(ctx, chatd.SendMessageOptions{
		ChatID:       chat.ID,
		CreatedBy:    user.ID,
		Content:      []codersdk.ChatMessagePart{codersdk.ChatMessageText("again")},
		BusyBehavior: chatd.SendMessageBusyBehaviorQueue,
	})
	require.NoError(t, err)
	waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	require.Len(t, requests.all(), 2)
	require.NotContains(t, string(requests.all()[1].RawBody), deleted)
}
