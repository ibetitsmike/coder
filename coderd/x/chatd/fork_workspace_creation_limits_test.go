package chatd_test

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCreateWorkspaceLimit runs create_workspace of a chat into the
// default workspace limit of its owner, then again when the limit has room. The
// owner is a member, who cannot read the settings of the organization.
func TestForkCreateWorkspaceLimit(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitSuperLong)
	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	values := coderdtest.DeploymentValues(t)
	values.Experiments = []string{string(codersdk.ExperimentForkRunawayGuard)}
	admin, _, api := coderdtest.NewWithAPI(t, &coderdtest.Options{Database: db, Pubsub: ps, DeploymentValues: values, IncludeProvisionerDaemon: true})
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)
	first := coderdtest.CreateFirstUser(t, admin)
	client, user := coderdtest.CreateAnotherUser(t, admin, first.OrganizationID, rbac.ScopedRoleAgentsAccess(first.OrganizationID))
	expClient := codersdk.NewExperimentalClient(client)
	version := coderdtest.CreateTemplateVersion(t, admin, first.OrganizationID, nil)
	coderdtest.AwaitTemplateVersionJobCompleted(t, admin, version.ID)
	template := coderdtest.CreateTemplate(t, admin, first.OrganizationID, version.ID)
	for range 20 {
		workspace := dbgen.Workspace(t, db, database.WorkspaceTable{OwnerID: user.ID, OrganizationID: first.OrganizationID, TemplateID: template.ID})
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO chatd.chat_workspace_creations (workspace_id, organization_id, owner_id, root_chat_id) VALUES ($1, $2, $3, $4)`,
			workspace.ID, first.OrganizationID, user.ID, uuid.New())
		require.NoError(t, err)
	}

	var steps atomic.Int32
	coderdtest.CreateOpenAICompatChatModel(t, codersdk.NewExperimentalClient(admin), chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("Workspaces")
		}
		// The first step of each turn creates a workspace.
		if step := steps.Add(1); step%2 == 1 {
			return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("bash",
				forkCLIToolBash(t, "create_workspace", fmt.Sprintf(`{"template_id":%q,"name":"limited-%d"}`, template.ID, step), 0)))
		}
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("Done.")...)
	}))
	content := []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "Create a workspace."}}
	chat, err := expClient.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: first.OrganizationID, Content: content})
	require.NoError(t, err)
	turnEnds := func(turns int32) {
		require.Eventually(t, func() bool {
			got, err := expClient.GetChat(ctx, chat.ID)
			return err == nil && got.Status == codersdk.ChatStatusWaiting && steps.Load() == 2*turns
		}, testutil.WaitLong, testutil.IntervalFast)
	}
	created := func() (names []string) {
		workspaces, err := client.Workspaces(ctx, codersdk.WorkspaceFilter{Owner: codersdk.Me, Name: "limited"})
		require.NoError(t, err)
		for _, workspace := range workspaces.Workspaces {
			names = append(names, workspace.Name)
		}
		return names
	}

	turnEnds(1)
	result := string(requireToolResultPart(t, chatToolParts(ctx, t, db, chat.ID), "bash").Result)
	require.Contains(t, result, "The agents and automations of this user created 20 workspaces in the last hour")
	require.Empty(t, created())

	_, err = sqlDB.ExecContext(ctx, `UPDATE chatd.chat_workspace_creations SET created_at = NOW() - INTERVAL '2 hours'`)
	require.NoError(t, err)
	_, err = expClient.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: content})
	require.NoError(t, err)
	turnEnds(2)
	names := created()
	require.Len(t, names, 1)
	require.True(t, strings.HasPrefix(names[0], "limited-"))
	var recorded bool
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM chatd.chat_workspace_creations r JOIN chats c ON c.workspace_id = r.workspace_id
		WHERE c.id = $1 AND r.root_chat_id = c.id AND r.owner_id = c.owner_id)`, chat.ID).Scan(&recorded))
	require.True(t, recorded)
}
