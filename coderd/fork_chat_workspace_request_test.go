package coderd_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/serpent"
)

// TestForkChatWorkspaceRequest covers who may answer and the responses. The
// checks of an approval are in TestForkAnswerWorkspaceRequest.
func TestForkChatWorkspaceRequest(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		name := map[bool]string{true: "On", false: "Off"}[on]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			db, ps := dbtestutil.NewDB(t)
			values := coderdtest.DeploymentValues(t)
			if on {
				values.Experiments = serpent.StringArray{string(codersdk.ExperimentForkWorkspaceReuse)}
			}
			admin := coderdtest.New(t, &coderdtest.Options{DeploymentValues: values, Database: db, Pubsub: ps})
			first := coderdtest.CreateFirstUser(t, admin)
			client, user := coderdtest.CreateAnotherUser(t, admin, first.OrganizationID, rbac.ScopedRoleAgentsAccess(first.OrganizationID))
			other, _ := coderdtest.CreateAnotherUser(t, admin, first.OrganizationID, rbac.ScopedRoleAgentsAccess(first.OrganizationID))

			version := dbgen.TemplateVersion(t, db, database.TemplateVersion{OrganizationID: first.OrganizationID, CreatedBy: user.ID})
			template := dbgen.Template(t, db, database.Template{OrganizationID: first.OrganizationID, CreatedBy: user.ID, ActiveVersionID: version.ID, AgentsAllowed: true})
			ask := func(workspaceID uuid.UUID, workspaceName string) database.Chat {
				chat := dbgen.Chat(t, db, database.Chat{
					OrganizationID: first.OrganizationID, OwnerID: user.ID,
					LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: first.OrganizationID}).ID,
				})
				question, err := json.Marshal([]any{map[string]any{"workspace": map[string]any{"id": workspaceID, "name": workspaceName, "owner": user.Username}}})
				require.NoError(t, err)
				fdb, err := forkdb.From(db)
				require.NoError(t, err)
				_, err = fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{ChatID: chat.ID, ToolCallID: "call-1", Questions: question})
				require.NoError(t, err)
				return chat
			}
			workspace := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{OwnerID: user.ID, OrganizationID: first.OrganizationID, TemplateID: template.ID}).Do().Workspace
			chat := ask(workspace.ID, workspace.Name)
			approve := codersdk.ChatWorkspaceRequestAnswer{ToolCallID: "call-1", Approve: true}
			status := func(client *codersdk.Client, chat database.Chat, want int) *codersdk.Error {
				t.Helper()
				err := client.AnswerChatWorkspaceRequest(ctx, chat.ID, approve)
				var sdkErr *codersdk.Error
				require.ErrorAs(t, err, &sdkErr)
				require.Equal(t, want, sdkErr.StatusCode(), sdkErr.Error())
				return sdkErr
			}
			// waiting reads the request as client and returns its call ID.
			waiting := func(client *codersdk.Client, chat database.Chat, want int) string {
				t.Helper()
				res, err := client.Request(ctx, http.MethodGet, "/api/v2/chats/fork/"+chat.ID.String()+"/workspace-request", nil)
				require.NoError(t, err)
				defer res.Body.Close()
				require.Equal(t, want, res.StatusCode)
				if want != http.StatusOK {
					return ""
				}
				var got codersdk.ChatWorkspaceRequest
				require.NoError(t, json.NewDecoder(res.Body).Decode(&got))
				require.Equal(t, user.Username, got.Workspace.Owner)
				require.WithinDuration(t, time.Now(), got.CreatedAt, testutil.WaitLong)
				return got.ToolCallID
			}
			bound := func() uuid.NullUUID {
				got, err := db.GetChatByID(ctx, chat.ID)
				require.NoError(t, err)
				return got.WorkspaceID
			}
			if !on {
				status(client, chat, http.StatusForbidden)
				waiting(client, chat, http.StatusForbidden)
				require.False(t, bound().Valid)
				return
			}

			status(admin, chat, http.StatusForbidden)
			status(other, chat, http.StatusNotFound)
			waiting(admin, chat, http.StatusForbidden)
			waiting(other, chat, http.StatusNotFound)
			require.Equal(t, "call-1", waiting(client, chat, http.StatusOK))
			require.False(t, bound().Valid)
			require.NoError(t, client.AnswerChatWorkspaceRequest(ctx, chat.ID, approve))
			require.Equal(t, workspace.ID, bound().UUID)
			status(client, chat, http.StatusConflict)
			waiting(client, chat, http.StatusNoContent)

			gone := ask(uuid.New(), "gone-box")
			require.Equal(t, codersdk.Response{Message: "This chat cannot use the workspace any more. Nothing was changed."}, status(client, gone, http.StatusConflict).Response)
		})
	}
}
