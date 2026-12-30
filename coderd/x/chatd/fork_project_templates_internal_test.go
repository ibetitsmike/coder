package chatd

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

func seedForkTemplate(t *testing.T, db database.Store, seed database.Template) database.Template {
	version := dbgen.TemplateVersion(t, db, database.TemplateVersion{OrganizationID: seed.OrganizationID, CreatedBy: seed.CreatedBy})
	seed.ActiveVersionID, seed.AgentsAllowed = version.ID, true
	template := dbgen.Template(t, db, seed)
	require.NoError(t, db.UpdateTemplateVersionByID(chatdTestContext(t), database.UpdateTemplateVersionByIDParams{ID: version.ID, TemplateID: uuid.NullUUID{UUID: template.ID, Valid: true}, Name: version.Name}))
	return template
}

// seedForkTemplateProject creates a project with templates and returns its ID.
func seedForkTemplateProject(t *testing.T, db database.Store, project database.ChatProject, defaultID uuid.UUID, templates ...database.Template) uuid.NullUUID {
	project.DefaultTemplateID = uuid.NullUUID{UUID: defaultID, Valid: defaultID != uuid.Nil}
	project = dbgen.ChatProject(t, db, project)
	for _, template := range templates {
		dbgen.ChatProjectTemplate(t, db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: template.ID, CreatedBy: project.OwnerID})
	}
	return uuid.NullUUID{UUID: project.ID, Valid: true}
}

type failingProjectStore struct{ database.Store }

func (failingProjectStore) GetChatProjectByID(context.Context, uuid.UUID) (database.ChatProject, error) {
	return database.ChatProject{}, xerrors.New("pq: raw detail")
}

