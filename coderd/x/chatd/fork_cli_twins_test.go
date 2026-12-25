package chatd_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/aibridge"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/db2sdk"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chatadvisor"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk/agentconnmock"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// This file is fork code for issue #729. Each test repeats an upstream test
// with Config.ForkCLITools on, so the model reaches every tool through a
// literal `coder tool` command in bash.

// requireForkCLITools asserts that a provider request offers exactly the
// two tools of the CLI surface.
func requireForkCLITools(t testing.TB, names []string) {
	t.Helper()
	require.ElementsMatch(t, []string{"bash", "attach_file"}, names)
}

func forkCLIAnthropicToolNames(req chattest.AnthropicRequest) []string {
	names := make([]string, 0, len(req.Tools))
	for _, tool := range req.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// forkCLITwinRecorder keeps the streamed OpenAI requests in order.
type forkCLITwinRecorder struct {
	mu       sync.Mutex
	requests []chattest.OpenAIRequest
}

// record keeps req and returns its number, starting at one.
func (r *forkCLITwinRecorder) record(req *chattest.OpenAIRequest) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, *req)
	return len(r.requests)
}

func (r *forkCLITwinRecorder) all() []chattest.OpenAIRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chattest.OpenAIRequest(nil), r.requests...)
}

// requireTools asserts that every recorded request offers exactly the two
// tools of the CLI surface.
func (r *forkCLITwinRecorder) requireTools(t testing.TB) {
	t.Helper()
	for _, req := range r.all() {
		requireForkCLITools(t, recordOpenAIRequest(t, &req).Tools)
	}
}

// forkCLIReadFileConn is an agent connection that serves /tmp/a.txt to
// read_file exactly once.
func forkCLIReadFileConn(t *testing.T) *agentconnmock.MockAgentConn {
	t.Helper()
	conn := agentconnmock.NewMockAgentConn(gomock.NewController(t))
	setupToolExecutionAgentConn(t, conn)
	conn.EXPECT().ReadFileLines(gomock.Any(), "/tmp/a.txt", int64(1), int64(0), gomock.Any()).
		Return(workspacesdk.ReadFileLinesResponse{Success: true, FileSize: 12, TotalLines: 1, LinesRead: 1, Content: "1\tpackage main"}, nil).
		Times(1)
	return conn
}

// forkCLITwinAgentConn makes conn the connection of agent agentID.
func forkCLITwinAgentConn(t *testing.T, agentID uuid.UUID, conn workspacesdk.AgentConn) func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
	return func(_ context.Context, id uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		require.Equal(t, agentID, id)
		return conn, func() {}, nil
	}
}

