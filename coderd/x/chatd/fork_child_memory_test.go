package chatd_test

// This file is fork code: it tests the fork-child-memory experiment on the
// real model requests of child chats.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/audit"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// projectLookupErrorStore fails project lookups while fail is set.
type projectLookupErrorStore struct {
	database.Store
	fail atomic.Bool
}

func (s *projectLookupErrorStore) GetChatProjectByID(ctx context.Context, id uuid.UUID) (database.ChatProject, error) {
	if s.fail.Load() {
		return database.ChatProject{}, xerrors.New("connection reset")
	}
	return s.Store.GetChatProjectByID(ctx, id)
}

// TestForkChildMemory spawns a child, and in the nested cases a grandchild,
// from a root chat in a shared project with one memory.
func TestForkChildMemory(t *testing.T) {
	t.Parallel()

	const memoryBody = "Ask Alice before tagging."
	prompts := []string{"ROOT-TASK", "FIRST-CHILD", "NESTED-CHILD"}
	snapshot := chattool.FormatMemoryIndexSnapshot([]chattool.MemoryIndexEntry{{Name: "release-owner", Description: "Alice owns releases"}})
	memory := codersdk.Experiments{codersdk.ExperimentForkChildMemory}
	nested := append(slices.Clone(memory), codersdk.ExperimentForkNestedSubagents)
	all := []string{chattool.SaveMemoryToolName, chattool.EditMemoryToolName, chattool.DeleteMemoryToolName, chattool.ConsolidateMemoryToolName}
	definitions := append(slices.Clone(nested), codersdk.ExperimentForkAgentDefinitions)

	cases := []struct {
		name        string
		experiments codersdk.Experiments
		spawnArgs   string
		// definition is the front matter of the agent type "custom".
		definition string
		planMode   bool
		// before runs before the second turn of the child.
		before string
		want   bool
		// writes are the tools that change memory in the first turn of every
		// child.
		writes []string
	}{
		{name: "General", experiments: memory, spawnArgs: `"type":"general"`, before: "nothing", want: true, writes: all},
		{name: "Explore", experiments: memory, spawnArgs: `"type":"explore"`, want: true},
		{name: "PlanMode", experiments: memory, spawnArgs: `"type":"general"`, planMode: true, want: true},
		{name: "Nested", experiments: nested, spawnArgs: `"type":"general"`, want: true, writes: all},
		{name: "ExperimentOff", experiments: nested[1:], spawnArgs: `"type":"general"`},
		{name: "SpawnOptOut", experiments: nested, spawnArgs: `"type":"general","project_memory":false`},
		{name: "DefinitionOptOut", experiments: definitions, spawnArgs: `"type":"custom"`, definition: "project_memory: false"},
		{name: "ReadOnlyDefinition", experiments: definitions, spawnArgs: `"type":"custom"`, definition: "readonly: true", want: true},
		{name: "ToolPolicyWithoutSomeWriters", experiments: definitions, spawnArgs: `"type":"custom"`, definition: "disallowed_tools: [save_memory, consolidate_memory, spawn_agent]", want: true, writes: []string{chattool.EditMemoryToolName, chattool.DeleteMemoryToolName}},
		{name: "ToolPolicyWithoutWriters", experiments: definitions, spawnArgs: `"type":"custom"`, definition: "tools: [read_memory]", want: true},
		{name: "ToolPolicyWithoutReadMemory", experiments: definitions, spawnArgs: `"type":"custom"`, definition: "disallowed_tools: [read_memory, spawn_agent]"},
		{name: "AccessRevoked", experiments: memory, spawnArgs: `"type":"general"`, before: "revoke", want: true, writes: all},
		{name: "LookupFails", experiments: memory, spawnArgs: `"type":"general"`, before: "fail", want: true, writes: all},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, ps := dbtestutil.NewDB(t)
			failing := &projectLookupErrorStore{Store: db}
			ctx := testutil.Context(t, testutil.WaitLong)

			var mu sync.Mutex
			requests := map[int][]*chattest.OpenAIRequest{}
			openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
				if !req.Stream {
					return chattest.OpenAINonStreamingResponse("title")
				}
				depth := slices.IndexFunc(prompts, func(prompt string) bool { return childMemoryCount(req, "user", prompt) > 0 })
				results := childMemoryCount(req, "tool", "")
				mu.Lock()
				defer mu.Unlock()
				requests[depth] = append(requests[depth], req)
				call := func(name, args string) chattest.OpenAIResponse {
					return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk(name, args))
				}
				tools := offeredToolNames(t, req)
				spawns := depth < 2 && slices.Contains(tools, "spawn_agent")
				switch {
				case spawns && results == 0:
					args := []string{tc.spawnArgs, `"type":"general"`}[depth]
					return call("spawn_agent", fmt.Sprintf(`{%s,"prompt":%q}`, args, prompts[depth+1]))
				case spawns && results == 1:
					// The spawn result names the child as chat_id.
					return call("wait_agent", req.Messages[len(req.Messages)-1].Content)
				case depth > 0 && results == 0 && slices.Contains(tools, chattool.ReadMemoryToolName):
					return call(chattool.ReadMemoryToolName, `{"name":"release-owner"}`)
				}
				return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
			})
			user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
			projectOwner := dbgen.User(t, db, database.User{})
			project := dbgen.ChatProject(t, db, database.ChatProject{OrganizationID: org.ID, OwnerID: projectOwner.ID})
			share := func(acl database.ChatACL) {
				require.NoError(t, db.UpdateChatProjectACLByID(ctx, database.UpdateChatProjectACLByIDParams{ID: project.ID, UserACL: acl, GroupACL: database.ChatACL{}}))
			}
			share(database.ChatACL{user.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}})
			save := func(name, description, body string) {
				dbgen.ChatProjectMemory(t, db, database.ChatProjectMemory{ProjectID: project.ID, OrganizationID: org.ID, CreatedBy: projectOwner.ID, Name: name, Description: description, Body: body})
			}
			save("release-owner", "Alice owns releases", memoryBody)
			if tc.definition != "" {
				fdb, err := forkdb.From(db)
				require.NoError(t, err)
				_, err = fdb.InsertUserAgentDefinition(ctx, forkdb.InsertUserAgentDefinitionParams{
					OrganizationID: org.ID, UserID: user.ID, Name: "custom", Content: "---\nname: custom\n" + tc.definition + "\n---\nWork.\n",
				})
				require.NoError(t, err)
			}
			server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
				if tc.before == "fail" {
					cfg.Database = failing
				}
				cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
				cfg.Experiments = tc.experiments
			})
			root, err := server.CreateChat(ctx, chatd.CreateOptions{
				OrganizationID: org.ID, OwnerID: user.ID, Title: "child-memory", ModelConfigID: model.ID,
				ProjectID:          uuid.NullUUID{UUID: project.ID, Valid: true},
				PlanMode:           database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: tc.planMode},
				InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText(prompts[0])},
			})
			require.NoError(t, err)
			waitForChatStatus(ctx, t, db, root.ID, database.ChatStatusWaiting)

			// has requires that the index, the guidance and the memory
			// tools come together, and that the guidance names the tools.
			has := func(req *chattest.OpenAIRequest, index string) bool {
				got := childMemoryCount(req, "user", index) == 1
				tools := offeredToolNames(t, req)
				require.Equal(t, got, slices.Contains(tools, chattool.ReadMemoryToolName))
				require.Equal(t, got && len(tc.writes) == 0, childMemoryCount(req, "system", "Memory is read-only for you") == 1)
				for _, name := range all {
					writes := got && slices.Contains(tc.writes, name)
					require.Equal(t, writes, slices.Contains(tools, name), name)
					if name != chattool.SaveMemoryToolName {
						require.Equal(t, writes, childMemoryCount(req, "system", name) == 1, name)
					}
				}
				saves := got && slices.Contains(tc.writes, chattool.SaveMemoryToolName)
				require.Equal(t, saves, childMemoryCount(req, "system", "Other agents work on the same task") == 1)
				require.Equal(t, got && !saves, childMemoryCount(req, "system", "say so in your report to the parent agent") == 1)
				if slices.Contains(tc.experiments, codersdk.ExperimentForkChildMemory) {
					require.NotContains(t, string(req.RawBody), "cannot be edited")
				}
				return got
			}
			mu.Lock()
			on := slices.Contains(tc.experiments, codersdk.ExperimentForkChildMemory)
			rootTools := offeredToolNames(t, requests[0][0])
			for _, name := range all {
				require.Equal(t, on || name != chattool.EditMemoryToolName, slices.Contains(rootTools, name), "root chat, plan mode %v: %s", tc.planMode, name)
			}
			// Without the experiment, root chats keep the upstream texts.
			require.Equal(t, !on, childMemoryCount(requests[0][0], "system", chattool.FormatMemoryGuidance(project.Name)) == 1)
			require.Equal(t, !on, strings.Contains(string(requests[0][0].RawBody), "Memories cannot be edited; to change one, replace it with consolidate_memory."))
			require.Equal(t, slices.Contains(tc.experiments, codersdk.ExperimentForkChildMemory), strings.Contains(string(requests[0][0].RawBody), `"project_memory"`), "spawn_agent schema")
			require.NotEmpty(t, requests[1])
			require.Equal(t, strings.Contains(tc.spawnArgs, "general") && slices.Contains(tc.experiments, codersdk.ExperimentForkNestedSubagents) || strings.HasPrefix(tc.definition, "project_memory"), len(requests[2]) > 0, "grandchild")
			for depth := 1; depth <= 2; depth++ {
				for _, req := range requests[depth] {
					require.Equal(t, tc.want, has(req, snapshot), prompts[depth])
				}
			}
			if tc.want && len(requests[2]) == 0 {
				require.Equal(t, 1, childMemoryCount(requests[1][len(requests[1])-1], "tool", memoryBody))
			}
			first := len(requests[1])
			mu.Unlock()
			if tc.before == "" {
				return
			}

			save("later-fact", "Saved after the first turn", "Later.")
			switch tc.before {
			case "revoke":
				share(database.ChatACL{})
			case "fail":
				failing.fail.Store(true)
			}
			children, err := db.GetChildChatsByParentIDs(ctx, database.GetChildChatsByParentIDsParams{ParentIds: []uuid.UUID{root.ID}})
			require.NoError(t, err)
			child := children[0].Chat.ID
			_, err = server.SendMessage(ctx, chatd.SendMessageOptions{ChatID: child, CreatedBy: user.ID, Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText("SECOND-TURN")}})
			require.NoError(t, err)
			waitForChatStatus(ctx, t, db, child, database.ChatStatusWaiting)
			mu.Lock()
			defer mu.Unlock()
			require.Greater(t, len(requests[1]), first)
			for _, req := range requests[1][first:] {
				require.Equal(t, tc.before == "nothing", has(req, "later-fact"))
				require.Equal(t, 1, childMemoryCount(req, "user", snapshot), "the stored history stays")
			}
		})
	}
}

