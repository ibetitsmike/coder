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
