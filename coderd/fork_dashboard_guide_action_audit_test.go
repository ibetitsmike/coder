package coderd_test

// This file is fork code: it shows that each confirmed dashboard guide
// action of the fork-dashboard-guide experiment runs through the existing
// authorized endpoint, which writes its own audit entry next to the
// confirmation.

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/audit"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkDashboardGuideActionAudit(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	// The diff function records the url that the MCP server audit entry
	// tracks, so the test can show which url the action logged.
	auditor := audit.NewMockWithDiffFn(func(_, newVal any) audit.Map {
		cfg, ok := newVal.(database.MCPServerConfig)
		if !ok {
			return audit.Map{}
		}
		return audit.Map{"url": {New: cfg.Url}}
	})
	client, _, _ := newChatClientWithAPIAndDatabase(t, withChatWorkerDisabled, func(o *coderdtest.Options) {
		o.Auditor = auditor
		o.IncludeProvisionerDaemon = true
		o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkDashboardGuide))
	})
	owner := coderdtest.CreateFirstUser(t, client.Client)
	createChatModel(t, client)
	version := coderdtest.CreateTemplateVersion(t, client.Client, owner.OrganizationID, nil)
	coderdtest.AwaitTemplateVersionJobCompleted(t, client.Client, version.ID)
	template := coderdtest.CreateTemplate(t, client.Client, owner.OrganizationID, version.ID)

	// actionEntry returns the one audit entry that the action endpoint wrote
	// for the resource id.
	actionEntry := func(t *testing.T, resource database.ResourceType, id uuid.UUID) database.AuditLog {
		t.Helper()
		var found []database.AuditLog
		for _, log := range auditor.AuditLogs() {
			if log.ResourceType == resource && log.ResourceID == id && log.Action == database.AuditActionCreate {
				found = append(found, log)
			}
		}
		require.Len(t, found, 1)
		require.Equal(t, owner.UserID, found[0].UserID)
		require.Equal(t, owner.OrganizationID, found[0].OrganizationID)
		return found[0]
	}

	// Each guide confirms the exact target, then takes the action with
	// that target.
	require.NoError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
		GuideID:    codersdk.ForkDashboardGuideCreateWorkspace,
		TemplateID: template.ID,
		Name:       "guided-ws",
	}))
	workspace := coderdtest.CreateWorkspace(t, client.Client, template.ID, func(req *codersdk.CreateWorkspaceRequest) {
		req.Name = "guided-ws"
	})
	coderdtest.AwaitWorkspaceBuildJobCompleted(t, client.Client, workspace.LatestBuild.ID)

	require.NoError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
		GuideID: codersdk.ForkDashboardGuideStartChat,
	}))
	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID: owner.OrganizationID,
		Content:        []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "hello from the guide"}},
	})
	require.NoError(t, err)

	require.NoError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
		GuideID: codersdk.ForkDashboardGuideAddMCPServer,
		Name:    "Docs",
		URL:     forkGuideServerURL,
	}))
	server, err := client.CreateMCPServerConfig(ctx, owner.OrganizationID, codersdk.CreateMCPServerConfigRequest{
		DisplayName:   "Docs",
		Slug:          "docs",
		Transport:     "streamable_http",
		URL:           forkGuideServerURL,
		AuthType:      "none",
		Availability:  "default_off",
		Enabled:       true,
		ToolAllowList: []string{},
		ToolDenyList:  []string{},
	})
	require.NoError(t, err)

	confirmations := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
	require.Len(t, confirmations, 3)
	for _, entry := range confirmations {
		require.Equal(t, owner.UserID, entry.Log.UserID)
		require.Equal(t, int32(http.StatusNoContent), entry.Log.StatusCode)
		require.Equal(t, "false", entry.Details["executed"], "a confirmation never takes the action")
	}

	workspaceLog := actionEntry(t, database.ResourceTypeWorkspace, workspace.ID)
	require.Equal(t, string(codersdk.ForkDashboardGuideCreateWorkspace), confirmations[0].Operation)
	require.Equal(t, workspace.Name, confirmations[0].ResourceName)
	require.Equal(t, workspace.TemplateID.String(), confirmations[0].Details["template_id"])
	require.Equal(t, workspace.Name, workspaceLog.ResourceTarget)
	require.False(t, confirmations[0].Log.Time.After(workspaceLog.Time))

	chatLog := actionEntry(t, database.ResourceTypeChat, chat.ID)
	require.Equal(t, string(codersdk.ForkDashboardGuideStartChat), confirmations[1].Operation)
	require.Equal(t, int32(http.StatusCreated), chatLog.StatusCode)
	require.False(t, confirmations[1].Log.Time.After(chatLog.Time))

	serverLog := actionEntry(t, database.ResourceTypeMCPServerConfig, server.ID)
	require.Equal(t, string(codersdk.ForkDashboardGuideAddMCPServer), confirmations[2].Operation)
	require.Equal(t, server.DisplayName, confirmations[2].ResourceName)
	require.Equal(t, "https://mcp.example.com:8443", confirmations[2].Details["url_origin"])
	require.Equal(t, forkGuideServerURL, server.URL)
	require.Equal(t, int32(http.StatusCreated), serverLog.StatusCode)
	var serverDiff audit.Map
	require.NoError(t, json.Unmarshal(serverLog.Diff, &serverDiff))
	require.Equal(t, audit.Map{"url": {New: forkGuideServerURL}}, serverDiff, "the action logs only the confirmed url")
	require.False(t, confirmations[2].Log.Time.After(serverLog.Time))
}

