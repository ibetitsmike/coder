package chatd_test

// This file is fork code for issue #604: it tests that a message sent without
// some MCP servers leaves them out of its own turn only, behind
// fork-mcp-availability. Every MCP server and token here is synthetic.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/db2sdk"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

const forkSkipModelNote = "The user sent this message without the MCP server `GitHub`"

// sendSkipping sends text without the servers in skip and returns the result
// without waiting for the turn.
func (r *forkAvailabilityRun) sendSkipping(t *testing.T, text string, skip ...uuid.UUID) chatd.SendMessageResult {
	t.Helper()
	result, err := r.server.SendMessage(r.ctx, chatd.SendMessageOptions{
		ChatID:               r.chatID,
		CreatedBy:            r.userID,
		ModelConfigID:        r.modelID,
		Content:              []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)},
		BusyBehavior:         chatd.SendMessageBusyBehaviorQueue,
		ForkSkipMCPServerIDs: skip,
	})
	require.NoError(t, err)
	return result
}

// lastUserParts returns the stored parts of the chat's latest user message.
func (r *forkAvailabilityRun) lastUserParts(t *testing.T) (int64, []codersdk.ChatMessagePart) {
	t.Helper()
	messages := chatMessages(r.ctx, t, r.db, r.chatID)
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != database.ChatMessageRoleUser || messages[i].Deleted {
			continue
		}
		parts, err := chatprompt.ParseContent(messages[i])
		require.NoError(t, err)
		return messages[i].ID, parts
	}
	t.Fatal("no user message")
	return 0, nil
}

func forkSkipPartIDs(parts []codersdk.ChatMessagePart) []uuid.UUID {
	var ids []uuid.UUID
	for _, part := range parts {
		if part.Type == codersdk.ChatMessagePartTypeHookContext && part.MCPServerConfigID.Valid {
			ids = append(ids, part.MCPServerConfigID.UUID)
		}
	}
	return ids
}

func (r *forkAvailabilityRun) waitForRequests(t *testing.T, n int) {
	t.Helper()
	testutil.Eventually(r.ctx, t, func(context.Context) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.requests) >= n
	}, testutil.IntervalFast)
}

