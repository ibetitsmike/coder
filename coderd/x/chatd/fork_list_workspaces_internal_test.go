//go:build linux

package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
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
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
)

// listWorkspacesFixture is a server that enforces the permissions of the
// chat owner, with a sharer in the same organization.
type listWorkspacesFixture struct {
	*isolationFixture
	sharer database.User
	base   database.Template
	turn   forkToolsOption
}

func newListWorkspacesFixture(t *testing.T) listWorkspacesFixture {
	f := listWorkspacesFixture{isolationFixture: newIsolationFixture(t, codersdk.Experiments{codersdk.ExperimentForkWorkspaceReuse, codersdk.ExperimentForkProjectTemplates})}
	authz := rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry())
	f.server.db = dbauthz.New(f.db, authz, slogtest.Make(t, nil), nil)
	f.server.forkMayUpload = forkTestMayUpload(authz)
	f.sharer = f.member(t, database.User{Username: "sharer"})
	f.base = seedForkTemplate(t, f.db, database.Template{OrganizationID: f.org.ID, CreatedBy: f.user.ID, Name: "base"})
	return f
}

// forkTestMayUpload is the SSH check that coderd gives the server.
func forkTestMayUpload(authz rbac.Authorizer) func(context.Context, database.Workspace) bool {
	return func(ctx context.Context, workspace database.Workspace) bool {
		actor, ok := dbauthz.ActorFromContext(ctx)
		return ok && authz.Authorize(ctx, actor, policy.ActionSSH, workspace.RBACObject()) == nil
	}
}

func (f listWorkspacesFixture) member(t *testing.T, seed database.User) database.User {
	user := dbgen.User(t, f.db, seed)
	dbgen.OrganizationMember(t, f.db, database.OrganizationMember{UserID: user.ID, OrganizationID: f.org.ID})
	return user
}

// workspace creates a running workspace of the chat owner from the template
// base, unless seed says otherwise.
func (f listWorkspacesFixture) workspace(t *testing.T, name string, seed database.WorkspaceTable) database.WorkspaceTable {
	seed.Name = name
	if seed.OwnerID == uuid.Nil {
		seed.OwnerID = f.user.ID
	}
	if seed.TemplateID == uuid.Nil {
		seed.TemplateID, seed.OrganizationID = f.base.ID, f.org.ID
	}
	return dbfake.WorkspaceBuild(t, f.db, seed).Do().Workspace
}

func (f listWorkspacesFixture) list(t *testing.T, chat database.Chat, query string) (string, forkListWorkspacesResult) {
	input, err := json.Marshal(forkListWorkspacesArgs{Query: query})
	require.NoError(t, err)
	resp, err := f.server.listWorkspacesTool(chat).Run(chatdTestContext(t), fantasy.ToolCall{ID: "call", Input: string(input)})
	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	var result forkListWorkspacesResult
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &result))
	return resp.Content, result
}

func listedNames(result forkListWorkspacesResult) []string {
	names := []string{}
	for _, w := range result.Workspaces {
		names = append(names, w.Owner+"/"+w.Name)
	}
	return names
}

// refusedList is the whole result for a query that names a refused workspace,
// so a refusal cannot tell more than its match.
func refusedList(match, next string) string {
	return fmt.Sprintf(`{"workspaces":[],"complete":true,"match":%q,"next_step":%q}`, match, next)
}

