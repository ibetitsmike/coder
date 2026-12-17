package chatd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// TestForkChildMemoryHistoryTools proves that read_chat_transcript and
// chat_history do not return to a child chat the read_memory results it may
// no longer see, so revoked memory cannot come back through a history read.
func TestForkChildMemoryHistoryTools(t *testing.T) {
	t.Parallel()

	const (
		secretName = "secret-memory-name"
		secretBody = "secret-memory-body"
	)

	db, ps := dbtestutil.NewDB(t)
	authzDB := dbauthz.New(db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), nil)
	newServer := func(experiments ...codersdk.Experiment) *Server {
		return newInternalTestServer(t, authzDB, ps, withInternalTestServerExperiments(append(codersdk.Experiments{
			codersdk.ExperimentForkChatTodos, codersdk.ExperimentForkTokenBudget,
		}, experiments...)))
	}
	server := newServer(codersdk.ExperimentForkChildMemory)
	serverOff := newServer()
	user, org, model := seedInternalChatDeps(t, db)
	other := dbgen.User(t, db, database.User{})
	dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: other.ID, OrganizationID: org.ID})

	newChat := func(t *testing.T, project uuid.NullUUID, parent *database.Chat) database.Chat {
		t.Helper()
		chat := database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID, ProjectID: project}
		if parent != nil {
			chat.ParentChatID = uuid.NullUUID{UUID: parent.ID, Valid: true}
			chat.RootChatID = uuid.NullUUID{UUID: parent.ID, Valid: true}
			if parent.RootChatID.Valid {
				chat.RootChatID = parent.RootChatID
			}
		}
		return dbgen.Chat(t, db, chat)
	}
	// newTree returns a root chat and a child of it. The child can read the
	// root project's memory only when the user can use the project.
	newTree := func(t *testing.T, usable bool) (database.Chat, database.Chat) {
		t.Helper()
		owner := user.ID
		if !usable {
			owner = other.ID
		}
		project := dbgen.ChatProject(t, db, database.ChatProject{OrganizationID: org.ID, OwnerID: owner, Name: "platform"})
		root := newChat(t, uuid.NullUUID{UUID: project.ID, Valid: true}, nil)
		return root, newChat(t, uuid.NullUUID{}, &root)
	}
	// insertRead stores a read_memory call and its result in chat.
	insertRead := func(t *testing.T, chat database.Chat) {
		t.Helper()
		messages := [][]codersdk.ChatMessagePart{
			{codersdk.ChatMessageText("read the notes")},
			{codersdk.ChatMessageToolCall("call-memory", chattool.ReadMemoryToolName, json.RawMessage(`{"name":"`+secretName+`"}`))},
			{codersdk.ChatMessageToolResult("call-memory", chattool.ReadMemoryToolName, json.RawMessage(`{"body":"`+secretBody+`"}`), false, false)},
		}
		roles := []database.ChatMessageRole{database.ChatMessageRoleUser, database.ChatMessageRoleAssistant, database.ChatMessageRoleTool}
		params := database.InsertChatMessagesParams{ChatID: chat.ID}
		for i, parts := range messages {
			content, err := chatprompt.MarshalParts(parts)
			require.NoError(t, err)
			params.CreatedBy = append(params.CreatedBy, user.ID)
			params.ModelConfigID = append(params.ModelConfigID, model.ID)
			params.ReasoningEffort = append(params.ReasoningEffort, "")
			params.Role = append(params.Role, roles[i])
			params.Content = append(params.Content, string(content.RawMessage))
			params.ContentVersion = append(params.ContentVersion, chatprompt.CurrentContentVersion)
			params.Visibility = append(params.Visibility, database.ChatMessageVisibilityBoth)
			params.InputTokens = append(params.InputTokens, 0)
			params.OutputTokens = append(params.OutputTokens, 0)
			params.TotalTokens = append(params.TotalTokens, 0)
			params.ReasoningTokens = append(params.ReasoningTokens, 0)
			params.CacheCreationTokens = append(params.CacheCreationTokens, 0)
			params.CacheReadTokens = append(params.CacheReadTokens, 0)
			params.ContextLimit = append(params.ContextLimit, 0)
			params.Compressed = append(params.Compressed, false)
			params.RuntimeMs = append(params.RuntimeMs, 0)
		}
		_, err := db.InsertChatMessages(chatdTestContext(t), params)
		require.NoError(t, err)
	}
	run := func(t *testing.T, s *Server, chat database.Chat, name string, args any) string {
		t.Helper()
		tools, err := s.appendForkTools(chatdTestContext(t), nil, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		return runChatTodoTool(chatdTestContext(t), t, tools, name, args, false)
	}
	transcript := func(t *testing.T, s *Server, chat, target database.Chat) string {
		t.Helper()
		return run(t, s, chat, readChatTranscriptToolName, readChatTranscriptArgs{ChatID: target.ID.String()})
	}
	// history returns the list_items page, the search for the secret body and
	// every read_item of chat's own chat_history.
	history := func(t *testing.T, s *Server, chat database.Chat) []string {
		t.Helper()
		list := run(t, s, chat, chatHistoryToolName, chatHistoryArgs{Action: "list_items", Window: "w:1"})
		var items chatHistoryItemsResult
		require.NoError(t, json.Unmarshal([]byte(list), &items))
		require.Len(t, items.Items, 3)
		outputs := []string{list, run(t, s, chat, chatHistoryToolName, chatHistoryArgs{Action: "search", Query: secretBody})}
		for _, item := range items.Items {
			outputs = append(outputs, run(t, s, chat, chatHistoryToolName, chatHistoryArgs{Action: "read_item", ID: item.ID}))
		}
		return outputs
	}
	requireWithheld := func(t *testing.T, outputs ...string) {
		t.Helper()
		joined := strings.Join(outputs, "\n")
		require.NotContains(t, joined, secretName)
		require.NotContains(t, joined, secretBody)
		require.Contains(t, joined, ForkChildMemoryWithheld)
		require.Contains(t, joined, "call-memory")
	}
	requireShown := func(t *testing.T, outputs ...string) {
		t.Helper()
		joined := strings.Join(outputs, "\n")
		require.Contains(t, joined, secretName)
		require.Contains(t, joined, secretBody)
		require.NotContains(t, joined, ForkChildMemoryWithheld)
	}

	t.Run("RevokedChildOwnHistory", func(t *testing.T) {
		t.Parallel()
		_, child := newTree(t, false)
		insertRead(t, child)
		requireWithheld(t, transcript(t, server, child, child))
		outputs := history(t, server, child)
		requireWithheld(t, outputs...)
		var search chatHistorySearchResult
		require.NoError(t, json.Unmarshal([]byte(outputs[1]), &search))
		require.Empty(t, search.Matches, "a withheld body must not match a search")
	})

	t.Run("ExperimentOffWithholds", func(t *testing.T) {
		t.Parallel()
		_, child := newTree(t, true)
		insertRead(t, child)
		requireWithheld(t, transcript(t, serverOff, child, child))
		requireWithheld(t, history(t, serverOff, child)...)
	})

	t.Run("ChildWithAccessSeesMemory", func(t *testing.T) {
		t.Parallel()
		root, child := newTree(t, true)
		insertRead(t, child)
		requireShown(t, transcript(t, server, child, child))
		requireShown(t, history(t, server, child)...)
		// A nested child in the same tree reads its sibling's memory.
		sibling := newChat(t, uuid.NullUUID{}, &root)
		requireShown(t, transcript(t, server, sibling, child))
	})

	t.Run("OtherTreeWithholds", func(t *testing.T) {
		t.Parallel()
		_, child := newTree(t, true)
		insertRead(t, child)
		_, stranger := newTree(t, true)
		requireWithheld(t, transcript(t, server, stranger, child))
	})

	t.Run("RootChatsUnchanged", func(t *testing.T) {
		t.Parallel()
		root, child := newTree(t, false)
		insertRead(t, child)
		insertRead(t, root)
		// A root reads its children as before, and a child sees a root's
		// own reads as before.
		requireShown(t, transcript(t, server, root, child))
		requireShown(t, transcript(t, server, child, root))
		requireShown(t, history(t, server, root)...)
	})
}