// TestForkCLITwinCompaction is the CLI twin of the first subtest of
// TestActiveServer_Compaction. The high usage step calls read_file through
// bash, and the generation and compaction requests offer only the CLI
// surface.
func TestForkCLITwinCompaction(t *testing.T) {
	t.Parallel()

	const (
		compactionSummary = "summary text for compaction"
		compactionPrompt  = "You are performing a context compaction"
		contextLimit      = int64(100)
		thresholdPercent  = int32(70)
	)

	highUsageChunks := chattest.AnthropicToolCallChunks("bash", forkCLIToolBash(t, "read_file", `{"path":"/tmp/a.txt"}`, 0))
	for i := range highUsageChunks {
		if highUsageChunks[i].Type == "message_start" {
			highUsageChunks[i].Message.Usage = map[string]int{"input_tokens": 80}
		}
		if highUsageChunks[i].Type == "message_delta" {
			highUsageChunks[i].UsageMap = map[string]int{"output_tokens": 5}
		}
	}

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	requests := newAnthropicRequestRecorder()
	var streamCount atomic.Int32
	anthropicURL := chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
		requests.record(req)
		body := anthropicRequestBody(t, *req)
		if strings.Contains(body, compactionPrompt) {
			require.Contains(t, body, "read_file")
			require.Contains(t, body, "package main")
			return anthropicCompactionResponse(t, req, compactionSummary)
		}
		if !req.Stream {
			return chattest.AnthropicNonStreamingResponse("title")
		}
		switch streamCount.Add(1) {
		case 1:
			return chattest.AnthropicStreamingResponse(highUsageChunks...)
		default:
			require.Contains(t, body, compactionSummary)
			require.Contains(t, body, "The following is a summary of the earlier conversation")
			require.Contains(t, body, `"role":"user"`)
			return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunksWithCacheUsage(chattest.AnthropicUsage{
				InputTokens:  20,
				OutputTokens: 5,
			}, "continued after compaction")...)
		}
	})
	user, org, model := seedAnthropicChatDependencies(t, db, anthropicURL)
	model = updateChatModelCompressionThreshold(t, db, model, contextLimit, thresholdPercent)
	ws, dbAgent := seedWorkspaceWithAgent(t, db, user.ID)
	mockConn := forkCLIReadFileConn(t)

	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, anthropicURL, chattest.WithPreservePath()))
		cfg.AgentConn = forkCLITwinAgentConn(t, dbAgent.ID, mockConn)
	})
	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID: org.ID,
		OwnerID:        user.ID,
		WorkspaceID:    uuid.NullUUID{UUID: ws.ID, Valid: true},
		AgentID:        uuid.NullUUID{UUID: dbAgent.ID, Valid: true},
		Title:          "compaction-continues",
		ModelConfigID:  model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{
			codersdk.ChatMessageText("read the file and continue"),
		},
	})
	require.NoError(t, err)
	chat = waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	require.False(t, chat.WorkerID.Valid)
	require.False(t, chat.RunnerID.Valid)

	generationRequests := filterAnthropicStreamingRequests(requests.all())
	require.GreaterOrEqual(t, len(generationRequests), 2)
	require.Equal(t, int32(2), streamCount.Load())
	var compactions int
	for _, req := range generationRequests {
		requireForkCLITools(t, forkCLIAnthropicToolNames(req))
		if strings.Contains(anthropicRequestBody(t, req), compactionPrompt) {
			compactions++
		}
	}
	require.Equal(t, 1, compactions)

	messages := chatMessages(ctx, t, db, chat.ID)
	promptMessages, err := db.GetChatMessagesForPromptByChatID(ctx, chat.ID)
	require.NoError(t, err)
	compressed := compressedChatSummarizedMessages(t, append(promptMessages, messages...))
	require.Len(t, compressed.summaries, 1)
	require.Len(t, compressed.calls, 1)
	require.Len(t, compressed.results, 1)

	require.Equal(t, database.ChatMessageRoleUser, compressed.summaries[0].Role)
	require.Equal(t, database.ChatMessageVisibilityModel, compressed.summaries[0].Visibility)
	summaryText := messageText(t, compressed.summaries[0])
	require.Contains(t, summaryText, "The following is a summary of the earlier conversation")
	require.Contains(t, summaryText, compactionSummary)

	callPart := singlePartOfType(t, compressed.calls[0], codersdk.ChatMessagePartTypeToolCall)
	resultPart := singlePartOfType(t, compressed.results[0], codersdk.ChatMessagePartTypeToolResult)
	require.Equal(t, callPart.ToolCallID, resultPart.ToolCallID)
	require.Equal(t, "chat_summarized", resultPart.ToolName)
	require.JSONEq(t, fmt.Sprintf(`{"summary":"summary text for compaction","source":"automatic","threshold_percent":70,"usage_percent":80,"context_tokens":80,"context_limit_tokens":100,"estimated_context_tokens":%d,"trigger_context_limit_tokens":100}`, (len(summaryText)+2)/3), string(resultPart.Result))
	for _, msg := range []database.ChatMessage{compressed.summaries[0], compressed.calls[0], compressed.results[0]} {
		require.False(t, msg.InputTokens.Valid)
		require.False(t, msg.OutputTokens.Valid)
	}
	requireTextPart(t, messages[len(messages)-1], "continued after compaction")
}