// TestForkListWorkspacesRules has one workspace per rule.
func TestForkListWorkspacesRules(t *testing.T) {
	t.Parallel()
	f := newListWorkspacesFixture(t)
	other := dbgen.Organization(t, f.db, database.Organization{})
	dbgen.OrganizationMember(t, f.db, database.OrganizationMember{UserID: f.user.ID, OrganizationID: other.ID})
	template := func(name string, seed database.Template) database.WorkspaceTable {
		if seed.OrganizationID == uuid.Nil {
			seed.OrganizationID = f.org.ID
		}
		seed.CreatedBy, seed.Name = f.user.ID, name
		seed.ActiveVersionID = dbgen.TemplateVersion(t, f.db, database.TemplateVersion{OrganizationID: seed.OrganizationID, CreatedBy: f.user.ID}).ID
		return database.WorkspaceTable{TemplateID: dbgen.Template(t, f.db, seed).ID, OrganizationID: seed.OrganizationID}
	}
	group := dbgen.Group(t, f.db, database.Group{OrganizationID: f.org.ID})
	dbgen.GroupMember(t, f.db, database.GroupMemberTable{GroupID: group.ID, UserID: f.user.ID})
	use := database.WorkspaceACLEntry{Permissions: []policy.Action{policy.ActionRead, policy.ActionSSH}}
	readOnly := database.WorkspaceACLEntry{Permissions: []policy.Action{policy.ActionRead}}
	noAgents := template("noagents", database.Template{})
	hidden := template("hidden", database.Template{AgentsAllowed: true, GroupACL: database.TemplateACL{}})
	chat := dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: f.user.ID, LastModelConfigID: f.model.ID})

	f.workspace(t, "ws-owned", database.WorkspaceTable{})
	f.workspace(t, "ws-by-user", database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: database.WorkspaceACL{f.user.ID.String(): use}})
	f.workspace(t, "ws-by-group", database.WorkspaceTable{OwnerID: f.sharer.ID, GroupACL: database.WorkspaceACL{group.ID.String(): use}})
	f.workspace(t, "ws-read-only", database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: database.WorkspaceACL{f.user.ID.String(): readOnly}})
	f.workspace(t, "ws-not-given", database.WorkspaceTable{OwnerID: f.sharer.ID})
	f.workspace(t, "ws-dormant", database.WorkspaceTable{DormantAt: sql.NullTime{Time: time.Now(), Valid: true}})
	f.workspace(t, "ws-deleted", database.WorkspaceTable{Deleted: true})
	dbfake.WorkspaceBuild(t, f.db, database.WorkspaceTable{Name: "ws-deleting", OwnerID: f.user.ID, OrganizationID: f.org.ID, TemplateID: f.base.ID}).
		Seed(database.WorkspaceBuild{Transition: database.WorkspaceTransitionDelete}).Pending().Do()
	f.workspace(t, "ws-other-org", template("elsewhere", database.Template{AgentsAllowed: true, OrganizationID: other.ID}))
	f.workspace(t, "ws-no-agents", noAgents)
	f.workspace(t, "ws-hidden", hidden)

	raw, result := f.list(t, chat, "")
	require.Equal(t, []string{f.user.Username + "/ws-owned", "sharer/ws-by-group", "sharer/ws-by-user"}, listedNames(result))
	require.True(t, result.Complete)
	require.Equal(t, forkWorkspaceNextChoose, result.NextStep)
	require.Equal(t, 3, strings.Count(raw, `"ws-`), "nothing about a refused workspace")
	require.Equal(t, []bool{false, true, true}, []bool{result.Workspaces[0].Shared, result.Workspaces[1].Shared, result.Workspaces[2].Shared})
	require.Equal(t, "base", result.Workspaces[0].Template)
	require.Equal(t, codersdk.WorkspaceStatusRunning, result.Workspaces[0].Status)

	// A refusal of a workspace that the owner can see says only that. Any
	// other one is no match, as a name that does not exist.
	unavailable := refusedList(forkWorkspaceMatchUnavailable, forkWorkspaceNextUnavailable)
	none := refusedList(forkWorkspaceMatchNone, forkWorkspaceNextNone)
	for query, want := range map[string]string{
		"ws-read-only": unavailable, "sharer/ws-read-only": unavailable, "ws-dormant": unavailable, "ws-deleting": unavailable,
		"ws-no-agents": unavailable, "ws-hidden": unavailable,
		"ws-not-given": none, "sharer/ws-not-given": none, "ws-deleted": none, "ws-other-org": none, "ws-missing": none, "elsewhere": none,
		"ws-dorm": none, // Part of a refused name.
	} {
		raw, _ := f.list(t, chat, query)
		require.Equal(t, want, raw, query)
	}

	// The project of a chat can allow fewer templates.
	f.workspace(t, "ws-outside", template("outside", database.Template{AgentsAllowed: true}))
	_, result = f.list(t, chat, "ws-outside")
	require.Equal(t, forkWorkspaceMatchUnique, result.Match)
	project := seedForkTemplateProject(t, f.db, database.ChatProject{OrganizationID: f.org.ID, OwnerID: f.user.ID, LimitTemplates: true}, uuid.Nil, f.base)
	chat = dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: f.user.ID, LastModelConfigID: f.model.ID, ProjectID: project})
	raw, _ = f.list(t, chat, "ws-outside")
	require.Equal(t, unavailable, raw)

	// An administrator can read and use every workspace, and gets no longer list.
	admin := f.member(t, database.User{RBACRoles: []string{rbac.RoleOwner().String()}})
	chat = dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: admin.ID, LastModelConfigID: f.model.ID})
	raw, _ = f.list(t, chat, "")
	require.Equal(t, fmt.Sprintf(`{"workspaces":[],"complete":true,"next_step":%q}`, forkWorkspaceNextEmpty), raw)
	raw, _ = f.list(t, chat, "ws-owned")
	require.Equal(t, none, raw)
	f.workspace(t, "ws-admin", database.WorkspaceTable{OwnerID: admin.ID})
	_, result = f.list(t, chat, "")
	require.Equal(t, []string{admin.Username + "/ws-admin"}, listedNames(result))
}

