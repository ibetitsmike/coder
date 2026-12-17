package coderd_test

// This file is fork code: it covers the workspace attachment routes of the
// fork-workspace-reuse experiment.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatWorkspaceAttachments(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	// No worker runs the chat, so the outcome message stays where the
	// route put it.
	client, db := newChatClientWithDatabase(t, withChatWorkerDisabled, func(opts *coderdtest.Options) {
		opts.DeploymentValues.Experiments = append(
			opts.DeploymentValues.Experiments,
			string(codersdk.ExperimentForkWorkspaceReuse),
		)
	})
	admin := coderdtest.CreateFirstUser(t, client.Client)
	modelConfig := createChatModel(t, client)
	memberClient, member := coderdtest.CreateAnotherUser(t, client.Client, admin.OrganizationID)
	owner := codersdk.NewExperimentalClient(memberClient)
	sysCtx := dbauthz.AsSystemRestricted(ctx)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)

	workspace := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{
		OrganizationID: admin.OrganizationID,
		OwnerID:        member.ID,
		Name:           "api",
	}).Do().Workspace
	other := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{
		OrganizationID: admin.OrganizationID,
		OwnerID:        member.ID,
		Name:           "web",
	}).Do().Workspace
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    admin.OrganizationID,
		OwnerID:           member.ID,
		LastModelConfigID: modelConfig.ID,
	})
	request := func(callID string, target database.WorkspaceTable) {
		t.Helper()
		// The request records the newest user message, as the tool does.
		var lastUserID int64
		if last, err := db.GetLastChatMessageByRole(sysCtx, database.GetLastChatMessageByRoleParams{
			ChatID: chat.ID, Role: database.ChatMessageRoleUser,
		}); err == nil {
			lastUserID = last.ID
		}
		_, err := fdb.InsertChatWorkspaceAttachmentRequest(sysCtx, forkdb.InsertChatWorkspaceAttachmentRequestParams{
			ChatID:                 chat.ID,
			ToolCallID:             callID,
			WorkspaceID:            target.ID,
			WorkspaceOwnerID:       member.ID,
			WorkspaceOwnerUsername: member.Username,
			WorkspaceName:          target.Name,
			TemplateName:           "base",
			ConfirmationRequired:   true,
			Status:                 forkdb.ChatWorkspaceAttachmentStatusPending,
			LastUserMessageID:      lastUserID,
		})
		require.NoError(t, err)
	}
	outcomes := func() int {
		t.Helper()
		messages, err := db.GetChatMessagesByChatID(sysCtx, database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
		require.NoError(t, err)
		queued, err := db.GetChatQueuedMessages(sysCtx, chat.ID)
		require.NoError(t, err)
		contents := make([]string, 0, len(messages)+len(queued))
		for _, msg := range messages {
			require.Equal(t, database.ChatMessageRoleUser, msg.Role)
			contents = append(contents, string(msg.Content.RawMessage))
		}
		for _, msg := range queued {
			contents = append(contents, string(msg.Content))
		}
		n := 0
		for _, content := range contents {
			if strings.Contains(content, chattool.WorkspaceAttachmentResultPrefix) {
				n++
			}
		}
		require.Len(t, contents, n, "every message is an outcome")
		return n
	}
	bound := func() database.Chat {
		t.Helper()
		got, err := db.GetChatByID(sysCtx, chat.ID)
		require.NoError(t, err)
		return got
	}
	approve := codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-1", Approve: true}

	request("call-1", workspace)
	listed, err := owner.ForkChatWorkspaceAttachments(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusPending, listed[0].Status)
	require.Equal(t, workspace.ID, listed[0].WorkspaceID)
	require.Equal(t, member.Username, listed[0].WorkspaceOwnerUsername)
	require.Nil(t, listed[0].DecidedAt)

	// Only the chat owner answers. An admin who can read the chat cannot.
	_, err = client.DecideForkChatWorkspaceAttachment(ctx, chat.ID, approve)
	_ = requireSDKError(t, err, http.StatusForbidden)
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: " ", Approve: true})
	_ = requireSDKError(t, err, http.StatusBadRequest)
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "missing", Approve: true})
	_ = requireSDKError(t, err, http.StatusNotFound)
	require.False(t, bound().WorkspaceID.Valid)
	require.Zero(t, outcomes())

	got, err := owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, approve)
	require.NoError(t, err)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusAttached, got.Status)
	require.NotNil(t, got.DecidedAt)
	require.Equal(t, workspace.ID, bound().WorkspaceID.UUID)
	require.Equal(t, 1, outcomes(), "the chat is told the answer once")

	// A replayed answer returns the outcome and tells the chat nothing new.
	got, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, approve)
	require.NoError(t, err)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusAttached, got.Status)
	require.Equal(t, 1, outcomes())
	// Another answer is stale.
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-1"})
	_ = requireSDKError(t, err, http.StatusConflict)

	// A later request for another workspace on the bound chat is refused,
	// and the binding stays.
	request("call-2", other)
	got, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-2", Approve: true})
	require.NoError(t, err)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusRefused, got.Status)
	require.Equal(t, workspace.ID, bound().WorkspaceID.UUID)
	require.Equal(t, 2, outcomes())

	// A user message that reaches the chat while a request waits answers
	// it in the user's own words, so the request can no longer be
	// approved.
	request("call-3", other)
	dbgen.ChatMessage(t, db, database.ChatMessage{
		ChatID:    chat.ID,
		CreatedBy: uuid.NullUUID{UUID: member.ID, Valid: true},
		Role:      database.ChatMessageRoleUser,
		Content: pqtype.NullRawMessage{
			RawMessage: json.RawMessage(`[{"type":"text","text":"make a new workspace instead"}]`),
			Valid:      true,
		},
	})
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-3", Approve: true})
	_ = requireSDKError(t, err, http.StatusConflict)
	listed, err = owner.ForkChatWorkspaceAttachments(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, listed, 3)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusSuperseded, listed[2].Status)
}

func TestForkChatWorkspaceAttachmentsExperimentOff(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	client, db := newChatClientWithDatabase(t, withChatWorkerDisabled)
	admin := coderdtest.CreateFirstUser(t, client.Client)
	modelConfig := createChatModel(t, client)
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    admin.OrganizationID,
		OwnerID:           admin.UserID,
		LastModelConfigID: modelConfig.ID,
	})

	_, err := client.ForkChatWorkspaceAttachments(ctx, chat.ID)
	_ = requireSDKError(t, err, http.StatusForbidden)
	_, err = client.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-1", Approve: true})
	_ = requireSDKError(t, err, http.StatusForbidden)
}
