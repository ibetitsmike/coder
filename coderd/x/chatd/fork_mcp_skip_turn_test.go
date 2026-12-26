package chatd_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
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
)

const forkSkipPing = `coder tool gh__ping --json '{"input":"x"}'`

// TestForkMCPSkipChildren sends messages without GitHub. The agents that such
// a turn spawns or messages, at any depth, answer without GitHub too.
func TestForkMCPSkipChildren(t *testing.T) {
	t.Parallel()

	childID := regexp.MustCompile(`chat_id\W+([0-9a-f-]{36})`)
	var mu sync.Mutex
	// commands holds the bash commands each agent still runs. An empty one,
	// or none, ends the turn of the agent.
	commands := map[string][]string{}
	last := map[string]chattest.OpenAIRequest{}
	run := startForkAvailabilityChat(t, codersdk.ExperimentsKnown, func(run *forkAvailabilityRun, n int) chattest.OpenAIResponse {
		req := run.requests.all()[n-1]
		agent := "ROOT"
		for _, name := range []string{"GENERAL", "EXPLORE", "NESTED", "LATER", "REPORTER", "SLOW"} {
			if slices.ContainsFunc(req.Messages, func(msg chattest.OpenAIMessage) bool {
				return msg.Role == "user" && strings.HasPrefix(msg.Content, name+"-CHILD")
			}) {
				agent = name
			}
		}
		if agent == "SLOW" {
			waitForChatStatus(run.ctx, t, run.db, run.chat.ID, database.ChatStatusWaiting)
		}
		mu.Lock()
		defer mu.Unlock()
		last[agent] = req
		if len(commands[agent]) == 0 || commands[agent][0] == "" {
			commands[agent] = commands[agent][min(1, len(commands[agent])):]
			return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
		}
		command := commands[agent][0]
		commands[agent] = commands[agent][1:]
		// CHILD-ID stands for the agent the chat spawned last.
		var spawned string
		for _, msg := range req.Messages {
			if match := childID.FindStringSubmatch(msg.Content); match != nil && msg.Role == "tool" {
				spawned = match[1]
			}
		}
		return forkAvailabilityBash(t, strings.ReplaceAll(command, "CHILD-ID", spawned))
	})
	run.signIn(t)
	spawn := func(kind, name string) string {
		return fmt.Sprintf(`coder tool spawn_agent --json '{"type":%q,"prompt":"%s-CHILD"}'`, kind, name)
	}
	// turn runs one turn of the root chat and waits for its agents.
	turn := func(next map[string][]string, skip ...uuid.UUID) {
		mu.Lock()
		commands = next
		mu.Unlock()
		run.send(t, skip...)
		testutil.Eventually(run.ctx, t, func(ctx context.Context) bool {
			mu.Lock()
			defer mu.Unlock()
			for _, left := range commands {
				if len(left) > 0 {
					return false
				}
			}
			return true
		}, testutil.IntervalFast)
	}
	// requireResults checks the results of all GitHub calls of agent.
	requireResults := func(agent string, refused, answered int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		req := last[agent]
		require.Equal(t, refused, childMemoryCount(&req, "tool", forkSkipRefusal), agent)
		require.Equal(t, answered, childMemoryCount(&req, "tool", "gh pong: x"), agent)
	}

	turn(map[string][]string{
		"ROOT":    {spawn("general", "GENERAL"), spawn("explore", "EXPLORE"), ""},
		"GENERAL": {spawn("general", "NESTED"), forkSkipPing, ""},
		"EXPLORE": {forkSkipPing, ""},
		"NESTED":  {forkSkipPing, ""},
	}, run.githubID)
	requireResults("GENERAL", 1, 0)
	requireResults("EXPLORE", 1, 0)
	requireResults("NESTED", 1, 0)

	children, err := run.db.GetChildChatsByParentIDs(run.ctx, database.GetChildChatsByParentIDsParams{ParentIds: []uuid.UUID{run.chat.ID}})
	require.NoError(t, err)
	require.Len(t, children, 2)
	var message string
	for _, child := range children {
		if !child.Chat.Mode.Valid {
			message = fmt.Sprintf(`coder tool message_agent --json '{"chat_id":%q,"message":"again"}'`, child.Chat.ID)
		}
	}
	turn(map[string][]string{"ROOT": {message, ""}, "GENERAL": {forkSkipPing, ""}}, run.githubID)
	requireResults("GENERAL", 2, 0)

	// A turn with GitHub gives it to a new child and to the old one.
	turn(map[string][]string{
		"ROOT":    {message, spawn("general", "LATER"), ""},
		"GENERAL": {forkSkipPing, ""},
		"LATER":   {forkSkipPing, ""},
	})
	requireResults("GENERAL", 2, 1)
	requireResults("LATER", 0, 1)

	// REPORTER writes to the root chat while its turn waits for the agent.
	report := fmt.Sprintf(`coder tool message_family_chat --json '{"chat_id":%q,"message":"news"}'`, run.chat.ID)
	turn(map[string][]string{
		"ROOT":     {spawn("general", "REPORTER"), `coder tool wait_agent --json '{"chat_id":"CHILD-ID"}'`, forkSkipPing, ""},
		"REPORTER": {report, ""},
	}, run.githubID)
	requireResults("ROOT", 1, 0)
	root := last["ROOT"]
	require.Equal(t, 1, childMemoryCount(&root, "user", "news"))

	// SLOW ends after the turn, so its wake-up starts a new one.
	turn(map[string][]string{
		"ROOT": {spawn("general", "SLOW"), `coder tool wait_for_events --json '{"child_chat_ids":["CHILD-ID"]}'`, forkSkipPing, "", forkSkipPing, ""},
		"SLOW": {""},
	}, run.githubID)
	requireResults("ROOT", 2, 1)
}

