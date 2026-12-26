package chatd_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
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
)

const (
	forkAvailabilityHeader = "These MCP servers did not connect"
	forkAvailabilityFlaky  = "- `Flaky`: it could not connect."
	forkAvailabilityGitHub = "- `GitHub`: sign-in expired or missing. Reconnect it from the MCP menu."
	forkAvailabilityToken  = "synthetic-access-token"
	// forkAvailabilityRaw stands in for an upstream auth response.
	forkAvailabilityRaw = "raw-401-body-do-not-show"
)

// forkAvailabilityRun is one chat in an organization with four MCP servers:
// Healthy is selected, Flaky is required by the admin and answers 401 until
// flakyUp, GitHub is a selected oauth2 server without a token, and Unselected
// answers 401.
type forkAvailabilityRun struct {
	ctx      context.Context
	db       database.Store
	server   *chatd.Server
	chat     database.Chat
	githubID uuid.UUID
	flakyUp  atomic.Bool
	// githubCalls counts the HTTP requests that reached GitHub.
	githubCalls atomic.Int32
	requests    forkCLITwinRecorder
}

// startForkAvailabilityChat starts the chat and waits for its first turn.
// respond answers the model request with the 1-based number n.
func startForkAvailabilityChat(t *testing.T, experiments codersdk.Experiments, respond func(run *forkAvailabilityRun, n int) chattest.OpenAIResponse) *forkAvailabilityRun {
	t.Helper()
	db, ps := dbtestutil.NewDB(t)
	run := &forkAvailabilityRun{ctx: testutil.Context(t, testutil.WaitLong), db: db}
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		return respond(run, run.requests.record(req))
	})
	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	addServer := func(cfg database.MCPServerConfig, allow func(*http.Request) bool) uuid.UUID {
		srv := newTestMCPServer(cfg.Slug)
		addTestMCPTextTool(srv, "ping", "Ping the server", cfg.Slug+" pong: ")
		handler := testMCPHTTPHandler(srv)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if allow(r) {
				handler.ServeHTTP(w, r)
			} else {
				http.Error(w, forkAvailabilityRaw, http.StatusUnauthorized)
			}
		}))
		t.Cleanup(ts.Close)
		cfg.OrganizationID, cfg.Url = org.ID, ts.URL
		cfg.CreatedBy = uuid.NullUUID{UUID: user.ID, Valid: true}
		return dbgen.MCPServerConfig(t, db, cfg).ID
	}
	healthyID := addServer(database.MCPServerConfig{Slug: "healthy", DisplayName: "Healthy"},
		func(*http.Request) bool { return true })
	addServer(database.MCPServerConfig{Slug: "flaky", DisplayName: "Flaky", Availability: "force_on"},
		func(*http.Request) bool { return run.flakyUp.Load() })
	run.githubID = addServer(database.MCPServerConfig{Slug: "gh", DisplayName: "GitHub", AuthType: "oauth2"},
		func(r *http.Request) bool {
			run.githubCalls.Add(1)
			return r.Header.Get("Authorization") == "Bearer "+forkAvailabilityToken
		})
	addServer(database.MCPServerConfig{Slug: "unselected", DisplayName: "Unselected"},
		func(*http.Request) bool { return false })

	run.server = newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
		cfg.Experiments = experiments
	})
	chat, err := run.server.CreateChat(run.ctx, chatd.CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		Title:              "mcp availability",
		ModelConfigID:      model.ID,
		MCPServerIDs:       []uuid.UUID{healthyID, run.githubID},
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("ping everything")},
	})
	require.NoError(t, err)
	run.chat = waitForChatStatus(run.ctx, t, db, chat.ID, database.ChatStatusWaiting)
	return run
}

// send runs one more turn without the servers in skip.
func (r *forkAvailabilityRun) send(t *testing.T, skip ...uuid.UUID) {
	t.Helper()
	_, err := r.server.SendMessage(r.server.ForkWithSkippedMCPServers(r.ctx, skip), chatd.SendMessageOptions{
		ChatID:       r.chat.ID,
		CreatedBy:    r.chat.OwnerID,
		Content:      []codersdk.ChatMessagePart{codersdk.ChatMessageText("again")},
		BusyBehavior: chatd.SendMessageBusyBehaviorQueue,
	})
	require.NoError(t, err)
	waitForChatStatus(r.ctx, t, r.db, r.chat.ID, database.ChatStatusWaiting)
}

// signIn stores the user's token for GitHub, so the server connects.
func (r *forkAvailabilityRun) signIn(t *testing.T) {
	t.Helper()
	_, err := r.db.UpsertMCPServerUserToken(r.ctx, database.UpsertMCPServerUserTokenParams{
		MCPServerConfigID: r.githubID,
		UserID:            r.chat.OwnerID,
		AccessToken:       forkAvailabilityToken,
	})
	require.NoError(t, err)
}

