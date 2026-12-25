package coderd_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatRecallSetting(t *testing.T) {
	t.Parallel()

	t.Run("Enabled", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db := coderdtest.NewWithDatabase(t, &coderdtest.Options{
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				dv.Experiments = []string{string(codersdk.ExperimentForkChatRecall)}
			}),
		})
		owner := coderdtest.CreateFirstUser(t, client)
		orgID := owner.OrganizationID
		orgAdmin, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAdmin(orgID))
		member, _ := coderdtest.CreateAnotherUser(t, client, orgID)
		auditor, _ := coderdtest.CreateAnotherUser(t, client, orgID, rbac.ScopedRoleOrgAuditor(orgID))
		compat := dbgen.AIProvider(t, db, database.AIProvider{Type: database.AIProviderTypeOpenaiCompat})
		anthropic := dbgen.AIProvider(t, db, database.AIProvider{Type: database.AIProviderTypeAnthropic})
		disabled := dbgen.AIProvider(t, db, database.AIProvider{Type: database.AIProviderTypeOpenai}, func(p *database.InsertAIProviderParams) {
			p.Enabled = false
		})

		got, err := orgAdmin.ForkChatRecall(ctx, orgID)
		require.NoError(t, err)
		require.Nil(t, got.Settings, "recall is off by default")

		want := codersdk.ForkChatRecallSettings{AIProviderID: compat.ID, EmbeddingModel: "embed-1"}
		updated, err := orgAdmin.UpdateForkChatRecall(ctx, orgID, codersdk.ForkChatRecallSettings{AIProviderID: compat.ID, EmbeddingModel: " embed-1 "})
		require.NoError(t, err)
		require.Equal(t, &want, updated.Settings)

		for name, req := range map[string]codersdk.ForkChatRecallSettings{
			"no model":          {AIProviderID: compat.ID, EmbeddingModel: " "},
			"long model":        {AIProviderID: compat.ID, EmbeddingModel: strings.Repeat("é", 201)},
			"unknown provider":  {AIProviderID: uuid.New(), EmbeddingModel: "embed-1"},
			"disabled provider": {AIProviderID: disabled.ID, EmbeddingModel: "embed-1"},
			"no OpenAI API":     {AIProviderID: anthropic.ID, EmbeddingModel: "embed-1"},
		} {
			_, err = orgAdmin.UpdateForkChatRecall(ctx, orgID, req)
			require.Len(t, requireSDKError(t, err, http.StatusBadRequest).Validations, 1, name)
		}

		_, err = member.ForkChatRecall(ctx, orgID)
		_ = requireSDKError(t, err, http.StatusNotFound)
		_, err = member.UpdateForkChatRecall(ctx, orgID, want)
		_ = requireSDKError(t, err, http.StatusNotFound)
		_ = requireSDKError(t, member.DeleteForkChatRecall(ctx, orgID), http.StatusNotFound)
		_, err = auditor.UpdateForkChatRecall(ctx, orgID, want)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_ = requireSDKError(t, auditor.DeleteForkChatRecall(ctx, orgID), http.StatusForbidden)

		got, err = auditor.ForkChatRecall(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, &want, got.Settings, "rejected writes change nothing")

		require.NoError(t, orgAdmin.DeleteForkChatRecall(ctx, orgID))
		got, err = orgAdmin.ForkChatRecall(ctx, orgID)
		require.NoError(t, err)
		require.Nil(t, got.Settings)
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client := coderdtest.New(t, nil)
		owner := coderdtest.CreateFirstUser(t, client)

		_, err := client.ForkChatRecall(ctx, owner.OrganizationID)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.UpdateForkChatRecall(ctx, owner.OrganizationID, codersdk.ForkChatRecallSettings{})
		_ = requireSDKError(t, err, http.StatusForbidden)
		_ = requireSDKError(t, client.DeleteForkChatRecall(ctx, owner.OrganizationID), http.StatusForbidden)
	})
}
