package chattool_test

import (
	"context"
	"encoding/json"
	"sync/atomic"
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
	"github.com/coder/coder/v2/testutil"
)

type projectTemplatePolicyFixture struct {
	db      database.Store
	authzDB database.Store
	org     database.Organization
	user    database.User
	model   database.ChatModelConfig
	// def and other are attached to projects. outside is not attached.
	// hidden is attached but the user cannot read it.
	def, other, outside, hidden database.Template
	version                     database.TemplateVersion
}

func newProjectTemplatePolicyFixture(t *testing.T) projectTemplatePolicyFixture {
	t.Helper()
	db, _ := dbtestutil.NewDB(t)
	f := projectTemplatePolicyFixture{db: db}
	f.user = dbgen.User(t, db, database.User{})
	f.org = dbgen.Organization(t, db, database.Organization{})
	_ = dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: f.user.ID, OrganizationID: f.org.ID})
	f.model = seedModelConfig(t, db)
	f.version = dbgen.TemplateVersion(t, db, database.TemplateVersion{OrganizationID: f.org.ID, CreatedBy: f.user.ID})
	newTemplate := func(name string, acl database.TemplateACL) database.Template {
		return dbgen.Template(t, db, database.Template{
			OrganizationID: f.org.ID,
			CreatedBy:      f.user.ID,
			Name:           name,
			AgentsAllowed:  true,
			GroupACL:       acl,
		})
	}
	f.def = newTemplate("project-default", nil)
	f.other = newTemplate("project-other", nil)
	f.outside = newTemplate("not-attached", nil)
	f.hidden = newTemplate("secret-template", database.TemplateACL{})
	f.authzDB = dbauthz.New(db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), testAccessControlStorePointer())
	return f
}

func (f projectTemplatePolicyFixture) project(t *testing.T, seed database.ChatProject, attached ...database.Template) database.ChatProject {
	t.Helper()
	seed.OrganizationID = f.org.ID
	seed.OwnerID = f.user.ID
	project := dbgen.ChatProject(t, f.db, seed)
	for _, template := range attached {
		dbgen.ChatProjectTemplate(t, f.db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: template.ID, CreatedBy: f.user.ID})
	}
	return project
}

// load reads the project on every call, as chatd does, so changes made by a
// test apply to the next tool call.
func (f projectTemplatePolicyFixture) load(projectID uuid.UUID, usable *atomic.Bool) chattool.TemplatePolicyFn {
	return func(ctx context.Context) (chattool.TemplatePolicy, error) {
		project, err := f.db.GetChatProjectByID(ctx, projectID)
		if err != nil {
			return chattool.TemplatePolicy{}, err
		}
		if !usable.Load() {
			return chattool.UnusableTemplatePolicy(project), nil
		}
		return chattool.LoadTemplatePolicy(ctx, f.authzDB, project, f.user.ID)
	}
}

type createWorkspaceCall struct {
	called bool
	req    codersdk.CreateWorkspaceRequest
}

func (f projectTemplatePolicyFixture) createTool(ctx context.Context, t *testing.T, load chattool.TemplatePolicyFn, got *createWorkspaceCall) fantasy.AgentTool {
	t.Helper()
	chat, err := f.db.InsertChat(ctx, database.InsertChatParams{
		OrganizationID:    f.org.ID,
		OwnerID:           f.user.ID,
		LastModelConfigID: f.model.ID,
		Title:             "project-templates",
		Status:            database.ChatStatusWaiting,
		ClientType:        database.ChatClientTypeApi,
	})
	require.NoError(t, err)
	tool := chattool.CreateWorkspace(f.db, f.org.ID, chat.ID, chattool.CreateWorkspaceOptions{
		OwnerID: f.user.ID,
		CreateFn: func(_ context.Context, _, _ uuid.UUID, req codersdk.CreateWorkspaceRequest) (codersdk.Workspace, database.Chat, error) {
			got.called = true
			got.req = req
			return codersdk.Workspace{}, database.Chat{}, nil
		},
	})
	return chattool.WithCreateWorkspaceTemplatePolicy(tool, load)
}

func runCreateWorkspace(ctx context.Context, t *testing.T, tool fantasy.AgentTool, input map[string]any) fantasy.ToolResponse {
	t.Helper()
	encoded, err := json.Marshal(input)
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: uuid.NewString(), Name: "create_workspace", Input: string(encoded)})
	require.NoError(t, err)
	return resp
}

func requireCreated(t *testing.T, resp fantasy.ToolResponse) map[string]any {
	t.Helper()
	require.False(t, resp.IsError, "unexpected error: %s", resp.Content)
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &result))
	require.Equal(t, true, result["created"])
	return result
}

func usableFlag(v bool) *atomic.Bool {
	var b atomic.Bool
	b.Store(v)
	return &b
}

