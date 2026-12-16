package chatd_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

const forkSchemaNoticeHeader = "These MCP tools were left out of this step"

type forkSchemaLookupInput struct {
	ID string `json:"id"`
}

// newForkSchemaMCPServer serves a tool whose schema uses a local $ref and
// validates its arguments, and a tool whose schema points at a remote $ref
// that no provider copy can resolve.
func newForkSchemaMCPServer(t *testing.T) string {
	t.Helper()
	srv := newTestMCPServer("test-mcp")
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "lookup",
		Description: "Look up an id",
		InputSchema: map[string]any{
			"type": "object",
			"$defs": map[string]any{
				"id": map[string]any{"type": "string", "pattern": "^[a-z]+$"},
			},
			"properties": map[string]any{
				"id": map[string]any{"$ref": "#/$defs/id"},
			},
			"required": []any{"id"},
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in forkSchemaLookupInput) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "found " + in.ID}}}, nil, nil
	})
	srv.AddTool(&mcp.Tool{
		Name:        "broken",
		Description: "Uses a remote schema",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"x": map[string]any{"$ref": "https://example.com/x.json"},
			},
		},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "unreachable"}}}, nil
	})
	ts := httptest.NewServer(testMCPHTTPHandler(srv))
	t.Cleanup(ts.Close)
	return ts.URL
}

