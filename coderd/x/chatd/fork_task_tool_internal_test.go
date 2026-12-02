package chatd

// This file is fork code: it tests the Task tool behind the
// fork-task-tool experiment.

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/encoding/protojson"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	coderdpubsub "github.com/coder/coder/v2/coderd/pubsub"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// taskFixture is a root chat whose turn tools carry the fork tool wrappers.
type taskFixture struct {
	db     database.Store
	sqlDB  *sql.DB
	server *Server
	root   database.Chat
}

// newTaskFixture creates a root chat with the named experiments on.
func newTaskFixture(t *testing.T, experiments codersdk.Experiments) taskFixture {
	t.Helper()

	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	server := newInternalTestServer(t, db, ps, chatprovider.ProviderAPIKeys{},
		withInternalTestServerExperiments(experiments))

	ctx := chatdTestContext(t)
	user, org, model := seedInternalChatDeps(t, db)
	workspace, build, agent := seedWorkspaceBinding(t, db, user.ID)
	root, err := server.CreateChat(ctx, CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		WorkspaceID:        uuid.NullUUID{UUID: workspace.ID, Valid: true},
		BuildID:            uuid.NullUUID{UUID: build.ID, Valid: true},
		AgentID:            uuid.NullUUID{UUID: agent.ID, Valid: true},
		Title:              "task-root",
		ModelConfigID:      model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
	})
	require.NoError(t, err)
	root, err = db.GetChatByID(ctx, root.ID)
	require.NoError(t, err)
	return taskFixture{db: db, sqlDB: sqlDB, server: server, root: root}
}

// turnTools returns the tools of one turn of chat: the upstream subagent
// tools plus every fork tool the experiments offer.
func (f taskFixture) turnTools(t *testing.T, chat database.Chat) []fantasy.AgentTool {
	t.Helper()
	ctx := chatdTestContext(t)
	var tools []fantasy.AgentTool
	if !chat.ParentChatID.Valid {
		var err error
		tools, err = f.server.subagentTools(ctx, func() database.Chat { return chat }, chat.LastModelConfigID)
		require.NoError(t, err)
	}
	tools, err := f.server.appendForkTools(ctx, tools, chat, chat.LastModelConfigID)
	require.NoError(t, err)
	return tools
}

// taskTool returns the turn's Task tool, failing when it is absent.
func (f taskFixture) taskTool(t *testing.T, chat database.Chat) fantasy.AgentTool {
	t.Helper()
	tool := findToolByName(f.turnTools(t, chat), taskToolName)
	require.NotNil(t, tool, "Task tool must be present")
	return tool
}

// runTask runs one Task call with the given Cursor-style arguments.
func (f taskFixture) runTask(t *testing.T, chat database.Chat, args map[string]any) fantasy.ToolResponse {
	t.Helper()
	call := f.runTaskAsync(t, chat, args)
	resp, err := call.Await()
	require.NoError(t, err)
	return resp
}

