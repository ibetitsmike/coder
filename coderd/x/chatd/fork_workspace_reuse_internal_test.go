//go:build linux

package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	coderdpubsub "github.com/coder/coder/v2/coderd/pubsub"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// forkSkipWorkspaceConfirmation is the choice of the user.
func forkSkipWorkspaceConfirmation(ctx context.Context, t *testing.T, db database.Store, userID uuid.UUID) {
	t.Helper()
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	require.NoError(t, fdb.UpsertUserChatWorkspaceReuseSkipConfirmation(ctx, forkdb.UpsertUserChatWorkspaceReuseSkipConfirmationParams{UserID: userID, SkipConfirmation: true}))
}

// TestForkWorkspaceReuseOptOut names who gets no question. Every other request
// waits for the user.
func TestForkWorkspaceReuseOptOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		asks     bool
		policy   string
		noChoice bool
		shared   bool
		noOrigin bool
		bound    bool                // The chat already has the workspace.
		replies  int                 // Follow the message that started the turn.
		send     *SendMessageOptions // Starts the turn instead of the user.
		fileOnly bool                // send has a file and no text.
	}{
		{name: "Own"},
		{name: "PolicyOff", policy: "false"},
		{name: "NotChosen", noChoice: true, asks: true},
		{name: "BoundNotChosen", noChoice: true, bound: true},
		{name: "LongTurn", replies: 60},
		{name: "Policy", policy: "true", asks: true},
		{name: "PolicyUnreadable", policy: "?", asks: true},
		{name: "OtherOwner", shared: true, asks: true},
		{name: "NoOrigin", noOrigin: true, asks: true},
		{name: "Automation", send: &SendMessageOptions{AutomationID: uuid.NullUUID{UUID: uuid.New(), Valid: true}}, asks: true},
		{name: "LoopWakeup", send: &SendMessageOptions{forkOrigin: codersdk.ChatPartOriginAutomation}, asks: true},
		{name: "ModelWakeup", send: &SendMessageOptions{forkOrigin: codersdk.ChatPartOriginAgent}, asks: true},
		{name: "NextUserMessage", send: &SendMessageOptions{}},
		{name: "FileOnly", send: &SendMessageOptions{}, fileOnly: true, asks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := chatdTestContext(t)
			f := newListWorkspacesFixture(t)
			if !tc.noOrigin {
				f.server.experiments = append(f.server.experiments, codersdk.ExperimentForkVersionedParts)
			}
			if !tc.noChoice {
				forkSkipWorkspaceConfirmation(ctx, t, f.db, f.user.ID)
			}
			if tc.policy != "" {
				require.NoError(t, f.db.UpsertRuntimeConfig(ctx, database.UpsertRuntimeConfigParams{Key: WorkspaceReuseRequireConfirmationKey, Value: tc.policy}))
			}
			chat := f.rootChat(t, nil)
			if tc.send != nil {
				setChatStatus(ctx, t, f.db, chat.ID, database.ChatStatusWaiting, "")
				tc.send.ChatID, tc.send.CreatedBy = chat.ID, chat.OwnerID
				tc.send.Content = []codersdk.ChatMessagePart{codersdk.ChatMessageText("Use my workspace.")}
				if tc.fileOnly {
					file, err := f.db.InsertChatFile(ctx, database.InsertChatFileParams{OwnerID: chat.OwnerID, OrganizationID: chat.OrganizationID, Name: "a.png", Mimetype: "image/png", Data: []byte("png")})
					require.NoError(t, err)
					tc.send.Content = []codersdk.ChatMessagePart{codersdk.ChatMessageFile(file.ID, "image/png", "a.png")}
				}
				_, err := f.server.SendMessage(ctx, *tc.send)
				require.NoError(t, err)
			}
			seed, owner := database.WorkspaceTable{}, f.user.Username
			if tc.shared {
				seed, owner = database.WorkspaceTable{OwnerID: f.sharer.ID, UserACL: database.WorkspaceACL{f.user.ID.String(): {Permissions: []policy.Action{policy.ActionRead, policy.ActionSSH}}}}, f.sharer.Username
			}
			workspace := f.workspace(t, "box", seed)
			if tc.bound {
				_, err := f.db.UpdateChatWorkspaceBinding(ctx, database.UpdateChatWorkspaceBindingParams{ID: chat.ID, WorkspaceID: uuid.NullUUID{UUID: workspace.ID, Valid: true}})
				require.NoError(t, err)
			}
			for range tc.replies {
				dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
			}

			var mu sync.Mutex
			var selected uuid.UUID
			f.turn = forkToolsOption{workspaceMu: &mu, selectWorkspace: func(chat database.Chat) {
				require.False(t, mu.TryLock(), "create_workspace waits")
				selected = chat.WorkspaceID.UUID
			}}
			fdb, err := forkdb.From(f.db)
			require.NoError(t, err)
			// The page of the owner learns of the workspace from a status event.
			var events []string
			last := make(chan struct{})
			cancel, err := f.server.pubsub.Subscribe(coderdpubsub.ChatWatchEventChannel(f.user.ID), func(_ context.Context, payload []byte) {
				var event codersdk.ChatWatchEvent
				_ = json.Unmarshal(payload, &event)
				switch event.Kind {
				case codersdk.ChatWatchEventKindStatusChange:
					events = append(events, fmt.Sprint(event.Chat.Status, event.Chat.WorkspaceID))
				case codersdk.ChatWatchEventKindDeleted:
					close(last)
				}
			})
			require.NoError(t, err)
			defer cancel()

			// The second call is the first one again after a restart.
			for range 2 {
				resp := f.request(t, chat, workspace.ID.String(), owner+"/box")
				require.False(t, resp.IsError, resp.Content)
				require.Equal(t, !tc.asks, forkWorkspaceAttached(requestWorkspaceToolName, json.RawMessage(resp.Content)), resp.Content)
				bound, waits, _ := f.state(t, chat)
				require.Equal(t, !tc.asks, bound.UUID == workspace.ID)
				require.Equal(t, tc.asks, waits)
				family, err := fdb.GetChatFamilyActivity(ctx, chat.ID)
				require.NoError(t, err)
				require.Len(t, family, 1)
				require.Equal(t, tc.asks, family[0].AsksQuestion, "a chat that got its workspace waits for no answer")
				listed, err := fdb.GetChatActivityByChatIDs(ctx, []uuid.UUID{chat.ID})
				require.NoError(t, err)
				require.Equal(t, tc.asks, len(listed) == 1 && listed[0].AsksQuestion)
				require.Equal(t, !tc.asks && !tc.bound, selected == workspace.ID)
				require.False(t, forkWorkspaceAttached("propose_plan", json.RawMessage(resp.Content)), "only this tool")
			}
			f.server.publishChatPubsubEvent(chat, codersdk.ChatWatchEventKindDeleted, nil)
			testutil.TryReceive(ctx, t, last)
			var want []string
			if !tc.asks && !tc.bound {
				want = []string{fmt.Sprint(codersdk.ChatStatusRunning, &workspace.ID)}
			}
			require.Equal(t, want, events)
		})
	}
}