// TestForkCLITwinRetry is the CLI twin of
// TestActiveServer_RetryStatePersistedDuringBackoff. A bash read_file step
// comes first, so the rate limit hits the step that follows a tool call,
// and the retry must not run the tool again.
func TestForkCLITwinRetry(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	clock := quartz.NewMock(t).WithLogger(quartz.NoOpLogger)
	retryTrap := clock.Trap().NewTimer("chatworker", "generation-retry")
	defer retryTrap.Close()
	sink := testutil.NewFakeSink(t)
	readChunk := chattest.OpenAIToolCallChunk("bash", forkCLIToolBash(t, "read_file", `{"path":"/tmp/a.txt"}`, 0))
	readCallID := readChunk.Choices[0].ToolCalls[0].ID
	var requests forkCLITwinRecorder
	var calls atomic.Int32
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		requests.record(req)
		switch calls.Add(1) {
		case 1:
			return chattest.OpenAIStreamingResponse(readChunk)
		case 2:
			return chattest.OpenAIRateLimitResponse()
		default:
			return chattest.OpenAIStreamingResponse(openAITextChunksWithStop("recovered")...)
		}
	})
	user, org, model := seedChatDependenciesWithProvider(t, db, "openai", openAIURL)
	ws, dbAgent := seedWorkspaceWithAgent(t, db, user.ID)
	mockConn := forkCLIReadFileConn(t)
	factory := chattest.NewMockAIBridgeTransport(t, openAIURL)
	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.Clock = clock
		cfg.Logger = sink.Logger()
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(factory)
		cfg.AgentConn = forkCLITwinAgentConn(t, dbAgent.ID, mockConn)
	})

	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		WorkspaceID:        uuid.NullUUID{UUID: ws.ID, Valid: true},
		AgentID:            uuid.NullUUID{UUID: dbAgent.ID, Valid: true},
		Title:              "retry after a tool step",
		ModelConfigID:      model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
	})
	require.NoError(t, err)
	withRetry := waitForChatRetryState(ctx, t, db, chat.ID)
	require.Equal(t, database.ChatStatusRunning, withRetry.Status)
	require.True(t, withRetry.RetryState.Valid)
	require.Equal(t, withRetry.SnapshotVersion, withRetry.RetryStateVersion)
	require.Equal(t, int64(1), withRetry.GenerationAttempt)

	var retryPayload codersdk.ChatStreamRetry
	require.NoError(t, json.Unmarshal(withRetry.RetryState.RawMessage, &retryPayload))
	require.Equal(t, 1, retryPayload.Attempt)
	require.Equal(t, int64(1000), retryPayload.DelayMs)
	require.Equal(t, "OpenAI is rate limiting requests.", retryPayload.Error)
	require.Equal(t, codersdk.ChatErrorKindRateLimit, retryPayload.Kind)
	require.Equal(t, "openai", retryPayload.Provider)
	require.Equal(t, 429, retryPayload.StatusCode)
	require.False(t, retryPayload.RetryingAt.IsZero())

	retryTimer := retryTrap.MustWait(ctx)
	retryTimer.MustRelease(ctx)
	advanceMockClockBy(ctx, t, clock, retryTimer.Duration)
	waitUntilProviderCall(ctx, t, &calls, 3)
	waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	require.Equal(t, int32(3), calls.Load())
	latest, err := db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)
	require.False(t, latest.RetryState.Valid)
	entries := retryEntriesWithMessage(sink, "chat generation retrying")
	require.Len(t, entries, 1)
	require.Equal(t, "generate_assistant", retrySinkFieldValue(t, entries[0].Fields, "action"))
	require.Equal(t, "openai", retrySinkFieldValue(t, entries[0].Fields, "provider"))
	require.Equal(t, "429", retrySinkFieldValue(t, entries[0].Fields, "status_code"))
	require.Greater(t, latest.RetryStateVersion, withRetry.RetryStateVersion)

	// The failed and the retried request both carry the one tool result.
	// The mock connection fails the test when read_file runs twice.
	requests.requireTools(t)
	recorded := requests.all()
	require.Len(t, recorded, 3)
	for _, req := range recorded[1:] {
		require.Equal(t, 1, strings.Count(string(req.RawBody), "package main"))
	}
	var results []codersdk.ChatMessagePart
	for _, part := range chatToolParts(ctx, t, db, chat.ID) {
		if part.Type == codersdk.ChatMessagePartTypeToolResult {
			results = append(results, part)
		}
	}
	require.Len(t, results, 1)
	require.Equal(t, readCallID, results[0].ToolCallID)
	require.False(t, results[0].IsError, "bash result: %s", results[0].Result)
	require.Equal(t, "1\tpackage main", forkCLIToolOutput(t, results[0].Result)["content"])

	messages := chatMessages(ctx, t, db, chat.ID)
	requireTextPart(t, messages[len(messages)-1], "recovered")
}