// forkSchemaToolParameters returns the parameters a request sends for the
// named tool, or nil when the request does not carry the tool.
func forkSchemaToolParameters(t testing.TB, req *chattest.OpenAIRequest, name string) map[string]any {
	t.Helper()
	var body struct {
		Tools []struct {
			Name       string         `json:"name"`
			Parameters map[string]any `json:"parameters"`
			Function   struct {
				Name       string         `json:"name"`
				Parameters map[string]any `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if !assert.NoError(t, json.Unmarshal(req.RawBody, &body)) {
		return nil
	}
	for _, tool := range body.Tools {
		if tool.Function.Name == name {
			return tool.Function.Parameters
		}
		if tool.Name == name {
			return tool.Parameters
		}
	}
	return nil
}

// forkSchemaNotices returns the text of the user-visible system messages
// that report skipped MCP tools.
func forkSchemaNotices(ctx context.Context, t *testing.T, db database.Store, chatID uuid.UUID) []string {
	t.Helper()
	var notices []string
	for _, msg := range chatMessages(ctx, t, db, chatID) {
		if msg.Role != database.ChatMessageRoleSystem {
			continue
		}
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			if strings.HasPrefix(part.Text, forkSchemaNoticeHeader) {
				require.Equal(t, database.ChatMessageVisibilityUser, msg.Visibility)
				notices = append(notices, part.Text)
			}
		}
	}
	return notices
}

func TestForkMCPSchemaCompat(t *testing.T) {
	t.Parallel()

	t.Run("SkipsUnconvertibleToolAndKeepsTheChatWorking", func(t *testing.T) {
		t.Parallel()

		db, ps := dbtestutil.NewDB(t)
		ctx := testutil.Context(t, testutil.WaitLong)
		mcpURL := newForkSchemaMCPServer(t)

		var (
			streamCount atomic.Int32
			requestsMu  sync.Mutex
			requests    []recordedOpenAIRequest
			lookup      map[string]any
		)
		openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
			if !req.Stream {
				return chattest.OpenAINonStreamingResponse("title")
			}
			requestsMu.Lock()
			requests = append(requests, recordOpenAIRequest(t, req))
			requestsMu.Unlock()
			switch streamCount.Add(1) {
			case 1:
				return chattest.OpenAIStreamingResponse(
					chattest.OpenAIToolCallChunk(chattool.FindToolsName, `{"names":["test-mcp__lookup"]}`),
				)
			case 2:
				requestsMu.Lock()
				lookup = forkSchemaToolParameters(t, req, "test-mcp__lookup")
				requestsMu.Unlock()
				return chattest.OpenAIStreamingResponse(
					chattest.OpenAIToolCallChunk("test-mcp__lookup", `{"id":"NOT VALID"}`),
				)
			default:
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
			}
		})
		user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
		mcpConfig := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{
			OrganizationID: org.ID,
			DisplayName:    "Test MCP",
			Slug:           "test-mcp",
			Url:            mcpURL,
			CreatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
			UpdatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
		})
		server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
			cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
		})
		chat, err := server.CreateChat(ctx, chatd.CreateOptions{
			OrganizationID: org.ID,
			OwnerID:        user.ID,
			Title:          "schema compat",
			ModelConfigID:  model.ID,
			MCPServerIDs:   []uuid.UUID{mcpConfig.ID},
			InitialUserContent: []codersdk.ChatMessagePart{
				codersdk.ChatMessageText("look up an id"),
			},
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)

		notices := forkSchemaNotices(ctx, t, db, chat.ID)
		require.Len(t, notices, 1, "one notice for the turn, not one per step")
		require.Contains(t, notices[0], "`test-mcp__broken`")
		require.NotContains(t, notices[0], "test-mcp__lookup")

		_, err = server.SendMessage(ctx, chatd.SendMessageOptions{
			ChatID:        chat.ID,
			CreatedBy:     user.ID,
			ModelConfigID: model.ID,
			Content:       []codersdk.ChatMessagePart{codersdk.ChatMessageText("again")},
			BusyBehavior:  chatd.SendMessageBusyBehaviorQueue,
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
		require.Len(t, forkSchemaNotices(ctx, t, db, chat.ID), 2, "each turn shows the notice once")

		requestsMu.Lock()
		defer requestsMu.Unlock()
		require.Len(t, requests, 4)
		for _, request := range requests {
			require.NotContains(t, request.Offered, "test-mcp__broken")
			require.False(t, openAIMessagesContain(request.Messages, forkSchemaNoticeHeader),
				"the notice is for the user, not the model")
		}
		require.Contains(t, requests[0].Offered, "test-mcp__lookup")
		require.Contains(t, requests[1].Tools, "test-mcp__lookup")
		// The step after the failed call and the next turn still offer the
		// adapted tool.
		require.Contains(t, requests[2].Tools, "test-mcp__lookup")
		require.Contains(t, requests[3].Offered, "test-mcp__lookup")

		// The provider copy inlines the local $ref and keeps its pattern.
		require.NotNil(t, lookup)
		properties, ok := lookup["properties"].(map[string]any)
		require.True(t, ok, "lookup parameters: %v", lookup)
		require.Equal(t, map[string]any{"type": "string", "pattern": "^[a-z]+$"}, properties["id"])
		require.NotContains(t, string(mustJSON(t, lookup)), "$ref")
		require.NotContains(t, string(mustJSON(t, lookup)), "$defs")

		// The MCP server still validates the call against its own schema,
		// and the model sees the error as the tool result.
		require.True(t, openAIMessagesContain(requests[2].Messages, `validating "arguments"`),
			"tool result should carry the server validation error: %v", requests[2].Messages)
	})

	t.Run("ExperimentOffOffersTheToolAsUpstreamDoes", func(t *testing.T) {
		t.Parallel()

		db, ps := dbtestutil.NewDB(t)
		ctx := testutil.Context(t, testutil.WaitLong)
		mcpURL := newForkSchemaMCPServer(t)

		var (
			requestsMu sync.Mutex
			requests   []recordedOpenAIRequest
		)
		openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
			if !req.Stream {
				return chattest.OpenAINonStreamingResponse("title")
			}
			requestsMu.Lock()
			requests = append(requests, recordOpenAIRequest(t, req))
			requestsMu.Unlock()
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		})
		user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
		mcpConfig := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{
			OrganizationID: org.ID,
			DisplayName:    "Test MCP",
			Slug:           "test-mcp",
			Url:            mcpURL,
			CreatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
			UpdatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
		})
		server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
			cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
			cfg.Experiments = slices.DeleteFunc(slices.Clone(cfg.Experiments), func(e codersdk.Experiment) bool {
				return e == codersdk.ExperimentForkMCPSchemaCompat
			})
		})
		chat, err := server.CreateChat(ctx, chatd.CreateOptions{
			OrganizationID: org.ID,
			OwnerID:        user.ID,
			Title:          "schema compat off",
			ModelConfigID:  model.ID,
			MCPServerIDs:   []uuid.UUID{mcpConfig.ID},
			InitialUserContent: []codersdk.ChatMessagePart{
				codersdk.ChatMessageText("hello"),
			},
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)

		require.Empty(t, forkSchemaNotices(ctx, t, db, chat.ID))
		requestsMu.Lock()
		defer requestsMu.Unlock()
		require.Len(t, requests, 1)
		require.Contains(t, requests[0].Offered, "test-mcp__broken")
		require.Contains(t, requests[0].Offered, "test-mcp__lookup")
	})
}

func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}