// notices returns the text of the stored user-visible system messages. It
// also checks that no stored message holds the raw 401 body.
func (r *forkAvailabilityRun) notices(t *testing.T) []string {
	t.Helper()
	var notices []string
	for _, msg := range chatMessages(r.ctx, t, r.db, r.chat.ID) {
		require.NotContains(t, string(msg.Content.RawMessage), forkAvailabilityRaw)
		if msg.Role == database.ChatMessageRoleSystem && msg.Visibility == database.ChatMessageVisibilityUser {
			notices = append(notices, messageText(t, msg))
		}
	}
	return notices
}

// notes returns the availability note of each model request, or "". It also
// checks that each request offers the CLI tools and no raw 401 body.
func (r *forkAvailabilityRun) notes(t *testing.T) []string {
	t.Helper()
	r.requests.requireTools(t)
	var notes []string
	for _, req := range r.requests.all() {
		require.NotContains(t, string(req.RawBody), forkAvailabilityRaw)
		note := ""
		for _, msg := range req.Messages {
			if i := strings.Index(msg.Content, forkAvailabilityHeader); i >= 0 {
				require.Equal(t, "system", msg.Role)
				require.Empty(t, note, "one note per request")
				note = msg.Content[i:]
			}
		}
		notes = append(notes, note)
	}
	return notes
}

func forkAvailabilityBash(t *testing.T, command string) chattest.OpenAIResponse {
	return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("bash", forkCLIShellBash(t, command, 0)))
}

func TestForkMCPAvailability(t *testing.T) {
	t.Parallel()

	t.Run("NamesServersUntilTheyConnect", func(t *testing.T) {
		t.Parallel()

		run := startForkAvailabilityChat(t, codersdk.ExperimentsKnown, func(run *forkAvailabilityRun, n int) chattest.OpenAIResponse {
			switch n {
			case 1:
				return forkAvailabilityBash(t, `coder tool gh__ping --json '{"input":"one"}'`)
			case 2:
				return forkAvailabilityBash(t, `coder tool flaky__ping --help`)
			case 3:
				// Flaky connects before the last step of the turn.
				run.flakyUp.Store(true)
				return forkAvailabilityBash(t, `coder tool healthy__ping --json '{"input":"three"}'`)
			case 5:
				return forkAvailabilityBash(t, `coder tool flaky__ping --json '{"input":"five"}'`)
			default:
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
			}
		})
		const header = forkAvailabilityHeader + ", so their tools are not available in this turn:"
		first := header + "\n\n" + forkAvailabilityFlaky + "\n" + forkAvailabilityGitHub
		require.Equal(t, []string{first}, run.notices(t), "one notice for the turn, although its last step differs")

		notes := run.notes(t)
		require.Len(t, notes, 4)
		for i, note := range notes {
			require.Contains(t, note, forkAvailabilityGitHub)
			require.Contains(t, note, "not available in this turn")
			require.Contains(t, note, "Do not claim results from these servers.")
			require.NotContains(t, note, "Healthy")
			require.NotContains(t, note, "Unselected")
			require.Equal(t, i < 3, strings.Contains(note, forkAvailabilityFlaky), "request %d: %s", i+1, note)
		}
		// A call to a tool of a server that did not connect names the
		// server, and the healthy server still answers.
		requests := run.requests.all()
		require.True(t, openAIMessagesContain(requests[1].Messages, "not available in this turn: `GitHub`: sign-in expired"))
		require.True(t, openAIMessagesContain(requests[2].Messages, "not available in this turn: `Flaky`: it could not connect."))
		require.True(t, openAIMessagesContain(requests[3].Messages, "healthy pong: three"))

		// The next turn names only GitHub, and Flaky answers.
		run.send(t)
		require.Equal(t, []string{first, header + "\n\n" + forkAvailabilityGitHub}, run.notices(t))
		notes = run.notes(t)
		require.Len(t, notes, 6)
		require.NotContains(t, notes[4], "Flaky")
		require.True(t, openAIMessagesContain(run.requests.all()[5].Messages, "flaky pong: five"))

		// The user signs in. The next turn has no note and no notice.
		run.signIn(t)
		run.send(t)
		require.Len(t, run.notices(t), 2)
		notes = run.notes(t)
		require.Len(t, notes, 7)
		require.Empty(t, notes[6])
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		experiments := slices.DeleteFunc(slices.Clone(codersdk.ExperimentsKnown), func(e codersdk.Experiment) bool {
			return e == codersdk.ExperimentForkMCPAvailability
		})
		run := startForkAvailabilityChat(t, experiments, func(_ *forkAvailabilityRun, n int) chattest.OpenAIResponse {
			if n == 1 {
				return forkAvailabilityBash(t, `coder tool gh__ping --json '{"input":"one"}'`)
			}
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		})
		require.Empty(t, run.notices(t))
		require.Equal(t, []string{"", ""}, run.notes(t))
		require.True(t, openAIMessagesContain(run.requests.all()[1].Messages, "the tool is not available in this chat; run coder tool list"))
	})
}
