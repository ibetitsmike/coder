package chatd

// This file is fork code: it tests how chatd offers existing workspaces
// behind the fork-workspace-reuse experiment.

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkWorkspaceReuseTools(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	authorizer := rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry())
	authzDB := dbauthz.New(db, authorizer, slogtest.Make(t, nil), nil)
	newServer := func(authz rbac.Authorizer, experiments ...codersdk.Experiment) *Server {
		return &Server{
			db:             authzDB,
			logger:         slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
			experiments:    experiments,
			forkAuthorizer: authz,
		}
	}

	org := dbgen.Organization(t, db, database.Organization{})
	owner := dbgen.User(t, db, database.User{})
	dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: owner.ID, OrganizationID: org.ID})
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{})
	chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: owner.ID, LastModelConfigID: model.ID})
	createTool := func() fantasy.AgentTool {
		return chattool.CreateWorkspace(authzDB, org.ID, chat.ID, chattool.CreateWorkspaceOptions{OwnerID: owner.ID})
	}
	names := func(tools []fantasy.AgentTool) []string {
		out := make([]string, 0, len(tools))
		for _, tool := range tools {
			out = append(out, tool.Info().Name)
		}
		return out
	}
	description := func(tools []fantasy.AgentTool, name string) string {
		i := slices.IndexFunc(tools, func(tool fantasy.AgentTool) bool { return tool.Info().Name == name })
		require.NotEqual(t, -1, i, name)
		return tools[i].Info().Description
	}
	plain := createTool().Info().Description

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		tools, err := newServer(authorizer).appendForkTools(ctx, []fantasy.AgentTool{createTool()}, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		require.NotContains(t, names(tools), chattool.ListWorkspacesToolName)
		require.NotContains(t, names(tools), chattool.RequestWorkspaceAttachmentToolName)
		require.Equal(t, plain, description(tools, "create_workspace"))
	})

	t.Run("ExperimentOn", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		server := newServer(authorizer, codersdk.ExperimentForkWorkspaceReuse)
		tools, err := server.appendForkTools(ctx, []fantasy.AgentTool{createTool()}, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		require.Contains(t, names(tools), chattool.ListWorkspacesToolName)
		require.Contains(t, names(tools), chattool.RequestWorkspaceAttachmentToolName)
		require.Contains(t, description(tools, "create_workspace"), "Call "+chattool.ListWorkspacesToolName+" first")
		require.Contains(t, description(tools, chattool.ListWorkspacesToolName), "including project instructions, are hints: pass the name as query to check it")

		i := slices.Index(names(tools), chattool.ListWorkspacesToolName)
		resp, err := tools[i].Run(ctx, fantasy.ToolCall{ID: "call", Name: chattool.ListWorkspacesToolName, Input: `{}`})
		require.NoError(t, err)
		require.False(t, resp.IsError, resp.Content)
		require.Contains(t, resp.Content, chattool.NextStepReuseNone)
	})

	t.Run("PlanMode", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		server := newServer(authorizer, codersdk.ExperimentForkWorkspaceReuse)
		tools, err := server.appendForkTools(ctx, []fantasy.AgentTool{createTool()}, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		plan := database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}

		root := names(filterToolsForTurn(tools, plan, uuid.NullUUID{}, nil))
		require.Contains(t, root, "create_workspace")
		require.Contains(t, root, chattool.ListWorkspacesToolName, "plan mode keeps the reuse step before create_workspace")
		require.Contains(t, root, chattool.RequestWorkspaceAttachmentToolName, "plan mode can attach a workspace it may create")

		child := names(filterToolsForTurn(tools, plan, uuid.NullUUID{UUID: uuid.New(), Valid: true}, nil))
		require.NotContains(t, child, chattool.ListWorkspacesToolName, "list_workspaces is a root-chat tool")
		require.NotContains(t, child, chattool.RequestWorkspaceAttachmentToolName, "request_workspace_attachment is a root-chat tool")
	})

	t.Run("NoCreateWorkspace", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		server := newServer(authorizer, codersdk.ExperimentForkWorkspaceReuse)
		tools, err := server.appendForkTools(ctx, nil, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		require.NotContains(t, names(tools), chattool.ListWorkspacesToolName)
		require.NotContains(t, names(tools), chattool.RequestWorkspaceAttachmentToolName)
	})

	t.Run("NoAuthorizer", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		server := newServer(nil, codersdk.ExperimentForkWorkspaceReuse)
		tools, err := server.appendForkTools(ctx, []fantasy.AgentTool{createTool()}, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		require.NotContains(t, names(tools), chattool.ListWorkspacesToolName)
		require.NotContains(t, names(tools), chattool.RequestWorkspaceAttachmentToolName)
		require.Equal(t, plain, description(tools, "create_workspace"))
	})
}

