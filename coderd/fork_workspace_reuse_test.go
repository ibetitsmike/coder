package coderd_test

import (
	"database/sql"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkWorkspaceReuseConfirmation(t *testing.T) {
	t.Parallel()

	t.Run("Policy", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client := coderdtest.New(t, &coderdtest.Options{
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				dv.Experiments = []string{string(codersdk.ExperimentForkWorkspaceReuse)}
			}),
		})
		owner := coderdtest.CreateFirstUser(t, client)
		orgID := owner.OrganizationID
		orgAdmin, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAdmin(orgID))
		member, memberUser := coderdtest.CreateAnotherUser(t, client, orgID)
		other, otherUser := coderdtest.CreateAnotherUser(t, client, orgID)
		auditor, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAuditor(orgID))

		requireConfirmation := func(want codersdk.ForkMemberWorkspaceReuseConfirmation, msg string) {
			t.Helper()
			got, err := member.ForkMemberWorkspaceReuse(ctx, orgID, codersdk.Me)
			require.NoError(t, err)
			require.Equal(t, want, got, msg)
		}

		requireConfirmation(codersdk.ForkMemberWorkspaceReuseConfirmation{RequireConfirmation: true},
			"confirmation is on by default")
		orgPolicy, err := member.ForkOrganizationWorkspaceReusePolicy(ctx, orgID)
		require.NoError(t, err)
		require.False(t, orgPolicy.RequireConfirmation, "members can read the organization policy")

		got, err := member.UpdateForkMemberWorkspaceReuse(ctx, orgID, codersdk.Me, codersdk.ForkMemberWorkspaceReusePreference{SkipConfirmation: true})
		require.NoError(t, err)
		require.Equal(t, codersdk.ForkMemberWorkspaceReuseConfirmation{SkipRequested: true}, got)
		requireConfirmation(codersdk.ForkMemberWorkspaceReuseConfirmation{SkipRequested: true},
			"an opt-out without a mandate turns confirmation off")

		orgPolicy, err = orgAdmin.UpdateForkOrganizationWorkspaceReusePolicy(ctx, orgID, codersdk.ForkOrganizationWorkspaceReusePolicy{RequireConfirmation: true})
		require.NoError(t, err)
		require.True(t, orgPolicy.RequireConfirmation)
		requireConfirmation(codersdk.ForkMemberWorkspaceReuseConfirmation{SkipRequested: true, Mandated: true, RequireConfirmation: true},
			"the mandate wins over the opt-out")

		// The member cannot weaken the mandate: the opt-out stays stored
		// and without effect.
		got, err = member.UpdateForkMemberWorkspaceReuse(ctx, orgID, memberUser.ID.String(), codersdk.ForkMemberWorkspaceReusePreference{SkipConfirmation: true})
		require.NoError(t, err)
		require.True(t, got.RequireConfirmation)
		for _, c := range []*codersdk.Client{member, auditor} {
			_, err = c.UpdateForkOrganizationWorkspaceReusePolicy(ctx, orgID, codersdk.ForkOrganizationWorkspaceReusePolicy{})
			_ = requireSDKError(t, err, http.StatusForbidden)
		}
		orgPolicy, err = member.ForkOrganizationWorkspaceReusePolicy(ctx, orgID)
		require.NoError(t, err)
		require.True(t, orgPolicy.RequireConfirmation, "refused updates change nothing")

		_, err = orgAdmin.UpdateForkOrganizationWorkspaceReusePolicy(ctx, orgID, codersdk.ForkOrganizationWorkspaceReusePolicy{})
		require.NoError(t, err)
		requireConfirmation(codersdk.ForkMemberWorkspaceReuseConfirmation{SkipRequested: true},
			"dropping the mandate restores the opt-out")

		_, err = member.UpdateForkMemberWorkspaceReuse(ctx, orgID, codersdk.Me, codersdk.ForkMemberWorkspaceReusePreference{})
		require.NoError(t, err)
		requireConfirmation(codersdk.ForkMemberWorkspaceReuseConfirmation{RequireConfirmation: true},
			"opting back in turns confirmation on")

		// Another member can neither read nor set the preference, and an
		// admin cannot opt a member out either.
		_, err = other.ForkMemberWorkspaceReuse(ctx, orgID, memberUser.ID.String())
		_ = requireSDKError(t, err, http.StatusNotFound)
		for _, c := range []*codersdk.Client{other, orgAdmin, client} {
			_, err = c.UpdateForkMemberWorkspaceReuse(ctx, orgID, memberUser.ID.String(), codersdk.ForkMemberWorkspaceReusePreference{SkipConfirmation: true})
			_ = requireSDKError(t, err, http.StatusForbidden)
		}
		requireConfirmation(codersdk.ForkMemberWorkspaceReuseConfirmation{RequireConfirmation: true},
			"refused updates change nothing")
		got, err = other.ForkMemberWorkspaceReuse(ctx, orgID, otherUser.Username)
		require.NoError(t, err)
		require.True(t, got.RequireConfirmation)
	})

	t.Run("MembershipRemoval", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db := coderdtest.NewWithDatabase(t, &coderdtest.Options{
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				dv.Experiments = []string{string(codersdk.ExperimentForkWorkspaceReuse)}
			}),
		})
		owner := coderdtest.CreateFirstUser(t, client)
		member, memberUser := coderdtest.CreateAnotherUser(t, client, owner.OrganizationID)
		_, err := member.UpdateForkMemberWorkspaceReuse(ctx, owner.OrganizationID, codersdk.Me, codersdk.ForkMemberWorkspaceReusePreference{SkipConfirmation: true})
		require.NoError(t, err)

		sysCtx := dbauthz.AsSystemRestricted(ctx)
		err = db.DeleteOrganizationMember(sysCtx, database.DeleteOrganizationMemberParams{
			OrganizationID: owner.OrganizationID,
			UserID:         memberUser.ID,
		})
		require.NoError(t, err)
		fdb, err := forkdb.From(db)
		require.NoError(t, err)
		_, err = fdb.GetChatMemberWorkspaceReusePreference(sysCtx, forkdb.GetChatMemberWorkspaceReusePreferenceParams{
			OrganizationID: owner.OrganizationID,
			UserID:         memberUser.ID,
		})
		require.ErrorIs(t, err, sql.ErrNoRows, "a removed member loses the opt-out, so a later rejoin starts with confirmation on")
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client := coderdtest.New(t, nil)
		owner := coderdtest.CreateFirstUser(t, client)

		_, err := client.ForkOrganizationWorkspaceReusePolicy(ctx, owner.OrganizationID)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.UpdateForkOrganizationWorkspaceReusePolicy(ctx, owner.OrganizationID, codersdk.ForkOrganizationWorkspaceReusePolicy{})
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.ForkMemberWorkspaceReuse(ctx, owner.OrganizationID, codersdk.Me)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.UpdateForkMemberWorkspaceReuse(ctx, owner.OrganizationID, codersdk.Me, codersdk.ForkMemberWorkspaceReusePreference{})
		_ = requireSDKError(t, err, http.StatusForbidden)
	})
}
