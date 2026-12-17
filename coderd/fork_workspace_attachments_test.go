package coderd_test

// This file is fork code: it covers the workspace attachment routes of the
// fork-workspace-reuse experiment.

import (
	"cmp"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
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
		lastUserID, err := fdb.GetLastAuthoredChatUserMessageID(sysCtx, chat.ID)
		require.NoError(t, err)
		_, err = fdb.InsertChatWorkspaceAttachmentRequest(sysCtx, forkdb.InsertChatWorkspaceAttachmentRequestParams{
			OrganizationID:         admin.OrganizationID,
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
	// outcomes counts the answers the chat was told. Each one is a
	// model-visible user message and a user-visible system notice, and
	// neither names an author, so neither reads as words the owner typed.
	outcomes := func() int {
		t.Helper()
		// The user's view and the model's view together hold every
		// message.
		shown, err := db.GetChatMessagesByChatID(sysCtx, database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
		require.NoError(t, err)
		prompt, err := db.GetChatMessagesForPromptByChatID(sysCtx, chat.ID)
		require.NoError(t, err)
		byID := map[int64]database.ChatMessage{}
		for _, msg := range append(shown, prompt...) {
			byID[msg.ID] = msg
		}
		messages := slices.SortedFunc(maps.Values(byID), func(a, b database.ChatMessage) int { return cmp.Compare(a.ID, b.ID) })
		queued, err := db.GetChatQueuedMessages(sysCtx, chat.ID)
		require.NoError(t, err)
		require.Empty(t, queued, "the outcome is not queued as the owner")
		var unauthored []database.ChatMessage
		for _, msg := range messages {
			if msg.CreatedBy.Valid {
				require.NotContains(t, string(msg.Content.RawMessage), chattool.WorkspaceAttachmentResultPrefix)
				continue
			}
			unauthored = append(unauthored, msg)
		}
		require.Zero(t, len(unauthored)%2, "outcomes come in pairs")
		for i := 0; i < len(unauthored); i += 2 {
			result, notice := unauthored[i], unauthored[i+1]
			require.Equal(t, database.ChatMessageRoleUser, result.Role)
			require.Equal(t, database.ChatMessageVisibilityModel, result.Visibility)
			require.Contains(t, string(result.Content.RawMessage), chattool.WorkspaceAttachmentResultPrefix)
			require.Equal(t, database.ChatMessageRoleSystem, notice.Role)
			require.Equal(t, database.ChatMessageVisibilityUser, notice.Visibility)
			require.NotContains(t, string(notice.Content.RawMessage), chattool.WorkspaceAttachmentResultPrefix)
		}
		return len(unauthored) / 2
	}
	// idle ends the turn an outcome started, as a worker would.
	idle := func() {
		t.Helper()
		_, err := db.UpdateChatStatus(sysCtx, database.UpdateChatStatusParams{ID: chat.ID, Status: database.ChatStatusWaiting})
		require.NoError(t, err)
	}
	status := func() database.ChatStatus {
		t.Helper()
		got, err := db.GetChatByID(sysCtx, chat.ID)
		require.NoError(t, err)
		return got.Status
	}
	bound := func() database.Chat {
		t.Helper()
		got, err := db.GetChatByID(sysCtx, chat.ID)
		require.NoError(t, err)
		return got
	}
	approve := codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-1", WorkspaceID: workspace.ID, Approve: true}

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
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: " ", WorkspaceID: workspace.ID, Approve: true})
	_ = requireSDKError(t, err, http.StatusBadRequest)
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-1", Approve: true})
	_ = requireSDKError(t, err, http.StatusBadRequest)
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "missing", WorkspaceID: workspace.ID, Approve: true})
	_ = requireSDKError(t, err, http.StatusNotFound)
	// An answer for another workspace than the one shown changes nothing.
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-1", WorkspaceID: other.ID, Approve: true})
	_ = requireSDKError(t, err, http.StatusConflict)
	// A busy chat cannot take the outcome, so the answer waits.
	_, err = db.UpdateChatStatus(sysCtx, database.UpdateChatStatusParams{ID: chat.ID, Status: database.ChatStatusRunning})
	require.NoError(t, err)
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, approve)
	_ = requireSDKError(t, err, http.StatusConflict)
	idle()
	require.False(t, bound().WorkspaceID.Valid)
	require.Zero(t, outcomes())
	listed, err = owner.ForkChatWorkspaceAttachments(ctx, chat.ID)
	require.NoError(t, err)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusPending, listed[0].Status)

	got, err := owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, approve)
	require.NoError(t, err)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusAttached, got.Status)
	require.NotNil(t, got.DecidedAt)
	require.Equal(t, workspace.ID, bound().WorkspaceID.UUID)
	require.Equal(t, 1, outcomes(), "the chat is told the answer once")
	require.Equal(t, database.ChatStatusRunning, status(), "the outcome starts a turn")

	// A replayed answer returns the outcome and tells the chat nothing new.
	got, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, approve)
	require.NoError(t, err)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusAttached, got.Status)
	require.Equal(t, 1, outcomes())
	// Another answer is stale.
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-1", WorkspaceID: workspace.ID})
	_ = requireSDKError(t, err, http.StatusConflict)
	idle()

	// A later request for another workspace on the bound chat is refused,
	// and the binding stays.
	request("call-2", other)
	got, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-2", WorkspaceID: other.ID, Approve: true})
	require.NoError(t, err)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusRefused, got.Status)
	require.Equal(t, workspace.ID, bound().WorkspaceID.UUID)
	require.Equal(t, 2, outcomes())
	idle()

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
	_, err = owner.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-3", WorkspaceID: other.ID, Approve: true})
	_ = requireSDKError(t, err, http.StatusConflict)
	listed, err = owner.ForkChatWorkspaceAttachments(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, listed, 3)
	require.Equal(t, codersdk.ForkChatWorkspaceAttachmentStatusSuperseded, listed[2].Status)
	require.Equal(t, 2, outcomes())
	for _, row := range listed {
		require.Equal(t, admin.OrganizationID, row.OrganizationID)
	}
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
	_, err = client.DecideForkChatWorkspaceAttachment(ctx, chat.ID, codersdk.ForkDecideWorkspaceAttachmentRequest{ToolCallID: "call-1", WorkspaceID: uuid.New(), Approve: true})
	_ = requireSDKError(t, err, http.StatusForbidden)
}
