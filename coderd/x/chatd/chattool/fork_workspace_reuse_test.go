package chattool_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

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
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/testutil"
)

type workspaceReuseFixture struct {
	db      database.Store
	authzDB database.Store
	authz   rbac.Authorizer
	model   database.ChatModelConfig
	org     database.Organization
	other   database.Organization
	// base and gpu are templates in org. elsewhere is a template in other.
	base, gpu, elsewhere database.Template
}

func newWorkspaceReuseFixture(t *testing.T) workspaceReuseFixture {
	t.Helper()
	db, _ := dbtestutil.NewDB(t)
	f := workspaceReuseFixture{db: db}
	f.authz = rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry())
	f.authzDB = dbauthz.New(db, f.authz, slogtest.Make(t, nil), testAccessControlStorePointer())
	f.model = seedModelConfig(t, db)
	f.org = dbgen.Organization(t, db, database.Organization{})
	f.other = dbgen.Organization(t, db, database.Organization{})
	creator := f.user(t, f.org, f.other)
	f.base = f.template(t, f.org, creator, "base")
	f.gpu = f.template(t, f.org, creator, "gpu")
	f.elsewhere = f.template(t, f.other, creator, "elsewhere")
	return f
}

func (f workspaceReuseFixture) user(t *testing.T, orgs ...database.Organization) database.User {
	t.Helper()
	return f.userWithRoles(t, nil, orgs...)
}

func (f workspaceReuseFixture) userWithRoles(t *testing.T, roles []string, orgs ...database.Organization) database.User {
	t.Helper()
	user := dbgen.User(t, f.db, database.User{RBACRoles: roles})
	for _, org := range orgs {
		dbgen.OrganizationMember(t, f.db, database.OrganizationMember{UserID: user.ID, OrganizationID: org.ID})
	}
	return user
}

// template creates a template with an active version, so workspace builds
// can use it.
func (f workspaceReuseFixture) template(t *testing.T, org database.Organization, creator database.User, name string) database.Template {
	t.Helper()
	template := dbgen.Template(t, f.db, database.Template{OrganizationID: org.ID, CreatedBy: creator.ID, Name: name, AgentsAllowed: true})
	dbfake.TemplateVersion(t, f.db).Seed(database.TemplateVersion{
		TemplateID:     uuid.NullUUID{UUID: template.ID, Valid: true},
		OrganizationID: org.ID,
		CreatedBy:      creator.ID,
	}).Do()
	return template
}

func (f workspaceReuseFixture) workspace(t *testing.T, owner database.User, template database.Template, name string, seed database.WorkspaceTable) database.WorkspaceTable {
	t.Helper()
	seed.OwnerID = owner.ID
	seed.OrganizationID = template.OrganizationID
	seed.TemplateID = template.ID
	seed.Name = name
	return dbfake.WorkspaceBuild(t, f.db, seed).Do().Workspace
}

func (f workspaceReuseFixture) chat(t *testing.T, owner database.User, workspaceID uuid.NullUUID) database.Chat {
	t.Helper()
	return dbgen.Chat(t, f.db, database.Chat{
		OrganizationID:    f.org.ID,
		OwnerID:           owner.ID,
		WorkspaceID:       workspaceID,
		LastModelConfigID: f.model.ID,
	})
}

func (f workspaceReuseFixture) reuse(owner database.User, load chattool.TemplatePolicyFn) chattool.WorkspaceReuse {
	return chattool.WorkspaceReuse{
		DB:             f.authzDB,
		Authorizer:     f.authz,
		OrganizationID: f.org.ID,
		OwnerID:        owner.ID,
		TemplatePolicy: load,
	}
}

func (f workspaceReuseFixture) setACL(ctx context.Context, t *testing.T, workspace database.WorkspaceTable, userACL database.WorkspaceACL) {
	t.Helper()
	require.NoError(t, f.db.UpdateWorkspaceACLByID(ctx, database.UpdateWorkspaceACLByIDParams{
		ID:       workspace.ID,
		UserACL:  userACL,
		GroupACL: database.WorkspaceACL{},
	}))
}

