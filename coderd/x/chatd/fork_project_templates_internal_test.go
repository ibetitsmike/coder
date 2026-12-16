package chatd

// This file is fork code: it tests how chatd applies a chat project's
// template settings behind the fork-project-templates experiment.

import (
	"context"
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
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

func TestForkProjectTemplates(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	authzDB := dbauthz.New(db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), nil)
	newServer := func(experiments ...codersdk.Experiment) *Server {
		return &Server{
			db:          authzDB,
			logger:      slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
			experiments: experiments,
		}
	}
	server := newServer(codersdk.ExperimentForkProjectTemplates)

	org := dbgen.Organization(t, db, database.Organization{})
	owner := dbgen.User(t, db, database.User{})
	shared := dbgen.User(t, db, database.User{})
	for _, user := range []database.User{owner, shared} {
		dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: user.ID, OrganizationID: org.ID})
	}
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{})
	allowed := dbgen.Template(t, db, database.Template{OrganizationID: org.ID, CreatedBy: owner.ID, AgentsAllowed: true})
	other := dbgen.Template(t, db, database.Template{OrganizationID: org.ID, CreatedBy: owner.ID, AgentsAllowed: true})
	project := dbgen.ChatProject(t, db, database.ChatProject{
		OrganizationID:    org.ID,
		OwnerID:           owner.ID,
		LimitTemplates:    true,
		DefaultTemplateID: uuid.NullUUID{UUID: allowed.ID, Valid: true},
	})
	dbgen.ChatProjectTemplate(t, db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: allowed.ID, CreatedBy: owner.ID})
	inProject := uuid.NullUUID{UUID: project.ID, Valid: true}

	newChat := func(ownerID uuid.UUID, projectID uuid.NullUUID, root *database.Chat) database.Chat {
		seed := database.Chat{OrganizationID: org.ID, OwnerID: ownerID, ProjectID: projectID, LastModelConfigID: model.ID}
		if root != nil {
			seed.ParentChatID = uuid.NullUUID{UUID: root.ID, Valid: true}
			seed.RootChatID = uuid.NullUUID{UUID: root.ID, Valid: true}
		}
		return dbgen.Chat(t, db, seed)
	}
	check := func(ctx context.Context, chat database.Chat, templateID uuid.UUID) error {
		return server.checkForkProjectTemplate(ctx, chat, subagentWorkspaceSource{TemplateID: templateID})
	}

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		off := newServer()
		chat := newChat(owner.ID, inProject, nil)
		require.Nil(t, off.forkProjectTemplatePolicy(chat))
		require.NoError(t, off.checkForkProjectTemplate(ctx, chat, subagentWorkspaceSource{TemplateID: other.ID}))

		tools := []fantasy.AgentTool{chattool.CreateWorkspace(authzDB, org.ID, chat.ID, chattool.CreateWorkspaceOptions{OwnerID: owner.ID})}
		wrapped, err := off.appendForkTools(ctx, tools, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		require.Same(t, tools[0], wrapped[0])
		require.Contains(t, wrapped[0].Info().Required, "template_id")
	})

	t.Run("ExperimentOn", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		chat := newChat(owner.ID, inProject, nil)
		require.NoError(t, check(ctx, chat, allowed.ID))
		require.ErrorContains(t, check(ctx, chat, other.ID), "does not allow that template")

		loaded, err := server.forkProjectTemplatePolicy(chat)(ctx)
		require.NoError(t, err)
		def, ok := loaded.Default(org.ID)
		require.True(t, ok)
		require.Equal(t, allowed.ID, def.ID)

		tools := []fantasy.AgentTool{
			chattool.CreateWorkspace(authzDB, org.ID, chat.ID, chattool.CreateWorkspaceOptions{OwnerID: owner.ID}),
			chattool.ReadTemplate(authzDB, org.ID, chattool.ReadTemplateOptions{OwnerID: owner.ID}),
		}
		wrapped, err := server.appendForkTools(ctx, tools, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		require.NotContains(t, wrapped[0].Info().Required, "template_id")
		require.Contains(t, wrapped[0].Info().Parameters, "template_reason")
		input := `{"template_id":"` + other.ID.String() + `","template_reason":"needs a GPU"}`
		for _, tool := range wrapped {
			resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "call", Name: tool.Info().Name, Input: input})
			require.NoError(t, err)
			require.True(t, resp.IsError)
			require.Contains(t, resp.Content, "does not allow that template")
		}
	})

	t.Run("SubagentFollowsRoot", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		root := newChat(owner.ID, inProject, nil)
		child := newChat(owner.ID, uuid.NullUUID{}, &root)
		require.ErrorContains(t, check(ctx, child, other.ID), "does not allow that template")
		require.NoError(t, check(ctx, child, allowed.ID))
	})

	t.Run("NoProject", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		chat := newChat(owner.ID, uuid.NullUUID{}, nil)
		loaded, err := server.forkProjectTemplatePolicy(chat)(ctx)
		require.NoError(t, err)
		require.False(t, loaded.Applies())
		require.NoError(t, check(ctx, chat, other.ID))
	})

	t.Run("MovedOutOfProject", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		chat := newChat(owner.ID, inProject, nil)
		require.Error(t, check(ctx, chat, other.ID))
		require.NoError(t, db.UpdateChatProjectIDByID(ctx, database.UpdateChatProjectIDByIDParams{ID: chat.ID}))
		require.NoError(t, check(ctx, chat, other.ID))
	})

	t.Run("ChangedPermissions", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		sharedProject := dbgen.ChatProject(t, db, database.ChatProject{OrganizationID: org.ID, OwnerID: owner.ID, LimitTemplates: true})
		dbgen.ChatProjectTemplate(t, db, database.ChatProjectTemplate{ProjectID: sharedProject.ID, TemplateID: allowed.ID, CreatedBy: owner.ID})
		setACL := func(acl database.ChatACL) {
			require.NoError(t, db.UpdateChatProjectACLByID(ctx, database.UpdateChatProjectACLByIDParams{
				ID:       sharedProject.ID,
				UserACL:  acl,
				GroupACL: database.ChatACL{},
			}))
		}
		setACL(database.ChatACL{shared.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}})
		chat := newChat(shared.ID, uuid.NullUUID{UUID: sharedProject.ID, Valid: true}, nil)
		require.NoError(t, check(ctx, chat, allowed.ID))
		require.ErrorContains(t, check(ctx, chat, other.ID), "does not allow that template")

		setACL(database.ChatACL{})
		require.ErrorContains(t, check(ctx, chat, allowed.ID), "can no longer use the project")
		loaded, err := server.forkProjectTemplatePolicy(chat)(ctx)
		require.NoError(t, err)
		require.False(t, loaded.Usable)
		require.Empty(t, loaded.Templates.Templates)
	})
}