// forkAttachDB counts the attaches of its server. After the first one it
// waits, with the result not saved, until the server stops.
type forkAttachDB struct {
	database.Store
	attaches *atomic.Int32
	stop     bool
	bound    *context.Context
	attached chan struct{}
}

func (s forkAttachDB) ForkUnwrap() database.Store         { return s.Store }
func (forkAttachDB) ForkWrap(s forkdb.Store) forkdb.Store { return s }

func (s forkAttachDB) UpdateChatWorkspaceBinding(ctx context.Context, arg database.UpdateChatWorkspaceBindingParams) (database.Chat, error) {
	if s.bound != nil {
		s.attaches.Add(1)
		*s.bound = ctx
	}
	return s.Store.UpdateChatWorkspaceBinding(ctx, arg)
}

func (s forkAttachDB) InTx(fn func(database.Store) error, opts *database.TxOptions) error {
	var bound context.Context
	err := s.Store.InTx(func(tx database.Store) error {
		inner := s
		inner.Store, inner.bound = tx, &bound
		return fn(inner)
	}, opts)
	if err == nil && bound != nil && s.stop && s.attaches.Load() == 1 {
		s.attached <- struct{}{}
		<-bound.Done()
	}
	return err
}

// TestForkWorkspaceReuseTurn attaches a workspace in a turn, with bash and
// with native tools, and the next command of the same turn runs in it. With
// Restart, the server stops after the attach and before it saves the result.
func TestForkWorkspaceReuseTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ flat, restart bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		t.Run(fmt.Sprintf("Flat=%v/Restart=%v", tc.flat, tc.restart), func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, forkCLIE2ETimeout)
			marker := filepath.Join(t.TempDir(), "ran")
			attached := make(chan struct{}, 1)
			var attaches atomic.Int32
			var dialed sync.Map
			var workspace atomic.Pointer[database.GetWorkspacesRow]
			f := newForkCLIE2E(t, forkCLIE2EOptions{
				chatOrg: true, detached: true, production: !tc.flat, flat: tc.flat,
				experiments: codersdk.Experiments{codersdk.ExperimentForkWorkspaceReuse, codersdk.ExperimentForkVersionedParts},
				configure: func(server *Server) {
					rows, err := server.db.GetWorkspaces(ctx, database.GetWorkspacesParams{})
					require.NoError(t, err)
					require.Len(t, rows, 1)
					workspace.Store(&rows[0])
					forkSkipWorkspaceConfirmation(ctx, t, server.db, rows[0].OwnerID)
					server.forkMayUpload = func(context.Context, database.Workspace) bool { return true }
					server.db = forkAttachDB{Store: server.db, attaches: &attaches, stop: tc.restart, attached: attached}
					dial := server.agentConnFn
					server.agentConnFn = func(ctx context.Context, id uuid.UUID) (workspacesdk.AgentConn, func(), error) {
						dialed.Store(id, true)
						return dial(ctx, id)
					}
				},
				step: func(i int, _ *chattest.AnthropicRequest) []chattest.AnthropicChunk {
					id, name := workspace.Load().ID.String(), workspace.Load().OwnerUsername+"/"+workspace.Load().Name
					run := "echo ran >> " + forkCLIE2EQuote(marker)
					switch {
					case i == 0 && tc.flat:
						return chattest.AnthropicToolCallChunks(requestWorkspaceToolName, `{"workspace_id":"`+id+`","name":"`+name+`"}`)
					case i == 0:
						return forkCLIBashStep(t, "coder tool request_workspace --workspace_id "+id+" --name "+name)
					case i == 1 && tc.flat:
						return chattest.AnthropicToolCallChunks("execute", `{"command":"`+run+`"}`)
					case i == 1:
						return forkCLIBashStep(t, run)
					}
					return nil
				},
			})
			if tc.restart {
				testutil.RequireReceive(ctx, t, attached)
				require.NoError(t, f.server.Close())
				require.Empty(t, f.results(t), "the result is not saved")
				f.server = f.serve()
			}
			chat := f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, workspace.Load().ID, chat.WorkspaceID.UUID)
			require.EqualValues(t, 1, attaches.Load())
			require.Len(t, f.streams(), 3, "the turn goes on after the attach")
			ran, err := os.ReadFile(marker)
			require.NoError(t, err)
			require.Equal(t, "ran\n", string(ran))
			_, ok := dialed.Load(f.agent.manifest.AgentID)
			require.True(t, ok, "the command runs in the attached workspace")
			fdb, err := forkdb.From(f.db)
			require.NoError(t, err)
			_, err = fdb.GetPendingChatDescendantQuestion(ctx, chat.ID)
			require.ErrorIs(t, err, sql.ErrNoRows)
		})
	}
}