type listedWorkspaceResult struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	OwnerUsername          string `json:"owner_username"`
	Shared                 bool   `json:"shared"`
	TemplateName           string `json:"template_name"`
	Status                 string `json:"status"`
	ProjectDefaultTemplate bool   `json:"project_default_template"`
	Unavailable            string `json:"unavailable_reason"`
}

type listWorkspacesResult struct {
	Workspaces           []listedWorkspaceResult `json:"workspaces"`
	Count                int                     `json:"count"`
	ProjectHint          string                  `json:"project_hint"`
	Query                string                  `json:"query"`
	MatchingWorkspaceIDs []string                `json:"matching_workspace_ids"`
	Match                string                  `json:"match"`
	Unavailable          []listedWorkspaceResult `json:"unavailable"`
	CurrentWorkspaceID   string                  `json:"current_workspace_id"`
	NextStep             string                  `json:"next_step"`
}

func runListWorkspaces(ctx context.Context, t *testing.T, reuse chattool.WorkspaceReuse, chat database.Chat, query string) listWorkspacesResult {
	t.Helper()
	tool := chattool.ListWorkspaces(chattool.ListWorkspacesOptions{ChatID: chat.ID, Reuse: reuse})
	input, err := json.Marshal(map[string]string{"query": query})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: uuid.NewString(), Name: chattool.ListWorkspacesToolName, Input: string(input)})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	var result listWorkspacesResult
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &result))
	return result
}

func listedNames(listed []listedWorkspaceResult) []string {
	names := make([]string, 0, len(listed))
	for _, w := range listed {
		names = append(names, w.Name)
	}
	return names
}

func workspaceIDStrings(workspaces ...database.WorkspaceTable) []string {
	ids := make([]string, 0, len(workspaces))
	for _, w := range workspaces {
		ids = append(ids, w.ID.String())
	}
	return ids
}

var useWorkspace = database.WorkspaceACLEntry{Permissions: []policy.Action{policy.ActionRead, policy.ActionSSH}}

