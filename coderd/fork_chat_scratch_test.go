package coderd_test

// This file is fork code: it covers the shared-workspace check of the
// fork-chat-scratch experiment.

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkWorkspaceActiveChats(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, experiments []string) (database.Store, *codersdk.Client, codersdk.CreateFirstUserResponse) {
		t.Helper()
		db, ps := dbtestutil.NewDB(t)
		client := coderdtest.New(t, &coderdtest.Options{
			Database: db,
			Pubsub:   ps,
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				dv.Experiments = experiments
			}),
		})
		return db, client, coderdtest.CreateFirstUser(t, client)
	}
	// newChat adds a chat of ownerID on workspaceID. It never uses status
	// running, so the chat daemon leaves the chat alone.
	newChat := func(t *testing.T, db database.Store, owner codersdk.CreateFirstUserResponse, ownerID, workspaceID uuid.UUID, status database.ChatStatus) database.Chat {
		t.Helper()
		modelConfig := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: owner.OrganizationID})
		return dbgen.Chat(t, db, database.Chat{
			OrganizationID:    owner.OrganizationID,
			OwnerID:           ownerID,
			LastModelConfigID: modelConfig.ID,
			WorkspaceID:       uuid.NullUUID{UUID: workspaceID, Valid: true},
			Status:            status,
		})
	}
	newWorkspace := func(t *testing.T, db database.Store, owner codersdk.CreateFirstUserResponse, ownerID uuid.UUID) uuid.UUID {
		t.Helper()
		return dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{
			OrganizationID: owner.OrganizationID,
			OwnerID:        ownerID,
		}).Do().Workspace.ID
	}

	t.Run("Enabled", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		db, client, owner := setup(t, []string{string(codersdk.ExperimentForkChatScratch)})
		member, memberUser := coderdtest.CreateAnotherUser(t, client, owner.OrganizationID)
		workspaceID := newWorkspace(t, db, owner, memberUser.ID)

		active := func(excludeChatID uuid.UUID) bool {
			t.Helper()
			got, err := member.ForkWorkspaceActiveChats(ctx, workspaceID, excludeChatID)
			require.NoError(t, err)
			return got.OtherActiveChats
		}

		require.False(t, active(uuid.Nil), "no chats")
		_ = newChat(t, db, owner, memberUser.ID, workspaceID, database.ChatStatusWaiting)
		_ = newChat(t, db, owner, memberUser.ID, workspaceID, database.ChatStatusError)
		require.False(t, active(uuid.Nil), "idle chats are not active")

		self := newChat(t, db, owner, memberUser.ID, workspaceID, database.ChatStatusPaused)
		require.False(t, active(self.ID), "the excluded chat is not another chat")
		require.True(t, active(uuid.Nil), "a paused chat is active")

		// Another user's active chat counts, and the answer names nothing
		// about it.
		otherWorkspaceID := newWorkspace(t, db, owner, memberUser.ID)
		_ = newChat(t, db, owner, owner.UserID, otherWorkspaceID, database.ChatStatusRequiresAction)
		res, err := member.Request(ctx, http.MethodGet, "/api/v2/chats/fork/workspaces/"+otherWorkspaceID.String()+"/active-chats", nil)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(body, &fields))
		require.Equal(t, map[string]any{"other_active_chats": true}, fields)

		// A user who cannot reach the workspace learns nothing.
		outsider, _ := coderdtest.CreateAnotherUser(t, client, owner.OrganizationID)
		_, err = outsider.ForkWorkspaceActiveChats(ctx, workspaceID, uuid.Nil)
		_ = requireSDKError(t, err, http.StatusNotFound)
	})

	t.Run("Disabled", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		db, client, owner := setup(t, nil)
		workspaceID := newWorkspace(t, db, owner, owner.UserID)

		_, err := client.ForkWorkspaceActiveChats(ctx, workspaceID, uuid.Nil)
		_ = requireSDKError(t, err, http.StatusForbidden)
	})
}