// runTaskRefused runs one refused-path Task call with a short-lived context:
// a regression that takes the wait path fails in seconds with the timeout
// instead of hanging until the wait timeout.
func (f taskFixture) runTaskRefused(t *testing.T, chat database.Chat, args map[string]any) fantasy.ToolResponse {
	t.Helper()
	tool := f.taskTool(t, chat)
	input, err := json.Marshal(args)
	require.NoError(t, err)
	ctx, cancel := refusedResumeContext(t)
	defer cancel()
	resp, err := tool.Run(dbauthz.AsChatd(ctx), fantasy.ToolCall{
		ID:    uuid.NewString(),
		Name:  taskToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	return resp
}

// taskRun is one running Task call. Await blocks until the call returns.
type taskRun struct {
	resp fantasy.ToolResponse
	err  error
	done chan struct{}
	// childBaseline is the child count of the target chat before the
	// call started, so waitForChildSpawn detects the child this call
	// spawns and not one an earlier call added while it ran.
	childBaseline int
}

// Await returns the result of the Task call once it finished. The
// pointer receiver keeps the response the goroutine writes reachable:
// a value receiver would copy the struct before the goroutine filled it.
func (c *taskRun) Await() (fantasy.ToolResponse, error) {
	<-c.done
	return c.resp, c.err
}

// runTaskAsync starts a Task call without waiting for it, so a test can
// settle the child the call waits on. The context comes from the test and
// is canceled at its cleanup, so a regression that keeps the call on the
// foreground wait path fails with the test's deadline instead of hanging
// for the production five-minute wait_agent timeout.
func (f taskFixture) runTaskAsync(t *testing.T, chat database.Chat, args map[string]any) *taskRun {
	t.Helper()
	// turnTools has already run appendForkTools, so its Task tool is the
	// one to call: the goroutine re-runs f.taskTool(t, chat), which would
	// append a second Task onto a list that owns the name and skip it.
	tool := f.taskTool(t, chat)
	// The baseline is snapshotted before the call starts: a child the
	// call spawns in its goroutine must count as new.
	baseline := f.childCount(t, chat)
	ctx, span := trace.NewNoopTracerProvider().Tracer("fork_task_tool_test").Start(chatdTestContext(t), "task-call")
	call := taskRun{done: make(chan struct{}), childBaseline: baseline}
	go func() {
		defer span.End()
		input, err := json.Marshal(args)
		if err == nil {
			call.resp, call.err = tool.Run(ctx, fantasy.ToolCall{
				ID:    uuid.NewString(),
				Name:  taskToolName,
				Input: string(input),
			})
		} else {
			call.err = err
		}
		close(call.done)
	}()
	// A pointer, because a returned value would copy the struct before the
	// goroutine writes the response into it and Await would see nothing.
	return &call
}

// notifyChild publishes the chat state update the pubsub subscriber of
// awaitSubagentCompletion listens for, the way a state machine commit
// after setChatStatus does.
func (f taskFixture) notifyChild(ctx context.Context, t *testing.T, childID uuid.UUID) {
	t.Helper()
	require.NoError(t, f.server.pubsub.Publish(coderdpubsub.ChatStateUpdateChannel(childID), []byte("{}")))
}

// finishChild settles a live child while a foreground Task call waits on
// it: it inserts the child's final reply first, then marks the child done
// and publishes the state update the wait loop subscribes for. The reply
// precedes the status change, so a wait that reads the settled child sees
// both the reply and the terminal status at once. The wait also has a
// 5-second fallback poll, so the call completes even if the notify races
// with the subscription. Without a live worker in the passive test
// server, no child settles on its own.
func (f taskFixture) finishChild(ctx context.Context, t *testing.T, childID uuid.UUID, report string) {
	t.Helper()
	insertAssistantMessage(t, f.db, childID, f.root.LastModelConfigID, report)
	_, err := f.sqlDB.ExecContext(ctx, `UPDATE chats SET status = 'waiting' WHERE id = $1`, childID)
	require.NoError(t, err)
	f.notifyChild(ctx, t, childID)
}

// childCount returns the number of child chats of chat. The count spans the
// whole test, because the subtests of a fixture share one root chat: a
// subtest that spawns a child lifts the baseline for the ones after it.
func (f taskFixture) childCount(t *testing.T, chat database.Chat, baseline ...int) int {
	t.Helper()
	rows, err := f.db.GetChildChatsByParentIDs(chatdTestContext(t), database.GetChildChatsByParentIDsParams{
		ParentIds: []uuid.UUID{chat.ID},
	})
	require.NoError(t, err)
	count := len(rows)
	if len(baseline) > 0 {
		require.Equal(t, baseline[0], count)
	}
	return count
}

func TestForkTaskToolOffered(t *testing.T) {
	t.Parallel()

	on := codersdk.Experiments{codersdk.ExperimentForkTaskTool}

	t.Run("ExperimentOnOffersTask", func(t *testing.T) {
		t.Parallel()
		f := newTaskFixture(t, on)
		require.NotNil(t, findToolByName(f.turnTools(t, f.root), taskToolName))
	})

	t.Run("ExperimentOffOmitsTask", func(t *testing.T) {
		t.Parallel()
		f := newTaskFixture(t, upstreamExperimentsKnown())
		require.Nil(t, findToolByName(f.turnTools(t, f.root), taskToolName))
	})

	t.Run("ExploreChatOmitsTask", func(t *testing.T) {
		t.Parallel()
		f := newTaskFixture(t, on)
		explore := f.root
		explore.Mode = database.NullChatMode{ChatMode: database.ChatModeExplore, Valid: true}
		require.Nil(t, findToolByName(f.turnTools(t, explore), taskToolName))
	})

	t.Run("ExistingToolKeepsName", func(t *testing.T) {
		t.Parallel()
		f := newTaskFixture(t, on)
		// An MCP or client tool that owns the name keeps it: appendForkTools
		// sees one Task already in the list and adds none. The input starts
		// from the bare subagent tools, which carry no fork alias, so the
		// test exercises the gate itself instead of a list that already
		// holds a Task tool.
		owner := fantasy.NewAgentTool(taskToolName, "a client tool", func(ctx context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse("client tool"), nil
		})
		base, err := f.server.subagentTools(chatdTestContext(t), func() database.Chat { return f.root }, f.root.LastModelConfigID)
		require.NoError(t, err)
		require.Nil(t, findToolByName(base, taskToolName), "the bare subagent tools carry no Task tool")
		tools, err := f.server.appendForkTools(chatdTestContext(t), append(base, owner), f.root, f.root.LastModelConfigID)
		require.NoError(t, err)
		var tasks []fantasy.AgentTool
		for _, tool := range tools {
			if tool.Info().Name == taskToolName {
				tasks = append(tasks, tool)
			}
		}
		require.Len(t, tasks, 1, "the client tool owns the name and no alias is added")
		require.Equal(t, "a client tool", tasks[0].Info().Description)
	})

	t.Run("PromptIsRequiredInSchema", func(t *testing.T) {
		t.Parallel()
		f := newTaskFixture(t, on)
		info := f.taskTool(t, f.root).Info()
		require.Contains(t, info.Required, "prompt")
		require.Contains(t, info.Parameters, "subagent_type")
		require.Contains(t, info.Parameters, "readonly")
		require.Contains(t, info.Parameters, "model")
		require.Contains(t, info.Parameters, "run_in_background")
		require.Contains(t, info.Parameters, "resume")
		require.Contains(t, info.Parameters, "description")
	})

	t.Run("MissingSpawnAgentOmitsTask", func(t *testing.T) {
		t.Parallel()
		f := newTaskFixture(t, on)
		// A chat whose mode can spawn but whose turn lost spawn_agent gets
		// no Task tool: the alias has nothing to alias.
		tools := f.turnTools(t, f.root)
		without := make([]fantasy.AgentTool, 0, len(tools))
		for _, tool := range tools {
			if tool.Info().Name != spawnAgentToolName && tool.Info().Name != taskToolName {
				without = append(without, tool)
			}
		}
		// The Task tool of the first pass stays in the list when only
		// spawn_agent is dropped, so the filter drops it too: the
		// assertion is that a turn without spawn_agent gets no Task
		// tool from this append.
		tools, err := f.server.appendForkTools(chatdTestContext(t), without, f.root, f.root.LastModelConfigID)
		require.NoError(t, err)
		require.Nil(t, findToolByName(tools, taskToolName))
	})
}

func TestForkTaskToolTypeMapping(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})

	spawnedChild := func(t *testing.T, resp fantasy.ToolResponse) database.Chat {
		t.Helper()
		t.Logf("spawn response content: %q (isError=%v)", resp.Content, resp.IsError)
		childID := requireSpawnAgentChildChatID(t, resp)
		// Each subtest reads with its own context: a context made from the
		// parent test times out while the parallel subtests are still
		// spawning, which turns a healthy spawn into a deadline error.
		child, err := f.db.GetChatByID(chatdTestContext(t), childID)
		require.NoError(t, err)
		return child
	}

	t.Run("GeneralPurposeMapsToGeneral", func(t *testing.T) {
		t.Parallel()
		child := spawnedChild(t, f.runTask(t, f.root, map[string]any{
			"prompt":            "do the work",
			"subagent_type":     "generalPurpose",
			"description":       "the worker",
			"run_in_background": true,
		}))
		require.Equal(t, subagentTypeGeneral, subagentTypeFromChat(child))
		require.Equal(t, "the worker", child.Title)
	})

	t.Run("ExploreTypeMapsToExplore", func(t *testing.T) {
		t.Parallel()
		child := spawnedChild(t, f.runTask(t, f.root, map[string]any{
			"prompt":            "look it up",
			"subagent_type":     "explore",
			"run_in_background": true,
		}))
		require.Equal(t, subagentTypeExplore, subagentTypeFromChat(child))
	})

	t.Run("AbsentTypeDefaultsGeneral", func(t *testing.T) {
		t.Parallel()
		child := spawnedChild(t, f.runTask(t, f.root, map[string]any{
			"prompt":            "do the work",
			"run_in_background": true,
		}))
		require.Equal(t, subagentTypeGeneral, subagentTypeFromChat(child))
	})

	t.Run("ReadonlyTrueMapsToExplore", func(t *testing.T) {
		t.Parallel()
		child := spawnedChild(t, f.runTask(t, f.root, map[string]any{
			"prompt":            "look it up",
			"readonly":          true,
			"run_in_background": true,
		}))
		require.Equal(t, subagentTypeExplore, subagentTypeFromChat(child))
		require.Equal(t, database.ChatModeExplore, child.Mode.ChatMode)
	})

	t.Run("ReadonlyFalseKeepsType", func(t *testing.T) {
		t.Parallel()
		child := spawnedChild(t, f.runTask(t, f.root, map[string]any{
			"prompt":            "do the work",
			"subagent_type":     "generalPurpose",
			"readonly":          false,
			"run_in_background": true,
		}))
		require.Equal(t, subagentTypeGeneral, subagentTypeFromChat(child))
	})

	t.Run("UnknownTypeGetsSpawnAgentError", func(t *testing.T) {
		t.Parallel()
		resp := f.runTask(t, f.root, map[string]any{
			"prompt":        "do the work",
			"subagent_type": "does-not-exist",
		})
		t.Logf("unknown type response content: %q (isError=%v)", resp.Content, resp.IsError)
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "type must be one of:")
	})

	t.Run("PromptRequired", func(t *testing.T) {
		t.Parallel()
		resp := f.runTask(t, f.root, map[string]any{"prompt": "   "})
		t.Logf("empty prompt response content: %q (isError=%v)", resp.Content, resp.IsError)
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "prompt is required")
	})
}

