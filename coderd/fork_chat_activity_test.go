package coderd_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/agentsdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatActivity(t *testing.T) {
	t.Parallel()

	for name, enabled := range map[string]bool{"Enabled": true, "Disabled": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitSuperLong)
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
			eventsWakeup := func(chat database.Chat) forkdb.ChatWakeup {
				return insertForkChatWakeup(t, db, chat, func(p *forkdb.InsertChatWakeupParams) {
					p.Kind, p.IntervalSeconds, p.ExpiresAt = forkdb.ChatWakeupKindEvents, sql.NullInt32{}, p.NextRunAt
				})
			}
			watch := func(chat database.Chat) {
				_, err := fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
					ID: uuid.New(), WakeupID: eventsWakeup(chat).ID, Kind: forkdb.ChatWakeupWatchKindProcess, Spec: json.RawMessage(`{}`), CreatedAt: dbtime.Now(),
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
			newChat(owner.ID, &pausedRoot, &pausedRoot, database.ChatStatusPaused, activity{Active: true})
			newChat(owner.ID, &pausedRoot, &pausedRoot, database.ChatStatusRequiresAction, activity{Active: true})
			// Only a child that is at work.
			busyRoot := newChat(owner.ID, nil, nil, idle, activity{ActiveSubagents: 1, Working: true, WaitsForAnswer: true})
			newChat(owner.ID, &busyRoot, &busyRoot, database.ChatStatusInterrupting, activity{Active: true})
			ask(busyRoot) // The pending workspace request of a root changes no count.
			// Only a command.
			watch(newChat(owner.ID, nil, nil, idle, activity{BackgroundCommands: 1, Working: true, Active: true}))
			// Only a child that waits for a pull request, which is no work.
			reviewRoot := newChat(owner.ID, nil, nil, idle, activity{ActiveSubagents: 1})
			review := newChat(owner.ID, &reviewRoot, &reviewRoot, idle, activity{Active: true})
			_, err = fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
				ID: uuid.New(), WakeupID: eventsWakeup(review).ID, Kind: forkdb.ChatWakeupWatchKindPullRequest, Spec: json.RawMessage(`{}`), CreatedAt: dbtime.Now(),
				PullRequestUrl: sql.NullString{String: "https://github.com/o/r/pull/1", Valid: true},
			})
			require.NoError(t, err)
			// Only a question.
			askedRoot := newChat(owner.ID, nil, nil, idle, activity{UnansweredQuestions: 1})
			ask(newChat(owner.ID, &askedRoot, &askedRoot, idle, activity{WaitsForAnswer: true}))
			// Mixed and nested. The idle child waits for its own command, and the
			// asking child for the user, although it has a command too.
			mixed := newChat(owner.ID, nil, nil, idle, activity{ActiveSubagents: 2, BackgroundCommands: 1, UnansweredQuestions: 1, Working: true, Active: true})
			watch(mixed)
			child := newChat(owner.ID, &mixed, &mixed, idle, activity{ActiveSubagents: 1, BackgroundCommands: 1, Working: true, Active: true})
			watch(child)
			newChat(owner.ID, &mixed, &child, running, activity{Active: true})
			asking := newChat(owner.ID, &mixed, &mixed, idle, activity{BackgroundCommands: 1, Working: true, WaitsForAnswer: true})
			watch(asking)
			ask(asking)
			newChat(owner.ID, &mixed, &mixed, idle, activity{})
			// The owner may not read the running chat of another user below the
			// child, which also hides the owner's running chat below that.
			hidden := newChat(owner.ID, nil, nil, idle, activity{})
			hiddenChild := newChat(owner.ID, &hidden, &hidden, idle, activity{})
			foreign := newChat(first.UserID, &hidden, &hiddenChild, running, activity{})
			newChat(owner.ID, &hidden, &foreign, running, activity{Active: true})
			delete(want, foreign.ID)
			// An archived family counts nothing.
			archived := newChat(owner.ID, nil, nil, idle, activity{})
			archivedChild := newChat(owner.ID, &archived, &archived, running, activity{})
			ask(archivedChild)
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
			require.Equal(t, 18, check(chats))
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

