package coderd_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatOrganizationStagedFilePolicy(t *testing.T) {
	t.Parallel()

	defaults := codersdk.ForkStagedFilePolicyValues{
		MaxFileBytes:         25 << 20,
		MaxChatBytes:         100 << 20,
		MaxChatFiles:         20,
		MaxOrganizationBytes: 500 << 20,
		RetentionSeconds:     86400,
		AllowedMediaTypes:    []string{},
		BlockedMediaTypes:    []string{},
	}

	t.Run("Enabled", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client := coderdtest.New(t, &coderdtest.Options{
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				dv.Experiments = []string{string(codersdk.ExperimentForkStagedAttachments)}
			}),
		})
		owner := coderdtest.CreateFirstUser(t, client)
		orgID := owner.OrganizationID
		orgAdmin, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAdmin(orgID))
		member, _ := coderdtest.CreateAnotherUser(t, client, orgID)
		auditor, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAuditor(orgID))

		got, err := orgAdmin.ForkOrganizationStagedFilePolicy(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, codersdk.ForkOrganizationStagedFilePolicyResponse{
			Organization: codersdk.ForkOrganizationStagedFilePolicy{AllowedMediaTypes: []string{}, BlockedMediaTypes: []string{}},
			Default:      defaults,
			Effective:    defaults,
		}, got, "an organization without a policy uses the defaults")

		updated, err := orgAdmin.UpdateForkOrganizationStagedFilePolicy(ctx, orgID, codersdk.ForkOrganizationStagedFilePolicy{
			MaxFileBytes:      ptr.Ref[int64](100 << 20),
			MaxChatFiles:      ptr.Ref[int32](5),
			RetentionSeconds:  ptr.Ref[int32](3600),
			AllowedMediaTypes: []string{" Image/* ", "application/pdf", "image/*"},
			BlockedMediaTypes: []string{"image/svg+xml"},
		})
		require.NoError(t, err)
		policy := codersdk.ForkOrganizationStagedFilePolicy{
			MaxFileBytes:      ptr.Ref[int64](100 << 20),
			MaxChatFiles:      ptr.Ref[int32](5),
			RetentionSeconds:  ptr.Ref[int32](3600),
			AllowedMediaTypes: []string{"image/*", "application/pdf"},
			BlockedMediaTypes: []string{"image/svg+xml"},
		}
		effective := defaults
		effective.MaxFileBytes = 100 << 20
		effective.MaxChatFiles = 5
		effective.RetentionSeconds = 3600
		effective.AllowedMediaTypes = policy.AllowedMediaTypes
		effective.BlockedMediaTypes = policy.BlockedMediaTypes
		want := codersdk.ForkOrganizationStagedFilePolicyResponse{Organization: policy, Default: defaults, Effective: effective}
		require.Equal(t, want, updated, "media types are trimmed, lowercased and deduplicated")
		got, err = orgAdmin.ForkOrganizationStagedFilePolicy(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, want, got)

		for _, invalid := range []codersdk.ForkOrganizationStagedFilePolicy{
			{MaxFileBytes: ptr.Ref[int64](0)},
			{MaxFileBytes: ptr.Ref[int64](100<<20 + 1)},
			{MaxChatBytes: ptr.Ref[int64](-1)},
			{MaxChatFiles: ptr.Ref[int32](1001)},
			{MaxOrganizationBytes: ptr.Ref[int64](0)},
			{RetentionSeconds: ptr.Ref[int32](60)},
			{RetentionSeconds: ptr.Ref[int32](8 * 24 * 60 * 60)},
			{AllowedMediaTypes: []string{"text"}},
			{AllowedMediaTypes: []string{"*/*"}},
			{BlockedMediaTypes: []string{"text/plain; charset=utf-8"}},
			{BlockedMediaTypes: make([]string, 65)},
		} {
			_, err = orgAdmin.UpdateForkOrganizationStagedFilePolicy(ctx, orgID, invalid)
			require.Len(t, requireSDKError(t, err, http.StatusBadRequest).Validations, 1)
		}

		_, err = member.ForkOrganizationStagedFilePolicy(ctx, orgID)
		_ = requireSDKError(t, err, http.StatusNotFound)
		_, err = member.UpdateForkOrganizationStagedFilePolicy(ctx, orgID, codersdk.ForkOrganizationStagedFilePolicy{})
		_ = requireSDKError(t, err, http.StatusNotFound)

		got, err = auditor.ForkOrganizationStagedFilePolicy(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, want, got)
		_, err = auditor.UpdateForkOrganizationStagedFilePolicy(ctx, orgID, codersdk.ForkOrganizationStagedFilePolicy{})
		_ = requireSDKError(t, err, http.StatusForbidden)

		got, err = orgAdmin.ForkOrganizationStagedFilePolicy(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, want, got, "rejected writes change nothing")
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client := coderdtest.New(t, nil)
		owner := coderdtest.CreateFirstUser(t, client)

		_, err := client.ForkOrganizationStagedFilePolicy(ctx, owner.OrganizationID)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.UpdateForkOrganizationStagedFilePolicy(ctx, owner.OrganizationID, codersdk.ForkOrganizationStagedFilePolicy{})
		_ = requireSDKError(t, err, http.StatusForbidden)
	})
}