// A confirmation grants nothing: the action endpoint checks the roles the
// user has when the action runs.
func TestForkDashboardGuideActionRechecksRoles(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	rawDB, ps := dbtestutil.NewDB(t)
	client, _, _ := newChatClientWithAPIAndDatabase(t, withChatWorkerDisabled, func(o *coderdtest.Options) {
		o.Database = rawDB
		o.Pubsub = ps
		o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkDashboardGuide))
	})
	owner := coderdtest.CreateFirstUser(t, client.Client)
	createChatModel(t, client)
	// New members get no agents access, so only the roles set below count.
	org, err := rawDB.GetOrganizationByID(ctx, owner.OrganizationID)
	require.NoError(t, err)
	_, err = rawDB.UpdateOrganization(ctx, database.UpdateOrganizationParams{
		ID:                    org.ID,
		UpdatedAt:             dbtime.Now(),
		Name:                  org.Name,
		DisplayName:           org.DisplayName,
		Description:           org.Description,
		Icon:                  org.Icon,
		DefaultOrgMemberRoles: []string{},
	})
	require.NoError(t, err)
	memberClientRaw, member := coderdtest.CreateAnotherUser(t, client.Client, owner.OrganizationID)
	memberClient := codersdk.NewExperimentalClient(memberClientRaw)
	setRoles := func(roles ...string) {
		t.Helper()
		_, err := client.UpdateOrganizationMemberRoles(ctx, owner.OrganizationID, member.ID.String(), codersdk.UpdateRoles{Roles: roles})
		require.NoError(t, err)
	}

	setRoles(codersdk.RoleAgentsAccess, codersdk.RoleOrganizationAdmin)
	require.NoError(t, memberClient.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
		GuideID: codersdk.ForkDashboardGuideStartChat,
	}))
	require.NoError(t, memberClient.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
		GuideID: codersdk.ForkDashboardGuideAddMCPServer,
		Name:    "Docs",
		URL:     forkGuideServerURL,
	}))

	// The roles go away between the confirmation and the action.
	setRoles()
	_, err = memberClient.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID: owner.OrganizationID,
		Content:        []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "hello from the guide"}},
	})
	requireSDKError(t, err, http.StatusForbidden)
	_, err = memberClient.CreateMCPServerConfig(ctx, owner.OrganizationID, codersdk.CreateMCPServerConfigRequest{
		DisplayName:   "Docs",
		Slug:          "docs",
		Transport:     "streamable_http",
		URL:           forkGuideServerURL,
		AuthType:      "none",
		Availability:  "default_off",
		Enabled:       true,
		ToolAllowList: []string{},
		ToolDenyList:  []string{},
	})
	requireSDKError(t, err, http.StatusForbidden)

	chats, err := rawDB.GetChats(ctx, database.GetChatsParams{})
	require.NoError(t, err)
	require.Empty(t, chats)
	servers, err := client.MCPServerConfigs(ctx, owner.OrganizationID)
	require.NoError(t, err)
	require.Empty(t, servers)
}