func TestWorkspaceReuseEligibility(t *testing.T) {
	t.Parallel()
	f := newWorkspaceReuseFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	owner := f.user(t, f.org, f.other)
	sharer := f.user(t, f.org)
	group := dbgen.Group(t, f.db, database.Group{OrganizationID: f.org.ID})
	dbgen.GroupMember(t, f.db, database.GroupMemberTable{GroupID: group.ID, UserID: owner.ID})

	owned := f.workspace(t, owner, f.base, "owned", database.WorkspaceTable{})
	byUser := f.workspace(t, sharer, f.base, "by-user", database.WorkspaceTable{
		UserACL: database.WorkspaceACL{owner.ID.String(): useWorkspace},
	})
	byGroup := f.workspace(t, sharer, f.gpu, "by-group", database.WorkspaceTable{
		GroupACL: database.WorkspaceACL{group.ID.String(): useWorkspace},
	})
	readOnly := f.workspace(t, sharer, f.base, "read-only", database.WorkspaceTable{
		UserACL: database.WorkspaceACL{owner.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}},
	})
	notShared := f.workspace(t, sharer, f.base, "not-shared", database.WorkspaceTable{})
	otherOrg := f.workspace(t, owner, f.elsewhere, "other-org", database.WorkspaceTable{})
	dormant := f.workspace(t, owner, f.base, "dormant", database.WorkspaceTable{
		DormantAt: sql.NullTime{Time: time.Now(), Valid: true},
	})
	deleted := f.workspace(t, owner, f.base, "deleted", database.WorkspaceTable{Deleted: true})
	deleting := dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{
		OwnerID: owner.ID, OrganizationID: f.org.ID, TemplateID: f.base.ID, Name: "deleting",
	}).Seed(database.WorkspaceBuild{Transition: database.WorkspaceTransitionDelete}).Pending().Do().Workspace

	reuse := f.reuse(owner, nil)
	chat := f.chat(t, owner, uuid.NullUUID{})

	result := runListWorkspaces(ctx, t, reuse, chat, "")
	require.ElementsMatch(t, []string{"owned", "by-user", "by-group"}, listedNames(result.Workspaces))
	require.Equal(t, 3, result.Count)
	require.Equal(t, chattool.NextStepReuseChoose, result.NextStep)
	require.Empty(t, result.ProjectHint)
	for _, w := range result.Workspaces {
		require.Equal(t, "running", w.Status, w.Name)
		require.Empty(t, w.Unavailable, w.Name)
		switch w.Name {
		case "owned":
			require.False(t, w.Shared)
			require.Equal(t, owner.Username, w.OwnerUsername)
			require.Equal(t, "base", w.TemplateName)
		case "by-group":
			require.True(t, w.Shared)
			require.Equal(t, sharer.Username, w.OwnerUsername)
			require.Equal(t, "gpu", w.TemplateName)
		}
	}

	for _, workspace := range []database.WorkspaceTable{owned, byUser, byGroup} {
		got, err := reuse.Eligible(ctx, workspace.ID)
		require.NoError(t, err, workspace.Name)
		require.Equal(t, workspace.ID, got.ID)
	}
	for _, tc := range []struct {
		workspace database.WorkspaceTable
		reason    string
	}{
		{readOnly, "the chat owner cannot connect to it"},
		{otherOrg, "in a different organization"},
		{dormant, "it is dormant"},
		{deleting, "it is being deleted"},
	} {
		_, err := reuse.Eligible(ctx, tc.workspace.ID)
		require.ErrorContains(t, err, tc.reason, tc.workspace.Name)
		require.ErrorContains(t, err, tc.workspace.Name)
	}
	// The owner cannot see these, so the error names nothing about them.
	for _, workspace := range []database.WorkspaceTable{notShared, deleted} {
		_, err := reuse.Eligible(ctx, workspace.ID)
		require.ErrorIs(t, err, chattool.ErrWorkspaceNotEligible, workspace.Name)
	}
	_, err := reuse.Eligible(ctx, uuid.New())
	require.ErrorIs(t, err, chattool.ErrWorkspaceNotEligible)

	// A named workspace the chat cannot use is explained, not offered.
	result = runListWorkspaces(ctx, t, reuse, chat, "read-only")
	require.Equal(t, string(chattool.WorkspaceMatchNone), result.Match)
	require.Empty(t, result.MatchingWorkspaceIDs)
	require.Equal(t, []string{"read-only"}, listedNames(result.Unavailable))
	require.Equal(t, "the chat owner cannot connect to it", result.Unavailable[0].Unavailable)
	require.Equal(t, chattool.NextStepReuseUnavailable, result.NextStep)

	result = runListWorkspaces(ctx, t, reuse, chat, "not-shared")
	require.Equal(t, string(chattool.WorkspaceMatchNone), result.Match)
	require.Empty(t, result.Unavailable)
}

func TestWorkspaceReuseChangedPermissions(t *testing.T) {
	t.Parallel()
	f := newWorkspaceReuseFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	owner := f.user(t, f.org)
	sharer := f.user(t, f.org)
	shared := f.workspace(t, sharer, f.base, "shared", database.WorkspaceTable{
		UserACL: database.WorkspaceACL{owner.ID.String(): useWorkspace},
	})
	reuse := f.reuse(owner, nil)
	chat := f.chat(t, owner, uuid.NullUUID{})

	_, err := reuse.Eligible(ctx, shared.ID)
	require.NoError(t, err)
	require.Equal(t, 1, runListWorkspaces(ctx, t, reuse, chat, "").Count)

	f.setACL(ctx, t, shared, database.WorkspaceACL{owner.ID.String(): {Permissions: []policy.Action{policy.ActionRead}}})
	_, err = reuse.Eligible(ctx, shared.ID)
	require.ErrorContains(t, err, "cannot connect")
	result := runListWorkspaces(ctx, t, reuse, chat, "")
	require.Zero(t, result.Count)
	require.Equal(t, chattool.NextStepReuseNone, result.NextStep)

	f.setACL(ctx, t, shared, database.WorkspaceACL{})
	_, err = reuse.Eligible(ctx, shared.ID)
	require.ErrorIs(t, err, chattool.ErrWorkspaceNotEligible)

	f.setACL(ctx, t, shared, database.WorkspaceACL{owner.ID.String(): useWorkspace})
	_, err = reuse.Eligible(ctx, shared.ID)
	require.NoError(t, err)
}

