package coderd_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatWorkspaceReuseSettings(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	values := coderdtest.DeploymentValues(t)
	values.Experiments = []string{string(codersdk.ExperimentForkWorkspaceReuse)}
	admin := coderdtest.New(t, &coderdtest.Options{DeploymentValues: values})
	owner := coderdtest.CreateFirstUser(t, admin)
	member, _ := coderdtest.CreateAnotherUser(t, admin, owner.OrganizationID)

	// check reads both settings as the member, whom neither default skips.
	check := func(client *codersdk.Client, required, skip bool) {
		t.Helper()
		policy, err := client.ChatWorkspaceReusePolicy(ctx)
		require.NoError(t, err)
		require.Equal(t, codersdk.ChatWorkspaceReusePolicy{RequireConfirmation: required}, policy)
		settings, err := client.ChatWorkspaceReuseSettings(ctx)
		require.NoError(t, err)
		require.Equal(t, codersdk.ChatWorkspaceReuseSettings{SkipConfirmation: skip}, settings)
	}
	check(member, false, false)
	require.NoError(t, member.UpdateChatWorkspaceReuseSettings(ctx, codersdk.ChatWorkspaceReuseSettings{SkipConfirmation: true}))
	require.NoError(t, admin.UpdateChatWorkspaceReusePolicy(ctx, codersdk.ChatWorkspaceReusePolicy{RequireConfirmation: true}))
	requireSDKError(t, member.UpdateChatWorkspaceReusePolicy(ctx, codersdk.ChatWorkspaceReusePolicy{}), http.StatusForbidden)
	check(member, true, true)
	check(admin, true, false)
	require.NoError(t, member.UpdateChatWorkspaceReuseSettings(ctx, codersdk.ChatWorkspaceReuseSettings{}))
	check(member, true, false)
	// Turning it off again writes the default, which must replace the stored value.
	require.NoError(t, admin.UpdateChatWorkspaceReusePolicy(ctx, codersdk.ChatWorkspaceReusePolicy{}))
	check(member, false, false)

	off := coderdtest.New(t, nil)
	coderdtest.CreateFirstUser(t, off)
	_, err := off.ChatWorkspaceReuseSettings(ctx)
	requireSDKError(t, err, http.StatusForbidden)
	requireSDKError(t, off.UpdateChatWorkspaceReusePolicy(ctx, codersdk.ChatWorkspaceReusePolicy{}), http.StatusForbidden)
}