func TestForkListWorkspacesMatch(t *testing.T) {
	t.Parallel()
	f := newListWorkspacesFixture(t)
	chat := dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: f.user.ID, LastModelConfigID: f.model.ID})
	use := database.WorkspaceACL{f.user.ID.String(): {Permissions: []policy.Action{policy.ActionRead, policy.ActionSSH}}}
	dormant := sql.NullTime{Time: time.Now(), Valid: true}
	f.workspace(t, "api", database.WorkspaceTable{})
	f.workspace(t, "api-staging", database.WorkspaceTable{})
	refused := f.workspace(t, "db", database.WorkspaceTable{DormantAt: dormant})
	f.workspace(t, "db", database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: use})
	f.workspace(t, "web", database.WorkspaceTable{})
	f.workspace(t, "web", database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: use})
	f.workspace(t, "job", database.WorkspaceTable{DormantAt: dormant})
	f.workspace(t, "job-next", database.WorkspaceTable{})
	me := f.user.Username + "/"

	for _, tc := range []struct {
		query, match, next string
		want               []string
	}{
		// An exact name wins over names that contain it.
		{"api", forkWorkspaceMatchUnique, forkWorkspaceNextUnique, []string{me + "api"}},
		{"API", forkWorkspaceMatchUnique, forkWorkspaceNextUnique, []string{me + "api"}},
		{" API-Staging ", forkWorkspaceMatchUnique, forkWorkspaceNextUnique, []string{me + "api-staging"}},
		{strings.ToUpper(me) + "api", forkWorkspaceMatchUnique, forkWorkspaceNextUnique, []string{me + "api"}},
		{"stag", forkWorkspaceMatchUnique, forkWorkspaceNextUnique, []string{me + "api-staging"}},
		{"ap", forkWorkspaceMatchAmbiguous, forkWorkspaceNextAmbiguous, []string{me + "api", me + "api-staging"}},
		{"web", forkWorkspaceMatchAmbiguous, forkWorkspaceNextAmbiguous, []string{me + "web", "sharer/web"}},
		{"sharer/web", forkWorkspaceMatchUnique, forkWorkspaceNextUnique, []string{"sharer/web"}},
		// The usable one may not be the one meant.
		{"db", forkWorkspaceMatchNeedsOwner, forkWorkspaceNextNeedsOwner, []string{"sharer/db"}},
		{"sharer/db", forkWorkspaceMatchUnique, forkWorkspaceNextUnique, []string{"sharer/db"}},
		{me + "db", forkWorkspaceMatchUnavailable, forkWorkspaceNextUnavailable, []string{}},
		// A similar name does not take the place of a refused one.
		{"job", forkWorkspaceMatchUnavailable, forkWorkspaceNextUnavailable, []string{}},
		{"missing", forkWorkspaceMatchNone, forkWorkspaceNextNone, []string{}},
	} {
		raw, result := f.list(t, chat, tc.query)
		require.Equal(t, tc.want, listedNames(result), tc.query)
		// The refused one stays hidden beside a usable one of the same name.
		require.NotContains(t, raw, refused.ID.String(), tc.query)
		require.Equal(t, strings.Contains(strings.Join(tc.want, " "), me), strings.Contains(raw, f.user.Username), tc.query)
		require.Equal(t, []string{tc.match, tc.next}, []string{result.Match, result.NextStep}, tc.query)
		require.True(t, result.Complete, tc.query)
		// The workspace picker of a chat has no shared workspaces, so no text
		// sends the user there.
		require.NotContains(t, strings.ToLower(raw), "attach workspace", tc.query)
		if tc.match == forkWorkspaceMatchUnique || tc.match == forkWorkspaceMatchAmbiguous {
			require.Contains(t, result.NextStep, requestWorkspaceToolName, tc.query)
		}
	}
}