// insertForkProcessWatch adds an active wake-up of chat that waits for process
// and returns its ID.
func insertForkProcessWatch(ctx context.Context, t *testing.T, db database.Store, chat database.Chat, agentID uuid.UUID, process string) uuid.UUID {
	t.Helper()
	wakeup := insertForkChatWakeup(t, db, chat, func(p *forkdb.InsertChatWakeupParams) {
		p.Kind, p.IntervalSeconds, p.ExpiresAt = forkdb.ChatWakeupKindEvents, sql.NullInt32{}, p.NextRunAt
	})
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	_, err = fdb.InsertChatWakeupWatch(ctx, forkdb.InsertChatWakeupWatchParams{
		ID: uuid.New(), WakeupID: wakeup.ID, Kind: forkdb.ChatWakeupWatchKindProcess, Spec: json.RawMessage(`{}`), CreatedAt: dbtime.Now(),
		AgentID: uuid.NullUUID{UUID: agentID, Valid: true}, ProcessID: sql.NullString{String: process, Valid: true},
	})
	require.NoError(t, err)
	return wakeup.ID
}

// TestForkChatActivityWatch checks that every watch socket of the owner gets
// the new values when the newest command of a busy chat exits first, when the
// wake-up of the oldest is canceled, and when the chat is archived, which ends
// its last wake-up.
func TestForkChatActivityWatch(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	client, _ := newChatClientWithDatabase(t, withChatWorkerDisabled, func(o *coderdtest.Options) {
		o.Database, o.Pubsub = db, ps
		o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkChatActivity), string(codersdk.ExperimentForkChatWakeups))
	})
	user := coderdtest.CreateFirstUser(t, client.Client)
	workspace := dbfake.WorkspaceBuild(t, db, database.WorkspaceTable{OrganizationID: user.OrganizationID, OwnerID: user.UserID}).WithAgent().Do()
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID: user.OrganizationID, OwnerID: user.UserID,
		LastModelConfigID: createChatModel(t, client).ID, Status: database.ChatStatusRunning,
	})
	wakeups := map[string]uuid.UUID{}
	for _, process := range []string{"runs", "stays", "exits"} {
		wakeups[process] = insertForkProcessWatch(ctx, t, db, chat, workspace.Agents[0].ID, process)
	}
	var sockets []<-chan codersdk.ChatWatchEvent
	for range 3 {
		events, closer, err := client.WatchChats(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = closer.Close() })
		sockets = append(sockets, events)
	}
	requireActivity := func(want codersdk.ForkChatActivity) {
		t.Helper()
		for _, events := range sockets {
			for {
				event := testutil.RequireReceive(ctx, t, events)
				if event.ForkChange != nil && event.ForkChange.Activity != nil {
					require.Equal(t, []codersdk.ForkChatActivityUpdate{{ChatID: chat.ID, Activity: want}}, event.ForkChange.Activity)
					break
				}
			}
		}
	}

	agent, _, err := agentsdk.New(client.URL, agentsdk.WithFixedToken(workspace.AgentToken)).ConnectRPC210(ctx)
	require.NoError(t, err)
	defer agent.DRPCConn().Close()
	_, err = agent.(agentproto.DRPCForkChatProcessEventsClient).ReportChatProcessEvents(ctx, &agentproto.ReportChatProcessEventsRequest{
		Events: []*agentproto.ReportChatProcessEventsRequest_Event{{
			ChatId: chat.ID.String(), ProcessId: "exits",
			Kind: &agentproto.ReportChatProcessEventsRequest_Event_Exit_{Exit: &agentproto.ReportChatProcessEventsRequest_Event_Exit{}},
		}},
	})
	require.NoError(t, err)
	requireActivity(codersdk.ForkChatActivity{BackgroundCommands: 2, Working: true, Active: true})

	_, err = client.UpdateChatWakeup(ctx, chat.ID, wakeups["runs"], codersdk.UpdateChatWakeupRequest{Status: codersdk.ChatWakeupStatusCanceled})
	require.NoError(t, err)
	requireActivity(codersdk.ForkChatActivity{BackgroundCommands: 1, Working: true, Active: true})

	//nolint:gocritic // Only an idle chat can be archived.
	_, err = db.UpdateChatStatus(dbauthz.AsSystemRestricted(ctx), database.UpdateChatStatusParams{ID: chat.ID, Status: database.ChatStatusWaiting})
	require.NoError(t, err)
	for _, archived := range []bool{true, false} {
		require.NoError(t, client.UpdateChat(ctx, chat.ID, codersdk.UpdateChatRequest{Archived: &archived}))
		requireActivity(codersdk.ForkChatActivity{})
	}
}