// TestForkCLITwinModelSwitch is the CLI twin of
// TestAutoPromoteQueuedMessagesPreservesPerTurnModelOrder. The first turn
// runs a bash read_file step on an OpenAI compatible model, and one queued
// message switches the chat to an Anthropic model, which must get the bash
// call and its result.
func TestForkCLITwinModelSwitch(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitSuperLong)

	firstRunStarted := make(chan struct{})
	allowFirstRunFinish := make(chan struct{})
	secondRunStarted := make(chan struct{}, 1)
	bashInput := forkCLIToolBash(t, "read_file", `{"path":"/tmp/a.txt"}`, 0)
	var openAIRequests forkCLITwinRecorder
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		if openAIRequests.record(req) == 1 {
			return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("bash", bashInput))
		}
		chunks := make(chan chattest.OpenAIChunk, 1)
		go func() {
			defer close(chunks)
			chunks <- chattest.OpenAITextChunks("first run partial")[0]
			close(firstRunStarted)
			select {
			case <-allowFirstRunFinish:
			case <-ctx.Done():
			}
		}()
		return chattest.OpenAIResponse{StreamingChunks: chunks}
	})
	anthropicRequests := newAnthropicRequestRecorder()
	anthropicURL := chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
		if !req.Stream {
			return chattest.AnthropicNonStreamingResponse("title")
		}
		anthropicRequests.record(req)
		select {
		case secondRunStarted <- struct{}{}:
		default:
		}
		return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunks("second run done")...)
	})

	user, org, modelConfigA := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	dbgen.ChatProvider(t, db, database.ChatProvider{Provider: "anthropic", BaseUrl: anthropicURL})
	modelConfigB := insertChatModelConfigWithCallConfig(
		t,
		db,
		user.ID,
		"anthropic",
		"claude-sonnet-4-20250514",
		codersdk.ChatModelCallConfig{},
	)
	providerA, err := db.GetAIProviderByID(ctx, modelConfigA.AIProviderID.UUID)
	require.NoError(t, err)
	providerB, err := db.GetAIProviderByID(ctx, modelConfigB.AIProviderID.UUID)
	require.NoError(t, err)
	ws, dbAgent := seedWorkspaceWithAgent(t, db, user.ID)
	mockConn := forkCLIReadFileConn(t)

	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(providerRoutedTransportFactory{
			routes: map[string]aibridge.TransportFactory{
				providerA.Name: chattest.NewMockAIBridgeTransport(t, openAIURL),
				providerB.Name: chattest.NewMockAIBridgeTransport(t, anthropicURL, chattest.WithPreservePath()),
			},
		})
		cfg.AgentConn = forkCLITwinAgentConn(t, dbAgent.ID, mockConn)
		// Disable periodic polling so chained promotions must be driven by
		// signalWake.
		cfg.PendingChatAcquireInterval = time.Hour
	})

	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		WorkspaceID:        uuid.NullUUID{UUID: ws.ID, Valid: true},
		AgentID:            uuid.NullUUID{UUID: dbAgent.ID, Valid: true},
		Title:              "model switch after a tool step",
		ModelConfigID:      modelConfigA.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
	})
	require.NoError(t, err)

	testutil.TryReceive(ctx, t, firstRunStarted)

	queuedB, err := server.SendMessage(ctx, chatd.SendMessageOptions{
		ChatID:        chat.ID,
		Content:       []codersdk.ChatMessagePart{codersdk.ChatMessageText("queued b")},
		ModelConfigID: modelConfigB.ID,
		BusyBehavior:  chatd.SendMessageBusyBehaviorQueue,
	})
	require.NoError(t, err)
	require.True(t, queuedB.Queued)

	close(allowFirstRunFinish)

	testutil.TryReceive(ctx, t, secondRunStarted)
	require.NoError(t, chatd.WaitUntilIdleForTest(ctx, server))

	queuedMessages, err := db.GetChatQueuedMessages(ctx, chat.ID)
	require.NoError(t, err)
	require.Empty(t, queuedMessages)

	storedChat, err := db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)
	require.Equal(t, database.ChatStatusWaiting, storedChat.Status)
	require.Equal(t, modelConfigB.ID, storedChat.LastModelConfigID)

	messages := chatMessages(ctx, t, db, chat.ID)
	var userTexts []string
	var userModelConfigIDs []uuid.UUID
	for _, message := range messages {
		if message.Role != database.ChatMessageRoleUser {
			continue
		}
		sdkMessage := db2sdk.ChatMessage(message)
		require.Len(t, sdkMessage.Content, 1)
		userTexts = append(userTexts, sdkMessage.Content[0].Text)
		require.True(t, message.ModelConfigID.Valid)
		userModelConfigIDs = append(userModelConfigIDs, message.ModelConfigID.UUID)
	}
	require.Equal(t, []string{"hello", "queued b"}, userTexts)
	require.Equal(t, []uuid.UUID{modelConfigA.ID, modelConfigB.ID}, userModelConfigIDs)
	requireTextPart(t, messages[len(messages)-1], "second run done")

	require.Len(t, openAIRequests.all(), 2)
	openAIRequests.requireTools(t)
	switched := anthropicRequests.all()
	require.Len(t, switched, 1)
	requireForkCLITools(t, forkCLIAnthropicToolNames(switched[0]))

	type block struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
	}
	var uses, results []block
	for _, message := range switched[0].Messages {
		var blocks []block
		require.NoError(t, json.Unmarshal(message.Content, &blocks), "content: %s", message.Content)
		for _, b := range blocks {
			switch b.Type {
			case "tool_use":
				uses = append(uses, b)
			case "tool_result":
				results = append(results, b)
			}
		}
	}
	require.Len(t, uses, 1)
	require.Equal(t, "bash", uses[0].Name)
	require.JSONEq(t, bashInput, string(uses[0].Input))
	require.Len(t, results, 1)
	require.Equal(t, uses[0].ID, results[0].ToolUseID)
	require.Contains(t, string(results[0].Content), "package main")
}

