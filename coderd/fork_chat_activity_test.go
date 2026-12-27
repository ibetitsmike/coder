package coderd_test

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatActivity(t *testing.T) {
	t.Parallel()

	for name, enabled := range map[string]bool{"Enabled": true, "Disabled": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			db, ps := dbtestutil.NewDB(t)
			var children, descendants, queries atomic.Int64
			admin, _ := newChatClientWithDatabase(t, withChatWorkerDisabled, func(o *coderdtest.Options) {
				o.Database, o.Pubsub = chatTreeCountStore{Store: db, children: &children, descendants: &descendants, activity: &queries}, ps
				o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkNestedSubagents))
				if enabled {
					o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkChatActivity))
				}
			})
			first := coderdtest.CreateFirstUser(t, admin.Client)
			model := createChatModel(t, admin)
			ownerClient, owner := coderdtest.CreateAnotherUser(t, admin.Client, first.OrganizationID)
			viewerClient, viewer := coderdtest.CreateAnotherUser(t, admin.Client, first.OrganizationID)
			fdb, err := forkdb.From(db)
			require.NoError(t, err)

			want := map[uuid.UUID]codersdk.ForkChatActivity{}
			newChat := func(owner uuid.UUID, root, parent *database.Chat, status database.ChatStatus, activity codersdk.ForkChatActivity) database.Chat {
				seed := database.Chat{OrganizationID: first.OrganizationID, OwnerID: owner, LastModelConfigID: model.ID, Status: status}
				if parent != nil {
					seed.RootChatID = uuid.NullUUID{UUID: root.ID, Valid: true}
					seed.ParentChatID = uuid.NullUUID{UUID: parent.ID, Valid: true}
				}
				chat := dbgen.Chat(t, db, seed)
				want[chat.ID] = activity
				return chat
			}
			agentID := uuid.New()
			watch := func(chat database.Chat) {
				wakeup := insertForkChatWakeup(t, db, chat, func(p *forkdb.InsertChatWakeupParams) {
					p.Kind, p.IntervalSeconds = forkdb.ChatWakeupKindEvents, sql.NullInt32{}
					p.ExpiresAt = p.NextRunAt
				})
				_, err := fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
					ID: uuid.New(), WakeupID: wakeup.ID, Kind: forkdb.ChatWakeupWatchKindProcess, Spec: json.RawMessage(`{}`), CreatedAt: dbtime.Now(),
					AgentID: uuid.NullUUID{UUID: agentID, Valid: true}, ProcessID: sql.NullString{String: "p", Valid: true},
				})
				require.NoError(t, err)
			}
			ask := func(chat database.Chat) {
				_, err := fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{ChatID: chat.ID, ToolCallID: "c", Questions: json.RawMessage(`[]`)})
				require.NoError(t, err)
			}
			type activity = codersdk.ForkChatActivity
			const idle, running = database.ChatStatusWaiting, database.ChatStatusRunning

			// Nothing left, on the same workspace agent as the chats below.
			newChat(owner.ID, nil, nil, idle, activity{})
			// Only children, which are not at work.
			pausedRoot := newChat(owner.ID, nil, nil, idle, activity{ActiveSubagents: 2})
			newChat(owner.ID, &pausedRoot, &pausedRoot, database.ChatStatusPaused, activity{})
			newChat(owner.ID, &pausedRoot, &pausedRoot, database.ChatStatusRequiresAction, activity{})
			// Only a child that is at work.
			busyRoot := newChat(owner.ID, nil, nil, idle, activity{ActiveSubagents: 1, Working: true})
			newChat(owner.ID, &busyRoot, &busyRoot, database.ChatStatusInterrupting, activity{})
			ask(busyRoot) // The pending workspace request of a root changes no count.
			// Only a command.
			watch(newChat(owner.ID, nil, nil, idle, activity{BackgroundCommands: 1, Working: true}))
			// Only a question.
			askedRoot := newChat(owner.ID, nil, nil, idle, activity{UnansweredQuestions: 1})
			ask(newChat(owner.ID, &askedRoot, &askedRoot, idle, activity{}))
			// Mixed and nested. The idle child waits for its own command, and the
			// asking child for the user, although it has a command too.
			mixed := newChat(owner.ID, nil, nil, idle, activity{ActiveSubagents: 2, BackgroundCommands: 1, UnansweredQuestions: 1, Working: true})
			watch(mixed)
			child := newChat(owner.ID, &mixed, &mixed, idle, activity{ActiveSubagents: 1, BackgroundCommands: 1, Working: true})
			watch(child)
			newChat(owner.ID, &mixed, &child, running, activity{})
			asking := newChat(owner.ID, &mixed, &mixed, idle, activity{BackgroundCommands: 1, Working: true})
			watch(asking)
			ask(asking)
			newChat(owner.ID, &mixed, &mixed, idle, activity{})
			// The owner may not read the running chat of another user below the
			// child, which also hides the owner's running chat below that.
			hidden := newChat(owner.ID, nil, nil, idle, activity{})
			hiddenChild := newChat(owner.ID, &hidden, &hidden, idle, activity{})
			foreign := newChat(first.UserID, &hidden, &hiddenChild, running, activity{})
			newChat(owner.ID, &hidden, &foreign, running, activity{})
			delete(want, foreign.ID)
			// An archived family counts nothing.
			archived := newChat(owner.ID, nil, nil, idle, activity{})
			archivedChild := newChat(owner.ID, &archived, &archived, running, activity{})
			for _, chat := range []database.Chat{archivedChild, archived} {
				//nolint:gocritic // The test archives chats without a running worker.
				_, err := db.ArchiveChatByID(dbauthz.AsSystemRestricted(ctx), chat.ID)
				require.NoError(t, err)
			}

			get := func(client *codersdk.Client, path string, out any) {
				t.Helper()
				queries.Store(0)
				res, err := client.Request(ctx, http.MethodGet, path, nil)
				require.NoError(t, err)
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, res.StatusCode, string(body))
				require.NoError(t, json.Unmarshal(body, out))
				if enabled {
					require.EqualValues(t, 1, queries.Load(), "one query for a response")
				} else {
					require.Zero(t, queries.Load())
					require.NotContains(t, string(body), "fork_activity")
				}
			}
			// check compares the activity of chats and their children and returns
			// how many it saw.
			var check func(chats []codersdk.Chat) int
			check = func(chats []codersdk.Chat) int {
				t.Helper()
				seen := len(chats)
				for _, chat := range chats {
					if enabled {
						require.NotNil(t, chat.ForkActivity)
						require.Equal(t, want[chat.ID], *chat.ForkActivity, "chat %s", chat.ID)
					}
					seen += check(chat.Children)
				}
				return seen
			}

			var chats []codersdk.Chat
			get(ownerClient, "/api/v2/chats", &chats)
			require.Equal(t, 16, check(chats))
			for id := range want {
				var chat codersdk.Chat
				get(ownerClient, "/api/v2/chats/"+id.String(), &chat)
				check([]codersdk.Chat{chat})
			}

			// A viewer of a shared root may read its whole family, so the counts are
			// those of the owner.
			require.NoError(t, ownerClient.UpdateChatACL(ctx, mixed.ID, codersdk.UpdateChatACL{
				UserRoles: map[string]codersdk.ChatRole{viewer.ID.String(): codersdk.ChatRoleRead},
			}))
			get(viewerClient, "/api/v2/chats?q=source:shared_with_me", &chats)
			require.Len(t, chats, 1)
			require.Equal(t, 5, check(chats))
		})
	}
}
