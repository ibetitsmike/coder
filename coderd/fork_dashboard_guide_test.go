package coderd_test

// This file is fork code: it covers the dashboard guide ask endpoint of the
// fork-dashboard-guide experiment.

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkDashboardGuideAsk(t *testing.T) {
	t.Parallel()

	// setup returns a closure that lists the model request bodies so far.
	setup := func(t *testing.T, experiments []string, reply chattest.OpenAIResponse) (*codersdk.ExperimentalClient, database.Store, codersdk.CreateFirstUserResponse, func() []string) {
		t.Helper()
		dv := coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
			dv.Experiments = experiments
		})
		db, ps := dbtestutil.NewDB(t)
		client, _, api := coderdtest.NewWithAPI(t, newChatTestOptions(t, dv, func(opts *coderdtest.Options) {
			opts.Database = db
			opts.Pubsub = ps
		}))
		aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)
		owner := coderdtest.CreateFirstUser(t, client)
		exp := codersdk.NewExperimentalClient(client)
		var mu sync.Mutex
		var bodies []string
		baseURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
			mu.Lock()
			defer mu.Unlock()
			bodies = append(bodies, string(req.RawBody))
			return reply
		})
		ctx := testutil.Context(t, testutil.WaitLong)
		provider, err := exp.CreateAIProvider(ctx, codersdk.CreateAIProviderRequest{
			Type:    codersdk.AIProviderType("openai"),
			Name:    "test-guide-" + uuid.NewString(),
			BaseURL: baseURL,
			Enabled: true,
			APIKeys: []string{"test-api-key"},
		})
		require.NoError(t, err)
		_, err = exp.CreateChatModel(ctx, owner.OrganizationID, codersdk.CreateChatModelRequest{
			AIProviderID: &provider.ID,
			Model:        "gpt-4.1",
			ContextLimit: ptr.Ref(int64(4096)),
			IsDefault:    ptr.Ref(true),
		})
		require.NoError(t, err)
		return exp, db, owner, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(bodies)
		}
	}
	enabled := []string{string(codersdk.ExperimentForkDashboardGuide)}

	t.Run("Answers", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, owner, model := setup(t, enabled, chattest.OpenAINonStreamingResponse(`{"answer":"Open Workspaces and pick a template.","guide_id":"create_workspace"}`))

		resp, err := client.ForkDashboardGuideAsk(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideAskRequest{
			Question: "How do I create a workspace?",
		})
		require.NoError(t, err)
		require.Equal(t, "Open Workspaces and pick a template.", resp.Answer)
		require.Equal(t, codersdk.ForkDashboardGuideCreateWorkspace, resp.GuideID)

		bodies := model()
		require.Len(t, bodies, 1)
		require.Contains(t, bodies[0], "How do I create a workspace?")

		// Guidance changes nothing: no chat and no workspace.
		chats, err := db.GetChats(ctx, database.GetChatsParams{})
		require.NoError(t, err)
		require.Empty(t, chats)
		workspaces, err := db.GetWorkspaces(ctx, database.GetWorkspacesParams{})
		require.NoError(t, err)
		require.Empty(t, workspaces)
	})

	t.Run("EmptyQuestion", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, owner, model := setup(t, enabled, chattest.OpenAIResponse{})

		_, err := client.ForkDashboardGuideAsk(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideAskRequest{Question: "   "})
		sdkErr := requireSDKError(t, err, http.StatusBadRequest)
		require.Len(t, sdkErr.Validations, 1)
		require.Equal(t, "question", sdkErr.Validations[0].Field)

		_, err = client.ForkDashboardGuideAsk(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideAskRequest{
			Question: strings.Repeat("a", codersdk.ForkDashboardGuideMaxQuestionRunes+1),
		})
		requireSDKError(t, err, http.StatusBadRequest)
		require.Empty(t, model(), "an invalid question must not reach the model")
	})

	t.Run("DeniedWithoutChatAccess", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, owner, model := setup(t, enabled, chattest.OpenAINonStreamingResponse(`{"answer":"Open Agents and send a message.","guide_id":"start_chat"}`))
		// New members get no agents access, so they may not start a chat.
		org, err := db.GetOrganizationByID(ctx, owner.OrganizationID)
		require.NoError(t, err)
		_, err = db.UpdateOrganization(ctx, database.UpdateOrganizationParams{
			ID:                    org.ID,
			UpdatedAt:             dbtime.Now(),
			Name:                  org.Name,
			DisplayName:           org.DisplayName,
			Description:           org.Description,
			Icon:                  org.Icon,
			DefaultOrgMemberRoles: []string{codersdk.RoleOrganizationWorkspaceAccess},
		})
		require.NoError(t, err)
		memberRaw, member := coderdtest.CreateAnotherUser(t, client.Client, owner.OrganizationID)
		memberClient := codersdk.NewExperimentalClient(memberRaw)
		ask := func() error {
			_, err := memberClient.ForkDashboardGuideAsk(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideAskRequest{
				Question: "How do I start a chat?",
			})
			return err
		}

		requireSDKError(t, ask(), http.StatusForbidden)
		require.Empty(t, model(), "a denied question must not reach the model")

		// Each ask checks the current roles.
		_, err = client.UpdateOrganizationMemberRoles(ctx, owner.OrganizationID, member.ID.String(), codersdk.UpdateRoles{Roles: []string{codersdk.RoleAgentsAccess}})
		require.NoError(t, err)
		require.NoError(t, ask())
	})

	t.Run("DeniedToNonMemberOwner", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, _, model := setup(t, enabled, chattest.OpenAINonStreamingResponse(`{"answer":"Open Agents and send a message.","guide_id":"start_chat"}`))
		// The site owner may create chat objects in any organization, but
		// createChat still requires membership. Give the other organization
		// a default model, so only the membership check keeps the question
		// from the model.
		other := dbgen.Organization(t, db, database.Organization{})
		providers, err := client.AIProviders(ctx, codersdk.AIProvidersFilter{})
		require.NoError(t, err)
		providerIndex := slices.IndexFunc(providers, func(p codersdk.AIProvider) bool {
			return strings.HasPrefix(p.Name, "test-guide-")
		})
		require.GreaterOrEqual(t, providerIndex, 0)
		_, err = client.CreateChatModel(ctx, other.ID, codersdk.CreateChatModelRequest{
			AIProviderID: &providers[providerIndex].ID,
			Model:        "gpt-4.1",
			ContextLimit: ptr.Ref(int64(4096)),
			IsDefault:    ptr.Ref(true),
		})
		require.NoError(t, err)

		_, err = client.ForkDashboardGuideAsk(ctx, other.ID, codersdk.ForkDashboardGuideAskRequest{
			Question: "How do I start a chat?",
		})
		sdkErr := requireSDKError(t, err, http.StatusForbidden)
		require.Contains(t, sdkErr.Message, "not a member")
		require.Empty(t, model(), "a non-member's question must not reach the model")
	})

	t.Run("FlagOff", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, owner, model := setup(t, []string{string(codersdk.ExperimentForkChatScratch)}, chattest.OpenAIResponse{})

		_, err := client.ForkDashboardGuideAsk(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideAskRequest{
			Question: "How do I start a chat?",
		})
		sdkErr := requireSDKError(t, err, http.StatusForbidden)
		require.Contains(t, sdkErr.Message, string(codersdk.ExperimentForkDashboardGuide))
		require.Empty(t, model())
	})

	t.Run("ProviderFailure", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, _, owner, _ := setup(t, enabled, chattest.OpenAIErrorResponse(http.StatusBadRequest, "invalid_request_error", "synthetic provider detail"))

		_, err := client.ForkDashboardGuideAsk(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideAskRequest{Question: "How do I add an MCP server?"})
		sdkErr := requireSDKError(t, err, http.StatusInternalServerError)
		require.Equal(t, "Failed to answer the dashboard guide question.", sdkErr.Message)
		require.NotContains(t, sdkErr.Error(), "synthetic", "the provider error must stay out of the response")
	})

	t.Run("BudgetExhausted", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, owner, model := setup(t, enabled, chattest.OpenAINonStreamingResponse(`{"answer":"unused","guide_id":""}`))
		// The owner has spent the whole AI budget of a group they belong to.
		group := dbgen.Group(t, db, database.Group{OrganizationID: owner.OrganizationID})
		dbgen.GroupMember(t, db, database.GroupMemberTable{UserID: owner.UserID, GroupID: group.ID})
		_, err := db.UpsertGroupAIBudget(ctx, database.UpsertGroupAIBudgetParams{GroupID: group.ID, SpendLimitMicros: 1})
		require.NoError(t, err)
		_, err = db.IncrementUserAIDailySpend(ctx, database.IncrementUserAIDailySpendParams{UserID: owner.UserID, EffectiveGroupID: group.ID, Day: dbtime.Now(), CostMicros: 1})
		require.NoError(t, err)

		_, err = client.ForkDashboardGuideAsk(ctx, owner.OrganizationID, codersdk.ForkDashboardGuideAskRequest{Question: "How do I start a chat?"})
		requireSDKError(t, err, http.StatusConflict)
		require.Empty(t, model(), "the AI Gateway must block the call before the provider")
	})
}
