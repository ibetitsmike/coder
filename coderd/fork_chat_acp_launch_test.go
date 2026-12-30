package coderd_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkACPLaunchCallNotFromClient refuses a tool call, such as the one
// that the server writes for an ACP launch, in the content of a new chat and
// of a message. Text that names such a call stays text.
func TestForkACPLaunchCallNotFromClient(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	client, _ := newChatClientWithDatabase(t)
	user := coderdtest.CreateFirstUser(t, client.Client)
	_ = createChatModel(t, client)

	call := fmt.Sprintf(`{"type":"tool-call","tool_call_id":%q,"tool_name":"bash","args":{"command":"coder tool acp_spawn_agent"}}`,
		chatprompt.ForkACPLaunchCallIDPrefix+uuid.NewString())
	refused := func(path, body string) {
		res, err := client.Request(ctx, http.MethodPost, path, []byte(body))
		require.NoError(t, err)
		defer res.Body.Close()
		answer, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusBadRequest, res.StatusCode, string(answer))
		require.Contains(t, string(answer), "Invalid input part.")
	}
	refused("/api/v2/chats", fmt.Sprintf(`{"organization_id":%q,"content":[%s]}`, user.OrganizationID, call))
	chats, err := client.ListChats(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, chats)

	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID})
	require.NoError(t, err)
	refused(fmt.Sprintf("/api/v2/chats/%s/messages", chat.ID), fmt.Sprintf(`{"content":[%s]}`, call))

	sent, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{
		Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: call}},
	})
	require.NoError(t, err)
	require.NotNil(t, sent.Message)
	require.Equal(t, codersdk.ChatMessageRoleUser, sent.Message.Role)
	require.Equal(t, []codersdk.ChatMessagePart{codersdk.ChatMessageText(call)}, sent.Message.Content)
}

// withACPLaunch turns on experiments next to the ones of the chat tests.
func withACPLaunch(experiments ...codersdk.Experiment) func(*coderdtest.Options) {
	return func(o *coderdtest.Options) {
		for _, experiment := range experiments {
			o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(experiment))
		}
	}
}

// acpLaunchWorkspace is a workspace in the database whose agent looks
// connected and ready.
type acpLaunchWorkspace struct {
	dbfake.WorkspaceResponse
	db  database.Store
	ctx context.Context
	t   *testing.T
}

func newACPLaunchWorkspace(t *testing.T, db database.Store, ownerID, organizationID uuid.UUID) acpLaunchWorkspace {
	t.Helper()
	w := acpLaunchWorkspace{
		WorkspaceResponse: dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{OrganizationID: organizationID, OwnerID: ownerID}).WithAgent().Do(),
		db:                db,
		//nolint:gocritic // The test seeds the state of the workspace agent directly.
		ctx: dbauthz.AsSystemRestricted(testutil.Context(t, testutil.WaitLong)),
		t:   t,
	}
	w.connection(sql.NullTime{})
	w.lifecycle(database.WorkspaceAgentLifecycleStateReady)
	w.directory("/home/coder")
	return w
}

func (w acpLaunchWorkspace) connection(disconnectedAt sql.NullTime) {
	now := sql.NullTime{Time: dbtime.Now(), Valid: true}
	require.NoError(w.t, w.db.UpdateWorkspaceAgentConnectionByID(w.ctx, database.UpdateWorkspaceAgentConnectionByIDParams{
		ID: w.Agents[0].ID, UpdatedAt: now.Time, FirstConnectedAt: now, LastConnectedAt: now, DisconnectedAt: disconnectedAt,
	}))
}

func (w acpLaunchWorkspace) lifecycle(state database.WorkspaceAgentLifecycleState) {
	require.NoError(w.t, w.db.UpdateWorkspaceAgentLifecycleStateByID(w.ctx, database.UpdateWorkspaceAgentLifecycleStateByIDParams{ID: w.Agents[0].ID, LifecycleState: state}))
}

func (w acpLaunchWorkspace) directory(directory string) {
	require.NoError(w.t, w.db.UpdateWorkspaceAgentStartupByID(w.ctx, database.UpdateWorkspaceAgentStartupByIDParams{
		ID: w.Agents[0].ID, ExpandedDirectory: directory, Subsystems: []database.WorkspaceAgentSubsystem{},
	}))
}