func TestWorkspaceReuseAdminNotWidened(t *testing.T) {
	t.Parallel()
	f := newWorkspaceReuseFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	admin := f.userWithRoles(t, []string{rbac.RoleOwner().String()}, f.org)
	member := f.user(t, f.org)
	theirs := f.workspace(t, member, f.base, "theirs", database.WorkspaceTable{})
	mine := f.workspace(t, admin, f.base, "mine", database.WorkspaceTable{})
	reuse := f.reuse(admin, nil)

	result := runListWorkspaces(ctx, t, reuse, f.chat(t, admin, uuid.NullUUID{}), "")
	require.Equal(t, []string{"mine"}, listedNames(result.Workspaces))
	_, err := reuse.Eligible(ctx, mine.ID)
	require.NoError(t, err)
	_, err = reuse.Eligible(ctx, theirs.ID)
	require.ErrorIs(t, err, chattool.ErrWorkspaceNotEligible)
}

func TestWorkspaceReuseProjectPolicy(t *testing.T) {
	t.Parallel()
	f := newWorkspaceReuseFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	owner := f.user(t, f.org)
	project := dbgen.ChatProject(t, f.db, database.ChatProject{
		OrganizationID:    f.org.ID,
		OwnerID:           owner.ID,
		LimitTemplates:    true,
		DefaultTemplateID: uuid.NullUUID{UUID: f.base.ID, Valid: true},
	})
	dbgen.ChatProjectTemplate(t, f.db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: f.base.ID, CreatedBy: owner.ID})
	var usable atomic.Bool
	usable.Store(true)
	load := func(ctx context.Context) (chattool.TemplatePolicy, error) {
		current, err := f.db.GetChatProjectByID(ctx, project.ID)
		if err != nil {
			return chattool.TemplatePolicy{}, err
		}
		if !usable.Load() {
			return chattool.UnusableTemplatePolicy(current), nil
		}
		return chattool.LoadTemplatePolicy(ctx, f.authzDB, current, owner.ID)
	}
	reuse := f.reuse(owner, load)
	chat := f.chat(t, owner, uuid.NullUUID{})

	// With no workspace at all, the project default is no reason to create
	// one without telling the user.
	result := runListWorkspaces(ctx, t, reuse, chat, "")
	require.Zero(t, result.Count)
	require.NotEmpty(t, result.ProjectHint)
	require.Equal(t, chattool.NextStepReuseNone, result.NextStep)

	onBase := f.workspace(t, owner, f.base, "on-base", database.WorkspaceTable{})
	onGPU := f.workspace(t, owner, f.gpu, "on-gpu", database.WorkspaceTable{})

	result = runListWorkspaces(ctx, t, reuse, chat, "")
	require.Equal(t, []string{"on-base"}, listedNames(result.Workspaces))
	require.True(t, result.Workspaces[0].ProjectDefaultTemplate)
	require.Contains(t, result.ProjectHint, "not a reason to create a workspace")
	require.Equal(t, chattool.NextStepReuseChoose, result.NextStep)

	result = runListWorkspaces(ctx, t, reuse, chat, "on-base")
	require.Equal(t, string(chattool.WorkspaceMatchUnique), result.Match)
	require.Equal(t, workspaceIDStrings(onBase), result.MatchingWorkspaceIDs)
	require.Equal(t, chattool.NextStepReuseUnique, result.NextStep)

	// A workspace the project instructions name but the project does not
	// allow is explained, and no workspace is created in its place.
	result = runListWorkspaces(ctx, t, reuse, chat, "on-gpu")
	require.Equal(t, string(chattool.WorkspaceMatchNone), result.Match)
	require.Equal(t, []string{"on-gpu"}, listedNames(result.Unavailable))
	require.Equal(t, "this chat's project does not allow its template", result.Unavailable[0].Unavailable)
	require.Equal(t, chattool.NextStepReuseUnavailable, result.NextStep)
	require.Contains(t, result.NextStep, "ask before you create")
	_, err := reuse.Eligible(ctx, onGPU.ID)
	require.ErrorContains(t, err, "does not allow its template")

	// The policy is read on every call, so a change applies at once.
	dbgen.ChatProjectTemplate(t, f.db, database.ChatProjectTemplate{ProjectID: project.ID, TemplateID: f.gpu.ID, CreatedBy: owner.ID})
	_, err = reuse.Eligible(ctx, onGPU.ID)
	require.NoError(t, err)
	result = runListWorkspaces(ctx, t, reuse, chat, "on-")
	require.Equal(t, string(chattool.WorkspaceMatchAmbiguous), result.Match)
	require.ElementsMatch(t, workspaceIDStrings(onBase, onGPU), result.MatchingWorkspaceIDs)
	require.Equal(t, chattool.NextStepReuseAmbiguous, result.NextStep)

	// An owner who loses the project keeps none of its templates.
	usable.Store(false)
	_, err = reuse.Eligible(ctx, onBase.ID)
	require.ErrorContains(t, err, "can no longer use the project")
	result = runListWorkspaces(ctx, t, reuse, chat, "")
	require.Zero(t, result.Count)

	usable.Store(true)
	_, err = f.db.UpdateChatProjectByID(ctx, database.UpdateChatProjectByIDParams{
		ID:             project.ID,
		Name:           project.Name,
		LimitTemplates: sql.NullBool{Bool: false, Valid: true},
	})
	require.NoError(t, err)
	result = runListWorkspaces(ctx, t, reuse, chat, "")
	require.Equal(t, 2, result.Count)
}

