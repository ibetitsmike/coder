package chatd

// This file is fork code: it tests how chatd offers existing workspaces
// behind the fork-workspace-reuse experiment.

import (
	"slices"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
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