func TestForkListWorkspacesLimits(t *testing.T) {
	t.Parallel()
	f := newListWorkspacesFixture(t)
	chat := dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: f.user.ID, LastModelConfigID: f.model.ID})
	check := func(query string, shown int, complete bool, match, next string) {
		t.Helper()
		_, result := f.list(t, chat, query)
		require.Len(t, result.Workspaces, shown)
		require.Equal(t, complete, result.Complete)
		require.Equal(t, []string{match, next}, []string{result.Match, result.NextStep})
	}
	for i := range 25 {
		f.workspace(t, fmt.Sprintf("mine-%d", i), database.WorkspaceTable{})
	}
	check("", 25, true, "", forkWorkspaceNextChoose)
	f.workspace(t, "mine-last", database.WorkspaceTable{})
	check("", 25, false, "", forkWorkspaceNextPartial)
	check("mine", 25, false, forkWorkspaceMatchIncomplete, forkWorkspaceNextNarrow)
	check("mine-last", 1, true, forkWorkspaceMatchUnique, forkWorkspaceNextUnique)

	// The server reads 100. More than that never counts as none.
	admin := f.member(t, database.User{RBACRoles: []string{rbac.RoleOwner().String()}})
	read := database.WorkspaceACLEntry{Permissions: []policy.Action{policy.ActionRead}}
	readOnly := database.WorkspaceACL{f.user.ID.String(): read, admin.ID.String(): read}
	for i := range 100 {
		f.workspace(t, fmt.Sprintf("a-theirs-%d", i), database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: readOnly})
	}
	check("theirs", 0, true, forkWorkspaceMatchNone, forkWorkspaceNextNone)
	f.workspace(t, "a-theirs-last", database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: readOnly})
	check("theirs", 0, false, forkWorkspaceMatchIncomplete, forkWorkspaceNextNarrow)

	// The exact owner/name is found behind more than 100 matches, and only
	// when the owner was given it.
	f.workspace(t, "theirs", database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: database.WorkspaceACL{f.user.ID.String(): {Permissions: []policy.Action{policy.ActionRead, policy.ActionSSH}}}})
	f.workspace(t, "e", database.WorkspaceTable{OwnerID: f.sharer.ID})
	check("theirs", 0, false, forkWorkspaceMatchIncomplete, forkWorkspaceNextNarrow)
	check("sharer/Theirs", 1, true, forkWorkspaceMatchUnique, forkWorkspaceNextUnique)
	check("sharer/e", 0, false, forkWorkspaceMatchIncomplete, forkWorkspaceNextNarrow)
	check("sharer/a-theirs-last", 0, true, forkWorkspaceMatchUnavailable, forkWorkspaceNextUnavailable)
	chat = dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: admin.ID, LastModelConfigID: f.model.ID})
	check("sharer/e", 25, false, forkWorkspaceMatchIncomplete, forkWorkspaceNextNarrow) // The admin has SSH access, but was not given it.
}

