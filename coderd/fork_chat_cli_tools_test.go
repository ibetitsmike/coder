package coderd_test

// This file is fork code for issue #729: the production server gives an
// ordinary chat bash and attach_file, and runs every other tool as a
// `coder tool` command.

import (
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkChatCLIToolsProductionRequest builds a server through coderd.New
// and checks the tools of the first model request of an ordinary chat. It
// fails when coderd.go stops setting chatd.Config.ForkCLITools.
func TestForkChatCLIToolsProductionRequest(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)

	var (
		mu    sync.Mutex
		tools [][]string
	)
	baseURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("CLI tools")
		}
		names := make([]string, 0, len(req.Tools))
		for _, tool := range req.Tools {
			name := tool.Function.Name
			if name == "" {
				name = tool.Name
			}
			if name == "" {
				name = tool.Type
			}
			names = append(names, name)
		}
		mu.Lock()
		tools = append(tools, names)
		mu.Unlock()
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
	})

	client, _, api := newChatClientWithoutAIBridge(t)
	firstUser := coderdtest.CreateFirstUser(t, client.Client)
	_ = createChatModelWithBaseURL(t, client, baseURL)
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)

	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID: firstUser.OrganizationID,
		Content:        []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "hello"}},
	})
	require.NoError(t, err)
	settled := coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	require.Equal(t, database.ChatStatusWaiting, settled.Status)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, tools, "the provider did not receive the streaming request")
	got := slices.Clone(tools[0])
	slices.Sort(got)
	require.Equal(t, []string{"attach_file", "bash"}, got)
}

// TestForkCLIStoredWebSearchSources checks a chat that stored a provider
// web search before the switch. The API still lists the search and its
// sources, and the next step converts the stored message and runs.
func TestForkCLIStoredWebSearchSources(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)

	const (
		searchID = "ws_stored"
		pageURL  = "https://example.com/tokyo"
		answer   = "Tokyo has about 14 million people."
	)
	var (
		mu     sync.Mutex
		bodies []string
	)
	baseURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("stored search")
		}
		mu.Lock()
		bodies = append(bodies, string(req.RawBody))
		mu.Unlock()
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
	})

	client, db, api := newChatClientWithoutAIBridge(t)
	firstUser := coderdtest.CreateFirstUser(t, client.Client)
	model := createChatModelWithBaseURL(t, client, baseURL)
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)

	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID: firstUser.OrganizationID,
		Content:        []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "How many people live in Tokyo?"}},
	})
	require.NoError(t, err)
	settled := coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	require.Equal(t, database.ChatStatusWaiting, settled.Status)

	// The reply a flat server stored for a provider web search.
	source := codersdk.ChatMessageSource("src-1", pageURL, "Tokyo")
	source.ToolCallID = searchID
	call := codersdk.ChatMessageToolCall(searchID, "web_search", json.RawMessage(`{"query":"tokyo population"}`))
	call.ProviderExecuted = true
	result := codersdk.ChatMessageToolResult(searchID, "web_search", json.RawMessage(`{"status":"completed"}`), false, false)
	result.ProviderExecuted = true
	forkInsertChatMessage(ctx, t, db, chat, model.ID, database.ChatMessageRoleAssistant, database.ChatMessageVisibilityBoth,
		call, source, result, codersdk.ChatMessageText(answer))

	messages, err := client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)
	var shown []codersdk.ChatMessagePartType
	for _, message := range messages.Messages {
		for _, part := range message.Content {
			if part.ToolCallID != searchID {
				continue
			}
			shown = append(shown, part.Type)
			if part.Type == codersdk.ChatMessagePartTypeSource {
				require.Equal(t, pageURL, part.URL)
			}
		}
	}
	require.Equal(t, []codersdk.ChatMessagePartType{
		codersdk.ChatMessagePartTypeToolCall,
		codersdk.ChatMessagePartTypeSource,
		codersdk.ChatMessagePartTypeToolResult,
	}, shown)

	_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{
		Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "And Osaka?"}},
	})
	require.NoError(t, err)
	settled = coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	require.Equal(t, database.ChatStatusWaiting, settled.Status)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 2)
	require.Contains(t, bodies[1], answer, "the next step must carry the stored reply")
}