func TestForkProjectTemplatesSpawnWorkspace(t *testing.T) {
	t.Parallel()

	f := newIsolationFixture(t, codersdk.Experiments{codersdk.ExperimentForkSubagentIsolation, codersdk.ExperimentForkProjectTemplates})
	ctx := chatdTestContext(t)
	workspaces := &fakeWorkspaces{t: t, db: f.db}
	root, template := f.workspaceRoot(t, workspaces)
	// The project default is another template. A workspace-mode child copies
	// the parent's template, so only eligibility applies and no reason is needed.
	defaultTemplate := dbgen.Template(t, f.db, database.Template{OrganizationID: f.org.ID, CreatedBy: f.user.ID, AgentsAllowed: true})
	project := dbgen.ChatProject(t, f.db, database.ChatProject{
		OrganizationID:    f.org.ID,
		OwnerID:           f.user.ID,
		LimitTemplates:    true,
		DefaultTemplateID: uuid.NullUUID{UUID: defaultTemplate.ID, Valid: true},
	})
	dbgen.ChatProjectTemplate(t, f.db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: defaultTemplate.ID, CreatedBy: f.user.ID})
	require.NoError(t, f.db.UpdateChatProjectIDByID(ctx, database.UpdateChatProjectIDByIDParams{
		ID:        root.ID,
		ProjectID: uuid.NullUUID{UUID: project.ID, Valid: true},
	}))
	root, err := f.db.GetChatByID(ctx, root.ID)
	require.NoError(t, err)

	resp := f.spawn(t, root, map[string]any{"isolation": "workspace", "title": "child"})
	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "does not allow that template")
	workspaces.mu.Lock()
	require.Empty(t, workspaces.creates)
	workspaces.mu.Unlock()

	dbgen.ChatProjectTemplate(t, f.db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: template.ID, CreatedBy: f.user.ID})
	resp = f.spawn(t, root, map[string]any{"isolation": "workspace", "title": "child"})
	require.False(t, resp.IsError, resp.Content)
	workspaces.mu.Lock()
	require.Len(t, workspaces.creates, 1)
	workspaces.mu.Unlock()
}

// The policy can change between the spawn's early check and the creation of
// the child's workspace, so the creation checks it again.
func TestForkProjectTemplatesSpawnWorkspaceRecheck(t *testing.T) {
	t.Parallel()

	f := newIsolationFixture(t, codersdk.Experiments{codersdk.ExperimentForkSubagentIsolation, codersdk.ExperimentForkProjectTemplates})
	ctx := chatdTestContext(t)
	workspaces := &fakeWorkspaces{t: t, db: f.db}
	root, template := f.workspaceRoot(t, workspaces)
	project := dbgen.ChatProject(t, f.db, database.ChatProject{OrganizationID: f.org.ID, OwnerID: f.user.ID, LimitTemplates: true})
	dbgen.ChatProjectTemplate(t, f.db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: template.ID, CreatedBy: f.user.ID})
	require.NoError(t, f.db.UpdateChatProjectIDByID(ctx, database.UpdateChatProjectIDByIDParams{
		ID:        root.ID,
		ProjectID: uuid.NullUUID{UUID: project.ID, Valid: true},
	}))
	root, err := f.db.GetChatByID(ctx, root.ID)
	require.NoError(t, err)

	source, err := f.server.subagentWorkspaceSourceOf(ctx, root, chatstate.CreateChatInput{})
	require.NoError(t, err)
	child := dbgen.Chat(t, f.db, database.Chat{
		OrganizationID:    f.org.ID,
		OwnerID:           f.user.ID,
		LastModelConfigID: f.model.ID,
		ParentChatID:      uuid.NullUUID{UUID: root.ID, Valid: true},
		RootChatID:        uuid.NullUUID{UUID: root.ID, Valid: true},
		Status:            database.ChatStatusWaiting,
	})
	_, err = f.db.DeleteChatProjectTemplate(ctx, database.DeleteChatProjectTemplateParams{ProjectID: project.ID, TemplateID: template.ID})
	require.NoError(t, err)

	_, err = f.server.startSubagentWorkspace(ctx, child, source, chatstate.Message{})
	require.ErrorContains(t, err, "does not allow that template")
	f.server.drainInflight()
	workspaces.mu.Lock()
	require.Empty(t, workspaces.creates)
	require.Empty(t, workspaces.stops)
	workspaces.mu.Unlock()
	child, err = f.db.GetChatByID(ctx, child.ID)
	require.NoError(t, err)
	require.True(t, child.Archived)
}