// TestForkListWorkspacesChanges reads everything again on every call.
func TestForkListWorkspacesChanges(t *testing.T) {
	t.Parallel()
	f := newListWorkspacesFixture(t)
	ctx := chatdTestContext(t)
	project := seedForkTemplateProject(t, f.db, database.ChatProject{OrganizationID: f.org.ID, OwnerID: f.user.ID, LimitTemplates: true}, uuid.Nil, f.base)
	chat := dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: f.user.ID, LastModelConfigID: f.model.ID, ProjectID: project})
	share := func(actions ...policy.Action) database.WorkspaceACL {
		return database.WorkspaceACL{f.user.ID.String(): {Permissions: actions}}
	}
	shared := f.workspace(t, "shared", database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: share(policy.ActionRead, policy.ActionSSH)})
	mine := f.workspace(t, "mine", database.WorkspaceTable{})
	names := func() []string {
		_, result := f.list(t, chat, "")
		require.Nil(t, result.CurrentWorkspaceID)
		return listedNames(result)
	}
	require.Equal(t, []string{f.user.Username + "/mine", "sharer/shared"}, names())
	require.NoError(t, f.db.UpdateWorkspaceACLByID(ctx, database.UpdateWorkspaceACLByIDParams{ID: shared.ID, UserACL: share(policy.ActionRead), GroupACL: database.WorkspaceACL{}}))
	require.Equal(t, []string{f.user.Username + "/mine"}, names())
	_, err := f.db.DeleteChatProjectTemplate(ctx, database.DeleteChatProjectTemplateParams{ProjectID: project.UUID, TemplateID: f.base.ID})
	require.NoError(t, err)
	require.Empty(t, names())

	// The turn can bind a workspace after it read the chat. A deleted one
	// does not count.
	_, err = f.db.UpdateChatWorkspaceBinding(ctx, database.UpdateChatWorkspaceBindingParams{ID: chat.ID, WorkspaceID: uuid.NullUUID{UUID: mine.ID, Valid: true}})
	require.NoError(t, err)
	_, result := f.list(t, chat, "mine")
	require.Equal(t, &mine.ID, result.CurrentWorkspaceID)
	require.Equal(t, forkWorkspaceNextBound, result.NextStep)
	require.NoError(t, f.db.UpdateWorkspaceDeletedByID(ctx, database.UpdateWorkspaceDeletedByIDParams{ID: mine.ID, Deleted: true}))
	require.Empty(t, names())

	// A project that cannot be read lists nothing.
	f.server.db = failingProjectStore{f.server.db}
	resp, err := f.server.listWorkspacesTool(chat).Run(ctx, fantasy.ToolCall{Input: "{}"})
	require.NoError(t, err)
	require.Equal(t, fantasy.NewTextErrorResponse(errForkTemplatePolicy.Error()), resp)
}