// TestForkTaskToolReadonlyConflict checks that readonly true with a writing
// subagent_type refuses the call instead of spawning a writer.
func TestForkTaskToolReadonlyConflict(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})
	resp := f.runTask(t, f.root, map[string]any{
		"prompt":        "do the work",
		"subagent_type": "generalPurpose",
		"readonly":      true,
	})
	t.Logf("conflict response content: %q (isError=%v)", resp.Content, resp.IsError)
	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, subagentTypeGeneral)
	require.Contains(t, resp.Content, subagentTypeExplore)
	require.Equal(t, 0, f.childCount(t, f.root))
}

// TestForkTaskToolResumeReadonlyUsesStoredPolicy checks that the readonly
// gate on the resume path decides from the tool policy the child was spawned
// with, not from the agent definition's current text: a definition edited
// after the spawn can neither grant readonly on a child spawned writable nor
// take it away from a child spawned read-only.
//
//nolint:tparallel,paralleltest // The subtests repin the shared root's definitions; pinSubagentDefinition clears and copies the pinned rows, so concurrent pins collide on the (chat_id, source) key.
func TestForkTaskToolResumeReadonlyUsesStoredPolicy(t *testing.T) {
	t.Parallel()

	// The stubbed definitions stand in for the workspace agent's pushed
	// snapshot, so the test controls what the definition resolves to.
	f := newTaskFixture(t, codersdk.Experiments{
		codersdk.ExperimentForkTaskTool,
		codersdk.ExperimentForkAgentDefinitions,
	})
	agentID := f.agentID(t)
	pinSubagentDefinition(t, f, f.root.ID, agentID, "writer",
		agentDefinitionMarkdown("name: writer", "Write things."))
	pinSubagentDefinition(t, f, f.root.ID, agentID, "inspector",
		agentDefinitionMarkdown("name: inspector\nreadonly: true", "Look at things."))

	spawnCustomChild := func(t *testing.T, name string) uuid.UUID {
		t.Helper()
		ctx := chatdTestContext(t)
		child, err := f.server.spawnAgent(ctx, func() database.Chat { return f.root }, f.root, f.root.LastModelConfigID,
			spawnAgentArgs{Type: name, Prompt: "do the work"})
		require.NoError(t, err)
		return child.ID
	}

	// resumeFollowUp sends one read-only follow-up through Task.Run with
	// resume, so the accepted case asserts what a user-visible resume
	// delivers and not only the private predicate. run_in_background skips
	// the wait, which the passive test server has no worker to finish.
	resumeFollowUp := func(t *testing.T, childID uuid.UUID) {
		t.Helper()
		resp := f.runTask(t, f.root, map[string]any{
			"prompt":            "read-only follow-up",
			"resume":            childID.String(),
			"readonly":          true,
			"run_in_background": true,
		})
		require.False(t, resp.IsError, resp.Content)
		result := requireToolResponseMap(t, resp, false)
		require.Equal(t, childID.String(), result["chat_id"])
	}

	// deliveredFollowUp reports whether the child holds the follow-up,
	// queued or delivered into history. Queued rows carry the plain parts
	// JSON of the send, history rows the versioned message content.
	deliveredFollowUp := func(t *testing.T, childID uuid.UUID) bool {
		t.Helper()
		ctx := chatdTestContext(t)
		queued, err := f.db.GetChatQueuedMessages(ctx, childID)
		require.NoError(t, err)
		for _, row := range queued {
			var parts []codersdk.ChatMessagePart
			require.NoError(t, json.Unmarshal(row.Content, &parts))
			for _, part := range parts {
				if part.Type == codersdk.ChatMessagePartTypeText && part.Text == "read-only follow-up" {
					return true
				}
			}
		}
		messages, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{
			ChatID:  childID,
			AfterID: 0,
		})
		require.NoError(t, err)
		for _, message := range messages {
			if strings.Contains(string(message.Content.RawMessage), "read-only follow-up") {
				return true
			}
		}
		return false
	}

	t.Run("StoredWritableRefusedAfterDefinitionReadonly", func(t *testing.T) {
		childID := spawnCustomChild(t, "writer")

		// A spawned-writable child keeps its stored writable policy even
		// once the definition resolves to read-only: a read-only follow-up
		// is refused before message_agent runs, so the child never gets
		// the prompt.
		pinSubagentDefinition(t, f, f.root.ID, agentID, "writer",
			agentDefinitionMarkdown("name: writer\nreadonly: true", "Now read-only."))
		require.False(t, resumeReadonlyAnswer(t, f, childID),
			"a child spawned writable stays non-read-only after the definition changed")
		resp := f.runTaskRefused(t, f.root, map[string]any{
			"prompt":   "read-only follow-up",
			"resume":   childID.String(),
			"readonly": true,
		})
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, childID.String())
		require.Contains(t, resp.Content, "not a read-only agent")
		require.False(t, deliveredFollowUp(t, childID),
			"the writable child kept its stored policy and the follow-up was not delivered")
	})

	t.Run("StoredReadonlyAcceptedAfterDefinitionWritable", func(t *testing.T) {
		childID := spawnCustomChild(t, "inspector")

		// A spawned read-only child keeps its stored policy even once the
		// definition resolves to writable: the resume is accepted and the
		// child receives the read-only follow-up.
		pinSubagentDefinition(t, f, f.root.ID, agentID, "inspector",
			agentDefinitionMarkdown("name: inspector", "Now writable."))
		require.True(t, resumeReadonlyAnswer(t, f, childID),
			"a child spawned read-only stays read-only after the definition changed")
		resumeFollowUp(t, childID)
		require.True(t, deliveredFollowUp(t, childID),
			"the read-only child kept its stored policy and received the follow-up")
	})
}

