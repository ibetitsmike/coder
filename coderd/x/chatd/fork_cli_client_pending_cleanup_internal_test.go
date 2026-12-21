package chatd

import (
	"database/sql"
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkCLICleanupDB is a forkCLIPendingDB with its raw connection, so a test
// can count the rows of deleted messages too.
type forkCLICleanupDB struct {
	*forkCLIPendingDB
	sqlDB *sql.DB
}

func newForkCLICleanupDB(t *testing.T) forkCLICleanupDB {
	t.Helper()
	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	user, org, model := seedInternalChatDeps(t, db)
	return forkCLICleanupDB{
		forkCLIPendingDB: &forkCLIPendingDB{db: db, ps: ps, fdb: fdb, user: user, org: org, model: model},
		sqlDB:            sqlDB,
	}
}

// rows counts the pending rows of the chat, those of deleted messages too.
func (p forkCLICleanupDB) rows(t *testing.T, chatID uuid.UUID) int {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	var n int
	require.NoError(t, p.sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_client_pending_calls WHERE chat_id = $1", chatID).Scan(&n))
	return n
}

func (p forkCLICleanupDB) update(t *testing.T, chatID uuid.UUID, fn func(*chatstate.Tx, *chatstate.ChatSnapshot) error) error {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	_, err := chatstate.NewChatMachine(p.db, p.ps, chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		return fn(tx, snapshot)
	})
	return err
}

// force writes the execution state of the chat after mutate changes it.
func (p forkCLICleanupDB) force(t *testing.T, chatID uuid.UUID, mutate func(*database.UpdateChatExecutionStateParams)) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	chat := p.reload(t, chatID)
	params := database.UpdateChatExecutionStateParams{
		ID: chatID, Status: chat.Status, Archived: chat.Archived, WorkerID: chat.WorkerID, RunnerID: chat.RunnerID,
		LastError: chat.LastError, RequiresActionDeadlineAt: chat.RequiresActionDeadlineAt,
	}
	mutate(&params)
	_, err := p.db.UpdateChatExecutionState(ctx, params)
	require.NoError(t, err)
}

// userFixture parks a chat that starts with a user message on its pending
// row, and returns the fixture and that message.
func (p forkCLICleanupDB) userFixture(t *testing.T, newChat func(*testing.T, *forkCLISDKTool) database.Chat) (forkCLICancelFixture, database.ChatMessage) {
	t.Helper()
	sdk := newForkCLISDKTool()
	chat := newChat(t, sdk)
	user := p.message(t, chat.ID, database.ChatMessageRoleUser, codersdk.ChatMessageText("first"))
	return p.cancelFixtureFrom(t, p.enterFixtureOn(t, sdk, chat)), user
}

// bashDynamicSDKChat declares the client tool of sdk under the name bash.
func (p forkCLICleanupDB) bashDynamicSDKChat(t *testing.T, sdk *forkCLISDKTool) database.Chat {
	t.Helper()
	return p.bashDynamicChat(t, sdk.tool)
}

// leftoverFixture is a running chat that still holds the row of an answered
// call. CompleteRequiresAction on a chat that declares a client tool named
// bash answers the row-backed call by its raw name and keeps the row.
func (p forkCLICleanupDB) leftoverFixture(t *testing.T) forkCLICancelFixture {
	t.Helper()
	c := p.collisionCancelFixture(t)
	err := p.update(t, c.chat.ID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
		_, err := tx.CompleteRequiresAction(chatstate.CompleteRequiresActionInput{
			Snapshot: snapshot, CreatedBy: p.user.ID, ModelConfigID: p.model.ID,
			Results: []chatstate.ToolResultInput{{ToolCallID: c.call.ToolCallID, Output: json.RawMessage(`"done"`)}},
		})
		return err
	})
	require.NoError(t, err)
	require.Equal(t, database.ChatStatusRunning, p.reload(t, c.chat.ID).Status)
	require.Len(t, p.results(t, c.chat.ID), 1)
	require.Equal(t, 1, p.rows(t, c.chat.ID), "the case must start from a leftover row")
	return c
}

func (p forkCLICleanupDB) send(t *testing.T, chatID uuid.UUID, busy chatstate.BusyBehavior) error {
	t.Helper()
	return p.update(t, chatID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
		_, err := tx.SendMessage(chatstate.SendMessageInput{
			Snapshot: snapshot, Message: userTextMessage(t, "next", p.user.ID, p.model.ID),
			BusyBehavior: busy, MaxQueueSize: codersdk.DefaultChatMaxQueuedMessagesPerChat,
		})
		return err
	})
}