// With both experiments on, the project template rules load inside the
// attachment transaction. A pool of one connection proves they read on the
// transaction: a read on the outer store would wait for the connection the
// transaction holds until the context ends.
func TestForkWorkspaceAttachmentOneConnection(t *testing.T) {
	t.Parallel()

	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	authorizer := rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry())
	authzDB := dbauthz.New(db, authorizer, slogtest.Make(t, nil), nil)
	server := &Server{
		db:             authzDB,
		pubsub:         ps,
		logger:         slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
		experiments:    codersdk.Experiments{codersdk.ExperimentForkWorkspaceReuse, codersdk.ExperimentForkProjectTemplates},
		forkAuthorizer: authorizer,
	}

	org := dbgen.Organization(t, db, database.Organization{})
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{})
	newOwner := func() database.User {
		user := dbgen.User(t, db, database.User{})
		dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: user.ID, OrganizationID: org.ID})
		return user
	}
	creator := newOwner()
	template := dbgen.Template(t, db, database.Template{OrganizationID: org.ID, CreatedBy: creator.ID, AgentsAllowed: true})
	dbfake.TemplateVersion(t, db).Seed(database.TemplateVersion{
		TemplateID:     uuid.NullUUID{UUID: template.ID, Valid: true},
		OrganizationID: org.ID,
		CreatedBy:      creator.ID,
	}).Do()

	type fixture struct {
		owner     database.User
		workspace database.WorkspaceTable
		chat      database.Chat
	}
	newFixture := func(name string) fixture {
		owner := newOwner()
		project := dbgen.ChatProject(t, db, database.ChatProject{OrganizationID: org.ID, OwnerID: owner.ID, LimitTemplates: true})
		dbgen.ChatProjectTemplate(t, db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: template.ID, CreatedBy: owner.ID})
		workspace := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{
			OwnerID:        owner.ID,
			OrganizationID: org.ID,
			TemplateID:     template.ID,
			Name:           name,
		}).Do().Workspace
		chat := dbgen.Chat(t, db, database.Chat{
			OrganizationID:    org.ID,
			OwnerID:           owner.ID,
			ProjectID:         uuid.NullUUID{UUID: project.ID, Valid: true},
			LastModelConfigID: model.ID,
			Status:            database.ChatStatusWaiting,
		})
		return fixture{owner: owner, workspace: workspace, chat: chat}
	}
	request := func(ctx context.Context, t *testing.T, f fixture) map[string]any {
		t.Helper()
		create := chattool.CreateWorkspace(authzDB, org.ID, f.chat.ID, chattool.CreateWorkspaceOptions{OwnerID: f.owner.ID})
		tools, err := server.appendForkTools(ctx, []fantasy.AgentTool{create}, f.chat, f.chat.LastModelConfigID)
		require.NoError(t, err)
		i := slices.IndexFunc(tools, func(tool fantasy.AgentTool) bool {
			return tool.Info().Name == chattool.RequestWorkspaceAttachmentToolName
		})
		require.NotEqual(t, -1, i)
		input, err := json.Marshal(map[string]string{
			"workspace_id": f.workspace.ID.String(),
			"workspace":    f.owner.Username + "/" + f.workspace.Name,
		})
		require.NoError(t, err)
		resp, err := tools[i].Run(ctx, fantasy.ToolCall{ID: "call", Name: chattool.RequestWorkspaceAttachmentToolName, Input: string(input)})
		require.NoError(t, err)
		require.False(t, resp.IsError, resp.Content)
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(resp.Content), &result))
		return result
	}
	confirmed := newFixture("confirmed")
	direct := newFixture("direct")
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	_, err = fdb.UpsertChatMemberWorkspaceReusePreference(dbauthz.AsChatd(testutil.Context(t, testutil.WaitShort)), forkdb.UpsertChatMemberWorkspaceReusePreferenceParams{
		OrganizationID:   org.ID,
		UserID:           direct.owner.ID,
		SkipConfirmation: true,
	})
	require.NoError(t, err)
	// Seeding is done, so every later query shares one connection.
	sqlDB.SetMaxOpenConns(1)

	t.Run("Confirmed", func(t *testing.T) {
		t.Parallel()
		ctx := dbauthz.AsChatd(testutil.Context(t, testutil.WaitMedium))
		f := confirmed
		require.Equal(t, "pending", request(ctx, t, f)["status"])

		decision, err := server.ForkDecideWorkspaceAttachment(ctx, f.chat, chattool.WorkspaceAttachmentAnswer{
			ToolCallID:  "call",
			WorkspaceID: f.workspace.ID,
			Approve:     true,
		})
		require.NoError(t, err)
		require.True(t, decision.Changed)
		require.Equal(t, forkdb.ChatWorkspaceAttachmentStatusAttached, decision.Request.Status)
		chat, err := db.GetChatByID(ctx, f.chat.ID)
		require.NoError(t, err)
		require.Equal(t, uuid.NullUUID{UUID: f.workspace.ID, Valid: true}, chat.WorkspaceID)
		require.Equal(t, database.ChatStatusRunning, chat.Status)
	})

	t.Run("SkipConfirmation", func(t *testing.T) {
		t.Parallel()
		ctx := dbauthz.AsChatd(testutil.Context(t, testutil.WaitMedium))
		f := direct
		require.Equal(t, "attached", request(ctx, t, f)["status"])
		chat, err := db.GetChatByID(ctx, f.chat.ID)
		require.NoError(t, err)
		require.Equal(t, uuid.NullUUID{UUID: f.workspace.ID, Valid: true}, chat.WorkspaceID)
	})
}