func TestForkMCPSkip(t *testing.T) {
	t.Parallel()

	// GitHub recovers before the turn runs. The message that left it out
	// still runs without it on every step, and the selection keeps it.
	t.Run("LeavesServerOutAfterRecovery", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, forkAvailabilityOptions{
			respond: func(n int) chattest.OpenAIResponse {
				if n == 2 {
					return chattest.OpenAIStreamingResponse(
						chattest.OpenAIToolCallChunk(chattool.FindToolsName, `{"names":["gh__ping"]}`),
					)
				}
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
			},
		})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)

		run.reconnect(t)
		run.sendSkipping(t, "without github", run.oauthID)
		chat := waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)
		require.Contains(t, chat.MCPServerIDs, run.oauthID, "the stored selection keeps the server")

		_, parts := run.lastUserParts(t)
		require.Equal(t, []uuid.UUID{run.oauthID}, forkSkipPartIDs(parts))

		requests := run.recorded(t)
		require.Len(t, requests, 3, "the skipping turn has two steps")
		for _, request := range requests[1:] {
			require.NotContains(t, request.Offered, "gh__ping")
			require.NotContains(t, request.Tools, "gh__ping")
			require.True(t, openAIMessagesContain(request.Messages, forkSkipModelNote))
		}
		notices := run.notices(t)
		require.Len(t, notices, 2, "flaky is still down")
		require.NotContains(t, notices[1], "GitHub", "a skipped server is not reported unavailable")

		run.send(t, "with github")
		requests = run.recorded(t)
		require.Len(t, requests, 4)
		require.Contains(t, requests[3].Offered, "gh__ping")
	})

	// A queued message keeps its skip until it is promoted, and a queued
	// edit sets one. The API never shows the skip parts.
	t.Run("QueuedMessages", func(t *testing.T) {
		t.Parallel()

		release := make(chan struct{})
		var once sync.Once
		releaseFn := func() { once.Do(func() { close(release) }) }
		run := startForkAvailabilityChat(t, forkAvailabilityOptions{
			respond: func(n int) chattest.OpenAIResponse {
				if n == 1 {
					<-release
				}
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
			},
		})
		// Registered after the start so it runs before the model server
		// closes, which would otherwise wait on the blocked request.
		t.Cleanup(releaseFn)
		run.waitForRequests(t, 1)

		first := run.sendSkipping(t, "queued without github", run.oauthID)
		require.True(t, first.Queued)
		require.NotNil(t, first.QueuedMessage)
		for _, part := range db2sdk.ChatQueuedMessage(*first.QueuedMessage).Content {
			require.NotEqual(t, codersdk.ChatMessagePartTypeHookContext, part.Type)
		}

		second := run.sendSkipping(t, "queued with github")
		require.True(t, second.Queued)
		require.NoError(t, run.server.EditQueuedMessage(run.ctx, chatd.EditQueuedMessageOptions{
			ChatID:               run.chatID,
			QueuedMessageID:      second.QueuedMessage.ID,
			Content:              []codersdk.ChatMessagePart{codersdk.ChatMessageText("edited without github")},
			ForkSkipMCPServerIDs: []uuid.UUID{run.oauthID},
		}))

		run.reconnect(t)
		releaseFn()
		run.waitForRequests(t, 3)
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)

		requests := run.recorded(t)
		require.Len(t, requests, 3)
		for _, request := range requests[1:] {
			require.NotContains(t, request.Offered, "gh__ping")
			require.True(t, openAIMessagesContain(request.Messages, forkSkipModelNote))
		}

		run.send(t, "with github")
		requests = run.recorded(t)
		require.Len(t, requests, 4)
		require.Contains(t, requests[3].Offered, "gh__ping")
	})

	// Edit and create carry the skip too.
	t.Run("EditAndCreate", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, forkAvailabilityOptions{})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)
		run.reconnect(t)

		messageID, _ := run.lastUserParts(t)
		_, err := run.server.EditMessage(run.ctx, chatd.EditMessageOptions{
			ChatID:               run.chatID,
			CreatedBy:            run.userID,
			EditedMessageID:      messageID,
			Content:              []codersdk.ChatMessagePart{codersdk.ChatMessageText("edited")},
			ForkSkipMCPServerIDs: []uuid.UUID{run.oauthID},
		})
		require.NoError(t, err)
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)
		requests := run.recorded(t)
		require.Len(t, requests, 2)
		require.NotContains(t, requests[1].Offered, "gh__ping")

		chat, err := run.db.GetChatByID(run.ctx, run.chatID)
		require.NoError(t, err)
		created, err := run.server.CreateChat(run.ctx, chatd.CreateOptions{
			OrganizationID:       chat.OrganizationID,
			OwnerID:              run.userID,
			Title:                "created without github",
			ModelConfigID:        run.modelID,
			MCPServerIDs:         chat.MCPServerIDs,
			InitialUserContent:   []codersdk.ChatMessagePart{codersdk.ChatMessageText("hi")},
			ForkSkipMCPServerIDs: []uuid.UUID{run.oauthID},
		})
		require.NoError(t, err)
		waitForChatStatus(run.ctx, t, run.db, created.ID, database.ChatStatusWaiting)
		requests = run.recorded(t)
		require.Len(t, requests, 3)
		require.NotContains(t, requests[2].Offered, "gh__ping")
		require.True(t, openAIMessagesContain(requests[2].Messages, forkSkipModelNote))
	})

	// A server an admin forces on stays in the turn, and an ID that names no
	// server of the organization is dropped.
	t.Run("KeepsRequiredServers", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, forkAvailabilityOptions{})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)
		chat, err := run.db.GetChatByID(run.ctx, run.chatID)
		require.NoError(t, err)
		required := dbgen.MCPServerConfig(t, run.db, database.MCPServerConfig{
			OrganizationID: chat.OrganizationID,
			DisplayName:    "Policy",
			Slug:           "policy",
			Url:            forkAvailabilityMCPURL(t, "policy", func(*http.Request) bool { return true }),
			AuthType:       "none",
			Availability:   "force_on",
			CreatedBy:      uuid.NullUUID{UUID: run.userID, Valid: true},
			UpdatedBy:      uuid.NullUUID{UUID: run.userID, Valid: true},
		})

		run.reconnect(t)
		run.sendSkipping(t, "without everything", run.oauthID, required.ID, uuid.New())
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)

		_, parts := run.lastUserParts(t)
		require.Equal(t, []uuid.UUID{run.oauthID}, forkSkipPartIDs(parts))
		requests := run.recorded(t)
		require.Len(t, requests, 2)
		require.Contains(t, requests[1].Offered, "policy__ping")
		require.NotContains(t, requests[1].Offered, "gh__ping")
		require.False(t, openAIMessagesContain(requests[1].Messages, "`Policy`"))
	})

	// Automatic compaction in the middle of the skipping turn folds the
	// message that left Docs out into the summary. The steps after it still
	// run without Docs, and the next message gets it back.
	t.Run("KeepsSkipThroughCompaction", func(t *testing.T) {
		t.Parallel()

		const (
			carryNote        = "This turn continues without the MCP server `Docs`"
			compactionPrompt = "You are performing a context compaction"
			oneServer        = "1 deferred tools across 1 servers"
		)
		ctx := testutil.Context(t, testutil.WaitLong)
		db, ps := dbtestutil.NewDB(t)
		var (
			mu          sync.Mutex
			bodies      []string
			steps       int
			compactions int
		)
		anthropicURL := chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
			if strings.Contains(anthropicRequestBody(t, *req), compactionPrompt) {
				mu.Lock()
				compactions++
				mu.Unlock()
				return anthropicCompactionResponse(t, req, "summary of the docs turn")
			}
			if !req.Stream {
				return chattest.AnthropicNonStreamingResponse("title")
			}
			mu.Lock()
			steps++
			n := steps
			mu.Unlock()
			if n == 1 {
				chunks := chattest.AnthropicToolCallChunks(chattool.FindToolsName, `{"names":["healthy__ping"]}`)
				for i := range chunks {
					if chunks[i].Type == "message_start" {
						chunks[i].Message.Usage = map[string]int{"input_tokens": 80}
					}
					if chunks[i].Type == "message_delta" {
						chunks[i].UsageMap = map[string]int{"output_tokens": 5}
					}
				}
				return chattest.AnthropicStreamingResponse(chunks...)
			}
			return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunksWithCacheUsage(chattest.AnthropicUsage{
				InputTokens:  20,
				OutputTokens: 5,
			}, "done")...)
		})
		// The typed Anthropic request drops tool descriptions, which carry the
		// find_tools catalog, so a proxy keeps the raw body of each step.
		target, err := url.Parse(anthropicURL)
		require.NoError(t, err)
		proxy := httputil.NewSingleHostReverseProxy(target)
		recorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if !assert.NoError(t, err) {
				return
			}
			if text := string(body); strings.Contains(text, `"stream":true`) && !strings.Contains(text, compactionPrompt) {
				mu.Lock()
				bodies = append(bodies, text)
				mu.Unlock()
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(recorder.Close)
		user, org, model := seedAnthropicChatDependencies(t, db, recorder.URL)
		model = updateChatModelCompressionThreshold(t, db, model, 100, 70)
		newConfig := func(slug, display string) database.MCPServerConfig {
			return dbgen.MCPServerConfig(t, db, database.MCPServerConfig{
				OrganizationID: org.ID,
				DisplayName:    display,
				Slug:           slug,
				Url:            forkAvailabilityMCPURL(t, slug, func(*http.Request) bool { return true }),
				AuthType:       "none",
				CreatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
				UpdatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
			})
		}
		healthy := newConfig("healthy", "Healthy")
		docs := newConfig("docs", "Docs")
		server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
			cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, recorder.URL, chattest.WithPreservePath()))
		})
		chat, err := server.CreateChat(ctx, chatd.CreateOptions{
			OrganizationID:       org.ID,
			OwnerID:              user.ID,
			Title:                "skip through compaction",
			ModelConfigID:        model.ID,
			MCPServerIDs:         []uuid.UUID{healthy.ID, docs.ID},
			InitialUserContent:   []codersdk.ChatMessagePart{codersdk.ChatMessageText("ping without docs")},
			ForkSkipMCPServerIDs: []uuid.UUID{docs.ID},
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)

		mu.Lock()
		require.Equal(t, 1, compactions, "the first step crossed the threshold")
		require.Len(t, bodies, 2)
		// The tiny context limit shrinks the find_tools catalog to its
		// counts-only form, so the counts show which servers are present.
		require.Contains(t, bodies[0], oneServer, "the skipped server is out before compaction")
		require.Contains(t, bodies[1], "summary of the docs turn", "the second step runs after compaction")
		require.Contains(t, bodies[1], oneServer, "compaction does not bring the skipped server back")
		require.Contains(t, bodies[1], carryNote)
		mu.Unlock()

		_, err = server.SendMessage(ctx, chatd.SendMessageOptions{
			ChatID:        chat.ID,
			CreatedBy:     user.ID,
			ModelConfigID: model.ID,
			Content:       []codersdk.ChatMessagePart{codersdk.ChatMessageText("ping with docs")},
			BusyBehavior:  chatd.SendMessageBusyBehaviorQueue,
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, bodies, 3)
		require.Contains(t, bodies[2], "2 deferred tools across 2 servers", "the next message gets the server back")
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, forkAvailabilityOptions{configure: []func(*chatd.Config){func(cfg *chatd.Config) {
			cfg.Experiments = slices.DeleteFunc(slices.Clone(cfg.Experiments), func(e codersdk.Experiment) bool {
				return e == codersdk.ExperimentForkMCPAvailability
			})
		}}})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)

		run.reconnect(t)
		run.sendSkipping(t, "without github", run.oauthID)
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)

		_, parts := run.lastUserParts(t)
		require.Empty(t, forkSkipPartIDs(parts))
		requests := run.recorded(t)
		require.Len(t, requests, 2)
		require.Contains(t, requests[1].Offered, "gh__ping")
	})
}
