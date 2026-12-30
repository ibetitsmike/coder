package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/quartz"
)

// TestForkCLIProductionAdmit builds the steps of three chats on the turn
// source coderd installs. A readonly root agent with a ready workspace, a
// chat without a workspace and a chat whose workspace stopped each get bash
// and attach_file. The shell policy admits every input, and the snapshot
// refuses a plain shell command and runs one literal `coder tool` call on
// the server.
//
//nolint:paralleltest,tparallel // The subtests change one workspace, so they run in sequence.
func TestForkCLIProductionAdmit(t *testing.T) {
	t.Parallel()

	f := newAgentDefinitionsFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		func(database.ChatModelConfig) map[string]string { return nil },
		withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
	f.server.forkInitCLITools(true)
	ctx := chatdTestContext(t)
	_, err := f.fdb.InsertUserAgentDefinition(ctx, forkdb.InsertUserAgentDefinitionParams{
		OrganizationID: f.root.OrganizationID,
		UserID:         f.root.OwnerID,
		Name:           "readonly",
		Content:        agentDefinitionMarkdown("name: readonly\nreadonly: true", "ROOT-readonly"),
	})
	require.NoError(t, err)
	rootChat := func(t *testing.T, agentType string, attached bool) database.Chat {
		t.Helper()
		opts := CreateOptions{
			OrganizationID:     f.root.OrganizationID,
			OwnerID:            f.root.OwnerID,
			Title:              "production",
			ModelConfigID:      f.root.LastModelConfigID,
			InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		}
		if attached {
			opts.WorkspaceID, opts.BuildID, opts.AgentID = f.root.WorkspaceID, f.root.BuildID, f.root.AgentID
		}
		if agentType != "" {
			agent, err := f.server.ResolveRootAgent(ctx, RootAgentOptions{
				OwnerID:        f.root.OwnerID,
				OrganizationID: f.root.OrganizationID,
				AgentType:      agentType,
				ModelConfigID:  f.root.LastModelConfigID,
			})
			require.NoError(t, err)
			opts.RootAgent = &agent
		}
		chat, err := f.server.CreateChat(ctx, opts)
		require.NoError(t, err)
		chat, err = f.db.GetChatByID(ctx, chat.ID)
		require.NoError(t, err)
		return chat
	}
	build, err := f.db.GetWorkspaceBuildByID(ctx, f.root.BuildID.UUID)
	require.NoError(t, err)
	agent, err := f.db.GetWorkspaceAgentByID(ctx, f.root.AgentID.UUID)
	require.NoError(t, err)

	step := func(t *testing.T, chat database.Chat) turnEnvironment {
		t.Helper()
		messages, err := f.db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
		require.NoError(t, err)
		env, err := f.server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, Messages: messages})
		require.NoError(t, err)
		t.Cleanup(env.Close)
		return env
	}
	check := func(t *testing.T, chat database.Chat, shell forkCLIShellState) {
		t.Helper()
		env := step(t, chat)
		require.NotNil(t, env.forkCLI)
		require.Equal(t, shell, env.forkCLI.shell)
		names := make([]string, 0, len(env.Tools))
		for _, tool := range env.Tools {
			names = append(names, tool.Info().Name)
		}
		require.Contains(t, names, forkCLIBashToolName)
		require.Subset(t, []string{forkCLIBashToolName, "attach_file"}, names)
		require.Empty(t, env.ProviderTools)

		plain := forkCLIShellInput{Command: "ls -la", Description: "test"}
		require.NoError(t, env.forkCLI.admit(plain))
		refused := env.forkCLI.snap.admitShell(env.forkCLI.shell, plain)
		require.Equal(t, forkCLIForegroundRejected, refused.Kind)
		require.NotNil(t, refused.Refusal)

		literal := forkCLIShellInput{Command: "coder tool read_file --path a.txt", Description: "test"}
		require.NoError(t, env.forkCLI.admit(literal))
		decision := env.forkCLI.snap.admitShell(env.forkCLI.shell, literal)
		require.Nil(t, decision.Refusal)
		require.Equal(t, forkCLIForegroundLiteral, decision.Kind)
		require.Equal(t, forkCLIControlServer, decision.Route)
		require.Equal(t, "builtin:read_file", decision.Entry.ID)

		// Every step of the server shares one set of schema warnings.
		other := step(t, chat)
		require.NotNil(t, env.forkCLI.control.Dispatcher.schemaWarned)
		require.Same(t, env.forkCLI.control.Dispatcher.schemaWarned, env.forkCLI.script.Dispatcher.schemaWarned)
		require.Same(t, env.forkCLI.control.Dispatcher.schemaWarned, other.forkCLI.control.Dispatcher.schemaWarned)
	}

	t.Run("ReadonlyRootReady", func(t *testing.T) {
		forkCLIMakeReady(t, f.db, build, agent, forkCLIAgentConnected)
		check(t, rootChat(t, "readonly", true), forkCLIShellReady)
	})
	t.Run("DetachedRoot", func(t *testing.T) {
		check(t, rootChat(t, "", false), forkCLIShellDetached)
	})
	t.Run("StoppedRoot", func(t *testing.T) {
		now := sql.NullTime{Time: dbtime.Now(), Valid: true}
		workspace, err := f.db.GetWorkspaceByID(ctx, build.WorkspaceID)
		require.NoError(t, err)
		job := dbgen.ProvisionerJob(t, f.db, nil, database.ProvisionerJob{
			OrganizationID: workspace.OrganizationID,
			InitiatorID:    f.root.OwnerID,
			StartedAt:      now,
			CompletedAt:    now,
		})
		dbgen.WorkspaceBuild(t, f.db, database.WorkspaceBuild{
			WorkspaceID:       build.WorkspaceID,
			TemplateVersionID: build.TemplateVersionID,
			JobID:             job.ID,
			BuildNumber:       build.BuildNumber + 1,
			Transition:        database.WorkspaceTransitionStop,
		})
		check(t, rootChat(t, "", true), forkCLIShellStopped)
	})
}

