package coderd_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkMCPServerDeletedNotice deletes an MCP server config through the
// API and checks which chats get the notice.
func TestForkMCPServerDeletedNotice(t *testing.T) {
	t.Parallel()

	const notice = "An administrator deleted the MCP server `Deleted MCP`, so its tools are no longer available in this chat."
	for _, tt := range []struct {
		name        string
		experiments []string
		want        []string
	}{
		{name: "ExperimentOn", experiments: []string{string(codersdk.ExperimentForkMCPAvailability)}, want: []string{notice}},
		{name: "ExperimentOff"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			//nolint:gocritic // The test reads and archives chats directly.
			ctx := dbauthz.AsSystemRestricted(testutil.Context(t, testutil.WaitLong))
			client, _, api := coderdtest.NewWithAPI(t, &coderdtest.Options{
				DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
					dv.Experiments = tt.experiments
				}),
			})
			db := api.Database
			owner := coderdtest.CreateFirstUser(t, client)
			_, member := coderdtest.CreateAnotherUser(t, client, owner.OrganizationID)
			model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: owner.OrganizationID})
			// The backtick and the newline would break out of the code span.
			deleted := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{OrganizationID: owner.OrganizationID, DisplayName: "Deleted` \nMCP"})
			kept := dbgen.MCPServerConfig(t, db, database.MCPServerConfig{OrganizationID: owner.OrganizationID})
			chat := func(ownerID uuid.UUID, serverIDs ...uuid.UUID) uuid.UUID {
				return dbgen.Chat(t, db, database.Chat{
					OrganizationID:    owner.OrganizationID,
					OwnerID:           ownerID,
					LastModelConfigID: model.ID,
					MCPServerIDs:      serverIDs,
				}).ID
			}
			memberChat := chat(member.ID, deleted.ID, kept.ID)
			ownerChat := chat(owner.UserID, deleted.ID)
			otherChat := chat(member.ID, kept.ID)
			archivedChat := chat(member.ID, deleted.ID)
			_, err := db.ArchiveChatByID(ctx, archivedChat)
			require.NoError(t, err)

			require.NoError(t, client.DeleteMCPServerConfig(ctx, owner.OrganizationID, deleted.ID))
			require.NoError(t, chatd.WaitUntilIdleForTest(ctx, api.ChatDaemon()))

			for chatID, want := range map[uuid.UUID][]string{memberChat: tt.want, ownerChat: tt.want, otherChat: nil, archivedChat: nil} {
				msgs, err := db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: chatID})
				require.NoError(t, err)
				var got []string
				for _, msg := range msgs {
					parts, err := chatprompt.ParseContent(msg)
					require.NoError(t, err)
					require.Len(t, parts, 1)
					require.Equal(t, database.ChatMessageVisibilityUser, msg.Visibility)
					got = append(got, parts[0].Text)
				}
				require.Equal(t, want, got)
			}
			after, err := db.GetChatByID(ctx, memberChat)
			require.NoError(t, err)
			require.Equal(t, []uuid.UUID{kept.ID}, after.MCPServerIDs)
		})
	}
}