func (p forkCLICleanupDB) edit(t *testing.T, msg database.ChatMessage) error {
	t.Helper()
	raw, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText("edited")})
	require.NoError(t, err)
	return p.update(t, msg.ChatID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
		_, err := tx.EditMessage(chatstate.EditMessageInput{
			Snapshot: snapshot, MessageID: msg.ID, CreatedBy: p.user.ID,
			Content: raw,
		})
		return err
	})
}

func (p forkCLICleanupDB) finishTurn(t *testing.T, chatID uuid.UUID) {
	t.Helper()
	require.NoError(t, p.update(t, chatID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
		_, err := tx.FinishTurn(chatstate.FinishTurnInput{Snapshot: snapshot})
		return err
	}))
}

func (p forkCLICleanupDB) reconcile(t *testing.T, chatID uuid.UUID) (chatstate.ReconcileInvalidStateResult, error) {
	t.Helper()
	var result chatstate.ReconcileInvalidStateResult
	err := p.update(t, chatID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
		var err error
		result, err = tx.ReconcileInvalidState(chatstate.ReconcileInvalidStateInput{Snapshot: snapshot})
		return err
	})
	return result, err
}

// requireDropped fails unless the chat has no pending row, holds want tool
// results, and the hooks of the call ran once, in preflightShell.
func (c forkCLICancelFixture) requireDropped(t *testing.T, store forkCLICleanupDB, want int) {
	t.Helper()
	require.Zero(t, store.rows(t, c.chat.ID))
	require.Len(t, store.results(t, c.chat.ID), want)
	require.Len(t, c.f.consumer.recorded(), 1)
	requireForkCLINoneRan(t, c.f.tools)
}

// TestForkCLIClientPendingCleanupEdit drops the row when the user edits a
// message before the parked call. The edit deletes the call, so no result
// is written for it, and the row of the deleted message is gone too.
func TestForkCLIClientPendingCleanupEdit(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, newChat := range map[string]func(*testing.T, *forkCLISDKTool) database.Chat{
		"Client":      store.dynamicChat,
		"BashDynamic": store.bashDynamicSDKChat,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, user := store.userFixture(t, newChat)

			require.NoError(t, store.edit(t, user))

			require.Equal(t, database.ChatStatusRunning, store.reload(t, c.chat.ID).Status)
			c.requireDropped(t, store, 0)
		})
	}
}

// TestForkCLIClientPendingCleanupMismatch drops a row that names another
// call or input. These paths recover the chat, so they do not fail closed.
func TestForkCLIClientPendingCleanupMismatch(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	mutations := map[string]func(*forkdb.InsertChatClientPendingCallParams){
		"OtherCall":   func(p *forkdb.InsertChatClientPendingCallParams) { p.ProviderCallID = "call_else" },
		"OtherDigest": func(p *forkdb.InsertChatClientPendingCallParams) { p.OriginalInputDigest = forkCLIDigest("other") },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, user := store.userFixture(t, store.dynamicChat)
			store.replaceRow(t, store.exactRow(t, c.forkCLIEnterFixture), mutate)

			require.NoError(t, store.edit(t, user))

			c.requireDropped(t, store, 0)
		})
	}
}

// TestForkCLIClientPendingCleanupRollback keeps the row with the state when
// the transaction fails after the edit.
func TestForkCLIClientPendingCleanupRollback(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	c, user := store.userFixture(t, store.dynamicChat)
	want := store.reload(t, c.chat.ID)
	wantRow, _ := store.row(t, c.msg)
	raw, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText("edited")})
	require.NoError(t, err)
	failed := xerrors.New("fail after the edit")

	err = store.update(t, c.chat.ID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
		if _, err := tx.EditMessage(chatstate.EditMessageInput{
			Snapshot: snapshot, MessageID: user.ID, CreatedBy: store.user.ID,
			Content: raw,
		}); err != nil {
			return err
		}
		return failed
	})

	require.ErrorIs(t, err, failed)
	c.requireUnchanged(t, want, wantRow)
}

// TestForkCLIClientPendingCleanupOtherChat keeps the row of another chat.
func TestForkCLIClientPendingCleanupOtherChat(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	c, user := store.userFixture(t, store.dynamicChat)
	other := store.cancelFixture(t)
	wantRow, _ := store.row(t, other.msg)

	require.NoError(t, store.edit(t, user))

	c.requireDropped(t, store, 0)
	row, ok := store.row(t, other.msg)
	require.True(t, ok)
	require.Equal(t, wantRow, row)
}