// TestForkTaskToolCustomReadonly checks that readonly true follows a custom
// agent type's own definition: a writable definition refuses the Cursor
// field, because the child would not be read-only, and a read-only one
// spawns the custom child.
//
//nolint:tparallel,paralleltest // The subtests create their own root chats serially, because parallel CreateChat calls against a loaded CI database can exceed the test context deadline.
func TestForkTaskToolCustomReadonly(t *testing.T) {
	t.Parallel()

	db, ps, _ := dbtestutil.NewDBWithSQLDB(t)
	server := newInternalTestServer(t, db, ps, chatprovider.ProviderAPIKeys{},
		withInternalTestServerExperiments(codersdk.Experiments{
			codersdk.ExperimentForkTaskTool,
			codersdk.ExperimentForkAgentDefinitions,
		}))
	ctx := chatdTestContext(t)
	user, org, model := seedInternalChatDeps(t, db)
	workspace, build, agent := seedWorkspaceBinding(t, db, user.ID)
	writable := agentDefinitionMarkdown("name: writer", "Write things.")
	readable := agentDefinitionMarkdown("name: inspector\nreadonly: true", "Look at things.")
	now := dbtime.Now()
	_, err := db.UpsertWorkspaceAgentContextSnapshot(ctx, database.UpsertWorkspaceAgentContextSnapshotParams{
		WorkspaceAgentID: agent.ID,
		Version:          1,
		AggregateHash:    []byte("task-custom-readonly"),
		ReceivedAt:       now,
	})
	require.NoError(t, err)
	for name, definition := range map[string]string{"writer": writable, "inspector": readable} {
		body, err := protojson.Marshal(&agentproto.SubagentBody{Definition: []byte(definition), Name: name})
		require.NoError(t, err)
		_, err = db.UpsertWorkspaceAgentContextResource(ctx, database.UpsertWorkspaceAgentContextResourceParams{
			WorkspaceAgentID: agent.ID,
			Source:           "/home/coder/.claude/agents/" + name + ".md",
			BodyKind:         database.WorkspaceAgentContextBodyKindSubagent,
			Body:             body,
			ContentHash:      []byte(name),
			SizeBytes:        int64(len(definition)),
			Status:           database.WorkspaceAgentContextResourceStatusOk,
			Now:              now,
		})
		require.NoError(t, err)
	}
	// Each subtest gets its own root chat, so one spawning a child cannot
	// skew the other's child-count assertion. They run serially: parallel
	// CreateChat calls against a loaded CI database can exceed the test
	// context deadline. Each root is created with its own test context, so
	// a subtest never inherits a previous subtest's remaining deadline.
	newRoot := func(t *testing.T, title string) taskFixture {
		t.Helper()
		root, err := server.CreateChat(chatdTestContext(t), CreateOptions{
			OrganizationID:     org.ID,
			OwnerID:            user.ID,
			WorkspaceID:        uuid.NullUUID{UUID: workspace.ID, Valid: true},
			BuildID:            uuid.NullUUID{UUID: build.ID, Valid: true},
			AgentID:            uuid.NullUUID{UUID: agent.ID, Valid: true},
			Title:              title,
			ModelConfigID:      model.ID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		})
		require.NoError(t, err)
		got, err := db.GetChatByID(chatdTestContext(t), root.ID)
		require.NoError(t, err)
		return taskFixture{db: db, server: server, root: got}
	}

	t.Run("WritableDefinitionRefusesReadonly", func(t *testing.T) {
		f := newRoot(t, "task-custom-readonly-writable")
		resp := f.runTask(t, f.root, map[string]any{
			"prompt":        "do the work",
			"subagent_type": "writer",
			"readonly":      true,
		})
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "writer")
		require.Contains(t, resp.Content, "not read-only")
		require.Equal(t, 0, f.childCount(t, f.root))
	})

	t.Run("ReadonlyDefinitionSpawns", func(t *testing.T) {
		f := newRoot(t, "task-custom-readonly-readable")
		resp := f.runTask(t, f.root, map[string]any{
			"prompt":            "look it up",
			"subagent_type":     "inspector",
			"readonly":          true,
			"run_in_background": true,
		})
		childID := requireSpawnAgentChildChatID(t, resp)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		sub, err := fdb.GetChatSubagentByChatID(chatdTestContext(t), childID)
		require.NoError(t, err)
		var policy customAgentToolPolicy
		require.NoError(t, json.Unmarshal(sub.ToolPolicy.RawMessage, &policy))
		require.True(t, policy.ReadOnly)
	})
}