// TestForkCLITwinDynamicTool is the CLI twin of
// TestDynamicToolCallPausesAndResumes. The model lists the tools first,
// because the request no longer offers the dynamic tool by name, and calls
// it through bash. The client reads the call from the action_required
// event, which names the dynamic tool under the bash call ID.
func TestForkCLITwinDynamicTool(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	callChunk := chattest.OpenAIToolCallChunk("bash", forkCLIToolBash(t, "my_dynamic_tool", `{"input":"hello world"}`, 0))
	callID := callChunk.Choices[0].ToolCalls[0].ID
	var requests forkCLITwinRecorder
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("Dynamic tool test")
		}
		switch requests.record(req) {
		case 1:
			return chattest.OpenAIStreamingResponse(
				chattest.OpenAIToolCallChunk("bash", forkCLIShellBash(t, "coder tool list", 0)),
			)
		case 2:
			return chattest.OpenAIStreamingResponse(callChunk)
		default:
			return chattest.OpenAIStreamingResponse(
				chattest.OpenAITextChunks("Dynamic tool result received.")...,
			)
		}
	})

	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	factory := chattest.NewMockAIBridgeTransport(t, openAIURL)
	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(factory)
	})

	dynamicToolsJSON, err := json.Marshal([]mcp.Tool{{
		Name:        "my_dynamic_tool",
		Description: "A test dynamic tool.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"input": map[string]any{"type": "string"},
			},
			"required": []string{"input"},
		},
	}})
	require.NoError(t, err)

	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID: org.ID,
		OwnerID:        user.ID,
		Title:          "dynamic-tool-pause-resume",
		ModelConfigID:  model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{
			codersdk.ChatMessageText("Please call the dynamic tool."),
		},
		DynamicTools: dynamicToolsJSON,
	})
	require.NoError(t, err)

	// 1. Wait for the chat to reach requires_action status.
	waitForStatus := func(want database.ChatStatus) database.Chat {
		var got database.Chat
		testutil.Eventually(ctx, t, func(ctx context.Context) bool {
			latest, err := db.GetChatByID(ctx, chat.ID)
			if err != nil {
				return false
			}
			got = latest
			return got.Status == want || got.Status == database.ChatStatusError
		}, testutil.IntervalFast)
		require.Equal(t, want, got.Status, "last_error=%q", chatLastErrorMessage(got.LastError))
		return got
	}
	parked := waitForStatus(database.ChatStatusRequiresAction)
	require.Len(t, requests.all(), 2, "the model waits for the client")

	// 2. The owner's stream shows the call to the client.
	ownerCtx := dbauthz.As(ctx, rbac.Subject{ID: user.ID.String()})
	snapshot, _, cancel, ok := server.Subscribe(ownerCtx, chat.ID, nil, 0, 0)
	require.True(t, ok)
	cancel()
	var action *codersdk.ChatStreamActionRequired
	for _, event := range snapshot {
		if event.Type == codersdk.ChatStreamEventTypeActionRequired {
			action = event.ActionRequired
		}
	}
	require.NotNil(t, action, "the stream should send action_required")
	require.Len(t, action.ToolCalls, 1)
	require.Equal(t, "my_dynamic_tool", action.ToolCalls[0].ToolName)
	require.Equal(t, callID, action.ToolCalls[0].ToolCallID)
	require.JSONEq(t, `{"input":"hello world"}`, action.ToolCalls[0].Args)

	// 3. Submit tool results via SubmitToolResults.
	err = server.SubmitToolResults(ctx, chatd.SubmitToolResultsOptions{
		ChatID:        chat.ID,
		UserID:        user.ID,
		ModelConfigID: parked.LastModelConfigID,
		Results: []codersdk.ToolResult{{
			ToolCallID: action.ToolCalls[0].ToolCallID,
			Output:     json.RawMessage(`{"result":"dynamic tool output"}`),
		}},
	})
	require.NoError(t, err)

	// 4. The chat resumes and completes.
	waitForStatus(database.ChatStatusWaiting)

	// 5. Every request offers only the CLI surface.
	requests.requireTools(t)
	recorded := requests.all()
	require.Len(t, recorded, 3)

	// 6. The resumed request has the submitted result.
	var foundToolResult bool
	for _, message := range recorded[2].Messages {
		if message.Role == "tool" && strings.Contains(message.Content, "dynamic tool output") {
			foundToolResult = true
		}
	}
	require.True(t, foundToolResult,
		"expected the resumed LLM call to include the submitted dynamic tool result")

	// 7. The list shows the dynamic tool, as the tools of the upstream
	// request do.
	require.True(t, openAIMessagesContain(recorded[1].Messages, "my_dynamic_tool"),
		"coder tool list should list the dynamic tool")
}

// TestForkCLIDynamicToolAcrossDeploy parks a flat dynamic call on a flat
// server, then answers it on a server with the CLI runtime that started
// later. The answer resumes the chat on the CLI surface, and a new flat
// call of the dynamic tool by the model gets the redirect to its command.
func TestForkCLIDynamicToolAcrossDeploy(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	parkedChunk := chattest.OpenAIToolCallChunk("my_dynamic_tool", `{"input":"before"}`)
	newChunk := chattest.OpenAIToolCallChunk("my_dynamic_tool", `{"input":"after"}`)
	newCallID := newChunk.Choices[0].ToolCalls[0].ID
	var requests forkCLITwinRecorder
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		switch requests.record(req) {
		case 1:
			return chattest.OpenAIStreamingResponse(parkedChunk)
		case 2:
			return chattest.OpenAIStreamingResponse(newChunk)
		default:
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		}
	})
	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	dynamicToolsJSON, err := json.Marshal([]mcp.Tool{{
		Name:        "my_dynamic_tool",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"input": map[string]any{"type": "string"}}},
	}})
	require.NoError(t, err)

	serverConfig := func(cli bool) chatd.Config {
		return chatd.Config{
			Logger:                     slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
			Database:                   db,
			ReplicaID:                  uuid.New(),
			PendingChatAcquireInterval: 10 * time.Millisecond,
			InFlightChatStaleAfter:     testutil.WaitSuperLong,
			Experiments:                codersdk.ExperimentsKnown,
			AIBridgeTransportFactory:   chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL)),
			ForkCLITools:               cli,
		}
	}
	waitForStatus := func(chatID uuid.UUID, want database.ChatStatus) database.Chat {
		var got database.Chat
		testutil.Eventually(ctx, t, func(ctx context.Context) bool {
			got, err = db.GetChatByID(ctx, chatID)
			return err == nil && (got.Status == want || got.Status == database.ChatStatusError)
		}, testutil.IntervalFast)
		require.Equal(t, want, got.Status, "last_error=%q", chatLastErrorMessage(got.LastError))
		return got
	}

	// 1. A flat server parks the flat call.
	flat := newChatdServer(t, ps, serverConfig(false))
	flat.Start()
	chat, err := flat.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		Title:              "dynamic-tool-across-deploy",
		ModelConfigID:      model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("Call the dynamic tool.")},
		DynamicTools:       dynamicToolsJSON,
	})
	require.NoError(t, err)
	parked := waitForStatus(chat.ID, database.ChatStatusRequiresAction)
	require.NoError(t, flat.Close())
	require.Contains(t, recordOpenAIRequest(t, &requests.all()[0]).Tools, "my_dynamic_tool")

	// 2. The CLI server answers the call that was parked before it
	// started.
	cli := newChatdServer(t, ps, serverConfig(true))
	cli.Start()
	t.Cleanup(func() { require.NoError(t, cli.Close()) })
	err = cli.SubmitToolResults(ctx, chatd.SubmitToolResultsOptions{
		ChatID:        chat.ID,
		UserID:        user.ID,
		ModelConfigID: parked.LastModelConfigID,
		Results: []codersdk.ToolResult{{
			ToolCallID: parkedChunk.Choices[0].ToolCalls[0].ID,
			Output:     json.RawMessage(`{"result":"dynamic tool output"}`),
		}},
	})
	require.NoError(t, err)
	waitForStatus(chat.ID, database.ChatStatusWaiting)

	// 3. The resumed requests offer only the CLI surface. The first has
	// the answer, and the second the answer to the new call.
	recorded := requests.all()
	require.Len(t, recorded, 3)
	for _, req := range recorded[1:] {
		requireForkCLITools(t, recordOpenAIRequest(t, &req).Tools)
	}
	require.True(t, openAIMessagesContain(recorded[1].Messages, "dynamic tool output"))
	var answered bool
	for _, part := range chatToolParts(ctx, t, db, chat.ID) {
		if part.Type == codersdk.ChatMessagePartTypeToolResult && part.ToolCallID == newCallID {
			require.True(t, part.IsError, "result: %s", part.Result)
			require.Contains(t, string(part.Result), "my_dynamic_tool is a command here, not a tool. Run it with bash: `coder tool my_dynamic_tool --help` shows its flags.")
			answered = true
		}
	}
	require.True(t, answered, "the new flat call should get an error result")
}