// TestForkCLIClientPendingCleanupLeftover drops the row an answered call
// left behind on the next transition that closes every call: a direct
// send, a queue promotion and an unowned interruption. None writes a
// second result for the answered call.
func TestForkCLIClientPendingCleanupLeftover(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("SendFromWaiting", func(t *testing.T) {
		t.Parallel()
		c := store.leftoverFixture(t)
		store.finishTurn(t, c.chat.ID)
		require.Equal(t, database.ChatStatusWaiting, store.reload(t, c.chat.ID).Status)
		require.Equal(t, 1, store.rows(t, c.chat.ID), "FinishTurn without a queue keeps the row")

		require.NoError(t, store.send(t, c.chat.ID, chatstate.BusyBehaviorSteer))

		require.Equal(t, database.ChatStatusRunning, store.reload(t, c.chat.ID).Status)
		c.requireDropped(t, store, 1)
	})
	t.Run("SendFromError", func(t *testing.T) {
		t.Parallel()
		c := store.leftoverFixture(t)
		require.NoError(t, store.update(t, c.chat.ID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.FinishError(chatstate.FinishErrorInput{Snapshot: snapshot})
			return err
		}))

		require.NoError(t, store.send(t, c.chat.ID, chatstate.BusyBehaviorSteer))

		c.requireDropped(t, store, 1)
	})
	t.Run("Promotion", func(t *testing.T) {
		t.Parallel()
		c := store.leftoverFixture(t)
		require.NoError(t, store.send(t, c.chat.ID, chatstate.BusyBehaviorQueue))
		require.Equal(t, 1, store.rows(t, c.chat.ID))

		store.finishTurn(t, c.chat.ID)

		require.Equal(t, database.ChatStatusRunning, store.reload(t, c.chat.ID).Status)
		c.requireDropped(t, store, 1)
	})
	t.Run("UnownedInterrupt", func(t *testing.T) {
		t.Parallel()
		c := store.leftoverFixture(t)
		store.force(t, c.chat.ID, func(params *database.UpdateChatExecutionStateParams) {
			params.Status = database.ChatStatusRunning
			params.WorkerID, params.RunnerID = uuid.NullUUID{}, uuid.NullUUID{}
		})

		result, err := forkCLIInterrupt(t, store.forkCLIPendingDB, c.chat.ID)

		require.NoError(t, err)
		require.True(t, result.FinishedInterruption)
		require.Empty(t, result.CancellationMessages)
		c.requireDropped(t, store, 1)
	})
}

// TestForkCLIClientPendingCleanupReconcile drops the row when an invalid
// state is reconciled. A bash call is not dynamic, so it gets no result, as
// before. On a chat that also declares a client tool named bash, the
// upstream cancellation by raw name stays the only result.
func TestForkCLIClientPendingCleanupReconcile(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, tc := range map[string]struct {
		fixture func(*testing.T) forkCLICancelFixture
		results int
	}{
		"Client":      {fixture: store.cancelFixture, results: 0},
		"BashDynamic": {fixture: store.collisionCancelFixture, results: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := tc.fixture(t)
			store.force(t, c.chat.ID, func(params *database.UpdateChatExecutionStateParams) {
				params.Status = database.ChatStatusRequiresAction
				params.Archived = true
			})

			result, err := store.reconcile(t, c.chat.ID)

			require.NoError(t, err)
			require.Len(t, result.CancellationMessages, tc.results)
			require.Equal(t, database.ChatStatusError, store.reload(t, c.chat.ID).Status)
			c.requireDropped(t, store, tc.results)
			if tc.results > 0 {
				results := store.results(t, c.chat.ID)
				require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
				require.Equal(t, forkCLIBashToolName, results[0].ToolName)
				require.True(t, results[0].IsError)
			}
		})
	}
}

// TestForkCLIClientPendingCleanupNoRow keeps the upstream cancellation of a
// direct send on a chat without a row.
func TestForkCLIClientPendingCleanupNoRow(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	chat := store.dynamicChat(t, newForkCLISDKTool())
	call := fantasy.ToolCallContent{ToolCallID: "call_local", ToolName: "read_file", Input: `{"path":"a"}`}
	store.assistant(t, chat.ID, call)
	store.run(t, chat.ID)
	store.finishTurn(t, chat.ID)

	require.NoError(t, store.send(t, chat.ID, chatstate.BusyBehaviorSteer))

	results := store.results(t, chat.ID)
	require.Len(t, results, 1)
	require.Equal(t, call.ToolCallID, results[0].ToolCallID)
	require.True(t, results[0].IsError)
	require.Zero(t, store.rows(t, chat.ID))
}