// TestForkChatActivityTurn checks that a new turn of a root, from its start to
// its end, changes no value while a subagent and a command go on.
func TestForkChatActivityTurn(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	done, endTurn := make(chan struct{}), make(chan struct{})
	baseURL := chattest.NewOpenAI(t, func(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
		if !req.Stream {
			return chattest.OpenAINonStreamingResponse("title")
		}
		var users []string
		spawned := false
		for _, message := range req.Messages {
			if message.Role == "user" {
				users = append(users, message.Content)
			}
			spawned = spawned || message.Role == "tool"
		}
		wait := done // The subagent works until the test ends.
		if slices.Contains(users, "release") {
			if !spawned {
				return chattest.OpenAIStreamingResponse(chattest.OpenAIToolCallChunk("bash",
					`{"command":"coder tool spawn_agent --type general --title logs --prompt logs","description":"Spawn"}`))
			}
			wait = nil
			if slices.Contains(users, "how far?") {
				wait = endTurn
			}
		}
		if wait != nil {
			select {
			case <-wait:
			case <-done:
			}
		}
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("ok")...)
	})
	db, ps := dbtestutil.NewDB(t)
	client, _, api := newChatClientWithoutAIBridge(t, func(o *coderdtest.Options) {
		o.Database, o.Pubsub = db, ps
		o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkChatActivity), string(codersdk.ExperimentForkChatWakeups))
	})
	user := coderdtest.CreateFirstUser(t, client.Client)
	createChatModelWithBaseURL(t, client, baseURL)
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)
	t.Cleanup(func() { close(done) })
	text := func(text string) []codersdk.ChatInputPart {
		return []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: text}}
	}

	root, err := client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID, Content: text("release")})
	require.NoError(t, err)
	waitForChatStatus(ctx, t, client, root.ID, codersdk.ChatStatusWaiting)
	row, err := db.GetChatByID(ctx, root.ID)
	require.NoError(t, err)
	insertForkProcessWatch(ctx, t, db, row, uuid.New(), "runs")
	want := codersdk.ForkChatActivity{ActiveSubagents: 1, BackgroundCommands: 1, Working: true, Active: true}
	requireValue := func(status codersdk.ChatStatus) {
		t.Helper()
		got, err := client.GetChat(ctx, root.ID)
		require.NoError(t, err)
		require.Equal(t, status, got.Status)
		require.Equal(t, &want, got.ForkActivity)
	}
	requireValue(codersdk.ChatStatusWaiting)

	events, closer, err := client.WatchChats(ctx)
	require.NoError(t, err)
	defer closer.Close()
	requireEvent := func(match func(codersdk.ChatWatchEvent) bool) {
		t.Helper()
		for {
			event := testutil.RequireReceive(ctx, t, events)
			if event.ForkChange != nil {
				for _, update := range event.ForkChange.Activity {
					require.Equal(t, want, update.Activity)
				}
			}
			if match(event) {
				return
			}
		}
	}
	_, err = client.CreateChatMessage(ctx, root.ID, codersdk.CreateChatMessageRequest{Content: text("how far?")})
	require.NoError(t, err)
	for _, status := range []codersdk.ChatStatus{codersdk.ChatStatusRunning, codersdk.ChatStatusWaiting} {
		requireEvent(func(event codersdk.ChatWatchEvent) bool {
			return event.Kind == codersdk.ChatWatchEventKindStatusChange && event.Chat.ID == root.ID && event.Chat.Status == status
		})
		requireEvent(func(event codersdk.ChatWatchEvent) bool {
			return event.ForkChange != nil && event.ForkChange.Activity != nil
		})
		requireValue(status)
		if status == codersdk.ChatStatusRunning {
			close(endTurn)
		}
	}
}

