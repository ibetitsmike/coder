package chatd

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbmock"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk/agentconnmock"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// TestChatScratchMessage checks that the model hears about the chat's scratch
// directory once per prompt, only while fork-chat-scratch is on and the chat
// has a workspace.
func TestChatScratchMessage(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitShort)
	on := &Server{experiments: codersdk.Experiments{codersdk.ExperimentForkChatScratch}}
	chat := database.Chat{
		ID:          uuid.New(),
		WorkspaceID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
	}
	hello := tokenBudgetRow(t, database.ChatMessageRoleUser, database.ChatMessageVisibilityBoth, 0, codersdk.ChatMessageText("hello"))

	// scratch returns the text of a due message for rows, and the row that
	// syncForkContext would commit.
	scratch := func(t *testing.T, server *Server, chat database.Chat, rows ...database.ChatMessage) (string, database.ChatMessage, bool) {
		t.Helper()
		message, ok, err := server.chatScratchMessage(ctx, chat, rows)
		require.NoError(t, err)
		if !ok {
			return "", database.ChatMessage{}, false
		}
		require.Equal(t, database.ChatMessageRoleUser, message.Role)
		require.Equal(t, database.ChatMessageVisibilityModel, message.Visibility)
		row := database.ChatMessage{
			Role:           message.Role,
			Visibility:     message.Visibility,
			Content:        message.Content,
			ContentVersion: message.ContentVersion,
		}
		texts := memoryIndexTexts([]database.ChatMessage{row})
		require.Len(t, texts, 1)
		return texts[0], row, true
	}

	_, _, ok := scratch(t, &Server{}, chat, hello)
	require.False(t, ok, "experiment off")
	_, _, ok = scratch(t, on, database.Chat{ID: uuid.New()}, hello)
	require.False(t, ok, "chat without a workspace")

	text, row, ok := scratch(t, on, chat, hello)
	require.True(t, ok)
	require.Equal(t, chatScratchHeader+"~/.coder/chats/"+chat.ID.String()+"/tmp\n"+chatScratchGuidance, text)
	require.Contains(t, text, "$TMPDIR")
	_, _, ok = scratch(t, on, chat, hello, row)
	require.False(t, ok, "the prompt already shows the directory")

	// A child chat on the same workspace has its own directory, so the
	// parent's message does not count for it.
	child := database.Chat{ID: uuid.New(), WorkspaceID: chat.WorkspaceID}
	text, _, ok = scratch(t, on, child, hello, row)
	require.True(t, ok)
	require.Contains(t, text, child.ID.String())

	// Compaction leaves the summary and drops the message, so it is due again.
	summary := tokenBudgetRow(t, database.ChatMessageRoleUser, database.ChatMessageVisibilityModel, 0, codersdk.ChatMessageText("Compacted summary."))
	summary.Compressed = true
	_, _, ok = scratch(t, on, chat, summary)
	require.True(t, ok)
}

// TestForkChatScratchHeaders checks that the chat's agent connection asks for
// a chat scratch directory only while fork-chat-scratch is on.
func TestForkChatScratchHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		experiments codersdk.Experiments
		wantScratch bool
	}{
		{name: "Off"},
		{name: "On", experiments: codersdk.Experiments{codersdk.ExperimentForkChatScratch}, wantScratch: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			db := dbmock.NewMockStore(ctrl)
			workspaceID := uuid.New()
			expectLiveWorkspace(db, workspaceID)
			agent := database.WorkspaceAgent{
				ID:                       uuid.New(),
				Name:                     "main",
				CreatedAt:                time.Now().Add(-time.Second),
				ConnectionTimeoutSeconds: 600,
			}
			chat := database.Chat{
				ID:          uuid.New(),
				WorkspaceID: uuid.NullUUID{UUID: workspaceID, Valid: true},
				AgentID:     uuid.NullUUID{UUID: agent.ID, Valid: true},
			}
			db.EXPECT().GetWorkspaceAgentByID(gomock.Any(), agent.ID).Return(agent, nil).Times(1)

			want := http.Header{
				workspacesdk.CoderChatIDHeader:          {chat.ID.String()},
				workspacesdk.CoderAncestorChatIDsHeader: {"null"},
			}
			if tc.wantScratch {
				want.Set(workspacesdk.ForkChatScratchHeader, "1")
			}
			conn := agentconnmock.NewMockAgentConn(ctrl)
			conn.EXPECT().SetExtraHeaders(want).Times(1)

			server := &Server{
				db:                             db,
				logger:                         slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
				clock:                          quartz.NewReal(),
				agentInactiveDisconnectTimeout: 30 * time.Second,
				dialTimeout:                    defaultDialTimeout,
				experiments:                    tc.experiments,
			}
			server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
				return conn, func() {}, nil
			}

			currentChat := chat
			workspaceCtx := turnWorkspaceContext{
				server:           server,
				chatStateMu:      &sync.Mutex{},
				currentChat:      &currentChat,
				loadChatSnapshot: func(context.Context, uuid.UUID) (database.Chat, error) { return database.Chat{}, nil },
			}
			defer workspaceCtx.close()

			gotConn, err := workspaceCtx.getWorkspaceConn(testutil.Context(t, testutil.WaitMedium))
			require.NoError(t, err)
			require.Same(t, conn, gotConn)
		})
	}
}
