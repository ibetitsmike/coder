package chatd_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk/agentconnmock"
	"github.com/coder/coder/v2/testutil"
)

const (
	interleavedCallA = "call_interleaved_a"
	interleavedCallB = "call_interleaved_b"
	interleavedPathA = "/tmp/interleaved-a.txt"
	interleavedPathB = "/tmp/interleaved-b.txt"
)

// interleavedToolDelta is one wire event of a streamed tool call. An event
// with an id opens the call at its index; an event with a fragment appends
// to the arguments of the call at its index.
type interleavedToolDelta struct {
	index    int
	id       string
	fragment string
}

// interleavedToolChunks opens two read_file calls, then alternates their
// argument fragments. The fourth chunk carries both calls in reverse index
// order.
var interleavedToolChunks = [][]interleavedToolDelta{
	{{index: 0, id: interleavedCallA}},
	{{index: 1, id: interleavedCallB}},
	{{index: 0, fragment: `{"path":`}},
	{{index: 1, fragment: `{"path":`}},
	{{index: 1, fragment: `"/tmp/interleaved-b`}, {index: 0, fragment: `"` + interleavedPathA + `"}`}},
	{{index: 1, fragment: `.txt"}`}},
}

// TestForkInterleavedToolCallStream streams two tool calls whose argument
// fragments alternate on the wire. Each call must execute with its own
// arguments, and the live deltas, the live tool-call parts and the persisted
// parts must keep the two argument objects apart.
func TestForkInterleavedToolCallStream(t *testing.T) {
	t.Parallel()

	t.Run("ChatCompletions", func(t *testing.T) {
		t.Parallel()
		runInterleavedToolCallStream(t, func(t *testing.T, db database.Store) (string, database.User, database.Organization, database.ChatModelConfig) {
			url := interleavedOpenAIServer(t)
			user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", url)
			return url, user, org, model
		}, nil)
	})

	t.Run("Responses", func(t *testing.T) {
		t.Parallel()
		runInterleavedToolCallStream(t, func(t *testing.T, db database.Store) (string, database.User, database.Organization, database.ChatModelConfig) {
			url := interleavedOpenAIServer(t)
			user, org, model := seedChatDependenciesWithProvider(t, db, "openai", url)
			return url, user, org, model
		}, nil)
	})

	t.Run("Anthropic", func(t *testing.T) {
		t.Parallel()
		runInterleavedToolCallStream(t, func(t *testing.T, db database.Store) (string, database.User, database.Organization, database.ChatModelConfig) {
			url := interleavedAnthropicServer(t)
			user, org, model := seedAnthropicChatDependencies(t, db, url)
			return url, user, org, model
		}, []chattest.MockAIBridgeTransportOption{chattest.WithPreservePath()})
	})
}

// holdAssistantCommitStore holds the insert of assistant messages until
// release is closed. Subscribe returns before its relay reads the running
// step, and the relay drops the live parts of a step that has committed.
type holdAssistantCommitStore struct {
	database.Store
	release <-chan struct{}
}

func (s holdAssistantCommitStore) ForkUnwrap() database.Store           { return s.Store }
func (holdAssistantCommitStore) ForkWrap(fdb forkdb.Store) forkdb.Store { return fdb }

func (s holdAssistantCommitStore) InTx(fn func(database.Store) error, opts *database.TxOptions) error {
	return s.Store.InTx(func(tx database.Store) error {
		return fn(holdAssistantCommitStore{Store: tx, release: s.release})
	}, opts)
}

