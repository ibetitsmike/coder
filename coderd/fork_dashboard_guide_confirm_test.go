package coderd_test

// This file is fork code: it covers the dashboard guide confirm endpoint of
// the fork-dashboard-guide experiment.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/audit"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkGuideSecretURL marks every part of an MCP server URL after the host
// as a synthetic secret, so a test can tell that the audit kept only the
// origin and the guide refused the URL.
//
//nolint:gosec // The credentials are synthetic markers.
const forkGuideSecretURL = "https://synthetic-user:synthetic-password@mcp.example.com:8443/synthetic-path-secret/sse?token=synthetic-token#synthetic-fragment"

// forkGuideServerURL is an origin and a fixed path, the only URL form the
// guide adds.
const forkGuideServerURL = "https://mcp.example.com:8443/mcp"

func TestForkDashboardGuideConfirm(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, experiments ...codersdk.Experiment) (*codersdk.Client, database.Store, *audit.MockAuditor, codersdk.CreateFirstUserResponse) {
		t.Helper()
		auditor := audit.NewMock()
		db, ps := dbtestutil.NewDB(t)
		client := coderdtest.New(t, &coderdtest.Options{
			Database: db,
			Pubsub:   ps,
			Auditor:  auditor,
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				for _, experiment := range experiments {
					dv.Experiments = append(dv.Experiments, string(experiment))
				}
			}),
		})
		owner := coderdtest.CreateFirstUser(t, client)
		return client, db, auditor, owner
	}

	// newRolelessMember adds a member that has only the roles the test
	// gives it, with no default workspace or agents access.
	newRolelessMember := func(ctx context.Context, t *testing.T, client *codersdk.Client, db database.Store, orgID uuid.UUID) (*codersdk.Client, codersdk.User) {
		t.Helper()
		org, err := db.GetOrganizationByID(ctx, orgID)
		require.NoError(t, err)
		_, err = db.UpdateOrganization(ctx, database.UpdateOrganizationParams{
			ID:                    org.ID,
			UpdatedAt:             dbtime.Now(),
			Name:                  org.Name,
			DisplayName:           org.DisplayName,
			Description:           org.Description,
			Icon:                  org.Icon,
			DefaultOrgMemberRoles: []string{},
		})
		require.NoError(t, err)
		return coderdtest.CreateAnotherUser(t, client, orgID)
	}

	t.Run("Approves", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)
		template := dbgen.Template(t, db, database.Template{OrganizationID: owner.OrganizationID, CreatedBy: owner.UserID})

		require.NoError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID:    codersdk.ForkDashboardGuideCreateWorkspace,
			TemplateID: template.ID,
			Name:       "guided-ws",
		}))
		require.NoError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID: codersdk.ForkDashboardGuideStartChat,
		}))
		require.NoError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID: codersdk.ForkDashboardGuideAddMCPServer,
			Name:    "Docs",
			URL:     forkGuideServerURL,
		}))

		entries := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
		require.Len(t, entries, 3)
		require.Equal(t, string(codersdk.ForkDashboardGuideCreateWorkspace), entries[0].Operation)
		require.Equal(t, "guided-ws", entries[0].ResourceName)
		require.Equal(t, map[string]string{"executed": "false", "template_id": template.ID.String(), "template_name": template.Name}, entries[0].Details)
		require.Equal(t, string(codersdk.ForkDashboardGuideStartChat), entries[1].Operation)
		require.Equal(t, map[string]string{"executed": "false"}, entries[1].Details)
		require.Equal(t, string(codersdk.ForkDashboardGuideAddMCPServer), entries[2].Operation)
		require.Equal(t, "Docs", entries[2].ResourceName)
		require.Equal(t, map[string]string{"executed": "false", "url_origin": "https://mcp.example.com:8443"}, entries[2].Details)
		for _, entry := range entries {
			require.Equal(t, int32(http.StatusNoContent), entry.Log.StatusCode)
		}

		// A confirmation takes no action.
		workspaces, err := db.GetWorkspaces(ctx, database.GetWorkspacesParams{})
		require.NoError(t, err)
		require.Empty(t, workspaces)
		chats, err := db.GetChats(ctx, database.GetChatsParams{})
		require.NoError(t, err)
		require.Empty(t, chats)
		servers, err := client.MCPServerConfigs(ctx, owner.OrganizationID)
		require.NoError(t, err)
		require.Empty(t, servers)
	})

	t.Run("DeniesWithCurrentRoles", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)
		template := dbgen.Template(t, db, database.Template{OrganizationID: owner.OrganizationID, CreatedBy: owner.UserID})
		memberClient, member := newRolelessMember(ctx, t, client, db, owner.OrganizationID)

		err := memberClient.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID:    codersdk.ForkDashboardGuideCreateWorkspace,
			TemplateID: template.ID,
			Name:       "guided-ws",
		})
		requireSDKError(t, err, http.StatusForbidden)
		err = memberClient.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID: codersdk.ForkDashboardGuideAddMCPServer,
			Name:    "Docs",
			URL:     forkGuideServerURL,
		})
		requireSDKError(t, err, http.StatusForbidden)

		startChat := func() error {
			return memberClient.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
				GuideID: codersdk.ForkDashboardGuideStartChat,
			})
		}
		requireSDKError(t, startChat(), http.StatusForbidden)
		// Each confirmation checks the roles the user has now.
		setRoles := func(roles ...string) {
			t.Helper()
			_, err := client.UpdateOrganizationMemberRoles(ctx, owner.OrganizationID, member.ID.String(), codersdk.UpdateRoles{Roles: roles})
			require.NoError(t, err)
		}
		setRoles(codersdk.RoleAgentsAccess)
		require.NoError(t, startChat())
		setRoles()
		requireSDKError(t, startChat(), http.StatusForbidden)

		entries := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
		var statuses []int32
		for _, entry := range entries {
			require.Equal(t, member.ID, entry.Log.UserID)
			require.Equal(t, "false", entry.Details["executed"])
			statuses = append(statuses, entry.Log.StatusCode)
		}
		require.Equal(t, "https://mcp.example.com:8443", entries[1].Details["url_origin"])
		require.Equal(t, []int32{
			http.StatusForbidden, http.StatusForbidden, http.StatusForbidden,
			http.StatusNoContent, http.StatusForbidden,
		}, statuses)
	})

	t.Run("DeniesChatToNonMemberOwner", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, auditor, _ := setup(t, codersdk.ExperimentForkDashboardGuide)
		// The site owner can create a chat object in any organization, but
		// createChat still requires membership.
		other := dbgen.Organization(t, db, database.Organization{})

		err := client.ForkDashboardGuideConfirm(ctx, other.ID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID: codersdk.ForkDashboardGuideStartChat,
		})
		sdkErr := requireSDKError(t, err, http.StatusForbidden)
		require.Contains(t, sdkErr.Message, "not a member")

		entries := forkAuditEntries(t, auditor, other.ID, "dashboard_guide_confirmation")
		require.Len(t, entries, 1)
		require.Equal(t, string(codersdk.ForkDashboardGuideStartChat), entries[0].Operation)
		require.Equal(t, int32(http.StatusForbidden), entries[0].Log.StatusCode)
		require.Equal(t, "false", entries[0].Details["executed"])
	})

	t.Run("RejectsInvalidTargets", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)

		for _, tc := range []struct {
			req   codersdk.ForkDashboardGuideConfirmRequest
			field string
		}{
			{codersdk.ForkDashboardGuideConfirmRequest{GuideID: "delete_everything"}, "guide_id"},
			{codersdk.ForkDashboardGuideConfirmRequest{GuideID: codersdk.ForkDashboardGuideCreateWorkspace, Name: "guided-ws"}, "template_id"},
			{codersdk.ForkDashboardGuideConfirmRequest{GuideID: codersdk.ForkDashboardGuideCreateWorkspace, TemplateID: uuid.New(), Name: "Not a name"}, "name"},
			{codersdk.ForkDashboardGuideConfirmRequest{GuideID: codersdk.ForkDashboardGuideAddMCPServer, Name: " ", URL: "https://mcp.example.com"}, "name"},
			{codersdk.ForkDashboardGuideConfirmRequest{GuideID: codersdk.ForkDashboardGuideAddMCPServer, Name: "Docs", URL: "file:///etc/passwd"}, "url"},
		} {
			sdkErr := requireSDKError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, tc.req), http.StatusBadRequest)
			require.Len(t, sdkErr.Validations, 1)
			require.Equal(t, tc.field, sdkErr.Validations[0].Field)
		}
		// Only a catalog guide reaches the audit log.
		require.Len(t, forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation"), 4)
	})

	t.Run("RejectsSecretBearingServerURLs", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)

		// The MCP server endpoint audits the whole URL, so the guide refuses
		// every part that can carry a secret.
		rejected := []string{
			forkGuideSecretURL,
			"https://synthetic-user:synthetic-password@mcp.example.com/mcp",
			"https://mcp.example.com/mcp?token=synthetic-token",
			"https://mcp.example.com/mcp?",
			"https://mcp.example.com/mcp#synthetic-fragment",
			"https://mcp.example.com/synthetic-path-secret",
			"https://mcp.example.com/mcp/synthetic-path-secret",
			"https://mcp.example.com/%6Dcp",
			"https://mcp.example.com",
			"https://mcp.example.com/",
		}
		for _, serverURL := range rejected {
			sdkErr := requireSDKError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
				GuideID: codersdk.ForkDashboardGuideAddMCPServer,
				Name:    "Docs",
				URL:     serverURL,
			}), http.StatusBadRequest)
			require.Len(t, sdkErr.Validations, 1, serverURL)
			require.Equal(t, "url", sdkErr.Validations[0].Field, serverURL)
		}
		for _, serverURL := range []string{"https://mcp.example.com/mcp", "http://127.0.0.1:8080/sse"} {
			require.NoError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
				GuideID: codersdk.ForkDashboardGuideAddMCPServer,
				Name:    "Docs",
				URL:     serverURL,
			}), serverURL)
		}

		entries := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
		require.Len(t, entries, len(rejected)+2)
		for _, entry := range entries {
			require.NotContains(t, string(entry.Log.AdditionalFields), "synthetic", "the audit must keep only the URL origin")
		}
	})

	t.Run("RefusesLongServerURL", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)

		// A host of many kilobytes must not enter the audit as the origin.
		longURL := "https://" + strings.Repeat("synthetic-host.", 200) + "example.com/mcp"
		sdkErr := requireSDKError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID: codersdk.ForkDashboardGuideAddMCPServer,
			Name:    "Docs",
			URL:     longURL,
		}), http.StatusBadRequest)
		require.Len(t, sdkErr.Validations, 1)
		require.Equal(t, "url", sdkErr.Validations[0].Field)

		entries := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
		require.Len(t, entries, 1)
		require.NotContains(t, entries[0].Details, "url_origin")
		require.NotContains(t, string(entries[0].Log.AdditionalFields), "synthetic")
	})

	t.Run("AuditsOnlyKnownFields", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)
		template := dbgen.Template(t, db, database.Template{OrganizationID: owner.OrganizationID, CreatedBy: owner.UserID})

		// A client can send form values the request type does not have, such
		// as parameter values or tokens. None of them reaches the audit log.
		res, err := client.Request(ctx, http.MethodPost, fmt.Sprintf("/api/v2/chats/fork/organizations/%s/dashboard-guide/confirm", owner.OrganizationID), map[string]any{
			"guide_id":              codersdk.ForkDashboardGuideCreateWorkspace,
			"template_id":           template.ID,
			"name":                  "guided-ws",
			"rich_parameter_values": []map[string]string{{"name": "api_key", "value": "synthetic-parameter-secret"}},
			"token":                 "synthetic-token",
			"password":              "synthetic-password",
			"details":               map[string]string{"injected": "synthetic-detail"},
		})
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusNoContent, res.StatusCode)

		entries := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
		require.Len(t, entries, 1)
		require.Equal(t, map[string]string{"executed": "false", "template_id": template.ID.String(), "template_name": template.Name}, entries[0].Details)
		require.NotContains(t, string(entries[0].Log.AdditionalFields), "synthetic")
		require.NotContains(t, string(entries[0].Log.Diff), "synthetic")
	})

	t.Run("RefusesTemplateOfOtherOrganization", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)
		// The site owner may use the template, but it belongs to another
		// organization, so its name must not enter this organization's log.
		other := dbgen.Organization(t, db, database.Organization{})
		template := dbgen.Template(t, db, database.Template{OrganizationID: other.ID, CreatedBy: owner.UserID, Name: "synthetic-other-org-template"})

		err := client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID:    codersdk.ForkDashboardGuideCreateWorkspace,
			TemplateID: template.ID,
			Name:       "guided-ws",
		})
		sdkErr := requireSDKError(t, err, http.StatusBadRequest)
		require.Len(t, sdkErr.Validations, 1)
		require.Equal(t, "template_id", sdkErr.Validations[0].Field)

		entries := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
		require.Len(t, entries, 1)
		require.Equal(t, map[string]string{"executed": "false", "template_id": template.ID.String()}, entries[0].Details)
		require.NotContains(t, string(entries[0].Log.AdditionalFields), "synthetic")
	})

	t.Run("KeepsRefusedNamesOutOfAudit", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)
		template := dbgen.Template(t, db, database.Template{OrganizationID: owner.OrganizationID, CreatedBy: owner.UserID})

		for _, req := range []codersdk.ForkDashboardGuideConfirmRequest{
			{GuideID: codersdk.ForkDashboardGuideCreateWorkspace, TemplateID: template.ID, Name: "synthetic refused name"},
			{GuideID: codersdk.ForkDashboardGuideAddMCPServer, Name: strings.Repeat("synthetic-refused-name ", 12), URL: "https://mcp.example.com/mcp"},
		} {
			sdkErr := requireSDKError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, req), http.StatusBadRequest)
			require.Len(t, sdkErr.Validations, 1)
			require.Equal(t, "name", sdkErr.Validations[0].Field)
		}

		entries := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
		require.Len(t, entries, 2)
		for _, entry := range entries {
			require.Equal(t, int32(http.StatusBadRequest), entry.Log.StatusCode)
			require.Empty(t, entry.ResourceName)
			require.NotContains(t, string(entry.Log.AdditionalFields), "synthetic", "a refused name must not reach the audit log")
		}
	})

	t.Run("RefusesControlCharactersInServerName", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, auditor, owner := setup(t, codersdk.ExperimentForkDashboardGuide)

		// Postgres refuses a NUL in the jsonb of an audit row, so such a
		// name would leave an approved confirmation without an audit entry.
		for _, name := range []string{"synthetic\x00name", "synthetic\x1bname"} {
			sdkErr := requireSDKError(t, client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
				GuideID: codersdk.ForkDashboardGuideAddMCPServer,
				Name:    name,
				URL:     "https://mcp.example.com/mcp",
			}), http.StatusBadRequest)
			require.Len(t, sdkErr.Validations, 1)
			require.Equal(t, "name", sdkErr.Validations[0].Field)
		}

		entries := forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation")
		require.Len(t, entries, 2)
		for _, entry := range entries {
			require.Equal(t, int32(http.StatusBadRequest), entry.Log.StatusCode)
			require.Empty(t, entry.ResourceName)
			require.NotContains(t, string(entry.Log.AdditionalFields), "synthetic")
		}
	})

	t.Run("ActionEndpointsRecheckRoles", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, _, owner := setup(t, codersdk.ExperimentForkDashboardGuide)
		template := dbgen.Template(t, db, database.Template{OrganizationID: owner.OrganizationID, CreatedBy: owner.UserID})
		memberClient, member := newRolelessMember(ctx, t, client, db, owner.OrganizationID)
		setRoles := func(roles ...string) {
			t.Helper()
			_, err := client.UpdateOrganizationMemberRoles(ctx, owner.OrganizationID, member.ID.String(), codersdk.UpdateRoles{Roles: roles})
			require.NoError(t, err)
		}

		// A confirmation does not carry a role to the action: the action's
		// own endpoint checks the roles the user has when it runs.
		setRoles(codersdk.RoleOrganizationWorkspaceAccess)
		require.NoError(t, memberClient.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID:    codersdk.ForkDashboardGuideCreateWorkspace,
			TemplateID: template.ID,
			Name:       "guided-ws",
		}))
		setRoles()
		_, err := memberClient.CreateUserWorkspace(ctx, codersdk.Me, codersdk.CreateWorkspaceRequest{
			TemplateID: template.ID,
			Name:       "guided-ws",
		})
		sdkErr := requireSDKError(t, err, http.StatusForbidden)
		require.Equal(t, "Unauthorized to create workspace.", sdkErr.Message)

		setRoles(codersdk.RoleOrganizationAdmin)
		require.NoError(t, memberClient.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID: codersdk.ForkDashboardGuideAddMCPServer,
			Name:    "Docs",
			URL:     "https://mcp.example.com/mcp",
		}))
		setRoles()
		_, err = memberClient.CreateMCPServerConfig(ctx, owner.OrganizationID, codersdk.CreateMCPServerConfigRequest{
			DisplayName:   "Docs",
			Slug:          "docs",
			Transport:     "streamable_http",
			URL:           "https://mcp.example.com/mcp",
			AuthType:      "none",
			Availability:  "default_on",
			Enabled:       true,
			ToolAllowList: []string{},
			ToolDenyList:  []string{},
		})
		requireSDKError(t, err, http.StatusForbidden)
		servers, err := client.MCPServerConfigs(ctx, owner.OrganizationID)
		require.NoError(t, err)
		require.Empty(t, servers)
	})

	t.Run("FlagOff", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, auditor, owner := setup(t, codersdk.ExperimentForkChatScratch)

		err := client.ForkDashboardGuideConfirm(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideConfirmRequest{
			GuideID: codersdk.ForkDashboardGuideStartChat,
		})
		sdkErr := requireSDKError(t, err, http.StatusForbidden)
		require.Contains(t, sdkErr.Message, string(codersdk.ExperimentForkDashboardGuide))
		require.Empty(t, forkAuditEntries(t, auditor, owner.OrganizationID, "dashboard_guide_confirmation"))
	})
}
