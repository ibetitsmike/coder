package chatd

import (
	"context"
	"database/sql"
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

// Only a message that no user wrote, and that waited for a busy chat, keeps
// the skips of the turn before it.
func TestForkMCPSkipKeep(t *testing.T) {
	t.Parallel()

	ctx := chatdTestContext(t)
	server := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkMCPAvailability}}
	id := uuid.New()
	row := func(ctx context.Context, queued bool) database.ChatMessage {
		content, err := chatprompt.MarshalParts(forkAddMCPSkips(ctx, []codersdk.ChatMessagePart{codersdk.ChatMessageText("hi")}))
		require.NoError(t, err)
		return database.ChatMessage{
			Role: database.ChatMessageRoleUser, Content: content, ContentVersion: chatprompt.CurrentContentVersion,
			QueuedMessageID: sql.NullInt64{Int64: 1, Valid: queued},
		}
	}
	skip := row(server.ForkWithSkippedMCPServers(ctx, []uuid.UUID{id}), false)
	summary := skip
	summary.Compressed, summary.Visibility = true, database.ChatMessageVisibilityModel
	kept, direct := row(server.forkKeepingMCPSkips(ctx), true), row(server.forkKeepingMCPSkips(ctx), false)
	user := row(server.ForkWithSkippedMCPServers(ctx, []uuid.UUID{uuid.Nil}), true)

	for name, tc := range map[string]struct {
		rows []database.ChatMessage
		want []uuid.UUID
	}{
		"DuringTheTurn":     {[]database.ChatMessage{skip, kept, kept}, []uuid.UUID{id}},
		"AfterACompaction":  {[]database.ChatMessage{summary, kept}, []uuid.UUID{id}},
		"AfterTheTurn":      {[]database.ChatMessage{skip, direct}, nil},
		"UserMessage":       {[]database.ChatMessage{skip, user}, nil},
		"AfterAUserMessage": {[]database.ChatMessage{skip, user, kept}, nil},
	} {
		got, err := forkTurnMCPSkips(tc.rows)
		require.NoError(t, err, name)
		require.Equal(t, tc.want, got, name)
	}

	// The end report of a workflow has the mark.
	f := newForkWorkflowFixture(t)
	f.server = newInternalTestServer(t, f.db, f.ps, withInternalTestServerExperiments(server.experiments))
	parent := f.parentStatus(ctx, t, database.ChatStatusRunning)
	(&workflowRun{p: f.server, id: uuid.New(), parent: parent, result: &runWorkflowResult{Status: workflowStatusCompleted}}).notify(ctx)
	queued, err := f.db.GetChatQueuedMessages(ctx, parent.ID)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	kept.Content.RawMessage = queued[0].Content
	require.True(t, forkKeepsMCPSkips(kept))
}