// TestForkChatActivityOwnQuestion checks that a workspace request and an async
// question of a root chat stop waiting for the user when the user answers,
// which starts a turn, and when the user clears the context, which starts none.
func TestForkChatActivityOwnQuestion(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	client, _ := newChatClientWithDatabase(t, withChatWorkerDisabled, func(o *coderdtest.Options) {
		o.Database, o.Pubsub = db, ps
		o.DeploymentValues.Experiments = append(o.DeploymentValues.Experiments, string(codersdk.ExperimentForkChatActivity), string(codersdk.ExperimentForkWorkspaceReuse))
	})
	user := coderdtest.CreateFirstUser(t, client.Client)
	model := createChatModel(t, client)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	events, closer, err := client.WatchChats(ctx)
	require.NoError(t, err)
	defer closer.Close()

	request := `[{"workspace":{"id":"` + uuid.NewString() + `","name":"w","owner":"o"}}]`
	question := `[{"header":"h","question":"q?","async":true}]`
	clearChat := func(id uuid.UUID) error {
		_, err := client.ClearChat(ctx, id)
		return err
	}
	for _, tc := range []struct {
		questions string
		end       func(id uuid.UUID) error
		want      codersdk.ChatStatus
	}{
		{request, func(id uuid.UUID) error {
			return client.AnswerChatWorkspaceRequest(ctx, id, codersdk.ChatWorkspaceRequestAnswer{ToolCallID: "c"})
		}, codersdk.ChatStatusRunning},
		{request, clearChat, codersdk.ChatStatusWaiting},
		{question, func(id uuid.UUID) error {
			_, err := client.CreateChatMessage(ctx, id, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{
				{Type: codersdk.ChatInputPartTypeText, Text: chatstate.QuestionAnswerPrefix + "c:\nYes."},
			}})
			return err
		}, codersdk.ChatStatusRunning},
		{question, clearChat, codersdk.ChatStatusWaiting},
	} {
		chat := dbgen.Chat(t, db, database.Chat{OrganizationID: user.OrganizationID, OwnerID: user.UserID, LastModelConfigID: model.ID})
		dbgen.ChatMessage(t, db, database.ChatMessage{
			ChatID: chat.ID, ModelConfigID: uuid.NullUUID{UUID: model.ID, Valid: true}, Role: database.ChatMessageRoleAssistant,
			Content: pqtype.NullRawMessage{RawMessage: json.RawMessage(`[{"type":"text","text":"a"}]`), Valid: true},
		})
		_, err := fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{
			ChatID: chat.ID, ToolCallID: "c", Questions: json.RawMessage(tc.questions),
		})
		require.NoError(t, err)
		got, err := client.GetChat(ctx, chat.ID)
		require.NoError(t, err)
		require.Equal(t, &codersdk.ForkChatActivity{WaitsForAnswer: true}, got.ForkActivity)

		require.NoError(t, tc.end(chat.ID))
		for {
			event := testutil.RequireReceive(ctx, t, events)
			if event.ForkChange != nil && event.ForkChange.ChatID == chat.ID && event.ForkChange.Activity != nil {
				require.Equal(t, []codersdk.ForkChatActivityUpdate{{ChatID: chat.ID, Activity: codersdk.ForkChatActivity{Active: tc.want == codersdk.ChatStatusRunning}}}, event.ForkChange.Activity)
				break
			}
		}
		got, err = client.GetChat(ctx, chat.ID)
		require.NoError(t, err)
		require.Equal(t, tc.want, got.Status)
	}

	// An archived chat waits for nothing. Its question is open again after it
	// is unarchived.
	chat := dbgen.Chat(t, db, database.Chat{OrganizationID: user.OrganizationID, OwnerID: user.UserID, LastModelConfigID: model.ID})
	_, err = fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{ChatID: chat.ID, ToolCallID: "c", Questions: json.RawMessage(question)})
	require.NoError(t, err)
	for _, archived := range []bool{true, false} {
		require.NoError(t, client.UpdateChat(ctx, chat.ID, codersdk.UpdateChatRequest{Archived: ptr.Ref(archived)}))
		got, err := client.GetChat(ctx, chat.ID)
		require.NoError(t, err)
		require.Equal(t, &codersdk.ForkChatActivity{WaitsForAnswer: !archived}, got.ForkActivity)
	}
}