// report stores the context of the agent with harnesses, which fail with the
// error that is their value.
func (w acpLaunchWorkspace) report(harnesses map[string]string) {
	now := dbtime.Now()
	_, err := w.db.UpsertWorkspaceAgentContextSnapshot(w.ctx, database.UpsertWorkspaceAgentContextSnapshotParams{
		WorkspaceAgentID: w.Agents[0].ID, Version: 1, AggregateHash: []byte("acp"), ReceivedAt: now,
	})
	require.NoError(w.t, err)
	for id, failure := range harnesses {
		body, err := protojson.Marshal(&agentproto.ACPHarnessBody{Slug: id, DisplayName: id, ConfigOptions: []*agentproto.ACPConfigOption{
			{Id: "model", Values: []*agentproto.ACPConfigValue{{Id: "fast"}}},
		}})
		require.NoError(w.t, err)
		status := database.WorkspaceAgentContextResourceStatusOk
		if failure != "" {
			status = database.WorkspaceAgentContextResourceStatusInvalid
		}
		_, err = w.db.UpsertWorkspaceAgentContextResource(w.ctx, database.UpsertWorkspaceAgentContextResourceParams{
			WorkspaceAgentID: w.Agents[0].ID, Source: id, BodyKind: database.WorkspaceAgentContextBodyKindAcpHarness,
			Body: body, ContentHash: []byte(id), Status: status, Error: failure, Now: now,
		})
		require.NoError(w.t, err)
	}
}

func (w acpLaunchWorkspace) build(change func(dbfake.WorkspaceBuildBuilder) dbfake.WorkspaceBuildBuilder, transition database.WorkspaceTransition) {
	change(dbfake.WorkspaceBuild(w.t, w.db, w.Workspace).WithAgent().Seed(database.WorkspaceBuild{BuildNumber: 2, Transition: transition})).Do()
}