// TestForkTaskToolModel checks that Task's model argument resolves the way
// spawn_agent's does, and that it is refused without fork-agent-definitions.
func TestForkTaskToolModel(t *testing.T) {
	t.Parallel()

	taskWithModel := func(t *testing.T) taskFixture {
		t.Helper()
		db, ps, _ := dbtestutil.NewDBWithSQLDB(t)
		server := newInternalTestServer(t, db, ps, chatprovider.ProviderAPIKeys{},
			withInternalTestServerExperiments(codersdk.Experiments{
				codersdk.ExperimentForkTaskTool,
				codersdk.ExperimentForkAgentDefinitions,
			}))
		ctx := chatdTestContext(t)
		user, org, model := seedInternalChatDeps(t, db)
		raw, err := json.Marshal(codersdk.ChatModelCallConfig{Aliases: []string{"opus"}})
		require.NoError(t, err)
		insertInternalChatModelConfigWithOptions(t, db, org.ID, "openai", "claude-opus-5-5", true, raw)
		root, err := server.CreateChat(ctx, CreateOptions{
			OrganizationID:     org.ID,
			OwnerID:            user.ID,
			Title:              "task-model-root",
			ModelConfigID:      model.ID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		})
		require.NoError(t, err)
		root, err = db.GetChatByID(ctx, root.ID)
		require.NoError(t, err)
		return taskFixture{db: db, server: server, root: root}
	}

	t.Run("AliasResolvesModel", func(t *testing.T) {
		t.Parallel()
		f := taskWithModel(t)
		resp := f.runTask(t, f.root, map[string]any{
			"prompt":            "do the work",
			"model":             "opus",
			"run_in_background": true,
		})
		child := f.dbGetChild(t, requireSpawnAgentChildChatID(t, resp))
		require.NotEqual(t, f.root.LastModelConfigID, child.LastModelConfigID)
		config, err := f.db.GetChatModelConfigByID(chatdTestContext(t), child.LastModelConfigID)
		require.NoError(t, err)
		require.Equal(t, "claude-opus-5-5", config.Model)
	})

	t.Run("UnknownModelErrors", func(t *testing.T) {
		t.Parallel()
		f := taskWithModel(t)
		resp := f.runTask(t, f.root, map[string]any{
			"prompt": "do the work",
			"model":  "no-such-model",
		})
		t.Logf("unknown model response content: %q (isError=%v)", resp.Content, resp.IsError)
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, `unknown model "no-such-model"`)
		require.Contains(t, resp.Content, listSubagentModelsToolName)
		require.Equal(t, 0, f.childCount(t, f.root))
	})

	t.Run("WithoutAgentDefinitionsRefusesModel", func(t *testing.T) {
		t.Parallel()
		f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})
		resp := f.runTask(t, f.root, map[string]any{
			"prompt": "do the work",
			"model":  "opus",
		})
		t.Logf("no-definitions response content: %q (isError=%v)", resp.Content, resp.IsError)
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "fork-agent-definitions")
		require.Equal(t, 0, f.childCount(t, f.root))
	})
}

func (f taskFixture) dbGetChild(t *testing.T, childID uuid.UUID) database.Chat {
	t.Helper()
	child, err := f.db.GetChatByID(chatdTestContext(t), childID)
	require.NoError(t, err)
	return child
}

// TestForkTaskToolBackground checks run_in_background: true returns the
// child at once and false or absent waits for the child's final reply.
// A fresh-spawn foreground wait is settled from the test while the call
// runs, because the passive test server has no worker to complete the
// child on its own. The subtests share one fixture and one child pool,
// so they run in sequence.
//
//nolint:paralleltest,tparallel // The subtests share one fixture and settle each other's children.
func TestForkTaskToolBackground(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})

	t.Run("BackgroundTrueReturnsChildAtOnce", func(t *testing.T) {
		resp := f.runTask(t, f.root, map[string]any{
			"prompt":            "do the work",
			"run_in_background": true,
		})
		child := f.dbGetChild(t, requireSpawnAgentChildChatID(t, resp))
		require.Equal(t, database.ChatStatusRunning, child.Status)
	})

	t.Run("BackgroundFalseReturnsFinalReply", func(t *testing.T) {
		call := f.runTaskAsync(t, f.root, map[string]any{
			"prompt":            "do the work",
			"run_in_background": false,
		})
		childID := f.waitForChildSpawn(t, call, "TASK-FINAL-REPLY")
		resp, err := call.Await()
		require.NoError(t, err)
		result := requireToolResponseMap(t, resp, false)
		require.Equal(t, childID.String(), result["chat_id"])
		require.Equal(t, "TASK-FINAL-REPLY", result["report"])
	})

	t.Run("BackgroundAbsentWaitsLikeFalse", func(t *testing.T) {
		call := f.runTaskAsync(t, f.root, map[string]any{"prompt": "do the work"})
		childID := f.waitForChildSpawn(t, call, "ABSENT-FINAL-REPLY")
		resp, err := call.Await()
		require.NoError(t, err)
		result := requireToolResponseMap(t, resp, false)
		require.Equal(t, childID.String(), result["chat_id"])
		require.Equal(t, "ABSENT-FINAL-REPLY", result["report"])
	})
}