// TestForkCLITwinMCPInvocation is the CLI twin of
// TestMCPServerToolInvocation. The model lists the tools first, because the
// request no longer offers the MCP tool by name, and calls it through bash
// under its prefixed name. The result is stored as a bash result.
func TestForkCLITwinMCPInvocation(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	// Start a real MCP server that exposes an "echo" tool, and record the
	// calls it gets.
	mcpSrv := newTestMCPServer("test-mcp")
	addTestMCPTextTool(mcpSrv, "echo", "Echoes the input", "echo: ")
	mcpCalls := make(chan *mcp.CallToolParamsRaw, 10)
	mcpSrv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if params, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok {
				mcpCalls <- params
			}
			return next(ctx, method, req)
		}
	})
	mcpTS := httptest.NewServer(testMCPHTTPHandler(mcpSrv))
	t.Cleanup(mcpTS.Close)

	callChunk := chattest.OpenAIToolCallChunk("bash", forkCLIToolBash(t, "test-mcp__echo", `{"input":"hello from LLM"}`, 0))
	callID := callChunk.Choices[0].ToolCalls[0].ID
	var requests forkCLITwinRecorder
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		switch requests.record(req) {
		case 1:
			return chattest.OpenAIStreamingResponse(
				chattest.OpenAIToolCallChunk("bash", forkCLIShellBash(t, "coder tool list", 0)),
			)
		case 2:
			return chattest.OpenAIStreamingResponse(callChunk)
		default:
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("Got it!")...)
		}
	})

	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	mcpConfig := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{
		OrganizationID: org.ID,
		DisplayName:    "Test MCP",
		Slug:           "test-mcp",
		Url:            mcpTS.URL,
		CreatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
		UpdatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
	})
	ws, dbAgent := seedWorkspaceWithAgent(t, db, user.ID)
	mockConn := agentconnmock.NewMockAgentConn(gomock.NewController(t))
	setupToolExecutionAgentConn(t, mockConn)

	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
		cfg.AgentConn = forkCLITwinAgentConn(t, dbAgent.ID, mockConn)
	})

	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID: org.ID,
		OwnerID:        user.ID,
		Title:          "mcp-tool-test",
		ModelConfigID:  model.ID,
		WorkspaceID:    uuid.NullUUID{UUID: ws.ID, Valid: true},
		MCPServerIDs:   []uuid.UUID{mcpConfig.ID},
		InitialUserContent: []codersdk.ChatMessagePart{
			codersdk.ChatMessageText("Echo something via MCP."),
		},
	})
	require.NoError(t, err)

	// Verify MCPServerIDs were persisted on the chat record.
	dbChat, err := db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{mcpConfig.ID}, dbChat.MCPServerIDs)

	// Wait for the chat to finish processing.
	var chatResult database.Chat
	testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		got, err := db.GetChatByID(ctx, chat.ID)
		if err != nil {
			return false
		}
		chatResult = got
		return got.Status == database.ChatStatusWaiting || got.Status == database.ChatStatusError
	}, testutil.IntervalFast)
	require.Equal(t, database.ChatStatusWaiting, chatResult.Status, "last_error=%q", chatLastErrorMessage(chatResult.LastError))

	// The MCP server got the call once, with the args of the command.
	require.Len(t, mcpCalls, 1)
	mcpCall := testutil.RequireReceive(ctx, t, mcpCalls)
	require.Equal(t, "echo", mcpCall.Name)
	require.JSONEq(t, `{"input":"hello from LLM"}`, string(mcpCall.Arguments))

	requests.requireTools(t)
	recorded := requests.all()
	require.Len(t, recorded, 3)
	require.False(t, openAIMessagesContain(recorded[0].Messages, "test-mcp__echo"))
	require.True(t, openAIMessagesContain(recorded[1].Messages, "test-mcp__echo"),
		"coder tool list should list the MCP tool")
	var foundMCPResult bool
	for _, message := range recorded[2].Messages {
		if message.Role == "tool" && strings.Contains(message.Content, "echo: hello from LLM") {
			foundMCPResult = true
		}
	}
	require.True(t, foundMCPResult, "MCP tool result should appear in the LLM call after it")

	// Verify the tool result was persisted in the database.
	var foundToolMessage bool
	for _, part := range chatToolParts(ctx, t, db, chat.ID) {
		if part.Type == codersdk.ChatMessagePartTypeToolResult && part.ToolCallID == callID {
			require.Equal(t, "bash", part.ToolName)
			require.False(t, part.IsError, "bash result: %s", part.Result)
			require.Contains(t, string(part.Result), "echo: hello from LLM")
			foundToolMessage = true
		}
	}
	require.True(t, foundToolMessage,
		"MCP tool result should be persisted as a tool message in the database")
}