// TestForkCLIProductionTurnComputerUse checks that a computer-use chat keeps
// its flat tools.
func TestForkCLIProductionTurnComputerUse(t *testing.T) {
	t.Parallel()

	server := &Server{clock: quartz.NewMock(t), logger: slogtest.Make(t, nil)}
	tools := []fantasy.AgentTool{forkCLITool("execute"), forkCLITool("read_file")}
	env := &turnEnvironment{
		Chat:  database.Chat{Mode: database.NullChatMode{ChatMode: database.ChatModeComputerUse, Valid: true}},
		Tools: tools,
	}
	turn, err := server.forkCLIProductionTurn()(context.Background(), env)
	require.NoError(t, err)
	require.Nil(t, turn)
	require.Equal(t, tools, env.Tools)
}

// TestForkCLILegacyFlatStep checks which last steps run on the flat tools:
// only a step written before the server started that has an unanswered call
// to a name the projection does not offer.
func TestForkCLILegacyFlatStep(t *testing.T) {
	t.Parallel()

	started := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	before, after := started.Add(-time.Minute), started.Add(time.Minute)
	proj := forkCLIProjection{Tools: []fantasy.AgentTool{forkCLITool(forkCLIBashToolName), forkCLITool("attach_file")}}
	var id atomic.Int64
	message := func(t *testing.T, role database.ChatMessageRole, at time.Time, parts ...codersdk.ChatMessagePart) database.ChatMessage {
		t.Helper()
		content, err := chatprompt.MarshalParts(parts)
		require.NoError(t, err)
		return database.ChatMessage{ID: id.Add(1), Role: role, Content: content, ContentVersion: chatprompt.CurrentContentVersion, CreatedAt: at}
	}
	call := func(callID, name string) codersdk.ChatMessagePart {
		return codersdk.ChatMessageToolCall(callID, name, json.RawMessage(`{}`))
	}
	answer := func(t *testing.T, callID, name string) database.ChatMessage {
		return message(t, database.ChatMessageRoleTool, after, codersdk.ChatMessageToolResult(callID, name, json.RawMessage(`{}`), false, false))
	}
	user := func(t *testing.T) database.ChatMessage {
		return message(t, database.ChatMessageRoleUser, before, codersdk.ChatMessageText("hello"))
	}
	assistant := func(t *testing.T, at time.Time, parts ...codersdk.ChatMessagePart) database.ChatMessage {
		return message(t, database.ChatMessageRoleAssistant, at, parts...)
	}

	cases := []struct {
		name     string
		messages func(*testing.T) []database.ChatMessage
		legacy   bool
	}{
		{name: "UnansweredExecuteBeforeStart", legacy: true, messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{user(t), assistant(t, before, call("c1", "execute"))}
		}},
		{name: "UnansweredExecuteAfterStart", messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{user(t), assistant(t, after, call("c1", "execute"))}
		}},
		{name: "UnansweredExecuteAtStart", messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{user(t), assistant(t, started, call("c1", "execute"))}
		}},
		{name: "UnansweredAttachFileOnly", messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{user(t), assistant(t, before, call("c1", "attach_file"))}
		}},
		{name: "UnansweredBash", messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{user(t), assistant(t, before, call("c1", forkCLIBashToolName))}
		}},
		{name: "AnsweredExecute", messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{user(t), assistant(t, before, call("c1", "execute")), answer(t, "c1", "execute")}
		}},
		{name: "AttachFileAndUnansweredExecute", legacy: true, messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{user(t), assistant(t, before, call("c1", "attach_file"), call("c2", "execute"))}
		}},
		{name: "AnsweredExecuteAndPendingAttachFile", messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{
				user(t), assistant(t, before, call("c1", "execute"), call("c2", "attach_file")), answer(t, "c1", "execute"),
			}
		}},
		{name: "NoAssistantMessage", messages: func(t *testing.T) []database.ChatMessage {
			return []database.ChatMessage{user(t)}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			legacy, err := forkCLILegacyFlatStep(tc.messages(t), proj, started)
			require.NoError(t, err)
			require.Equal(t, tc.legacy, legacy)
		})
	}
}