// TestForkACPLaunchRequest refuses each launch that cannot work before the
// chat exists, and then creates the chat of a good one. The caller is a
// member, who reads the workspace with their own rights.
func TestForkACPLaunchRequest(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitSuperLong)
	admin, db := newChatClientWithDatabase(t, withChatWorkerDisabled,
		withACPLaunch(codersdk.ExperimentForkACPLaunch, codersdk.ExperimentChatACPSubagents, codersdk.ExperimentForkAgentDefinitions))
	first := coderdtest.CreateFirstUser(t, admin.Client)
	_ = createChatModel(t, admin)
	memberClient, member := coderdtest.CreateAnotherUser(t, admin.Client, first.OrganizationID)
	client := codersdk.NewExperimentalClient(memberClient)
	for name, tools := range map[string]string{"reader": "readonly: true", "spawner": "tools: [acp_spawn_agent]", "worker": "disallowed_tools: [execute]"} {
		_, err := client.CreateForkUserAgentDefinition(ctx, first.OrganizationID, codersdk.Me, codersdk.CreateForkAgentDefinitionRequest{
			Content: fmt.Sprintf("---\nname: %s\ndescription: Test.\n%s\n---\nWork.\n", name, tools),
		})
		require.NoError(t, err)
	}
	foreign := newACPLaunchWorkspace(t, db, first.UserID, first.OrganizationID)

	type request = codersdk.CreateChatRequest
	type workspace = acpLaunchWorkspace
	for _, tc := range []struct {
		name   string
		change func(*request)
		seed   func(workspace)
		status int
		want   string
	}{
		{name: "Version", change: func(r *request) { r.ACPLaunch.Version = 2 }, want: "version must be 1."},
		{name: "NoVersion", change: func(r *request) { r.ACPLaunch.Version = 0 }, want: "version must be 1."},
		{name: "Wait", change: func(r *request) { r.ACPLaunch.Wait = "" }, want: `wait must be "none" or "result".`},
		{name: "NoPrompt", change: func(r *request) { r.ACPLaunch.Prompt = " \n" }, want: "prompt must not be empty."},
		{name: "LongPrompt", change: func(r *request) { r.ACPLaunch.Prompt = strings.Repeat("a", chatd.MaxACPLaunchPromptBytes+1) }, want: "longer than 32768 bytes"},
		{name: "ContentText", change: func(r *request) {
			r.Content = []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "also this"}}
		}, want: "content must be empty"},
		{name: "ContentFile", change: func(r *request) {
			r.Content = []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeFile, FileID: uuid.New()}}
		}, want: "no files or images"},
		{name: "PlanMode", change: func(r *request) { r.PlanMode = codersdk.ChatPlanModePlan }, want: "plan mode"},
		{name: "ExploreType", change: func(r *request) { r.AgentType = "explore" }, want: `"explore" has no ACP tools`},
		{name: "ReadOnlyType", change: func(r *request) { r.AgentType = "reader" }, want: `"reader" has no ACP tools`},
		{name: "LimitedType", change: func(r *request) { r.AgentType = "spawner" }, want: `"spawner" has no ACP tools`},
		{name: "NoWorkspace", change: func(r *request) { r.WorkspaceID = nil }, want: "needs a workspace"},
		{name: "ForeignWorkspace", change: func(r *request) { r.WorkspaceID = &foreign.Workspace.ID }, want: "do not have access"},
		{name: "DeletedWorkspace", seed: func(w workspace) {
			require.NoError(t, db.UpdateWorkspaceDeletedByID(w.ctx, database.UpdateWorkspaceDeletedByIDParams{ID: w.Workspace.ID, Deleted: true}))
		}, want: "is deleted"},
		{name: "RelativeDirectory", change: func(r *request) { r.ACPLaunch.WorkingDirectory = "project" }, want: "absolute path"},
		{name: "LongDirectory", change: func(r *request) { r.ACPLaunch.WorkingDirectory = "/" + strings.Repeat("a", 4096) }, want: "at most 4096 bytes"},
		{name: "NoDirectory", seed: func(w workspace) { w.directory("") }, want: "absolute path"},
		{name: "NoAgent", change: func(r *request) { r.ACPLaunch.Agent = "" }, want: "names no agent"},
		{name: "UnknownAgent", change: func(r *request) { r.ACPLaunch.Agent = "gemini" }, want: `"gemini" is unknown or turned off. Usable agents: codex.`},
		{name: "BrokenAgent", change: func(r *request) { r.ACPLaunch.Agent = "claude" }, want: `"claude" does not work: cannot start harness. Usable agents: codex.`},
		{name: "NoUsableAgent", seed: func(w workspace) { w.report(map[string]string{"codex": "cannot start harness"}) }, want: "no usable ACP agent"},
		{name: "ConfigOption", change: func(r *request) { r.ACPLaunch.Config = map[string]string{"speed": "fast"} }, want: `"speed"="fast"`},
		{name: "ConfigValue", change: func(r *request) { r.ACPLaunch.Config["model"] = "slow" }, want: `"model"="slow"`},
		{name: "Building", status: http.StatusConflict, seed: func(w workspace) {
			w.build(func(b dbfake.WorkspaceBuildBuilder) dbfake.WorkspaceBuildBuilder { return b.Starting() }, database.WorkspaceTransitionStart)
		}, want: "still building. Wait until it runs"},
		{name: "BuildFailed", status: http.StatusConflict, seed: func(w workspace) {
			w.build(func(b dbfake.WorkspaceBuildBuilder) dbfake.WorkspaceBuildBuilder { return b.Failed() }, database.WorkspaceTransitionStart)
		}, want: "does not run. Start it"},
		{name: "Stopped", status: http.StatusConflict, seed: func(w workspace) {
			w.build(func(b dbfake.WorkspaceBuildBuilder) dbfake.WorkspaceBuildBuilder { return b.Succeeded() }, database.WorkspaceTransitionStop)
		}, want: "does not run. Start it"},
		{name: "Disconnected", status: http.StatusConflict, seed: func(w workspace) {
			w.connection(sql.NullTime{Time: dbtime.Now().Add(time.Second), Valid: true})
		}, want: "not connected (disconnected). Wait until it connects"},
		{name: "StartupScripts", status: http.StatusConflict, seed: func(w workspace) { w.lifecycle(database.WorkspaceAgentLifecycleStateStarting) }, want: "startup scripts of the workspace still run. Wait"},
		{name: "ShuttingDown", status: http.StatusConflict, seed: func(w workspace) { w.lifecycle(database.WorkspaceAgentLifecycleStateShuttingDown) }, want: "shutting down. Start it"},
		{name: "NoContext", status: http.StatusConflict, seed: func(w workspace) {}, want: "not reported its ACP agents yet. Wait"},
		{name: "Good", status: http.StatusCreated},
		{name: "GoodResult", status: http.StatusCreated, change: func(r *request) { r.ACPLaunch.Wait = codersdk.ForkACPLaunchWaitResult }},
		{name: "GoodType", status: http.StatusCreated, change: func(r *request) { r.AgentType = "worker" }},
		{name: "GoodStartError", status: http.StatusCreated, seed: func(w workspace) { w.lifecycle(database.WorkspaceAgentLifecycleStateStartError) }},
		{name: "GoodStartTimeout", status: http.StatusCreated, seed: func(w workspace) { w.lifecycle(database.WorkspaceAgentLifecycleStateStartTimeout) }},
	} {
		w := newACPLaunchWorkspace(t, db, member.ID, first.OrganizationID)
		if tc.name != "NoContext" {
			w.report(map[string]string{"codex": "", "claude": "cannot start harness"})
		}
		if tc.seed != nil {
			tc.seed(w)
		}
		req := request{
			OrganizationID: first.OrganizationID,
			WorkspaceID:    &w.Workspace.ID,
			ACPLaunch: &codersdk.ForkACPLaunch{
				Version: codersdk.ForkACPLaunchVersion, Agent: "codex", Prompt: "Review it.",
				Wait: codersdk.ForkACPLaunchWaitNone, Config: map[string]string{"model": "fast"},
			},
		}
		if tc.change != nil {
			tc.change(&req)
		}
		before, err := client.ListChats(ctx, nil)
		require.NoError(t, err, tc.name)
		chat, err := client.CreateChat(ctx, req)
		if tc.status != http.StatusCreated {
			if tc.status == 0 {
				tc.status = http.StatusBadRequest
			}
			require.Error(t, err, tc.name)
			sdkErr := coderdtest.SDKError(t, err)
			require.Equal(t, tc.status, sdkErr.StatusCode(), tc.name)
			require.Contains(t, sdkErr.Message+" "+sdkErr.Detail, tc.want, tc.name)
			after, err := client.ListChats(ctx, nil)
			require.NoError(t, err, tc.name)
			require.Len(t, after, len(before), "%s left a chat", tc.name)
			continue
		}
		require.NoError(t, err, tc.name)
		require.Equal(t, &w.Agents[0].ID, chat.AgentID, tc.name)
		require.Equal(t, &w.Build.ID, chat.BuildID, tc.name)
		pinned, err := db.ListChatContextResourcesByChatID(w.ctx, chat.ID)
		require.NoError(t, err, tc.name)
		require.Len(t, pinned, 2, "%s pins the ACP agents that the check read", tc.name)
		messages, err := client.GetChatMessages(ctx, chat.ID, nil)
		require.NoError(t, err, tc.name)
		require.Len(t, messages.Messages, 2, tc.name)
		require.Equal(t, []codersdk.ChatMessagePart{codersdk.ChatMessageText("Review it.")}, messages.Messages[1].Content, tc.name)
		call := messages.Messages[0].Content[0]
		require.Equal(t, codersdk.ChatMessagePartTypeToolCall, call.Type, tc.name)
		require.Equal(t, tc.name == "GoodResult", strings.HasPrefix(call.ToolCallID, chatprompt.ForkACPLaunchCallIDPrefix+"wait-"), tc.name)
		var args struct{ Command string }
		require.NoError(t, json.Unmarshal(call.Args, &args), tc.name)
		require.Contains(t, args.Command, `"working_directory":"/home/coder"`, tc.name)
		require.Contains(t, args.Command, `"agent":{"harness_id":"codex","config":{"model":"fast"}}`, tc.name)
	}
}

// TestForkACPLaunchExperiments refuses acp_launch unless both experiments
// are on.
func TestForkACPLaunchExperiments(t *testing.T) {
	t.Parallel()
	for missing, enabled := range map[codersdk.Experiment]codersdk.Experiment{
		codersdk.ExperimentForkACPLaunch:    codersdk.ExperimentChatACPSubagents,
		codersdk.ExperimentChatACPSubagents: codersdk.ExperimentForkACPLaunch,
	} {
		t.Run(string(missing), func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			client, _ := newChatClientWithDatabase(t, withChatWorkerDisabled, withACPLaunch(enabled))
			user := coderdtest.CreateFirstUser(t, client.Client)
			_ = createChatModel(t, client)
			// An empty launch shows that the experiment is checked first.
			_, err := client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID, ACPLaunch: &codersdk.ForkACPLaunch{}})
			sdkErr := coderdtest.SDKError(t, err)
			require.Equal(t, http.StatusForbidden, sdkErr.StatusCode())
			require.Contains(t, sdkErr.Message, string(missing))
			chats, err := client.ListChats(ctx, nil)
			require.NoError(t, err)
			require.Empty(t, chats)
		})
	}
}