// TestForkCLITwinAdvisor is the CLI twin of TestAdvisorHappyPath_RootChat.
// The parent model runs `coder tool advisor` in bash, the advisor model
// gets the question and the conversation, and its answer comes back as the
// bash result.
func TestForkCLITwinAdvisor(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	const (
		question         = "how should I approach this refactor?"
		advisorReply     = "break the problem into smaller pieces first"
		advisorReasoning = "advisor-only reasoning: compare the refactoring risks"
	)
	advisorDeltas := []string{"break the problem ", "into smaller pieces first"}
	callChunk := chattest.OpenAIToolCallChunk("bash", forkCLIToolBash(t, chatadvisor.ToolName, `{"question":"`+question+`"}`, 0))
	callID := callChunk.Choices[0].ToolCalls[0].ID

	// The nested stream waits until the live subscriber has the deltas,
	// as in the flat test, because the deltas are only streamed.
	var (
		liveMu        sync.Mutex
		liveDeltas    []string
		liveReasoning []string
		liveNames     []string
	)
	liveCaptured := func() bool {
		liveMu.Lock()
		defer liveMu.Unlock()
		return slices.Equal(advisorDeltas, liveDeltas) && slices.Equal([]string{advisorReasoning}, liveReasoning)
	}

	var requests forkCLITwinRecorder
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		switch requests.record(req) {
		case 1:
			return chattest.OpenAIStreamingResponse(callChunk)
		case 2:
			chunks := make(chan chattest.OpenAIChunk)
			go func() {
				defer close(chunks)
				chunks <- chattest.OpenAIChunk{Choices: []chattest.OpenAIChunkChoice{{ReasoningDelta: advisorReasoning}}}
				for _, chunk := range chattest.OpenAITextChunks(advisorDeltas...) {
					chunks <- chunk
				}
				deadline := time.NewTimer(testutil.WaitLong)
				defer deadline.Stop()
				for !liveCaptured() {
					select {
					case <-deadline.C:
						return
					case <-time.After(testutil.IntervalFast):
					}
				}
			}()
			return chattest.OpenAIResponse{StreamingChunks: chunks}
		default:
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("acknowledged")...)
		}
	})

	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	seedAdvisorConfig(ctx, t, db, codersdk.AdvisorConfig{
		Enabled:         true,
		MaxUsesPerRun:   3,
		MaxOutputTokens: 16384,
	})
	server := newTestServer(t, db, ps, uuid.New(), func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
	})

	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		Title:              "advisor-cli",
		ModelConfigID:      model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("help me refactor this module")},
	})
	require.NoError(t, err)

	_, events, cancelLive, ok := server.Subscribe(ctx, chat.ID, nil, 0, 0)
	require.True(t, ok)
	collectorDone := make(chan struct{})
	go func() {
		defer close(collectorDone)
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-events:
				if !ok {
					return
				}
				if event.Type != codersdk.ChatStreamEventTypeMessagePart || event.MessagePart == nil {
					continue
				}
				part := event.MessagePart.Part
				if event.MessagePart.Role != codersdk.ChatMessageRoleTool || part.Type != codersdk.ChatMessagePartTypeToolResult || part.ToolCallID != callID {
					continue
				}
				liveMu.Lock()
				if part.ResultDelta != "" {
					liveDeltas = append(liveDeltas, part.ResultDelta)
					liveNames = append(liveNames, part.ToolName)
				}
				if part.ReasoningDelta != "" {
					liveReasoning = append(liveReasoning, part.ReasoningDelta)
				}
				liveMu.Unlock()
			}
		}
	}()

	server.Start()
	got := waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	require.False(t, got.LastError.Valid, "last_error=%q", chatLastErrorMessage(got.LastError))

	recorded := requests.all()
	require.Len(t, recorded, 3)
	parent, nested, final := recorded[0], recorded[1], recorded[2]
	requireForkCLITools(t, recordOpenAIRequest(t, &parent).Tools)
	requireForkCLITools(t, recordOpenAIRequest(t, &final).Tools)
	require.True(t, openAIMessagesContain(parent.Messages, chatadvisor.ParentGuidanceBlock),
		"the parent's first request must carry the advisor guidance")

	// The nested call offers no tools, gets the question and the
	// conversation, and sees its own bash call as pending.
	require.Empty(t, nested.Tools, "the advisor's nested call must run without tools")
	require.True(t, openAIMessagesContain(nested.Messages, question))
	require.True(t, slices.ContainsFunc(nested.Messages, func(msg chattest.OpenAIMessage) bool {
		return msg.Role == "user" && strings.Contains(msg.Content, "help me refactor this module")
	}), "the advisor must get the conversation")
	require.False(t, openAIMessagesContain(nested.Messages, chatadvisor.ParentGuidanceBlock))
	require.False(t, openAIMessagesContain(nested.Messages, "did not receive a result"),
		"the advisor must not see its own pending call as interrupted")
	require.True(t, slices.ContainsFunc(nested.Messages, func(msg chattest.OpenAIMessage) bool {
		return strings.Contains(msg.Content, "ran the bash tool") && strings.Contains(msg.Content, "Result: pending")
	}), "the advisor must see its own bash call marked as pending")

	// The answer comes back to the parent as the bash result.
	require.True(t, slices.ContainsFunc(final.Messages, func(msg chattest.OpenAIMessage) bool {
		return msg.Role == "tool" && strings.Contains(msg.Content, advisorReply)
	}), "the parent must see the advisor reply as the bash result")
	require.False(t, openAIMessagesContain(final.Messages, advisorReasoning))

	require.Eventually(t, liveCaptured, testutil.WaitLong, testutil.IntervalFast,
		"the advisor deltas must stream into the bash tool card")
	cancelLive()
	<-collectorDone
	liveMu.Lock()
	require.Equal(t, advisorDeltas, liveDeltas)
	require.Equal(t, []string{advisorReasoning}, liveReasoning)
	for _, name := range liveNames {
		require.Equal(t, chatadvisor.ToolName, name, "a part only the user reads keeps the inner name")
	}
	liveMu.Unlock()

	var results []codersdk.ChatMessagePart
	for _, part := range chatToolParts(ctx, t, db, chat.ID) {
		if part.Type == codersdk.ChatMessagePartTypeToolResult {
			results = append(results, part)
		}
	}
	require.Len(t, results, 1)
	require.Equal(t, callID, results[0].ToolCallID)
	require.Equal(t, "bash", results[0].ToolName)
	require.False(t, results[0].IsError, "bash result: %s", results[0].Result)
	require.Contains(t, string(results[0].Result), advisorReply)
	for _, msg := range chatMessages(ctx, t, db, chat.ID) {
		require.NotContains(t, string(msg.Content.RawMessage), advisorReasoning)
		require.NotContains(t, string(msg.Content.RawMessage), "result_delta", "advisor deltas are stream only")
	}
}

