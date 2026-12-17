package coderd_test

// This file is fork code for issue #604: it checks that the chat endpoints
// pass fork_skip_mcp_server_ids to chatd behind fork-mcp-availability.

import (
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/serpent"
)

func TestForkMCPSkipEndpoints(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	client, db := newChatClientWithDatabase(t, func(o *coderdtest.Options) {
		o.DeploymentValues.Experiments = serpent.StringArray{string(codersdk.ExperimentForkMCPAvailability)}
	})
	user := coderdtest.CreateFirstUser(t, client.Client)
	_ = createChatModel(t, client)
	cfg := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{
		OrganizationID: user.OrganizationID,
		DisplayName:    "GitHub",
		Availability:   "default_on",
		CreatedBy:      uuid.NullUUID{UUID: user.UserID, Valid: true},
	})
	text := func(s string) []codersdk.ChatInputPart {
		return []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: s}}
	}
	// skipIDs returns the skip parts of every stored user message and queued
	// message of the chat, in order.
	skipIDs := func(chatID uuid.UUID) []uuid.UUID {
		t.Helper()
		sysCtx := dbauthz.AsSystemRestricted(ctx)
		var ids []uuid.UUID
		collect := func(parts []codersdk.ChatMessagePart) {
			for _, part := range parts {
				if part.Type == codersdk.ChatMessagePartTypeHookContext && part.MCPServerConfigID.Valid {
					ids = append(ids, part.MCPServerConfigID.UUID)
				}
			}
		}
		messages, err := db.GetChatMessagesByChatID(sysCtx, database.GetChatMessagesByChatIDParams{ChatID: chatID})
		require.NoError(t, err)
		for _, msg := range messages {
			if msg.Role != database.ChatMessageRoleUser {
				continue
			}
			parts, err := chatprompt.ParseContent(msg)
			require.NoError(t, err)
			collect(parts)
		}
		queued, err := db.GetChatQueuedMessages(sysCtx, chatID)
		require.NoError(t, err)
		for _, msg := range queued {
			parts, err := chatprompt.ParseContent(database.ChatMessage{
				Role:           database.ChatMessageRoleUser,
				Content:        pqtype.NullRawMessage{RawMessage: msg.Content, Valid: len(msg.Content) > 0},
				ContentVersion: chatprompt.CurrentContentVersion,
			})
			require.NoError(t, err)
			collect(parts)
		}
		return ids
	}

	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID:       user.OrganizationID,
		Content:              text("without github"),
		MCPServerIDs:         []uuid.UUID{cfg.ID},
		ForkSkipMCPServerIDs: []uuid.UUID{cfg.ID},
	})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{cfg.ID}, skipIDs(chat.ID))

	_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{
		Content:              text("again without github"),
		ForkSkipMCPServerIDs: []uuid.UUID{cfg.ID, uuid.New()},
	})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{cfg.ID, cfg.ID}, skipIDs(chat.ID), "an unknown ID is dropped")
}