func TestCreateWorkspaceTemplatePolicy(t *testing.T) {
	t.Parallel()
	f := newProjectTemplatePolicyFixture(t)

	t.Run("ForbiddenDirectID", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{LimitTemplates: true}, f.def, f.hidden)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(project.ID, usableFlag(true)), &got)

		for _, template := range []database.Template{f.outside, f.hidden} {
			resp := runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": template.ID.String()})
			require.True(t, resp.IsError)
			require.Contains(t, resp.Content, "does not allow that template")
			require.NotContains(t, resp.Content, template.Name)
			require.False(t, got.called)
		}

		requireCreated(t, runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": f.def.ID.String()}))
		require.Equal(t, f.def.ID, got.req.TemplateID)
	})

	t.Run("StaleChoiceAfterDetach", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{LimitTemplates: true}, f.def, f.other)
		load := f.load(project.ID, usableFlag(true))

		var first createWorkspaceCall
		requireCreated(t, runCreateWorkspace(ctx, t, f.createTool(ctx, t, load, &first), map[string]any{"template_id": f.other.ID.String()}))
		require.True(t, first.called)

		_, err := f.db.DeleteChatProjectTemplate(ctx, database.DeleteChatProjectTemplateParams{ProjectID: project.ID, TemplateID: f.other.ID})
		require.NoError(t, err)
		var second createWorkspaceCall
		resp := runCreateWorkspace(ctx, t, f.createTool(ctx, t, load, &second), map[string]any{"template_id": f.other.ID.String()})
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "does not allow that template")
		require.False(t, second.called)
	})

	t.Run("ProjectNoLongerUsable", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		usable := usableFlag(true)
		project := f.project(t, database.ChatProject{LimitTemplates: true}, f.def)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(project.ID, usable), &got)
		requireCreated(t, runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": f.def.ID.String()}))

		usable.Store(false)
		got = createWorkspaceCall{}
		resp := runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": f.def.ID.String()})
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "can no longer use the project")
		require.False(t, got.called)
	})

	t.Run("NoPolicy", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{}, f.def)
		noProject := func(context.Context) (chattool.TemplatePolicy, error) { return chattool.TemplatePolicy{}, nil }
		for _, load := range []chattool.TemplatePolicyFn{f.load(project.ID, usableFlag(true)), f.load(project.ID, usableFlag(false)), noProject} {
			var got createWorkspaceCall
			requireCreated(t, runCreateWorkspace(ctx, t, f.createTool(ctx, t, load, &got), map[string]any{"template_id": f.outside.ID.String()}))
			require.Equal(t, f.outside.ID, got.req.TemplateID)
		}
	})
}

func TestListAndReadTemplatesTemplatePolicy(t *testing.T) {
	t.Parallel()
	f := newProjectTemplatePolicyFixture(t)

	listedIDs := func(t *testing.T, result map[string]any) map[string]bool {
		t.Helper()
		ids := map[string]bool{}
		for _, item := range listTemplateItems(t, result) {
			ids[item["id"].(string)] = true
		}
		return ids
	}

	t.Run("Limit", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{LimitTemplates: true}, f.def, f.other, f.hidden)
		tool := chattool.ListTemplates(f.db, f.org.ID, chattool.ListTemplatesOptions{
			OwnerID:        f.user.ID,
			TemplatePolicy: f.load(project.ID, usableFlag(true)),
		})
		result := runListTemplates(ctx, t, tool, "{}")
		require.Equal(t, map[string]bool{f.def.ID.String(): true, f.other.ID.String(): true}, listedIDs(t, result))
		require.Contains(t, result["project_template_policy"], "only its own templates")
	})

	t.Run("NoLimit", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{}, f.def)
		tool := chattool.ListTemplates(f.db, f.org.ID, chattool.ListTemplatesOptions{
			OwnerID:        f.user.ID,
			TemplatePolicy: f.load(project.ID, usableFlag(true)),
		})
		result := runListTemplates(ctx, t, tool, "{}")
		require.Contains(t, listedIDs(t, result), f.outside.ID.String())
		require.NotContains(t, result, "project_template_policy")
	})

	t.Run("Unusable", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{LimitTemplates: true}, f.def)
		tool := chattool.ListTemplates(f.db, f.org.ID, chattool.ListTemplatesOptions{
			OwnerID:        f.user.ID,
			TemplatePolicy: f.load(project.ID, usableFlag(false)),
		})
		result := runListTemplates(ctx, t, tool, "{}")
		require.Empty(t, listTemplateItems(t, result))
		require.Equal(t, chattool.NextStepNoTemplates, result[chattool.NextStepField])
		require.Contains(t, result["project_template_policy"], "can no longer use")
	})

	t.Run("ReadTemplate", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{LimitTemplates: true}, f.def)
		tool := chattool.WithReadTemplateTemplatePolicy(
			chattool.ReadTemplate(f.db, f.org.ID, chattool.ReadTemplateOptions{OwnerID: f.user.ID}),
			f.load(project.ID, usableFlag(true)),
		)
		resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "read", Name: "read_template", Input: `{"template_id":"` + f.outside.ID.String() + `"}`})
		require.NoError(t, err)
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "does not allow that template")

		resp, err = tool.Run(ctx, fantasy.ToolCall{ID: "read", Name: "read_template", Input: `{"template_id":"` + f.def.ID.String() + `"}`})
		require.NoError(t, err)
		require.False(t, resp.IsError, resp.Content)
	})
}