// TestForkCLIAdvisorLimitAcrossSteps asks the advisor through bash in two
// steps of one turn that allows one use. The advisor runtime is built anew
// for each step, so the second call only meets the limit when the count
// includes the advisor calls that bash ran in the earlier steps.
func TestForkCLIAdvisorLimitAcrossSteps(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	const advisorReply = "break the problem into smaller pieces first"
	var parents, nested atomic.Int32
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		if len(req.Tools) == 0 {
			nested.Add(1)
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks(advisorReply)...)
		}
		if n := parents.Add(1); n <= 2 {
			return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("bash",
				forkCLIToolBash(t, chatadvisor.ToolName, fmt.Sprintf(`{"question":"question %d"}`, n), 0)))
		}
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
	})

	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	seedAdvisorConfig(ctx, t, db, codersdk.AdvisorConfig{
		Enabled:         true,
		MaxUsesPerRun:   1,
		MaxOutputTokens: 16384,
	})
	server := newTestServer(t, db, ps, uuid.New(), func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
	})
	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		Title:              "advisor-cli-limit",
		ModelConfigID:      model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("help me refactor this module")},
	})
	require.NoError(t, err)
	server.Start()
	got := waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	require.False(t, got.LastError.Valid, "last_error=%q", chatLastErrorMessage(got.LastError))

	var results []string
	for _, part := range chatToolParts(ctx, t, db, chat.ID) {
		if part.Type == codersdk.ChatMessagePartTypeToolResult {
			require.Equal(t, "bash", part.ToolName)
			results = append(results, string(part.Result))
		}
	}
	require.Len(t, results, 2)
	require.Contains(t, results[0], advisorReply)
	require.Contains(t, results[1], string(chatadvisor.ResultTypeLimitReached))
	require.EqualValues(t, 1, nested.Load(), "the second question must not reach the advisor model")
}
