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
	// def is the project default. other is attached too. outside is not
	// attached. hidden is attached but the user cannot read it.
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
	return chattool.WithCreateWorkspaceTemplatePolicy(tool, f.db, f.org.ID, f.user.ID, load)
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

func buildParameters(req codersdk.CreateWorkspaceRequest) map[string]string {
	parameters := map[string]string{}
	for _, p := range req.RichParameterValues {
		parameters[p.Name] = p.Value
	}
	return parameters
}

func usableFlag(v bool) *atomic.Bool {
	var b atomic.Bool
	b.Store(v)
	return &b
}

func TestCreateWorkspaceTemplatePolicy(t *testing.T) {
	t.Parallel()
	f := newProjectTemplatePolicyFixture(t)

	t.Run("DefaultWithParameters", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{
			DefaultTemplateID: uuid.NullUUID{UUID: f.def.ID, Valid: true},
			DefaultParameters: json.RawMessage(`{"region":"eu","size":"small"}`),
		}, f.def, f.other)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(project.ID, usableFlag(true)), &got)

		result := requireCreated(t, runCreateWorkspace(ctx, t, tool, map[string]any{"parameters": map[string]string{"size": "large"}}))
		require.True(t, got.called)
		require.Equal(t, f.def.ID, got.req.TemplateID)
		require.Equal(t, map[string]string{"region": "eu", "size": "large"}, buildParameters(got.req))
		require.Equal(t, uuid.Nil, got.req.TemplateVersionPresetID)
		require.Equal(t, f.def.ID.String(), result["template_id"])
		require.Equal(t, string(chattool.TemplateChoiceProjectDefault), result["template_source"])
		require.Equal(t, f.def.Name, result["template_name"])
		require.NotContains(t, result, "template_reason")
	})

	t.Run("DefaultWithPreset", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		preset := dbgen.Preset(t, f.db, database.InsertPresetParams{TemplateVersionID: f.version.ID})
		project := f.project(t, database.ChatProject{
			DefaultTemplateID:              uuid.NullUUID{UUID: f.def.ID, Valid: true},
			DefaultTemplateVersionPresetID: uuid.NullUUID{UUID: preset.ID, Valid: true},
		}, f.def)
		load := f.load(project.ID, usableFlag(true))

		var got createWorkspaceCall
		tool := f.createTool(ctx, t, load, &got)
		requireCreated(t, runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": f.def.ID.String()}))
		require.Equal(t, f.def.ID, got.req.TemplateID)
		require.Equal(t, preset.ID, got.req.TemplateVersionPresetID)

		// A preset the chat names wins over the project's.
		chosen := uuid.New()
		var gotChosen createWorkspaceCall
		tool = f.createTool(ctx, t, load, &gotChosen)
		requireCreated(t, runCreateWorkspace(ctx, t, tool, map[string]any{"preset_id": chosen.String()}))
		require.Equal(t, chosen, gotChosen.req.TemplateVersionPresetID)
	})

	t.Run("OverrideWithReason", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{
			DefaultTemplateID: uuid.NullUUID{UUID: f.def.ID, Valid: true},
			DefaultParameters: json.RawMessage(`{"region":"eu"}`),
		}, f.def, f.other)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(project.ID, usableFlag(true)), &got)

		result := requireCreated(t, runCreateWorkspace(ctx, t, tool, map[string]any{
			"template_id":     f.other.ID.String(),
			"template_reason": "  The task needs a GPU.  ",
		}))
		require.Equal(t, f.other.ID, got.req.TemplateID)
		require.Empty(t, buildParameters(got.req), "project defaults apply only to the default template")
		require.Equal(t, string(chattool.TemplateChoiceOverride), result["template_source"])
		require.Equal(t, "The task needs a GPU.", result["template_reason"])
		require.Equal(t, f.other.Name, result["template_name"])
	})

	t.Run("MissingReason", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{DefaultTemplateID: uuid.NullUUID{UUID: f.def.ID, Valid: true}}, f.def, f.other)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(project.ID, usableFlag(true)), &got)

		resp := runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": f.other.ID.String(), "template_reason": "   "})
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "template_reason")
		require.False(t, got.called)
	})

	t.Run("NonObjectInput", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{DefaultTemplateID: uuid.NullUUID{UUID: f.def.ID, Valid: true}}, f.def)
		load := f.load(project.ID, usableFlag(true))

		for _, input := range []string{"null", " null ", "[]", `"text"`, "1", "{"} {
			var got createWorkspaceCall
			resp, err := f.createTool(ctx, t, load, &got).Run(ctx, fantasy.ToolCall{ID: uuid.NewString(), Name: "create_workspace", Input: input})
			require.NoError(t, err, input)
			require.True(t, resp.IsError, input)
			require.Contains(t, resp.Content, "invalid parameters", input)
			require.False(t, got.called, input)
		}

		// An empty object or no input uses the project default.
		for _, input := range []string{"{}", ""} {
			var got createWorkspaceCall
			resp, err := f.createTool(ctx, t, load, &got).Run(ctx, fantasy.ToolCall{ID: uuid.NewString(), Name: "create_workspace", Input: input})
			require.NoError(t, err, input)
			requireCreated(t, resp)
			require.Equal(t, f.def.ID, got.req.TemplateID, input)
		}
	})

	t.Run("ForbiddenDirectID", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{
			LimitTemplates:    true,
			DefaultTemplateID: uuid.NullUUID{UUID: f.def.ID, Valid: true},
		}, f.def, f.other, f.hidden)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(project.ID, usableFlag(true)), &got)

		// hidden is attached, but the owner cannot read it, so it is refused
		// like a template outside the project, and the error names neither.
		for _, template := range []database.Template{f.outside, f.hidden} {
			resp := runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": template.ID.String(), "template_reason": "I prefer it."})
			require.True(t, resp.IsError)
			require.Contains(t, resp.Content, "does not allow that template")
			require.NotContains(t, resp.Content, template.Name)
			require.False(t, got.called)
		}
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
		limited := f.project(t, database.ChatProject{
			LimitTemplates:    true,
			DefaultTemplateID: uuid.NullUUID{UUID: f.def.ID, Valid: true},
		}, f.def)
		usable := usableFlag(true)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(limited.ID, usable), &got)
		requireCreated(t, runCreateWorkspace(ctx, t, tool, map[string]any{}))

		// The owner loses access to the project.
		usable.Store(false)
		got = createWorkspaceCall{}
		resp := runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": f.def.ID.String()})
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "can no longer use the project")
		require.False(t, got.called)

		// Without a limit the chat may still choose a template, but the
		// default no longer applies.
		open := f.project(t, database.ChatProject{DefaultTemplateID: uuid.NullUUID{UUID: f.def.ID, Valid: true}}, f.def)
		load := f.load(open.ID, usableFlag(false))
		resp = runCreateWorkspace(ctx, t, f.createTool(ctx, t, load, &got), map[string]any{})
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "can no longer use this chat's project")
		require.False(t, got.called)

		result := requireCreated(t, runCreateWorkspace(ctx, t, f.createTool(ctx, t, load, &got), map[string]any{"template_id": f.outside.ID.String()}))
		require.Equal(t, f.outside.ID, got.req.TemplateID)
		require.Equal(t, string(chattool.TemplateChoiceChosen), result["template_source"])
	})

	t.Run("InaccessibleDefault", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{DefaultTemplateID: uuid.NullUUID{UUID: f.hidden.ID, Valid: true}}, f.hidden, f.other)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(project.ID, usableFlag(true)), &got)

		resp := runCreateWorkspace(ctx, t, tool, map[string]any{})
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "not available to the chat owner")
		require.NotContains(t, resp.Content, f.hidden.Name)
		require.NotContains(t, resp.Content, f.hidden.ID.String())
		require.False(t, got.called)

		// Another template needs no reason while the default is unusable.
		result := requireCreated(t, runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": f.other.ID.String()}))
		require.Equal(t, string(chattool.TemplateChoiceChosen), result["template_source"])
	})

	t.Run("NoPolicy", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{}, f.def)
		var got createWorkspaceCall
		tool := f.createTool(ctx, t, f.load(project.ID, usableFlag(true)), &got)

		resp := runCreateWorkspace(ctx, t, tool, map[string]any{"template_id": f.outside.ID.String()})
		require.False(t, resp.IsError, resp.Content)
		require.Equal(t, f.outside.ID, got.req.TemplateID)
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(resp.Content), &result))
		require.NotContains(t, result, "template_source", "a chat without a project rule keeps the upstream result")

		noProject := func(context.Context) (chattool.TemplatePolicy, error) { return chattool.TemplatePolicy{}, nil }
		resp = runCreateWorkspace(ctx, t, f.createTool(ctx, t, noProject, &got), map[string]any{})
		require.True(t, resp.IsError)
		require.Contains(t, resp.Content, "template_id")
	})

	t.Run("Schema", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		var got createWorkspaceCall
		info := f.createTool(ctx, t, f.load(uuid.New(), usableFlag(true)), &got).Info()
		require.Contains(t, info.Parameters, "template_reason")
		require.Contains(t, info.Parameters, "template_id")
		require.NotContains(t, info.Required, "template_id")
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

	t.Run("LimitAndDefault", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{
			LimitTemplates:    true,
			DefaultTemplateID: uuid.NullUUID{UUID: f.def.ID, Valid: true},
		}, f.def, f.other, f.hidden)
		tool := chattool.ListTemplates(f.db, f.org.ID, chattool.ListTemplatesOptions{
			OwnerID:        f.user.ID,
			TemplatePolicy: f.load(project.ID, usableFlag(true)),
		})
		result := runListTemplates(ctx, t, tool, "{}")
		require.Equal(t, map[string]bool{f.def.ID.String(): true, f.other.ID.String(): true}, listedIDs(t, result))
		require.Equal(t, f.def.ID.String(), result["project_default_template_id"])
		require.Equal(t, f.def.ID.String(), result["recommended_template_id"])
		require.Equal(t, chattool.NextStepUseProjectDefault, result[chattool.NextStepField])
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

	t.Run("InaccessibleDefault", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		project := f.project(t, database.ChatProject{DefaultTemplateID: uuid.NullUUID{UUID: f.hidden.ID, Valid: true}}, f.hidden)
		tool := chattool.ListTemplates(f.db, f.org.ID, chattool.ListTemplatesOptions{
			OwnerID:        f.user.ID,
			TemplatePolicy: f.load(project.ID, usableFlag(true)),
		})
		result := runListTemplates(ctx, t, tool, `{"query":"project-default"}`)
		require.NotContains(t, result, "project_default_template_id")
		require.Contains(t, result["project_template_policy"], "not available to the chat owner")
		require.NotContains(t, result["project_template_policy"], f.hidden.Name)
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