// TestForkChildMemoryWrites runs the whole path: a child saves a memory and
// edits it, and then its parent and a new chat of the project see it. The
// edit runs seconds after the save, so it also shows that the generation loop
// tells the first run of a call from a replay.
func TestForkChildMemoryWrites(t *testing.T) {
	t.Parallel()

	db, ps := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	var mu sync.Mutex
	requests := map[string][]*chattest.OpenAIRequest{}
	openAIURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		prompts := []string{"CHILD-TASK", "NEW-CHAT", "READ-IT", "ROOT-TASK"}
		i := slices.IndexFunc(prompts, func(prompt string) bool { return childMemoryCount(req, "user", prompt) > 0 })
		results := childMemoryCount(req, "tool", "")
		mu.Lock()
		defer mu.Unlock()
		key := prompts[i]
		requests[key] = append(requests[key], req)
		call := func(name, args string) chattest.OpenAIResponse {
			return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk(name, args))
		}
		switch {
		case key == "ROOT-TASK" && results == 0:
			return call("spawn_agent", `{"type":"general","prompt":"CHILD-TASK"}`)
		case key == "ROOT-TASK" && results == 1:
			return call("wait_agent", req.Messages[len(req.Messages)-1].Content)
		case key == "CHILD-TASK" && results == 0:
			return call(chattool.SaveMemoryToolName, `{"name":"deploy-day","description":"Day of deploys","body":"Deploy on Monday.\nAsk Alice."}`)
		case key == "CHILD-TASK" && results == 1:
			return call(chattool.EditMemoryToolName, `{"name":"deploy-day","description":"Deploys are on Tuesday","edits":[{"search":"Monday","replace":"Tuesday"}]}`)
		case key == "READ-IT" && results == 2, key == "NEW-CHAT" && results == 0:
			return call(chattool.ReadMemoryToolName, `{"name":"deploy-day"}`)
		}
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("done")...)
	})
	user, org, model := seedChatDependenciesWithProvider(t, db, "openai-compat", openAIURL)
	// The chats belong to a user the project is shared with.
	projectOwner := dbgen.User(t, db, database.User{})
	project := dbgen.ChatProject(t, db, database.ChatProject{OrganizationID: org.ID, OwnerID: projectOwner.ID})
	require.NoError(t, db.UpdateChatProjectACLByID(ctx, database.UpdateChatProjectACLByIDParams{
		ID: project.ID, UserACL: database.ChatACL{user.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}}, GroupACL: database.ChatACL{},
	}))
	auditor := audit.NewMock()
	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, openAIURL))
		cfg.Experiments = codersdk.Experiments{codersdk.ExperimentForkChildMemory}
		var asInterface audit.Auditor = auditor
		cfg.Auditor = &atomic.Pointer[audit.Auditor]{}
		cfg.Auditor.Store(&asInterface)
	})
	create := func(prompt string) database.Chat {
		chat, err := server.CreateChat(ctx, chatd.CreateOptions{
			OrganizationID: org.ID, OwnerID: user.ID, Title: "memory-writes", ModelConfigID: model.ID,
			ProjectID:          uuid.NullUUID{UUID: project.ID, Valid: true},
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText(prompt)},
		})
		require.NoError(t, err)
		waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
		return chat
	}
	root := create("ROOT-TASK")
	children, err := db.GetChildChatsByParentIDs(ctx, database.GetChildChatsByParentIDsParams{ParentIds: []uuid.UUID{root.ID}})
	require.NoError(t, err)
	require.Len(t, children, 1)
	row, err := db.GetChatProjectMemoryByName(ctx, database.GetChatProjectMemoryByNameParams{ProjectID: project.ID, Name: "deploy-day"})
	require.NoError(t, err)
	require.Equal(t, "Deploy on Tuesday.\nAsk Alice.", row.ChatProjectMemory.Body)
	require.Equal(t, user.ID, row.ChatProjectMemory.CreatedBy)

	_, err = server.SendMessage(ctx, chatd.SendMessageOptions{ChatID: root.ID, CreatedBy: user.ID, Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText("READ-IT")}})
	require.NoError(t, err)
	waitForChatStatus(ctx, t, db, root.ID, database.ChatStatusWaiting)
	create("NEW-CHAT")

	mu.Lock()
	defer mu.Unlock()
	for _, key := range []string{"READ-IT", "NEW-CHAT"} {
		require.Len(t, requests[key], 2, key)
		require.Equal(t, 1, childMemoryCount(requests[key][0], "user", "- deploy-day: Deploys are on Tuesday"), key)
		require.Equal(t, 1, childMemoryCount(requests[key][1], "tool", "Deploy on Tuesday."), key)
	}
	// The tools and the system prompt stay the same after the writes.
	for _, reqs := range requests {
		for _, req := range reqs[1:] {
			require.Equal(t, reqs[0].Tools, req.Tools)
			require.Equal(t, reqs[0].Messages[0], req.Messages[0])
		}
	}

	logs := slices.DeleteFunc(auditor.AuditLogs(), func(log database.AuditLog) bool {
		return log.ResourceType != database.ResourceTypeChatProjectMemory
	})
	require.Len(t, logs, 2)
	for i, action := range []database.AuditAction{database.AuditActionCreate, database.AuditActionWrite} {
		require.Equal(t, action, logs[i].Action)
		require.Equal(t, "deploy-day", logs[i].ResourceTarget)
		require.Equal(t, user.ID, logs[i].UserID)
		require.Contains(t, string(logs[i].AdditionalFields), children[0].Chat.ID.String(), "the entry names the child chat")
	}
	require.Equal(t, row.ChatProjectMemory.ID, logs[1].ResourceID)
}

// childMemoryCount counts the messages of role in req that contain text.
func childMemoryCount(req *chattest.OpenAIRequest, role, text string) int {
	n := 0
	for _, msg := range req.Messages {
		if msg.Role == role && strings.Contains(msg.Content, text) {
			n++
		}
	}
	return n
}
