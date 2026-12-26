package coderd_test

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkMCPSkipEndpoints sends fork_skip_mcp_server_ids on each request
// that starts a turn, and checks the model request of that turn. Each request
// leaves out its own server, so a swapped or dropped field fails.
func TestForkMCPSkipEndpoints(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	var (
		mu     sync.Mutex
		bodies []string
	)
	started, released := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	baseURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("skip")
		}
		mu.Lock()
		bodies = append(bodies, string(req.RawBody))
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			close(started)
			<-released
		}
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
	})
	client, db, api := newChatClientWithoutAIBridge(t, func(opts *coderdtest.Options) {
		opts.DeploymentValues.Experiments = append(opts.DeploymentValues.Experiments, string(codersdk.ExperimentForkMCPAvailability))
	})
	defer release()
	firstUser := coderdtest.CreateFirstUser(t, client.Client)
	_ = createChatModelWithBaseURL(t, client, baseURL)
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)
	ids := make(map[string]uuid.UUID)
	for _, name := range []string{"Create", "Send", "QueuedEdit", "Edit"} {
		ids[name] = dbgen.MCPServerConfig(t, db, database.MCPServerConfig{
			OrganizationID: firstUser.OrganizationID,
			DisplayName:    name,
			// Nothing listens here. A skipped server is not contacted.
			Url: "http://127.0.0.1:1",
		}).ID
	}
	text := func(s string) []codersdk.ChatInputPart {
		return []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: s}}
	}

	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID:       firstUser.OrganizationID,
		Content:              text("create"),
		MCPServerIDs:         []uuid.UUID{ids["Create"], ids["Send"], ids["QueuedEdit"], ids["Edit"]},
		ForkSkipMCPServerIDs: []uuid.UUID{ids["Create"]},
	})
	require.NoError(t, err)
	testutil.TryReceive(ctx, t, started)

	// Both messages wait in the queue. An edit replaces the skip of the
	// second one.
	send := func(name string) codersdk.CreateChatMessageResponse {
		resp, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{
			Content:              text(name),
			BusyBehavior:         codersdk.ChatBusyBehaviorQueue,
			ForkSkipMCPServerIDs: []uuid.UUID{ids["Send"]},
		})
		require.NoError(t, err)
		require.True(t, resp.Queued)
		requireNoForkSkip(t, resp)
		return resp
	}
	send("send")
	queued := send("queued")
	require.NoError(t, client.EditChatQueuedMessage(ctx, chat.ID, queued.QueuedMessage.ID, codersdk.EditChatQueuedMessageRequest{
		Content:              text("queued edit"),
		ForkSkipMCPServerIDs: []uuid.UUID{ids["QueuedEdit"]},
	}))
	release()
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)

	messages, err := client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)
	requireNoForkSkip(t, messages)
	var last codersdk.ChatMessage
	for _, msg := range messages.Messages {
		if msg.Role == codersdk.ChatMessageRoleUser && msg.ID > last.ID {
			last = msg
		}
	}
	edited, err := client.EditChatMessage(ctx, chat.ID, last.ID, codersdk.EditChatMessageRequest{
		Content:              text("edit"),
		ForkSkipMCPServerIDs: []uuid.UUID{ids["Edit"]},
	})
	require.NoError(t, err)
	requireNoForkSkip(t, edited)
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 4)
	for i, name := range []string{"Create", "Send", "QueuedEdit", "Edit"} {
		const note = "The user sent this message without the MCP server"
		require.Equal(t, 1, strings.Count(bodies[i], note), name)
		require.Contains(t, bodies[i], note+" `"+name+"`")
	}
}

// requireNoForkSkip checks that an API response shows no skip part.
func requireNoForkSkip(t *testing.T, response any) {
	t.Helper()
	data, err := json.Marshal(response)
	require.NoError(t, err)
	require.NotContains(t, string(data), string(codersdk.ChatMessagePartTypeHookContext))
}
