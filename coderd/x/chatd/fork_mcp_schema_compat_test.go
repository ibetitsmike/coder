package chatd_test

import (
	"context"
	"encoding/json"
	"net/http"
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
	"github.com/coder/quartz"
)

const forkSchemaNoticeHeader = "These MCP tools were left out of this step"

type forkSchemaLookupInput struct {
	ID   string `json:"id"`
	Next any    `json:"next,omitempty"`
}

// newForkSchemaMCPServer serves a tool whose schema uses local and
// recursive $refs and validates its arguments, and a tool whose schema
// points at a remote $ref that no provider copy can resolve.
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
				"link": map[string]any{
					"type":        "object",
					"description": "A linked id",
					"properties": map[string]any{
						"id":   map[string]any{"$ref": "#/$defs/id"},
						"next": map[string]any{"$ref": "#/$defs/link"},
					},
				},
			},
			"properties": map[string]any{
				"id":   map[string]any{"$ref": "#/$defs/id"},
				"next": map[string]any{"$ref": "#/$defs/link"},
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

// forkSchemaRun is one chat with the schema test MCP server attached.
type forkSchemaRun struct {
	ctx     context.Context
	db      database.Store
	server  *chatd.Server
	chatID  uuid.UUID
	userID  uuid.UUID
	modelID uuid.UUID

	mu       sync.Mutex
	requests []recordedOpenAIRequest
}

// startForkSchemaChat starts a chat whose streaming model requests are
// recorded and answered by respond, which gets the 1-based request number.
func startForkSchemaChat(
	t *testing.T,
	respond func(n int, req *chattest.OpenAIRequest) chattest.OpenAIResponse,
	configure ...func(*chatd.Config),
) *forkSchemaRun {
	t.Helper()
	db, ps := dbtestutil.NewDB(t)
	run := &forkSchemaRun{ctx: testutil.Context(t, testutil.WaitLong), db: db}
	mcpURL := newForkSchemaMCPServer(t)
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		run.mu.Lock()
		run.requests = append(run.requests, recordOpenAIRequest(t, req))
		n := len(run.requests)
		run.mu.Unlock()
		return respond(n, req)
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
	configure = append([]func(*chatd.Config){func(cfg *chatd.Config) {
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
	}}, configure...)
	run.server = newActiveTestServer(t, db, ps, configure...)
	chat, err := run.server.CreateChat(run.ctx, chatd.CreateOptions{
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
	run.chatID, run.userID, run.modelID = chat.ID, user.ID, model.ID
	return run
}

// recorded returns the streaming requests so far and checks that none of
// them shows the notice to the model or offers the unconvertible tool.
func (r *forkSchemaRun) recorded(t *testing.T) []recordedOpenAIRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, request := range r.requests {
		require.NotContains(t, request.Offered, "test-mcp__broken")
		require.False(t, openAIMessagesContain(request.Messages, forkSchemaNoticeHeader),
			"the notice is for the user, not the model")
	}
	return slices.Clone(r.requests)
}

// forkSchemaToolResults counts the tool results of a request that contain
// text.
func forkSchemaToolResults(request recordedOpenAIRequest, text string) int {
	count := 0
	for _, msg := range request.Messages {
		if msg.Role == "tool" && strings.Contains(msg.Content, text) {
			count++
		}
	}
	return count
}

func TestForkMCPSchemaCompat(t *testing.T) {
	t.Parallel()

	t.Run("SkipsUnconvertibleToolAndKeepsTheChatWorking", func(t *testing.T) {
		t.Parallel()

		var lookup atomic.Pointer[map[string]any]
		run := startForkSchemaChat(t, func(n int, req *chattest.OpenAIRequest) chattest.OpenAIResponse {
			switch n {
			case 1:
				return chattest.OpenAIStreamingResponse(
					chattest.OpenAIToolCallChunk(chattool.FindToolsName, `{"names":["test-mcp__lookup"]}`),
				)
			case 2:
				parameters := forkSchemaToolParameters(t, req, "test-mcp__lookup")
				lookup.Store(&parameters)
				// The provider copy keeps this pattern.
				return chattest.OpenAIStreamingResponse(
					chattest.OpenAIToolCallChunk("test-mcp__lookup", `{"id":"NOT VALID"}`),
				)
			case 3:
				// The provider copy stubs the recursive link, so only the
				// MCP server checks this nested id.
				return chattest.OpenAIStreamingResponse(
					chattest.OpenAIToolCallChunk("test-mcp__lookup", `{"id":"abc","next":{"next":{"id":"NOT VALID"}}}`),
				)
			case 5:
				// The second user turn calls the tool with valid arguments.
				return chattest.OpenAIStreamingResponse(
					chattest.OpenAIToolCallChunk("test-mcp__lookup", `{"id":"abc","next":{"id":"def"}}`),
				)
			default:
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
			}
		})
		ctx, db := run.ctx, run.db
		waitForChatStatus(ctx, t, db, run.chatID, database.ChatStatusWaiting)

		notices := forkSchemaNotices(ctx, t, db, run.chatID)
		require.Len(t, notices, 1, "one notice for the turn, not one per step")
		require.Contains(t, notices[0], "`test-mcp__broken`")
		require.NotContains(t, notices[0], "test-mcp__lookup")

		_, err := run.server.SendMessage(ctx, chatd.SendMessageOptions{
			ChatID:        run.chatID,
			CreatedBy:     run.userID,
			ModelConfigID: run.modelID,
			Content:       []codersdk.ChatMessagePart{codersdk.ChatMessageText("again")},
			BusyBehavior:  chatd.SendMessageBusyBehaviorQueue,
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, run.chatID, database.ChatStatusWaiting)
		require.Len(t, forkSchemaNotices(ctx, t, db, run.chatID), 2, "each turn shows the notice once")

		requests := run.recorded(t)
		require.Len(t, requests, 6)
		require.Contains(t, requests[0].Offered, "test-mcp__lookup")
		// Every step after the search, including the second user turn,
		// has the adapted tool loaded without a new search.
		for _, request := range requests[1:] {
			require.Contains(t, request.Tools, "test-mcp__lookup")
		}
		secondTurn := func(msg chattest.OpenAIMessage) bool {
			return msg.Role == "user" && strings.Contains(msg.Content, "again")
		}
		require.False(t, slices.ContainsFunc(requests[3].Messages, secondTurn))
		require.True(t, slices.ContainsFunc(requests[4].Messages, secondTurn), "%v", requests[4].Messages)

		// The provider copy inlines the local $refs, keeps the pattern and
		// stubs the recursive link with its type and description.
		require.NotNil(t, lookup.Load())
		params := *lookup.Load()
		require.NotContains(t, string(mustJSON(t, params)), "$ref")
		require.NotContains(t, string(mustJSON(t, params)), "$defs")
		properties, ok := params["properties"].(map[string]any)
		require.True(t, ok, "lookup parameters: %v", params)
		idSchema := map[string]any{"type": "string", "pattern": "^[a-z]+$"}
		require.Equal(t, idSchema, properties["id"])
		next, ok := properties["next"].(map[string]any)
		require.True(t, ok, "next: %v", properties["next"])
		nextProperties, ok := next["properties"].(map[string]any)
		require.True(t, ok, "next: %v", next)
		require.Equal(t, idSchema, nextProperties["id"])
		require.Equal(t, map[string]any{"type": "object", "description": "A linked id"}, nextProperties["next"],
			"the copy omits the constraints below the recursion")

		// The MCP server still validates each call against its own schema,
		// including the constraint the copy omits, and the model sees the
		// error as the tool result.
		const validationError = `validating "arguments"`
		require.Equal(t, 1, forkSchemaToolResults(requests[2], validationError),
			"retained pattern: %v", requests[2].Messages)
		require.Equal(t, 2, forkSchemaToolResults(requests[3], validationError),
			"omitted constraint: %v", requests[3].Messages)
		// The valid call in the second turn runs, and its result reaches
		// the model.
		require.Zero(t, forkSchemaToolResults(requests[4], "found abc"))
		require.Equal(t, 2, forkSchemaToolResults(requests[5], validationError))
		require.Equal(t, 1, forkSchemaToolResults(requests[5], "found abc"), "%v", requests[5].Messages)
	})

	// A step that ends without committing a model response still stores
	// the notice once, so the user sees why a tool was missing.
	t.Run("EmptyResponseStoresTheNotice", func(t *testing.T) {
		t.Parallel()

		run := startForkSchemaChat(t, func(int, *chattest.OpenAIRequest) chattest.OpenAIResponse {
			return chattest.OpenAIStreamingResponse(chattest.OpenAIChunk{
				ID:      "chatcmpl-empty",
				Object:  "chat.completion.chunk",
				Model:   "gpt-4",
				Choices: []chattest.OpenAIChunkChoice{{FinishReason: "stop"}},
			})
		})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)
		require.Len(t, forkSchemaNotices(run.ctx, t, run.db, run.chatID), 1)
		require.Len(t, run.recorded(t), 1)
	})

	t.Run("ProviderErrorStoresTheNotice", func(t *testing.T) {
		t.Parallel()

		run := startForkSchemaChat(t, func(int, *chattest.OpenAIRequest) chattest.OpenAIResponse {
			return chattest.OpenAIErrorResponse(http.StatusBadRequest, "invalid_request_error", "bad request")
		})
		chat := waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusError)
		require.True(t, chat.LastError.Valid, "the turn keeps its error")
		require.Len(t, forkSchemaNotices(run.ctx, t, run.db, run.chatID), 1)
		require.Len(t, run.recorded(t), 1)
	})

	t.Run("RetryStoresTheNoticeOnce", func(t *testing.T) {
		t.Parallel()

		clock := quartz.NewMock(t).WithLogger(quartz.NoOpLogger)
		retryTrap := clock.Trap().NewTimer("chatworker", "generation-retry")
		defer retryTrap.Close()
		run := startForkSchemaChat(t, func(n int, _ *chattest.OpenAIRequest) chattest.OpenAIResponse {
			if n == 1 {
				return chattest.OpenAIRateLimitResponse()
			}
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		}, func(cfg *chatd.Config) { cfg.Clock = clock })
		retryTimer := retryTrap.MustWait(run.ctx)
		retryTimer.MustRelease(run.ctx)
		advanceMockClockBy(run.ctx, t, clock, retryTimer.Duration)
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)
		require.Len(t, forkSchemaNotices(run.ctx, t, run.db, run.chatID), 1)
		require.Len(t, run.recorded(t), 2)
	})

	t.Run("ExperimentOffOffersTheToolAsUpstreamDoes", func(t *testing.T) {
		t.Parallel()

		run := startForkSchemaChat(t, func(int, *chattest.OpenAIRequest) chattest.OpenAIResponse {
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		}, func(cfg *chatd.Config) {
			cfg.Experiments = slices.DeleteFunc(slices.Clone(cfg.Experiments), func(e codersdk.Experiment) bool {
				return e == codersdk.ExperimentForkMCPSchemaCompat
			})
		})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)

		require.Empty(t, forkSchemaNotices(run.ctx, t, run.db, run.chatID))
		run.mu.Lock()
		defer run.mu.Unlock()
		require.Len(t, run.requests, 1)
		require.Contains(t, run.requests[0].Offered, "test-mcp__broken")
		require.Contains(t, run.requests[0].Offered, "test-mcp__lookup")
	})
}

func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}