// waitForChildSpawn returns the child chat ID of a running foreground
// Task call once its child exists, then settles the child with the
// report. It polls for the child because the spawn commits in the
// goroutine of the call, and the call's own tool response is not
// available until the wait it started returns.
func (f taskFixture) waitForChildSpawn(t *testing.T, call *taskRun, report string) uuid.UUID {
	t.Helper()
	ctx := chatdTestContext(t)
	childID := uuid.UUID{}
	require.Eventually(t, func() bool {
		if f.childCount(t, f.root) != call.childBaseline+1 {
			return false
		}
		// GetChildChatsByParentIDs sorts created_at DESC, id DESC, so the
		// child this call just spawned is the first row.
		rows, err := f.db.GetChildChatsByParentIDs(ctx, database.GetChildChatsByParentIDsParams{
			ParentIds: []uuid.UUID{f.root.ID},
		})
		if err != nil || len(rows) == 0 {
			return false
		}
		childID = rows[0].Chat.ID
		return true
	}, testutil.WaitLong, testutil.IntervalFast)
	f.finishChild(ctx, t, childID, report)
	return childID
}

// waitForChildMessage waits until the resume send has committed its user
// message into the child. The send runs in the Task call's goroutine: a
// settle that lands before it would be overwritten, because a send into a
// waiting child sets it running again.
func (f taskFixture) waitForChildMessage(t *testing.T, childID uuid.UUID) {
	t.Helper()
	require.Eventually(t, func() bool {
		messages, err := f.db.GetChatMessagesByChatID(chatdTestContext(t), database.GetChatMessagesByChatIDParams{
			ChatID:  childID,
			AfterID: 0,
		})
		return err == nil && len(messages) > 0
	}, testutil.WaitLong, testutil.IntervalFast)
}

// waitForChildRunning waits until the child runs again, which means the
// send of a foreground resume committed and the wait it started is
// polling.
func (f taskFixture) waitForChildRunning(t *testing.T, childID uuid.UUID) {
	t.Helper()
	require.Eventually(t, func() bool {
		child, err := f.db.GetChatByID(chatdTestContext(t), childID)
		return err == nil && child.Status == database.ChatStatusRunning
	}, testutil.WaitLong, testutil.IntervalFast)
}

// spawnRunningChild spawns one background Task child and leaves it
// running, which a resume send queues into.
func (f taskFixture) spawnRunningChild(t *testing.T) uuid.UUID {
	t.Helper()
	resp := f.runTask(t, f.root, map[string]any{
		"prompt":            "do the work",
		"run_in_background": true,
	})
	childID := requireSpawnAgentChildChatID(t, resp)
	setChatStatus(chatdTestContext(t), t, f.db, childID, database.ChatStatusRunning, "")
	return childID
}

// spawnWaitingChild spawns one background Task child and settles it with
// a final reply, which a resume send delivers straight into.
func (f taskFixture) spawnWaitingChild(t *testing.T) uuid.UUID {
	t.Helper()
	resp := f.runTask(t, f.root, map[string]any{
		"prompt":            "do the work",
		"run_in_background": true,
	})
	childID := requireSpawnAgentChildChatID(t, resp)
	f.finishChild(chatdTestContext(t), t, childID, "BASE-REPLY")
	return childID
}

// TestForkTaskToolReplaySafeSpawn checks that a Task spawn replays through
// the turn's wrapped spawn_agent: the same tool call ID returns the first
// child instead of creating another. The fixture turns on
// fork-nested-subagents, because the replay-safe wrapper only exists when
// that experiment is on.
func TestForkTaskToolReplaySafeSpawn(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{
		codersdk.ExperimentForkTaskTool,
		codersdk.ExperimentForkNestedSubagents,
	})
	ctx, span := trace.NewNoopTracerProvider().Tracer("fork_task_tool_test").Start(chatdTestContext(t), "task-call")
	defer span.End()
	callID := uuid.New()
	run := func(callID uuid.UUID) string {
		t.Helper()
		input, err := json.Marshal(map[string]any{"prompt": "do the work", "run_in_background": true})
		require.NoError(t, err)
		resp, err := f.taskTool(t, f.root).Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{
			ID:    uuid.NewString(),
			Name:  taskToolName,
			Input: string(input),
		})
		require.NoError(t, err)
		return requireSpawnAgentChildChatID(t, resp).String()
	}
	// The replay wrapper derives the child chat ID from the tool call ID,
	// which Task forwards to spawn through its own context. The calls run
	// in the background so the test does not wait on a child no worker
	// ever completes.
	first := run(callID)
	require.Equal(t, first, run(callID), "a replay returns the first child")
	require.Equal(t, 1, f.childCount(t, f.root))
}