// TestForkCLIProductionTurnLegacyStep checks that the turn source leaves a
// legacy flat step on its flat tools and gives a step written after the
// server started the CLI runtime.
func TestForkCLIProductionTurnLegacyStep(t *testing.T) {
	t.Parallel()

	clock := quartz.NewMock(t)
	server := &Server{clock: clock, logger: slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})}
	source := server.forkCLIProductionTurn()
	started := clock.Now()
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{
		codersdk.ChatMessageToolCall("c1", "execute", json.RawMessage(`{"command":"ls"}`)),
	})
	require.NoError(t, err)
	tools := []fantasy.AgentTool{forkCLITool("execute"), forkCLITool("read_file"), forkCLITool("attach_file")}
	for _, tc := range []struct {
		name   string
		at     time.Time
		legacy bool
	}{
		{name: "BeforeStart", at: started.Add(-time.Second), legacy: true},
		{name: "AfterStart", at: started.Add(time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := &turnEnvironment{
				Tools: tools,
				Messages: []database.ChatMessage{{
					ID: 1, Role: database.ChatMessageRoleAssistant, Content: content,
					ContentVersion: chatprompt.CurrentContentVersion, CreatedAt: tc.at,
				}},
			}
			turn, err := source(context.Background(), env)
			require.NoError(t, err)
			if tc.legacy {
				require.Nil(t, turn)
				require.Equal(t, tools, env.Tools)
				return
			}
			require.NotNil(t, turn)
			require.NotNil(t, turn.admit)
			require.NotNil(t, turn.control)
			require.NotNil(t, turn.script)
			names := make([]string, 0, len(env.Tools))
			for _, tool := range env.Tools {
				names = append(names, tool.Info().Name)
			}
			require.ElementsMatch(t, []string{forkCLIBashToolName, "attach_file"}, names)
		})
	}
}

// TestForkCLIReserveBash checks that a dynamic tool may not take the name
// bash once the server has a CLI runtime.
func TestForkCLIReserveBash(t *testing.T) {
	t.Parallel()

	names := []string{"execute"}
	server := &Server{clock: quartz.NewMock(t)}
	require.Equal(t, names, server.forkCLIReserveBash(names))
	server.forkInitCLITools(true)
	require.Equal(t, []string{"execute", forkCLIBashToolName}, server.forkCLIReserveBash(names))
}

// TestForkCLICompactionTools checks that the compaction call offers the
// projected tools of the step.
func TestForkCLICompactionTools(t *testing.T) {
	t.Parallel()

	env := turnEnvironment{Tools: []fantasy.AgentTool{forkCLITool(forkCLIBashToolName), forkCLITool("attach_file")}}
	require.Nil(t, forkCLICompactionTools(env).Compaction)

	flat := chatloop.BuildToolDefinitions([]fantasy.AgentTool{forkCLITool("execute")}, nil, nil)
	env.Compaction = &generationCompaction{Options: chatloop.GenerateCompactionOptions{ToolDefinitions: flat}}
	got := forkCLICompactionTools(env)
	names := make([]string, 0, len(got.Compaction.Options.ToolDefinitions))
	for _, tool := range got.Compaction.Options.ToolDefinitions {
		names = append(names, tool.GetName())
	}
	require.Equal(t, []string{forkCLIBashToolName, "attach_file"}, names)
	// The step's own compaction keeps its definitions.
	require.Equal(t, flat, env.Compaction.Options.ToolDefinitions)
}

// TestForkCLIProductionSkipsSchemaAdapt checks that a server with a CLI
// runtime leaves MCP schemas to the catalog, except in a computer-use chat,
// whose tools stay flat.
func TestForkCLIProductionSkipsSchemaAdapt(t *testing.T) {
	t.Parallel()

	incomplete := func(t *testing.T) []fantasy.AgentTool {
		return []fantasy.AgentTool{forkWorkspaceSchemaTool(t, map[string]any{
			"type":                                  "object",
			workspacesdk.ForkMCPSchemaIncompleteKey: true,
		})}
	}
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	server := &Server{clock: quartz.NewMock(t), experiments: codersdk.Experiments{codersdk.ExperimentForkMCPSchemaCompat}}
	computerUse := database.Chat{Mode: database.NullChatMode{ChatMode: database.ChatModeComputerUse, Valid: true}}

	flat := incomplete(t)
	require.NotEmpty(t, server.forkAdaptMCPSchemas(context.Background(), logger, database.Chat{}, resolvedModelCall{}, &flat))
	require.Empty(t, flat)

	server.forkInitCLITools(true)
	kept := incomplete(t)
	require.Empty(t, server.forkAdaptMCPSchemas(context.Background(), logger, database.Chat{}, resolvedModelCall{}, &kept))
	require.Len(t, kept, 1)

	computer := incomplete(t)
	require.NotEmpty(t, server.forkAdaptMCPSchemas(context.Background(), logger, computerUse, resolvedModelCall{}, &computer))
	require.Empty(t, computer)
}