func TestListWorkspacesQuery(t *testing.T) {
	t.Parallel()
	f := newWorkspaceReuseFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	owner := f.user(t, f.org)
	api := f.workspace(t, owner, f.base, "api", database.WorkspaceTable{})
	staging := f.workspace(t, owner, f.base, "api-staging", database.WorkspaceTable{})
	web := f.workspace(t, owner, f.gpu, "web", database.WorkspaceTable{})
	reuse := f.reuse(owner, nil)
	chat := f.chat(t, owner, uuid.NullUUID{})

	for _, tc := range []struct {
		query string
		match chattool.WorkspaceMatch
		want  []database.WorkspaceTable
	}{
		// An exact name wins over names that contain it.
		{"api", chattool.WorkspaceMatchUnique, []database.WorkspaceTable{api}},
		{"API-Staging", chattool.WorkspaceMatchUnique, []database.WorkspaceTable{staging}},
		{owner.Username + "/web", chattool.WorkspaceMatchUnique, []database.WorkspaceTable{web}},
		{"ap", chattool.WorkspaceMatchAmbiguous, []database.WorkspaceTable{api, staging}},
		{owner.Username, chattool.WorkspaceMatchAmbiguous, []database.WorkspaceTable{api, staging, web}},
		{"gpu", chattool.WorkspaceMatchUnique, []database.WorkspaceTable{web}},
		{"missing", chattool.WorkspaceMatchNone, nil},
	} {
		result := runListWorkspaces(ctx, t, reuse, chat, tc.query)
		require.Equal(t, string(tc.match), result.Match, tc.query)
		require.ElementsMatch(t, workspaceIDStrings(tc.want...), result.MatchingWorkspaceIDs, tc.query)
		require.Equal(t, 3, result.Count, tc.query)
		require.Empty(t, result.Unavailable, tc.query)
	}
}

func TestListWorkspacesBoundChat(t *testing.T) {
	t.Parallel()
	f := newWorkspaceReuseFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	owner := f.user(t, f.org)
	bound := f.workspace(t, owner, f.base, "bound", database.WorkspaceTable{})
	f.workspace(t, owner, f.base, "spare", database.WorkspaceTable{})
	chat := f.chat(t, owner, uuid.NullUUID{UUID: bound.ID, Valid: true})

	result := runListWorkspaces(ctx, t, f.reuse(owner, nil), chat, "spare")
	require.Equal(t, bound.ID.String(), result.CurrentWorkspaceID)
	require.Equal(t, string(chattool.WorkspaceMatchUnique), result.Match)
	require.Equal(t, chattool.NextStepWorkspaceBound, result.NextStep)
}