// TestForkMCPSkipCompaction compacts twice in a turn without GitHub: before
// its first step, while the user message still waits, and in its middle.
func TestForkMCPSkipCompaction(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	var (
		mu          sync.Mutex
		bodies      []string
		compactions int
	)
	// bash runs command in a step that used tokens.
	bash := func(command string, tokens int) chattest.AnthropicResponse {
		chunks := chattest.AnthropicToolCallChunks("bash", forkCLIShellBash(t, command, 0))
		for i := range chunks {
			switch chunks[i].Type {
			case "message_start":
				chunks[i].Message.Usage = map[string]int{"input_tokens": tokens}
			case "message_delta":
				chunks[i].UsageMap = map[string]int{"output_tokens": 5}
			}
		}
		return chattest.AnthropicStreamingResponse(chunks...)
	}
	done := func(tokens int) chattest.AnthropicResponse {
		return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunksWithCacheUsage(chattest.AnthropicUsage{InputTokens: tokens, OutputTokens: 5}, "done")...)
	}
	const high = 80_000
	anthropicURL := chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
		body := anthropicRequestBody(t, *req)
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(body, "You are performing a context compaction") {
			compactions++
			return anthropicCompactionResponse(t, req, "summary")
		}
		if !req.Stream {
			return chattest.AnthropicNonStreamingResponse("title")
		}
		bodies = append(bodies, body)
		switch len(bodies) {
		case 1:
			return done(high)
		case 2, 4, 6:
			return bash(forkSkipPing, 20)
		case 3:
			return bash("coder tool list", high)
		default:
			return done(20)
		}
	})
	user, org, model := seedAnthropicChatDependencies(t, db, anthropicURL)
	model = updateChatModelCompressionThreshold(t, db, model, 100_000, 70)
	srv := newTestMCPServer("gh")
	addTestMCPTextTool(srv, "ping", "Ping the server", "gh pong: ")
	ts := httptest.NewServer(testMCPHTTPHandler(srv))
	t.Cleanup(ts.Close)
	github := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{OrganizationID: org.ID, Slug: "gh", DisplayName: "GitHub", Url: ts.URL})
	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.ForkCLITools = true
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, anthropicURL, chattest.WithPreservePath()))
	})
	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID: org.ID, OwnerID: user.ID, Title: "skip and compact", ModelConfigID: model.ID,
		MCPServerIDs:       []uuid.UUID{github.ID},
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
	})
	require.NoError(t, err)
	waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	for _, skip := range [][]uuid.UUID{{github.ID}, nil} {
		_, err = server.SendMessage(server.ForkWithSkippedMCPServers(ctx, skip), chatd.SendMessageOptions{
			ChatID: chat.ID, CreatedBy: user.ID, ModelConfigID: model.ID,
			Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText("ping")},
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	}

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 7)
	require.Equal(t, 2, compactions)
	for i, body := range bodies {
		want := 0
		if i >= 1 && i <= 4 {
			want = 1
		}
		require.Equal(t, want, strings.Count(body, forkSkipNote), "notes in request %d", i+1)
	}
	require.Contains(t, bodies[2], forkSkipRefusal, "after the first compaction")
	require.Contains(t, bodies[4], forkSkipRefusal, "after the second compaction")
	require.Contains(t, bodies[6], "gh pong: x", "the next message has the server again")
}
