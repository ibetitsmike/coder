package chatd_test

// This file is fork code for issue #604: it tests the notices that name the
// MCP servers a turn could not use, behind fork-mcp-availability. Every MCP
// server and token here is synthetic.

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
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

const (
	forkAvailabilityNoticeHeader = "These MCP servers are unavailable"
	forkAvailabilityModelNote    = "MCP servers are unavailable in this step"
	forkAvailabilityToken        = "synthetic-access-token"
)

// forkAvailabilityRun is one chat with a healthy MCP server, a server that
// fails until it is told to recover, and an OAuth2 server that rejects calls
// without the synthetic token.
type forkAvailabilityRun struct {
	ctx     context.Context
	db      database.Store
	server  *chatd.Server
	chatID  uuid.UUID
	userID  uuid.UUID
	modelID uuid.UUID
	oauthID uuid.UUID
	flakyUp atomic.Bool

	mu       sync.Mutex
	requests []recordedOpenAIRequest
}

func forkAvailabilityMCPURL(t *testing.T, name string, allow func(*http.Request) bool) string {
	t.Helper()
	srv := newTestMCPServer(name)
	addTestMCPTextTool(srv, "ping", "Ping the server", name+" pong: ")
	handler := testMCPHTTPHandler(srv)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allow(r) {
			// The body stands in for a raw upstream auth response that must
			// never reach the user or the model.
			http.Error(w, "raw upstream body do-not-show", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

// forkAvailabilityOptions changes the chat that startForkAvailabilityChat
// starts.
type forkAvailabilityOptions struct {
	// respond answers the streaming model request with the 1-based number
	// n. Nil answers every request with text.
	respond func(n int) chattest.OpenAIResponse
	// schemaServer also attaches the server of newForkSchemaMCPServer, whose
	// test-mcp__broken tool fails the schema adaptation.
	schemaServer bool
	configure    []func(*chatd.Config)
}

func startForkAvailabilityChat(t *testing.T, opts forkAvailabilityOptions) *forkAvailabilityRun {
	t.Helper()
	db, ps := dbtestutil.NewDB(t)
	run := &forkAvailabilityRun{ctx: testutil.Context(t, testutil.WaitLong), db: db}
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		run.mu.Lock()
		run.requests = append(run.requests, recordOpenAIRequest(t, req))
		n := len(run.requests)
		run.mu.Unlock()
		if opts.respond != nil {
			return opts.respond(n)
		}
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
	})
	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	newConfig := func(slug, display, url, auth string) database.MCPServerConfig {
		cfg := database.MCPServerConfig{
			OrganizationID: org.ID,
			DisplayName:    display,
			Slug:           slug,
			Url:            url,
			AuthType:       auth,
			CreatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
			UpdatedBy:      uuid.NullUUID{UUID: user.ID, Valid: true},
		}
		if auth == "oauth2" {
			cfg.OAuth2ClientID = "synthetic-client"
			cfg.OAuth2TokenURL = "http://127.0.0.1:1/token"
		}
		return dbgen.MCPServerConfig(t, db, cfg)
	}
	healthy := newConfig("healthy", "Healthy", forkAvailabilityMCPURL(t, "healthy", func(*http.Request) bool { return true }), "none")
	flaky := newConfig("flaky", "Flaky", forkAvailabilityMCPURL(t, "flaky", func(*http.Request) bool { return run.flakyUp.Load() }), "none")
	oauth := newConfig("gh", "GitHub", forkAvailabilityMCPURL(t, "gh", func(r *http.Request) bool {
		return r.Header.Get("Authorization") == "Bearer "+forkAvailabilityToken
	}), "oauth2")
	run.oauthID = oauth.ID
	serverIDs := []uuid.UUID{healthy.ID, flaky.ID, oauth.ID}
	if opts.schemaServer {
		schema := newConfig("test-mcp", "Test MCP", newForkSchemaMCPServer(t), "none")
		serverIDs = append(serverIDs, schema.ID)
	}

	configure := append([]func(*chatd.Config){func(cfg *chatd.Config) {
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
	}}, opts.configure...)
	run.server = newActiveTestServer(t, db, ps, configure...)
	chat, err := run.server.CreateChat(run.ctx, chatd.CreateOptions{
		OrganizationID: org.ID,
		OwnerID:        user.ID,
		Title:          "mcp availability",
		ModelConfigID:  model.ID,
		MCPServerIDs:   serverIDs,
		InitialUserContent: []codersdk.ChatMessagePart{
			codersdk.ChatMessageText("ping everything"),
		},
	})
	require.NoError(t, err)
	run.chatID, run.userID, run.modelID = chat.ID, user.ID, model.ID
	return run
}

func (r *forkAvailabilityRun) send(t *testing.T, text string) {
	t.Helper()
	_, err := r.server.SendMessage(r.ctx, chatd.SendMessageOptions{
		ChatID:        r.chatID,
		CreatedBy:     r.userID,
		ModelConfigID: r.modelID,
		Content:       []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)},
		BusyBehavior:  chatd.SendMessageBusyBehaviorQueue,
	})
	require.NoError(t, err)
	waitForChatStatus(r.ctx, t, r.db, r.chatID, database.ChatStatusWaiting)
}