func TestForkProjectTemplates(t *testing.T) {
	t.Parallel()
	f := newIsolationFixture(t, codersdk.Experiments{codersdk.ExperimentForkProjectTemplates})
	db, orgID, userID := f.db, f.org.ID, f.user.ID
	f.server.db = dbauthz.New(db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), nil)
	template := func(name string, acl database.TemplateACL) database.Template {
		return seedForkTemplate(t, db, database.Template{OrganizationID: orgID, CreatedBy: userID, Name: name, GroupACL: acl})
	}
	def, other, outside := template("default", nil), template("other", nil), template("outside", nil)
	// The user cannot see the first one, and no chat can use the others.
	hidden, deprecated, deleted := template("hidden", database.TemplateACL{}), template("deprecated", nil), template("deleted", nil)
	require.NoError(t, db.UpdateTemplateAccessControlByID(t.Context(), database.UpdateTemplateAccessControlByIDParams{ID: deprecated.ID, Deprecated: "old"}))
	require.NoError(t, db.UpdateTemplateDeletedByID(t.Context(), database.UpdateTemplateDeletedByIDParams{ID: deleted.ID, Deleted: true}))
	secrets := strings.Join([]string{hidden.Name, hidden.ID.String(), deprecated.Name, deprecated.ID.String(), deleted.Name, deleted.ID.String()}, "|")
	preset := uuid.NullUUID{UUID: dbgen.Preset(t, db, database.InsertPresetParams{TemplateVersionID: def.ActiveVersionID}).ID, Valid: true}

	const refused, noDefault = "does not allow that template; allowed templates: default (", "default template of this chat's project is not available"
	for _, tc := range []struct {
		name       string
		project    database.ChatProject
		defaultID  uuid.UUID
		id, reason string
		want       database.Template // The template used, or none for a refusal.
		source     any
		wantErr    string
	}{
		{name: "LimitRefusesOutside", project: database.ChatProject{LimitTemplates: true}, id: outside.ID.String(), wantErr: refused + def.ID.String() + "), other (" + other.ID.String() + ")"},
		{name: "LimitRefusesHidden", project: database.ChatProject{LimitTemplates: true}, id: hidden.ID.String(), wantErr: refused},
		{name: "LimitBeatsReason", project: database.ChatProject{LimitTemplates: true}, defaultID: def.ID, id: outside.ID.String(), reason: "gpu", wantErr: refused},
		{name: "LimitAllowsAttached", project: database.ChatProject{LimitTemplates: true}, id: other.ID.String(), want: other, source: "chosen"},
		{name: "LimitOfUnsharedProject", project: database.ChatProject{LimitTemplates: true, OwnerID: dbgen.User(t, db, database.User{}).ID}, defaultID: def.ID, id: def.ID.String(), wantErr: "can use none of the templates"},
		{name: "PermissionsStillApply", defaultID: def.ID, id: hidden.ID.String(), reason: "gpu", wantErr: "look up template"},
		{name: "DefaultWithoutID", project: database.ChatProject{DefaultParameters: json.RawMessage(`{"region":"eu","size":"small"}`)}, defaultID: def.ID, want: def, source: "project_default"},
		{name: "DefaultByID", project: database.ChatProject{DefaultTemplateVersionPresetID: preset}, defaultID: def.ID, id: def.ID.String(), want: def, source: "project_default"},
		{name: "OtherWithoutReason", defaultID: def.ID, id: other.ID.String(), reason: " ", wantErr: "pass a reason"},
		{name: "OtherWithReason", defaultID: def.ID, id: other.ID.String(), reason: "gpu", want: other, source: "chosen"},
		{name: "HiddenDefault", defaultID: hidden.ID, wantErr: noDefault},
		{name: "DeprecatedDefault", defaultID: deprecated.ID, wantErr: noDefault},
		{name: "DeletedDefault", defaultID: deleted.ID, wantErr: noDefault},
		{name: "NoSettings", id: outside.ID.String(), want: outside},
		{name: "LimitWithoutID", project: database.ChatProject{LimitTemplates: true}, wantErr: "template_id is required"},
		{name: "NoSettingsWithoutID", wantErr: "template_id is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.project.OrganizationID, tc.project.OwnerID = orgID, cmp.Or(tc.project.OwnerID, userID)
			projectID := seedForkTemplateProject(t, db, tc.project, tc.defaultID, def, other, hidden, deprecated, deleted)
			chat := dbgen.Chat(t, db, database.Chat{OrganizationID: orgID, OwnerID: userID, LastModelConfigID: f.model.ID, ProjectID: projectID})
			workspaces := &fakeWorkspaces{t: t, db: db, noAgent: true}
			create := chattool.CreateWorkspace(f.server.db, orgID, chat.ID, chattool.CreateWorkspaceOptions{OwnerID: userID, CreateFn: workspaces.create})
			input, err := json.Marshal(map[string]any{"template_id": tc.id, "reason": tc.reason, "parameters": map[string]string{"size": "large"}})
			require.NoError(t, err)
			resp, err := chattool.WithForkTemplatePolicy(create, f.server.forkTemplatePolicy(chat)).
				Run(chatdTestContext(t), fantasy.ToolCall{ID: "call", Name: "create_workspace", Input: string(input)})
			require.NoError(t, err)
			if tc.wantErr != "" {
				require.Empty(t, workspaces.creates)
				require.True(t, resp.IsError)
				require.Contains(t, resp.Content, tc.wantErr)
				require.NotRegexp(t, secrets, resp.Content)
				return
			}
			require.Len(t, workspaces.creates, 1, resp.Content)
			require.Equal(t, tc.want.ID, workspaces.creates[0].TemplateID)
			require.Equal(t, tc.project.DefaultTemplateVersionPresetID.UUID, workspaces.creates[0].TemplateVersionPresetID)
			require.Contains(t, workspaces.creates[0].RichParameterValues, codersdk.WorkspaceBuildParameter{Name: "size", Value: "large"})
			require.Len(t, workspaces.creates[0].RichParameterValues, 1+min(1, len(tc.project.DefaultParameters)))
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(resp.Content), &got))
			require.Equal(t, tc.source, got["template_source"])
			require.Equal(t, tc.source != nil, got["template_id"] == tc.want.ID.String() && got["template_name"] == tc.want.Name)
			require.Equal(t, tc.reason != "", got["template_reason"] == "gpu")
		})
	}

	t.Run("ListAndChangedSetting", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		projectID := seedForkTemplateProject(t, db, database.ChatProject{OrganizationID: orgID, OwnerID: userID, LimitTemplates: true}, def.ID, def, other)
		chat := dbgen.Chat(t, db, database.Chat{OrganizationID: orgID, OwnerID: userID, LastModelConfigID: f.model.ID, ProjectID: projectID})
		tool := chattool.ListTemplates(f.server.db, orgID, chattool.ListTemplatesOptions{OwnerID: userID, ForkTemplatePolicy: f.server.forkTemplatePolicy(chat)})
		list := func() string {
			resp, err := tool.Run(ctx, fantasy.ToolCall{Input: "{}"})
			require.NoError(t, err)
			return resp.Content
		}
		got := list()
		require.Contains(t, got, `"recommended_template_id":"`+def.ID.String())
		require.Contains(t, got, chattool.NextStepUseProjectDefault)
		require.Contains(t, got, other.ID.String())
		require.NotContains(t, got, outside.ID.String())
		_, err := db.DeleteChatProjectTemplate(ctx, database.DeleteChatProjectTemplateParams{ProjectID: projectID.UUID, TemplateID: def.ID})
		require.NoError(t, err)
		require.NotContains(t, list(), def.ID.String())
	})

	t.Run("FailedRead", func(t *testing.T) {
		t.Parallel()
		projectID := seedForkTemplateProject(t, db, database.ChatProject{OrganizationID: orgID, OwnerID: userID, LimitTemplates: true}, uuid.Nil)
		chat := dbgen.Chat(t, db, database.Chat{OrganizationID: orgID, OwnerID: userID, LastModelConfigID: f.model.ID, ProjectID: projectID})
		load := (&Server{db: failingProjectStore{f.server.db}, logger: f.server.logger, experiments: f.server.experiments}).forkTemplatePolicy(chat)
		workspaces := &fakeWorkspaces{t: t, db: db, noAgent: true}
		for _, tool := range []fantasy.AgentTool{
			chattool.WithForkTemplatePolicy(chattool.CreateWorkspace(f.server.db, orgID, chat.ID, chattool.CreateWorkspaceOptions{OwnerID: userID, CreateFn: workspaces.create}), load),
			chattool.ListTemplates(f.server.db, orgID, chattool.ListTemplatesOptions{OwnerID: userID, ForkTemplatePolicy: load}),
		} {
			resp, err := tool.Run(chatdTestContext(t), fantasy.ToolCall{Input: `{"template_id":"` + outside.ID.String() + `"}`})
			require.NoError(t, err)
			require.Equal(t, fantasy.NewTextErrorResponse(errForkTemplatePolicy.Error()), resp)
		}
		require.Empty(t, workspaces.creates)
	})
}