// TestForkTaskToolResume checks that resume sends a follow-up through
// the turn's message_agent, that run_in_background true skips the wait,
// and that a resume without it waits for the child's final reply. Each
// subtest owns the child it mutates: resume sends flip a child between
// waiting and running, so a shared child would make the subtests race.
//
//nolint:tparallel,paralleltest // The subtests spawn children onto the shared root; concurrent spawns race each other's waitForChildSpawn child count, so they run in sequence.
func TestForkTaskToolResume(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})

	t.Run("InvalidResumeErrors", func(t *testing.T) {
		resp := f.runTask(t, f.root, map[string]any{
			"prompt": "follow up",
			"resume": "not-a-chat-id",
		})
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, "resume must be a chat ID")
	})

	t.Run("ResumeMessagesAndWaits", func(t *testing.T) {
		childID := f.spawnRunningChild(t)

		// The child is running, so the send queues. The response names
		// the child and carries no report, because the wait was skipped.
		resp := f.runTask(t, f.root, map[string]any{
			"prompt":            "follow up",
			"resume":            childID.String(),
			"run_in_background": true,
		})
		result := requireToolResponseMap(t, resp, false)
		require.Equal(t, childID.String(), result["chat_id"])
		require.NotContains(t, result, "report")

		queued, err := f.db.GetChatQueuedMessages(chatdTestContext(t), childID)
		require.NoError(t, err)
		require.Len(t, queued, 1)
	})

	t.Run("ResumeInBackgroundSkipsWait", func(t *testing.T) {
		childID := f.spawnWaitingChild(t)

		resp := f.runTask(t, f.root, map[string]any{
			"prompt":            "one more",
			"resume":            childID.String(),
			"run_in_background": true,
		})
		result := requireToolResponseMap(t, resp, false)
		require.Equal(t, childID.String(), result["chat_id"])
		require.NotContains(t, result, "report")
	})

	// ResumeWaitsForFinalReply covers the foreground resume: the send
	// delivers the follow-up to the waiting child, sets it running, and
	// the same call waits for its final reply. The passive test server
	// has no worker, so the test settles the child once the send's own
	// commit is visible: the child runs again and the sent message is in
	// its history, and nothing rewrites the status after that.
	t.Run("ResumeWaitsForFinalReply", func(t *testing.T) {
		childID := f.spawnWaitingChild(t)

		call := f.runTaskAsync(t, f.root, map[string]any{
			"prompt": "follow up again",
			"resume": childID.String(),
		})
		f.waitForChildRunning(t, childID)
		f.waitForChildMessage(t, childID)
		f.finishChild(chatdTestContext(t), t, childID, "RESUME-FINAL-REPLY")
		resp, err := call.Await()
		require.NoError(t, err)
		result := requireToolResponseMap(t, resp, false)
		require.Equal(t, childID.String(), result["chat_id"])
		require.Equal(t, "RESUME-FINAL-REPLY", result["report"])
	})

	// ResumeReadonlyRefusedWithoutDelivery covers the readonly gate on the
	// resume path: readonly true against a general child is a tool error
	// before message_agent runs, so no message reaches the child.
	t.Run("ResumeReadonlyRefusedWithoutDelivery", func(t *testing.T) {
		childID := f.spawnRunningChild(t)

		resp := f.runTaskRefused(t, f.root, map[string]any{
			"prompt":   "read-only follow-up",
			"resume":   childID.String(),
			"readonly": true,
		})
		t.Logf("readonly resume response content: %q (isError=%v)", resp.Content, resp.IsError)
		require.True(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, childID.String())
		require.Contains(t, resp.Content, "not a read-only agent")

		// The send must not have reached the child: no queued message, no
		// follow-up message in its history (the spawn's initial user message
		// stays) and no started turn.
		queued, err := f.db.GetChatQueuedMessages(chatdTestContext(t), childID)
		require.NoError(t, err)
		require.Empty(t, queued, "the refused resume must not queue a message")
		messages, err := f.db.GetChatMessagesByChatID(chatdTestContext(t), database.GetChatMessagesByChatIDParams{
			ChatID:  childID,
			AfterID: 0,
		})
		require.NoError(t, err)
		for _, message := range messages {
			// The spawn's initial user message stays in history, so the
			// refused resume must only leave no follow-up message.
			require.NotContains(t, string(message.Content.RawMessage), "read-only follow-up",
				"the refused resume must not deliver its prompt to the child")
		}
		child := f.dbGetChild(t, childID)
		require.Equal(t, database.ChatStatusRunning, child.Status, "the refused resume must not start a turn")
	})

	// ResumeReadonlyAcceptedForExploreChild checks the other side of the
	// gate: an explore child honors a read-only follow-up, so the send
	// goes through and the response names the child.
	t.Run("ResumeReadonlyAcceptedForExploreChild", func(t *testing.T) {
		resp := f.runTask(t, f.root, map[string]any{
			"prompt":            "look it up",
			"readonly":          true,
			"run_in_background": true,
		})
		childID := requireSpawnAgentChildChatID(t, resp)
		setChatStatus(chatdTestContext(t), t, f.db, childID, database.ChatStatusRunning, "")

		resp = f.runTask(t, f.root, map[string]any{
			"prompt":            "read-only follow-up",
			"resume":            childID.String(),
			"readonly":          true,
			"run_in_background": true,
		})
		require.False(t, resp.IsError, resp.Content)
		result := requireToolResponseMap(t, resp, false)
		require.Equal(t, childID.String(), result["chat_id"])
	})
}

// TestForkTaskToolReplaySafeWithoutNestedSubagents checks that a Task spawn
// replays with fork-nested-subagents off: the fork-task-tool experiment
// alone keeps the replay-safe spawn and message wrappers active, because a
// chatd stop in the middle of a tool batch reruns the Task call with the
// same tool call ID and must return the child the first run created. The
// same holds for a replayed resume send.
func TestForkTaskToolReplaySafeWithoutNestedSubagents(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})
	ctx, span := trace.NewNoopTracerProvider().Tracer("fork_task_tool_test").Start(chatdTestContext(t), "task-call")
	defer span.End()
	callID := uuid.New()
	run := func(callID uuid.UUID) string {
		t.Helper()
		input, err := json.Marshal(map[string]any{"prompt": "do the work", "run_in_background": true})
		require.NoError(t, err)
		resp, err := f.taskTool(t, f.root).Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{
			ID:    uuid.NewString(),
			Name:  taskToolName,
			Input: string(input),
		})
		require.NoError(t, err)
		return requireSpawnAgentChildChatID(t, resp).String()
	}
	first := run(callID)
	require.Equal(t, first, run(callID), "a replay returns the first child")
	require.Equal(t, 1, f.childCount(t, f.root))

	// A replayed resume send returns the recipient without delivering the
	// message again: the record of the first send carries the child ID.
	// The resume runs twice with the same tool call ID, because spawn and
	// message deduplicate through separate mechanisms: reusing the spawn's
	// call ID proves nothing about the send's own replay wrapper.
	childID, err := uuid.Parse(first)
	require.NoError(t, err)
	f.finishChild(chatdTestContext(t), t, childID, "BASE-REPLY")
	resumeInput, err := json.Marshal(map[string]any{"prompt": "one more", "resume": first, "run_in_background": true})
	require.NoError(t, err)
	runResume := func() {
		t.Helper()
		resp, err := f.taskTool(t, f.root).Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{
			ID:    uuid.NewString(),
			Name:  taskToolName,
			Input: string(resumeInput),
		})
		require.NoError(t, err)
		result := requireToolResponseMap(t, resp, false)
		require.Equal(t, first, result["chat_id"])
	}
	runResume()
	// The identical resume replays: the send goes out once, so the child
	// holds exactly the spawn's user message and one follow-up.
	runResume()
	messages, err := f.db.GetChatMessagesByChatID(chatdTestContext(t), database.GetChatMessagesByChatIDParams{
		ChatID:  childID,
		AfterID: 0,
	})
	require.NoError(t, err)
	userMessages := 0
	for _, message := range messages {
		if message.Role == database.ChatMessageRoleUser {
			userMessages++
		}
	}
	require.Equal(t, 2, userMessages, "the replayed resume sent the follow-up once")
}