func (s holdAssistantCommitStore) InsertChatMessages(ctx context.Context, arg database.InsertChatMessagesParams) ([]database.InsertChatMessagesRow, error) {
	if slices.Contains(arg.Role, database.ChatMessageRoleAssistant) {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Store.InsertChatMessages(ctx, arg)
}

func runInterleavedToolCallStream(
	t *testing.T,
	setup func(t *testing.T, db database.Store) (string, database.User, database.Organization, database.ChatModelConfig),
	transportOpts []chattest.MockAIBridgeTransportOption,
) {
	t.Helper()

	wantArgs := map[string]string{
		interleavedCallA: `{"path":"` + interleavedPathA + `"}`,
		interleavedCallB: `{"path":"` + interleavedPathB + `"}`,
	}

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	providerURL, user, org, model := setup(t, db)
	ws, dbAgent := seedWorkspaceWithAgent(t, db, user.ID)

	ctrl := gomock.NewController(t)
	mockConn := agentconnmock.NewMockAgentConn(ctrl)
	setupToolExecutionAgentConn(t, mockConn)
	for _, path := range []string{interleavedPathA, interleavedPathB} {
		mockConn.EXPECT().ReadFileLines(gomock.Any(), path, int64(1), int64(0), gomock.Any()).
			Return(workspacesdk.ReadFileLinesResponse{
				Success: true, FileSize: int64(len(path)), TotalLines: 1, LinesRead: 1, Content: path,
			}, nil).
			Times(1)
	}

	liveSeen := make(chan struct{})
	server := newActiveTestServer(t, holdAssistantCommitStore{Store: db, release: liveSeen}, ps, func(cfg *chatd.Config) {
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, providerURL, transportOpts...))
		cfg.AgentConn = func(_ context.Context, agentID uuid.UUID) (workspacesdk.AgentConn, func(), error) {
			require.Equal(t, dbAgent.ID, agentID)
			return mockConn, func() {}, nil
		}
	})
	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID: org.ID,
		OwnerID:        user.ID,
		WorkspaceID:    uuid.NullUUID{UUID: ws.ID, Valid: true},
		AgentID:        uuid.NullUUID{UUID: dbAgent.ID, Valid: true},
		Title:          "interleaved-tool-stream",
		ModelConfigID:  model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{
			codersdk.ChatMessageText("read both files"),
		},
	})
	require.NoError(t, err)

	_, events, cancelEvents, ok := server.Subscribe(ctx, chat.ID, nil, 0, 0)
	require.True(t, ok)
	t.Cleanup(cancelEvents)

	var (
		liveMu    sync.Mutex
		liveDelta = map[string]string{}
		liveArgs  = map[string]string{}
	)
	go func() {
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
				if part.Type != codersdk.ChatMessagePartTypeToolCall {
					continue
				}
				liveMu.Lock()
				liveDelta[part.ToolCallID] += part.ArgsDelta
				if len(part.Args) > 0 {
					liveArgs[part.ToolCallID] = string(part.Args)
				}
				liveMu.Unlock()
			}
		}
	}()

	// The deltas reassembled per call id are what the UI renders while the
	// arguments stream; the complete tool-call part replaces them.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		liveMu.Lock()
		defer liveMu.Unlock()
		assert.Equal(c, wantArgs, liveDelta, "live deltas reassembled per call id")
		assert.Len(c, liveArgs, 2, "live tool-call parts")
	}, testutil.WaitShort, testutil.IntervalFast)
	close(liveSeen)
	waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	liveMu.Lock()
	for id, want := range wantArgs {
		require.True(t, json.Valid([]byte(liveDelta[id])), "live delta for %s", id)
		require.JSONEq(t, want, liveArgs[id], "live tool-call args for %s", id)
	}
	liveMu.Unlock()

	var calls, results []codersdk.ChatMessagePart
	for _, part := range chatToolParts(ctx, t, db, chat.ID) {
		switch part.Type {
		case codersdk.ChatMessagePartTypeToolCall:
			calls = append(calls, part)
		case codersdk.ChatMessagePartTypeToolResult:
			results = append(results, part)
		}
	}
	require.Len(t, calls, 2)
	require.Equal(t, interleavedCallA, calls[0].ToolCallID)
	require.Equal(t, interleavedCallB, calls[1].ToolCallID)
	for _, call := range calls {
		require.Empty(t, call.ArgsDelta)
		require.JSONEq(t, wantArgs[call.ToolCallID], string(call.Args))
	}
	require.Len(t, results, 2)
	for i, wantPath := range []string{interleavedPathA, interleavedPathB} {
		require.Equal(t, calls[i].ToolCallID, results[i].ToolCallID)
		require.False(t, results[i].IsError, string(results[i].Result))
		require.Contains(t, string(results[i].Result), wantPath)
	}
}

// interleavedOpenAIServer serves interleavedToolChunks as tool_calls deltas
// keyed by index. The fake converts them to Responses API events keyed by
// output index for the openai provider.
func interleavedOpenAIServer(t *testing.T) string {
	var modelCalls atomic.Int32
	return chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		if modelCalls.Add(1) > 1 {
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		}
		var chunks []chattest.OpenAIChunk
		for _, wireChunk := range interleavedToolChunks {
			calls := make([]chattest.OpenAIToolCall, 0, len(wireChunk))
			for _, delta := range wireChunk {
				call := chattest.OpenAIToolCall{
					Index:    delta.index,
					Function: chattest.OpenAIToolCallFunction{Arguments: delta.fragment},
				}
				if delta.id != "" {
					call.ID = delta.id
					call.Type = "function"
					call.Function.Name = "read_file"
				}
				calls = append(calls, call)
			}
			chunks = append(chunks, chattest.OpenAIChunk{
				ID:      "chatcmpl-interleaved",
				Object:  "chat.completion.chunk",
				Model:   "gpt-4",
				Choices: []chattest.OpenAIChunkChoice{{ToolCalls: calls}},
			})
		}
		return chattest.OpenAIStreamingResponse(chunks...)
	})
}

// interleavedAnthropicServer serves interleavedToolChunks as two open
// tool_use blocks whose input_json_delta events alternate by block index.
func interleavedAnthropicServer(t *testing.T) string {
	var modelCalls atomic.Int32
	return chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
		if !req.Stream {
			return chattest.AnthropicNonStreamingResponse("title")
		}
		if modelCalls.Add(1) > 1 {
			return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunks("done")...)
		}
		chunks := []chattest.AnthropicChunk{{
			Type: "message_start",
			Message: chattest.AnthropicChunkMessage{
				ID:    "msg-interleaved",
				Type:  "message",
				Role:  "assistant",
				Model: "claude-sonnet-4-20250514",
				Usage: map[string]int{"input_tokens": 10},
			},
		}}
		for _, wireChunk := range interleavedToolChunks {
			for _, delta := range wireChunk {
				if delta.id != "" {
					chunks = append(chunks, chattest.AnthropicChunk{
						Type:  "content_block_start",
						Index: delta.index,
						ContentBlock: chattest.AnthropicContentBlock{
							Type:  "tool_use",
							ID:    delta.id,
							Name:  "read_file",
							Input: json.RawMessage("{}"),
						},
					})
					continue
				}
				chunks = append(chunks, chattest.AnthropicChunk{
					Type:  "content_block_delta",
					Index: delta.index,
					Delta: chattest.AnthropicDeltaBlock{Type: "input_json_delta", PartialJSON: delta.fragment},
				})
			}
		}
		chunks = append(chunks,
			chattest.AnthropicChunk{Type: "content_block_stop", Index: 0},
			chattest.AnthropicChunk{Type: "content_block_stop", Index: 1},
			chattest.AnthropicChunk{
				Type:       "message_delta",
				StopReason: "tool_use",
				UsageMap:   map[string]int{"output_tokens": 5},
			},
			chattest.AnthropicChunk{Type: "message_stop"},
		)
		return chattest.AnthropicStreamingResponse(chunks...)
	})
}