// TestForkProjectTemplatesBash calls the two tools through bash in a project that allows no template, with the experiment on and off.
func TestForkProjectTemplatesBash(t *testing.T) {
	t.Parallel()
	on := codersdk.Experiments{codersdk.ExperimentForkProjectTemplates}
	for _, tc := range []struct {
		name        string
		experiments codersdk.Experiments
		input, want string
		creates     int
	}{
		{"List", on, "list_templates", chattool.NextStepNoTemplates, 0},
		{"On", on, "create_workspace --reason gpu --template_id ID", "can use none of the templates", 0},
		{"Off", nil, "create_workspace --template_id ID", "no_agent", 1},
		{"OffHasNoReason", nil, "create_workspace --reason gpu --template_id ID", "the tool's flags are not valid", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			projectID, templateID := uuid.New(), uuid.New()
			workspaces := &fakeWorkspaces{t: t, noAgent: true}
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				authz: true, control: forkCLIControlScope(), experiments: tc.experiments,
				projectID: uuid.NullUUID{UUID: projectID, Valid: true},
				steps:     [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool "+strings.ReplaceAll(tc.input, "ID", templateID.String()))},
				setup: func(server *Server, db database.Store, user database.User, org database.Organization) {
					workspaces.db, server.createWorkspaceFn = db, workspaces.create
					seedForkTemplate(t, db, database.Template{ID: templateID, OrganizationID: org.ID, CreatedBy: user.ID})
					seedForkTemplateProject(t, db, database.ChatProject{ID: projectID, OrganizationID: org.ID, OwnerID: user.ID, LimitTemplates: true}, uuid.Nil)
				},
			})
			f.wait(t, database.ChatStatusWaiting)
			require.Contains(t, promptLoadRequestText(t, f.streams()[1]), tc.want)
			require.Len(t, workspaces.creates, tc.creates)
		})
	}
}

// TestForkProjectTemplatesSpawn spawns a child with isolation workspace in a
// project whose default is another template than the parent's.
func TestForkProjectTemplatesSpawn(t *testing.T) {
	t.Parallel()
	f := newIsolationFixture(t, codersdk.Experiments{codersdk.ExperimentForkSubagentIsolation, codersdk.ExperimentForkProjectTemplates})
	workspaces := &fakeWorkspaces{t: t, db: f.db}
	root, template := f.workspaceRoot(t, workspaces)
	def := seedForkTemplate(t, f.db, database.Template{OrganizationID: f.org.ID, CreatedBy: f.user.ID, Name: "default"})
	projectID := seedForkTemplateProject(t, f.db, database.ChatProject{OrganizationID: f.org.ID, OwnerID: f.user.ID, LimitTemplates: true}, def.ID, def)
	require.NoError(t, f.db.UpdateChatProjectIDByID(chatdTestContext(t), database.UpdateChatProjectIDByIDParams{ID: root.ID, ProjectID: projectID}))

	resp := f.spawn(t, root, map[string]any{"isolation": "workspace"})
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, "does not allow that template; allowed templates: default (")
	require.Empty(t, f.children(t, root))

	dbgen.ChatProjectTemplate(t, f.db, database.ChatProjectTemplate{ProjectID: projectID.UUID, TemplateID: template.ID, CreatedBy: f.user.ID})
	resp = f.spawn(t, root, map[string]any{"isolation": "workspace"})
	require.False(t, resp.IsError, resp.Content)
	require.Len(t, workspaces.creates, 1)
	require.Equal(t, template.ID, workspaces.creates[0].TemplateID)

	// A child has no project of its own, and its own children stay limited.
	child := f.children(t, root)[0].Chat
	require.Error(t, f.server.checkForkSpawnTemplate(chatdTestContext(t), child, uuid.New()))
}
