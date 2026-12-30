package coderd_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/audit"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkOrganizationRunawaySettings stores and replaces every setting, and
// tests the validation, the permissions and the audit log.
func TestForkOrganizationRunawaySettings(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	auditLog := audit.NewMock()
	client := coderdtest.New(t, &coderdtest.Options{
		Auditor: auditLog,
		DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
			dv.Experiments = []string{string(codersdk.ExperimentForkRunawayGuard)}
		}),
	})
	orgID := coderdtest.CreateFirstUser(t, client).OrganizationID
	orgAdmin, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAdmin(orgID))
	member, _ := coderdtest.CreateAnotherUser(t, client, orgID)
	auditor, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAuditor(orgID))

	unset, err := orgAdmin.ForkOrganizationRunawaySettings(ctx, orgID)
	require.NoError(t, err)
	require.Equal(t, codersdk.ForkOrganizationRunawaySettings{}, unset.Organization)
	require.EqualValues(t, 15, unset.Default.SameResultHint)
	require.Equal(t, unset.Default, unset.Effective)

	all := codersdk.ForkOrganizationRunawaySettings{
		Mode:           new(codersdk.ForkRunawayModeOff),
		SameResultHint: new(int32(2)), SameResultPause: new(int32(3)),
		SameFailureHint: new(int32(4)), SameFailurePause: new(int32(5)),
		SameFailureSlowHint: new(int32(6)), SameFailureSlowPause: new(int32(7)),
		NoNewCommandHint: new(int32(199)), NoNewCommandPause: new(int32(200)),
		MaxChatsPerRootChat: new(int32(1)), MaxChatsPerUser: new(int32(10_000)),
		MaxWorkspacesPerRootChat: new(int32(11)), MaxWorkspacesPerUser: new(int32(12)),
	}
	updated, err := orgAdmin.UpdateForkOrganizationRunawaySettings(ctx, orgID, all)
	require.NoError(t, err)
	want := codersdk.ForkOrganizationRunawaySettingsResponse{
		Organization: all,
		Default:      unset.Default,
		Effective: codersdk.ForkRunawaySettingValues{
			Mode: codersdk.ForkRunawayModeOff, SameResultHint: 2, SameResultPause: 3, SameFailureHint: 4, SameFailurePause: 5,
			SameFailureSlowHint: 6, SameFailureSlowPause: 7, NoNewCommandHint: 199, NoNewCommandPause: 200,
			MaxChatsPerRootChat: 1, MaxChatsPerUser: 10_000, MaxWorkspacesPerRootChat: 11, MaxWorkspacesPerUser: 12,
		},
	}
	require.Equal(t, want, updated)

	for field, invalid := range map[string]codersdk.ForkOrganizationRunawaySettings{
		"mode":                         {Mode: new(codersdk.ForkRunawayMode("stop"))},
		"same_result_hint":             {SameResultHint: new(int32(1))},
		"same_result_pause":            {SameResultPause: new(int32(2))},
		"same_failure_hint":            {SameFailureHint: new(int32(200))},
		"same_failure_pause":           {SameFailurePause: new(int32(201))},
		"same_failure_slow_hint":       {SameFailureSlowHint: new(int32(9)), SameFailureSlowPause: new(int32(9))},
		"no_new_command_hint":          {NoNewCommandHint: new(int32(10)), NoNewCommandPause: new(int32(9))},
		"max_chats_per_root_chat":      {MaxChatsPerRootChat: new(int32(0))},
		"max_chats_per_user":           {MaxChatsPerUser: new(int32(10_001))},
		"max_workspaces_per_root_chat": {MaxWorkspacesPerRootChat: new(int32(-1))},
		"max_workspaces_per_user":      {MaxWorkspacesPerUser: new(int32(0))},
	} {
		_, err = orgAdmin.UpdateForkOrganizationRunawaySettings(ctx, orgID, invalid)
		validations := requireSDKError(t, err, http.StatusBadRequest).Validations
		require.Len(t, validations, 1, field)
		require.Equal(t, field, validations[0].Field)
	}
	_, err = member.ForkOrganizationRunawaySettings(ctx, orgID)
	_ = requireSDKError(t, err, http.StatusNotFound)
	_, err = member.UpdateForkOrganizationRunawaySettings(ctx, orgID, codersdk.ForkOrganizationRunawaySettings{})
	_ = requireSDKError(t, err, http.StatusNotFound)
	_, err = auditor.UpdateForkOrganizationRunawaySettings(ctx, orgID, codersdk.ForkOrganizationRunawaySettings{})
	_ = requireSDKError(t, err, http.StatusForbidden)
	got, err := auditor.ForkOrganizationRunawaySettings(ctx, orgID)
	require.NoError(t, err)
	require.Equal(t, want, got, "rejected writes change nothing")

	// A stored hint wins over the default pause. What the request leaves out
	// uses the default again.
	partial := codersdk.ForkOrganizationRunawaySettings{Mode: new(codersdk.ForkRunawayModePause), SameResultHint: new(int32(40))}
	updated, err = orgAdmin.UpdateForkOrganizationRunawaySettings(ctx, orgID, partial)
	require.NoError(t, err)
	want = codersdk.ForkOrganizationRunawaySettingsResponse{Organization: partial, Default: unset.Default, Effective: unset.Default}
	want.Effective.Mode, want.Effective.SameResultHint, want.Effective.SameResultPause = codersdk.ForkRunawayModePause, 40, 41
	require.Equal(t, want, updated)

	updated, err = orgAdmin.UpdateForkOrganizationRunawaySettings(ctx, orgID, codersdk.ForkOrganizationRunawaySettings{})
	require.NoError(t, err)
	require.Equal(t, unset, updated)

	entries := forkAuditEntries(t, auditLog, orgID, "runaway_settings")
	last := entries[len(entries)-2].Changes
	require.JSONEq(t, `2`, string(last["same_result_hint"].Old))
	require.JSONEq(t, `40`, string(last["same_result_hint"].New))
	require.JSONEq(t, `"off"`, string(last["mode"].Old))
	require.JSONEq(t, `"pause"`, string(last["mode"].New))
	last = entries[len(entries)-1].Changes
	require.JSONEq(t, `"pause"`, string(last["mode"].Old))
	require.Empty(t, last["mode"].New)
}

// TestForkOrganizationRunawaySettingsOff requires that the API needs the
// experiment.
func TestForkOrganizationRunawaySettingsOff(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	client := coderdtest.New(t, nil)
	orgID := coderdtest.CreateFirstUser(t, client).OrganizationID
	_, err := client.ForkOrganizationRunawaySettings(ctx, orgID)
	_ = requireSDKError(t, err, http.StatusForbidden)
	_, err = client.UpdateForkOrganizationRunawaySettings(ctx, orgID, codersdk.ForkOrganizationRunawaySettings{})
	_ = requireSDKError(t, err, http.StatusForbidden)
}