// TestForkWorkspaceReuseSteered starts a turn as the user, who skips the
// question. Another chat sends a message in the middle of it, so the request
// that follows asks.
func TestForkWorkspaceReuseSteered(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	started, sent := make(chan struct{}), make(chan struct{})
	var command string
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		chatOrg: true, detached: true, production: true,
		experiments: codersdk.Experiments{codersdk.ExperimentForkWorkspaceReuse, codersdk.ExperimentForkVersionedParts},
		configure: func(server *Server) {
			rows, err := server.db.GetWorkspaces(ctx, database.GetWorkspacesParams{})
			require.NoError(t, err)
			command = "coder tool request_workspace --workspace_id " + rows[0].ID.String() + " --name " + rows[0].OwnerUsername + "/" + rows[0].Name
			forkSkipWorkspaceConfirmation(ctx, t, server.db, rows[0].OwnerID)
			server.forkMayUpload = func(context.Context, database.Workspace) bool { return true }
		},
		step: func(i int, _ *chattest.AnthropicRequest) []chattest.AnthropicChunk {
			switch i {
			case 0:
				close(started)
				<-sent
				return forkCLIBashStep(t, "coder tool list_workspaces")
			case 1:
				return forkCLIBashStep(t, command)
			}
			return nil
		},
	})
	testutil.TryReceive(ctx, t, started)
	_, err := f.server.SendMessage(f.ctx, SendMessageOptions{
		ChatID: f.chat.ID, CreatedBy: f.chat.OwnerID, BusyBehavior: SendMessageBusyBehaviorSteer, forkOrigin: codersdk.ChatPartOriginAgent,
		Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText("Use the workspace.")},
	})
	require.NoError(t, err)
	close(sent)
	chat := f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 2, "the request ends the turn")
	require.Contains(t, string(f.streams()[1].Messages[len(f.streams()[1].Messages)-1].Content), "Use the workspace.")
	require.False(t, chat.WorkspaceID.Valid)
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	_, err = fdb.GetPendingChatDescendantQuestion(ctx, chat.ID)
	require.NoError(t, err)
}