func TestForkListWorkspacesTool(t *testing.T) {
	t.Parallel()
	f := newListWorkspacesFixture(t)
	root := dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.org.ID, OwnerID: f.user.ID, LastModelConfigID: f.model.ID})
	child, explore := root, root
	child.ParentChatID = uuid.NullUUID{UUID: root.ID, Valid: true}
	explore.Mode = database.NullChatMode{ChatMode: database.ChatModeExplore, Valid: true}
	names := func(tools []fantasy.AgentTool) (names []string) {
		for _, tool := range tools {
			if name := tool.Info().Name; name == listWorkspacesToolName || name == requestWorkspaceToolName {
				names = append(names, name)
			}
		}
		return names
	}
	offered := func(chat database.Chat) []string {
		tools, err := f.server.appendForkTools(chatdTestContext(t), nil, chat, chat.LastModelConfigID)
		require.NoError(t, err)
		plan := database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}
		require.Equal(t, names(tools), names(filterToolsForTurn(tools, plan, chat.ParentChatID, nil)), "plan mode has them too")
		return names(tools)
	}
	require.Equal(t, []string{listWorkspacesToolName, requestWorkspaceToolName}, offered(root))
	require.Empty(t, offered(child))
	require.Empty(t, offered(explore))
	f.server.experiments = codersdk.Experiments{codersdk.ExperimentForkProjectTemplates}
	require.Empty(t, offered(root))
}

// TestForkListWorkspacesNoWorkspace runs the command in a chat without a
// workspace, which has no shell, with the experiment on and off.
func TestForkListWorkspacesNoWorkspace(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprint(on), func(t *testing.T) {
			t.Parallel()
			experiments := codersdk.Experiments{codersdk.ExperimentForkProjectTemplates}
			if on {
				experiments = append(experiments, codersdk.ExperimentForkWorkspaceReuse)
			}
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				authz: true, control: forkCLIControlScope(), experiments: experiments,
				steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool list"), forkCLIBashStep(t, "coder tool list_workspaces --query box")},
				setup: func(server *Server, db database.Store, user database.User, org database.Organization) {
					server.forkMayUpload = func(context.Context, database.Workspace) bool { return true }
					template := seedForkTemplate(t, db, database.Template{OrganizationID: org.ID, CreatedBy: user.ID})
					dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{Name: "unused-box", OwnerID: user.ID, OrganizationID: org.ID, TemplateID: template.ID}).Do()
				},
			})
			f.wait(t, database.ChatStatusWaiting)
			streams := f.streams()
			require.Len(t, streams, 3)
			require.NotContains(t, promptLoadRequestText(t, streams[0]), listWorkspacesToolName, "the prompt text is the same")
			require.Equal(t, on, strings.Contains(promptLoadRequestText(t, streams[1]), listWorkspacesToolName))
			require.Equal(t, on, strings.Contains(promptLoadRequestText(t, streams[2]), "unused-box"))
		})
	}
}

// TestForkCLIE2EListWorkspaces calls the tool in a chat with a real agent. A
// script does not get the list.
func TestForkCLIE2EListWorkspaces(t *testing.T) {
	t.Parallel()
	for _, script := range []bool{false, true} {
		t.Run(fmt.Sprint(script), func(t *testing.T) {
			t.Parallel()
			command := "coder tool list_workspaces"
			if script {
				command = forkCLIE2EClient(t, listWorkspacesToolName) + "; echo rc=$?"
			}
			f := newForkCLIE2E(t, forkCLIE2EOptions{
				production: true, chatOrg: true, experiments: codersdk.Experiments{codersdk.ExperimentForkWorkspaceReuse},
				steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
				configure: func(server *Server) {
					server.forkMayUpload = func(context.Context, database.Workspace) bool { return true }
				},
			})
			f.wait(t, database.ChatStatusWaiting)
			streams := f.streams()
			require.Len(t, streams, 2)
			text := promptLoadRequestText(t, streams[1])
			if script {
				require.Contains(t, text, "standalone_required: list_workspaces must be called on its own, not from a script")
				require.NotContains(t, text, "rc=0")
				require.NotContains(t, text, "current_workspace_id")
				return
			}
			require.Contains(t, text, `"current_workspace_id": "`+f.chat.WorkspaceID.UUID.String())
			require.Contains(t, text, forkWorkspaceNextBound)
		})
	}
}