// TestForkTaskToolPolicyDropsTask checks that a custom agent tool policy
// that removes any subagent tool also removes Task: Task holds the turn's
// wrapped spawn_agent, wait_agent and message_agent, so a call to it would
// run an operation the policy denies.
func TestForkTaskToolPolicyDropsTask(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})

	t.Run("DisallowedWaitAgentDropsTask", func(t *testing.T) {
		t.Parallel()
		policy := &customAgentToolPolicy{DisallowedTools: []string{"wait_agent"}, MCPMode: "inherit"}
		got, _, _, err := f.server.applyCustomAgentToolPolicy(chatdTestContext(t), f.root, policy, f.turnTools(t, f.root), nil, nil)
		require.NoError(t, err)
		require.Nil(t, findToolByName(got, taskToolName))
		require.Contains(t, toolNames(got), spawnAgentToolName)
	})

	t.Run("PolicyWithoutSubagentDropsKeepsTask", func(t *testing.T) {
		t.Parallel()
		policy := &customAgentToolPolicy{DisallowedTools: []string{"write_file"}, MCPMode: "inherit"}
		got, _, _, err := f.server.applyCustomAgentToolPolicy(chatdTestContext(t), f.root, policy, f.turnTools(t, f.root), nil, nil)
		require.NoError(t, err)
		require.NotNil(t, findToolByName(got, taskToolName))
	})

	// An MCP tool that inherits the name Task is not the alias: a policy
	// that removes a subagent tool must not delete it, and with the
	// experiment off nothing named Task is the alias at all.
	t.Run("MCPTaskToolKeptWhenPolicyDropsSubagentTool", func(t *testing.T) {
		t.Parallel()
		mcpTask := newTestMCPAgentTool("docs__Task", uuid.New())
		tools := append(f.turnTools(t, f.root), mcpTask)
		policy := &customAgentToolPolicy{DisallowedTools: []string{"wait_agent"}, MCPMode: "inherit"}
		got, _, _, err := f.server.applyCustomAgentToolPolicy(chatdTestContext(t), f.root, policy, tools, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, findToolByName(got, "docs__Task"))
		require.Nil(t, findToolByName(got, taskToolName), "the fork alias goes when a subagent tool is gone")
	})

	t.Run("NamedTaskToolKeptWithoutExperiment", func(t *testing.T) {
		t.Parallel()
		plain := &Server{experiments: upstreamExperimentsKnown(), db: f.db}
		tools := []fantasy.AgentTool{
			newTestAgentTool(spawnAgentToolName),
			newTestAgentTool(taskToolName),
		}
		policy := &customAgentToolPolicy{DisallowedTools: []string{spawnAgentToolName}, MCPMode: "inherit"}
		got, _, _, err := plain.applyCustomAgentToolPolicy(chatdTestContext(t), f.root, policy, tools, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, findToolByName(got, taskToolName), "without fork-task-tool no tool named Task is the alias")
	})
}

// TestForkTaskToolSurvivingTaskToolBilled checks that the Task exemption in
// unbilledSubagentToolNames matches the tool that survives the dynamic-tool
// collision: with the fork-task-tool experiment on and the chat's dynamic
// tools claiming the name, upstream's built-in precedence keeps the
// server-owned fork alias and drops the dynamic definition, so Task stays
// unbilled. Dynamic tool calls are split out of the billed local-call set
// before billing, so the static exemption never bills a dynamic call.
func TestForkTaskToolSurvivingTaskToolBilled(t *testing.T) {
	t.Parallel()

	f := newTaskFixture(t, codersdk.Experiments{codersdk.ExperimentForkTaskTool})

	chatWithDynamicTask := f.root
	chatWithDynamicTask.DynamicTools = pqtype.NullRawMessage{
		RawMessage: testDynamicToolJSON(t, taskToolName),
		Valid:      true,
	}

	// The dynamic tool joins after the fork hook, but upstream's collision
	// order deletes the name from dynamicToolNames and keeps the built-in
	// alias, so the surviving Task tool is forkTaskTool.
	tools := f.turnTools(t, f.root)
	tools, dynamicToolNames, err := appendDynamicTools(chatdTestContext(t), testutil.Logger(t), tools,
		chatWithDynamicTask.DynamicTools, database.NullChatPlanMode{}, f.root.Mode)
	require.NoError(t, err)
	require.Empty(t, dynamicToolNames, "the collision drops the dynamic definition")
	tools = f.server.dropTaskToolOwnedByLaterSource(chatdTestContext(t), testutil.Logger(t), tools, dynamicToolNames)
	require.True(t, isForkTaskTool(findToolByName(tools, taskToolName)), "the surviving Task tool is the server-owned alias")
	require.True(t, unbilledSubagentToolNames[taskToolName],
		"the surviving fork alias stays unbilled")

	// The same chat without the dynamic definition keeps the server-owned
	// alias, which stays unbilled.
	require.True(t, isForkTaskTool(findToolByName(f.turnTools(t, f.root), taskToolName)), "without dynamic tools the alias survives")
	require.True(t, unbilledSubagentToolNames[taskToolName],
		"the surviving fork alias stays unbilled")
}

// isForkTaskTool reports whether tool is the server-owned Task alias.
func isForkTaskTool(tool fantasy.AgentTool) bool {
	if tool == nil {
		return false
	}
	_, ok := tool.(forkTaskTool)
	return ok
}

// testDynamicToolJSON builds the dynamic tools column with one tool of the
// given name, as a caller-supplied tool definition reaches a chat.
func testDynamicToolJSON(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := json.Marshal([]codersdk.DynamicTool{{
		Name:        name,
		Description: "A test dynamic tool.",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}})
	require.NoError(t, err)
	return raw
}