// notices returns the availability notices of the chat and checks that each
// one is a user-visible system message without raw server text.
func (r *forkAvailabilityRun) notices(t *testing.T) []string {
	t.Helper()
	var notices []string
	for _, msg := range chatMessages(r.ctx, t, r.db, r.chatID) {
		if msg.Role != database.ChatMessageRoleSystem {
			continue
		}
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			if strings.HasPrefix(part.Text, forkAvailabilityNoticeHeader) {
				require.Equal(t, database.ChatMessageVisibilityUser, msg.Visibility)
				require.NotContains(t, part.Text, "do-not-show")
				notices = append(notices, part.Text)
			}
		}
	}
	return notices
}

// systemNotices returns every user-visible system message of the chat, so a
// test sees the availability and schema notices of one step together.
func (r *forkAvailabilityRun) systemNotices(t *testing.T) []string {
	t.Helper()
	var notices []string
	for _, msg := range chatMessages(r.ctx, t, r.db, r.chatID) {
		if msg.Role != database.ChatMessageRoleSystem || msg.Visibility != database.ChatMessageVisibilityUser {
			continue
		}
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		var text strings.Builder
		for _, part := range parts {
			_, _ = text.WriteString(part.Text)
		}
		notices = append(notices, text.String())
	}
	return notices
}

// reconnect stores the synthetic token for the OAuth2 server.
func (r *forkAvailabilityRun) reconnect(t *testing.T) {
	t.Helper()
	_, err := r.db.UpsertMCPServerUserToken(r.ctx, database.UpsertMCPServerUserTokenParams{
		MCPServerConfigID: r.oauthID,
		UserID:            r.userID,
		AccessToken:       forkAvailabilityToken,
		TokenType:         "Bearer",
		Expiry:            sql.NullTime{Time: time.Now().Add(time.Hour), Valid: true},
	})
	require.NoError(t, err)
}

func (r *forkAvailabilityRun) recorded(t *testing.T) []recordedOpenAIRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, request := range r.requests {
		require.Contains(t, request.Offered, "healthy__ping", "the healthy server stays usable")
		require.False(t, openAIMessagesContain(request.Messages, "do-not-show"))
		require.False(t, openAIMessagesContain(request.Messages, forkAvailabilityNoticeHeader+", so"),
			"the user notice is not sent to the model")
	}
	return slices.Clone(r.requests)
}

