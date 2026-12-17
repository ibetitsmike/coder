package coderd_test

// This file is fork code for issue #604: it covers the notice that chats get
// when an admin deletes an MCP server config they selected.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkMCPServerDeletedNotice(t *testing.T) {
	t.Parallel()

	const notice = "An administrator deleted the MCP server `Deleted MCP`, so its tools are no longer available in this chat."

	setup := func(t *testing.T, experiments ...codersdk.Experiment) (database.Store, *codersdk.Client, codersdk.CreateFirstUserResponse) {
		t.Helper()
		db, ps := dbtestutil.NewDB(t)
		client := coderdtest.New(t, &coderdtest.Options{
			Database: db,
			Pubsub:   ps,
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				for _, e := range experiments {
					dv.Experiments = append(dv.Experiments, string(e))
				}
			}),
		})
		return db, client, coderdtest.CreateFirstUser(t, client)
	}
	createConfig := func(t *testing.T, client *codersdk.Client, orgID uuid.UUID, slug, name string) codersdk.MCPServerConfig {
		t.Helper()
		cfg, err := client.CreateMCPServerConfig(testutil.Context(t, testutil.WaitLong), orgID, codersdk.CreateMCPServerConfigRequest{
			DisplayName:   name,
			Slug:          slug,
			Transport:     "streamable_http",
			URL:           "https://mcp.example.com/" + slug,
			AuthType:      "none",
			Availability:  "default_off",
			Enabled:       true,
			ToolAllowList: []string{},
			ToolDenyList:  []string{},
		})
		require.NoError(t, err)
		return cfg
	}
	notices := func(t *testing.T, db database.Store, chatID uuid.UUID) []string {
		t.Helper()
		//nolint:gocritic // The test reads the chat's messages directly.
		msgs, err := db.GetChatMessagesByChatID(dbauthz.AsSystemRestricted(testutil.Context(t, testutil.WaitShort)), database.GetChatMessagesByChatIDParams{ChatID: chatID})
		require.NoError(t, err)
		var texts []string
		for _, m := range msgs {
			if m.Role == database.ChatMessageRoleSystem && m.Visibility == database.ChatMessageVisibilityUser {
				texts = append(texts, string(m.Content.RawMessage))
			}
		}
		return texts
	}

	t.Run("TellsChatsThatSelectedTheServer", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		db, client, owner := setup(t, codersdk.ExperimentForkMCPAvailability)
		_, member := coderdtest.CreateAnotherUser(t, client, owner.OrganizationID)
		model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: owner.OrganizationID})
		// The backtick in the name would break out of the notice's code span.
		deleted := createConfig(t, client, owner.OrganizationID, "deleted-mcp", "Deleted `MCP")
		kept := createConfig(t, client, owner.OrganizationID, "kept-mcp", "Kept MCP")

		chat := func(ids ...uuid.UUID) database.Chat {
			return dbgen.Chat(t, db, database.Chat{
				OrganizationID:    owner.OrganizationID,
				OwnerID:           member.ID,
				LastModelConfigID: model.ID,
				MCPServerIDs:      ids,
			})
		}
		mine := chat(deleted.ID, kept.ID)
		ownerChat := dbgen.Chat(t, db, database.Chat{
			OrganizationID:    owner.OrganizationID,
			OwnerID:           owner.UserID,
			LastModelConfigID: model.ID,
			MCPServerIDs:      []uuid.UUID{deleted.ID},
		})
		other := chat(kept.ID)
		archived := chat(deleted.ID)
		//nolint:gocritic // The test archives the chat directly.
		_, err := db.ArchiveChatByID(dbauthz.AsSystemRestricted(ctx), archived.ID)
		require.NoError(t, err)

		require.NoError(t, client.DeleteMCPServerConfig(ctx, owner.OrganizationID, deleted.ID))

		for _, id := range []uuid.UUID{mine.ID, ownerChat.ID} {
			testutil.Eventually(ctx, t, func(_ context.Context) bool {
				return len(notices(t, db, id)) > 0
			}, testutil.IntervalFast)
			got := notices(t, db, id)
			require.Len(t, got, 1)
			require.Contains(t, got[0], notice)
		}
		require.Empty(t, notices(t, db, other.ID))
		require.Empty(t, notices(t, db, archived.ID))

		//nolint:gocritic // The test reads the chat directly.
		after, err := db.GetChatByID(dbauthz.AsSystemRestricted(ctx), mine.ID)
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{kept.ID}, after.MCPServerIDs)
	})
}
