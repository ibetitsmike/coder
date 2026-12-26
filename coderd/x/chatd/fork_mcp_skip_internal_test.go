package chatd

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// A dotted slug must match the sanitized tool name, and the rows that other
// readers of the step share stay as they are.
func TestForkSkipMCPServersDottedSlug(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitShort)
	server := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkMCPAvailability}}
	cfg := database.MCPServerConfig{ID: uuid.New(), Slug: "awslabs.docs", DisplayName: "AWS"}
	parts := forkAddMCPSkips(server.ForkWithSkippedMCPServers(ctx, []uuid.UUID{cfg.ID}), []codersdk.ChatMessagePart{codersdk.ChatMessageText("hi")})
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	rows := []database.ChatMessage{{Role: database.ChatMessageRoleUser, Content: content, ContentVersion: chatprompt.CurrentContentVersion}}

	kept, noted, skipped := server.forkSkipMCPServers([]database.MCPServerConfig{cfg}, rows)
	require.Empty(t, kept)
	require.Equal(t, content, rows[0].Content)
	require.NotEqual(t, content, noted[0].Content)
	require.Equal(t, forkclitool.ErrorUnavailable, skipped.unknownTool("awslabs_docs__search", "unknown").Code)

	// A stored skip has no effect after the experiment is turned off.
	kept, _, skipped = (&Server{}).forkSkipMCPServers([]database.MCPServerConfig{cfg}, rows)
	require.Len(t, kept, 1)
	require.Empty(t, skipped)

	// A spawn reads no rows then: this server has no store.
	_, err = (&Server{}).forkWithTurnMCPSkips(ctx, uuid.New())
	require.NoError(t, err)
}