func TestForkMCPAvailability(t *testing.T) {
	t.Parallel()

	t.Run("NamesUnavailableServersUntilTheyRecover", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, forkAvailabilityOptions{})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)

		notices := run.notices(t)
		require.Len(t, notices, 1)
		require.Contains(t, notices[0], "- `Flaky`: it could not connect or list its tools.")
		require.Contains(t, notices[0], "- `GitHub`: sign-in expired or missing. Reconnect it from the MCP menu.")
		require.NotContains(t, notices[0], "Healthy")
		requests := run.recorded(t)
		require.Len(t, requests, 1)
		require.True(t, openAIMessagesContain(requests[0].Messages, forkAvailabilityModelNote))
		require.True(t, openAIMessagesContain(requests[0].Messages, "`Flaky`"))
		require.True(t, openAIMessagesContain(requests[0].Messages, "`GitHub`"))
		require.NotContains(t, requests[0].Offered, "flaky__ping")

		// The flaky server recovers. The next turn names only GitHub.
		run.flakyUp.Store(true)
		run.send(t, "again")
		notices = run.notices(t)
		require.Len(t, notices, 2)
		require.NotContains(t, notices[1], "Flaky")
		require.Contains(t, notices[1], "`GitHub`")
		requests = run.recorded(t)
		require.Len(t, requests, 2)
		require.Contains(t, requests[1].Offered, "flaky__ping")
		require.False(t, openAIMessagesContain(requests[1].Messages, "`Flaky`"))

		// The user reconnects GitHub. The next turn has no notice and no
		// note for the model.
		run.reconnect(t)
		run.send(t, "once more")
		require.Len(t, run.notices(t), 2)
		requests = run.recorded(t)
		require.Len(t, requests, 3)
		require.Contains(t, requests[2].Offered, "gh__ping")
		require.False(t, openAIMessagesContain(requests[2].Messages, forkAvailabilityModelNote))
	})

	// One turn has an unavailable server and a healthy server with a tool
	// that fails the schema adaptation. Its two steps store one notice that
	// holds both lists. After the servers recover, the next turn keeps only
	// the schema list.
	t.Run("KeepsSchemaNoticeBesideUnavailableServers", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, forkAvailabilityOptions{
			schemaServer: true,
			respond: func(n int) chattest.OpenAIResponse {
				if n == 1 {
					return chattest.OpenAIStreamingResponse(
						chattest.OpenAIToolCallChunk(chattool.FindToolsName, `{"names":["test-mcp__lookup"]}`),
					)
				}
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
			},
		})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)

		requests := run.recorded(t)
		require.Len(t, requests, 2, "the first turn has two steps")
		for _, request := range requests {
			require.True(t, openAIMessagesContain(request.Messages, forkAvailabilityModelNote))
			require.NotContains(t, request.Offered, "test-mcp__broken")
			require.False(t, openAIMessagesContain(request.Messages, forkSchemaNoticeHeader))
		}
		require.Contains(t, requests[1].Tools, "test-mcp__lookup", "the healthy schema server keeps its good tool")

		notices := run.systemNotices(t)
		require.Len(t, notices, 1, "one notice for the turn, not one per step")
		require.True(t, strings.HasPrefix(notices[0], forkAvailabilityNoticeHeader), notices[0])
		require.Contains(t, notices[0], "- `Flaky`:")
		require.Contains(t, notices[0], "- `GitHub`:")
		require.Contains(t, notices[0], forkSchemaNoticeHeader)
		require.Contains(t, notices[0], "`test-mcp__broken`")
		require.NotContains(t, notices[0], "Test MCP", "the schema server is healthy")
		require.NotContains(t, notices[0], "do-not-show")

		run.flakyUp.Store(true)
		run.reconnect(t)
		run.send(t, "again")

		notices = run.systemNotices(t)
		require.Len(t, notices, 2)
		require.True(t, strings.HasPrefix(notices[1], forkSchemaNoticeHeader), notices[1])
		require.NotContains(t, notices[1], forkAvailabilityNoticeHeader)
		require.NotContains(t, notices[1], "Flaky")
		require.NotContains(t, notices[1], "GitHub")
		require.Contains(t, notices[1], "`test-mcp__broken`")
		requests = run.recorded(t)
		require.Len(t, requests, 3)
		require.False(t, openAIMessagesContain(requests[2].Messages, forkAvailabilityModelNote))
		require.Contains(t, requests[2].Offered, "flaky__ping")
		require.Contains(t, requests[2].Offered, "gh__ping")
		require.NotContains(t, requests[2].Offered, "test-mcp__broken")
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, forkAvailabilityOptions{configure: []func(*chatd.Config){func(cfg *chatd.Config) {
			cfg.Experiments = slices.DeleteFunc(slices.Clone(cfg.Experiments), func(e codersdk.Experiment) bool {
				return e == codersdk.ExperimentForkMCPAvailability
			})
		}}})
		waitForChatStatus(run.ctx, t, run.db, run.chatID, database.ChatStatusWaiting)
		require.Empty(t, run.notices(t))
		requests := run.recorded(t)
		require.Len(t, requests, 1)
		require.False(t, openAIMessagesContain(requests[0].Messages, forkAvailabilityModelNote))
	})
}
