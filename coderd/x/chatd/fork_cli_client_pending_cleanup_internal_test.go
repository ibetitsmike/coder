package chatd

import (
	"database/sql"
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

// markers counts the pending markers of the chat, those of deleted
// messages too.
func (p forkCLICleanupDB) markers(t *testing.T, chatID uuid.UUID) int {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	var n int
	require.NoError(t, p.sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM chat_client_pending_markers WHERE chat_id = $1", chatID).Scan(&n))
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

// snapshot loads the chat and its queue as a transaction of another chat
// could receive them.
func (p forkCLICleanupDB) snapshot(t *testing.T, chatID uuid.UUID) *chatstate.ChatSnapshot {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	queue, err := chatstate.LoadQueueState(ctx, p.db, chatID)
	require.NoError(t, err)
	return &chatstate.ChatSnapshot{Chat: p.reload(t, chatID), Queue: queue}
}

// queued counts the queued messages of the chat.
func (p forkCLICleanupDB) queued(t *testing.T, chatID uuid.UUID) int64 {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	n, err := p.db.CountChatQueuedMessages(ctx, chatID)
	require.NoError(t, err)
	return n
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

// leftoverFixture is a running chat that still holds the row and the marker
// of an answered call. CompleteRequiresAction now refuses a pending call and
// ForkCompleteClientPending deletes both, so the case writes the answer
// and the running state directly, as a completion from before #724 G7g
// left them on a chat that declares a client tool named bash.
func (p forkCLICleanupDB) leftoverFixture(t *testing.T) forkCLICancelFixture {
	t.Helper()
	c := p.collisionCancelFixture(t)
	p.answer(t, c.chat.ID, c.call)
	p.force(t, c.chat.ID, func(params *database.UpdateChatExecutionStateParams) {
		params.Status = database.ChatStatusRunning
		params.RequiresActionDeadlineAt = sql.NullTime{}
	})
	require.Equal(t, database.ChatStatusRunning, p.reload(t, c.chat.ID).Status)
	require.Len(t, p.results(t, c.chat.ID), 1)
	require.Equal(t, 1, p.rows(t, c.chat.ID), "the case must start from a leftover row")
	require.Equal(t, 1, p.markers(t, c.chat.ID), "the case must start from a leftover marker")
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

// requireDropped fails unless the chat has no pending row and no marker,
// holds want tool results, and the hooks of the call ran once, in
// preflightShell.
func (c forkCLICancelFixture) requireDropped(t *testing.T, store forkCLICleanupDB, want int) {
	t.Helper()
	require.Zero(t, store.rows(t, c.chat.ID))
	require.Zero(t, store.markers(t, c.chat.ID))
	require.Len(t, store.results(t, c.chat.ID), want)
	require.Len(t, c.f.consumer.recorded(), 1)
	requireForkCLINoneRan(t, c.f.tools)
}

// TestForkCLIClientPendingCleanupEdit drops the row and the marker when the
// user edits a message before the parked call. The edit deletes the call,
// so no result is written for it, and the row and the marker of the deleted
// message are gone too. A marker whose payload dbcrypt deleted goes too.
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
		t.Run(name+"PayloadDeleted", func(t *testing.T) {
			t.Parallel()
			c, user := store.userFixture(t, newChat)
			store.deleteRow(t, store.exactRow(t, c.forkCLIEnterFixture))

			require.NoError(t, store.edit(t, user))

			require.Equal(t, database.ChatStatusRunning, store.reload(t, c.chat.ID).Status)
			c.requireDropped(t, store, 0)
		})
	}
}

// TestForkCLIClientPendingCleanupMismatch drops a row or a marker that
// names another call or input. These paths recover the chat, so they do not
// fail closed.
func TestForkCLIClientPendingCleanupMismatch(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	otherCall := func(p *forkdb.InsertChatClientPendingCallParams) { p.ProviderCallID = "call_else" }
	otherDigest := func(p *forkdb.InsertChatClientPendingCallParams) { p.OriginalInputDigest = forkCLIDigest("other") }
	mutations := map[string]func(*testing.T, forkdb.InsertChatClientPendingCallParams){
		"OtherCall":         func(t *testing.T, p forkdb.InsertChatClientPendingCallParams) { store.replaceRow(t, p, otherCall) },
		"OtherDigest":       func(t *testing.T, p forkdb.InsertChatClientPendingCallParams) { store.replaceRow(t, p, otherDigest) },
		"MarkerOtherCall":   func(t *testing.T, p forkdb.InsertChatClientPendingCallParams) { store.replaceMarker(t, p, otherCall) },
		"MarkerOtherDigest": func(t *testing.T, p forkdb.InsertChatClientPendingCallParams) { store.replaceMarker(t, p, otherDigest) },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, user := store.userFixture(t, store.dynamicChat)
			mutate(t, store.exactRow(t, c.forkCLIEnterFixture))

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
	wantPending := store.pendingState(t, c.msg)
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
	c.requireUnchanged(t, want, wantPending)
}

// TestForkCLIClientPendingCleanupOtherChat keeps the row and the marker of
// another chat.
func TestForkCLIClientPendingCleanupOtherChat(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	c, user := store.userFixture(t, store.dynamicChat)
	other := store.cancelFixture(t)
	wantPending := store.pendingState(t, other.msg)

	require.NoError(t, store.edit(t, user))

	c.requireDropped(t, store, 0)
	got := store.pendingState(t, other.msg)
	require.True(t, got.hasRow)
	require.True(t, got.hasMarker)
	require.Equal(t, wantPending, got)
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
	t.Run("MarkerOnlySend", func(t *testing.T) {
		t.Parallel()
		c := store.leftoverFixture(t)
		store.deleteRow(t, forkdb.InsertChatClientPendingCallParams{
			ChatID: c.chat.ID, AssistantMessageID: c.msg.ID, ProviderCallID: c.call.ToolCallID,
		})
		store.finishTurn(t, c.chat.ID)
		require.Equal(t, 1, store.markers(t, c.chat.ID), "FinishTurn without a queue keeps the marker")

		require.NoError(t, store.send(t, c.chat.ID, chatstate.BusyBehaviorSteer))

		c.requireDropped(t, store, 1)
	})
}

// TestForkCLIClientPendingCleanupReconcile drops the row and the marker, or
// the marker whose payload dbcrypt deleted, when an invalid state is
// reconciled. A bash call is not dynamic, so it gets no result, as
// before. On a chat that also declares a client tool named bash, the
// upstream cancellation by raw name stays the only result.
func TestForkCLIClientPendingCleanupReconcile(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, tc := range map[string]struct {
		fixture       func(*testing.T) forkCLICancelFixture
		results       int
		deletePayload bool
	}{
		"Client":                    {fixture: store.cancelFixture, results: 0},
		"BashDynamic":               {fixture: store.collisionCancelFixture, results: 1},
		"ClientPayloadDeleted":      {fixture: store.cancelFixture, results: 0, deletePayload: true},
		"BashDynamicPayloadDeleted": {fixture: store.collisionCancelFixture, results: 1, deletePayload: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := tc.fixture(t)
			if tc.deletePayload {
				store.deleteRow(t, store.exactRow(t, c.forkCLIEnterFixture))
			}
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

// TestForkCLIClientPendingCleanupForeignSnapshot passes the snapshot of
// chat B to a transaction that locked chat A, on every path that cancels a
// pending client call or drops the pending rows. The reads would follow B
// and the writes would go to A, so each path fails with ErrInvalidState,
// the upstream writes before the hook roll back, and neither chat changes:
// state, versions, history, queue, results, rows and markers.
func TestForkCLIClientPendingCleanupForeignSnapshot(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	send := func(busy chatstate.BusyBehavior) func(*testing.T, *chatstate.Tx, *chatstate.ChatSnapshot, database.ChatMessage) error {
		return func(t *testing.T, tx *chatstate.Tx, snap *chatstate.ChatSnapshot, _ database.ChatMessage) error {
			_, err := tx.SendMessage(chatstate.SendMessageInput{
				Snapshot: snap, Message: userTextMessage(t, "next", store.user.ID, store.model.ID),
				BusyBehavior: busy, MaxQueueSize: codersdk.DefaultChatMaxQueuedMessagesPerChat,
			})
			return err
		}
	}
	interrupt := func(_ *testing.T, tx *chatstate.Tx, snap *chatstate.ChatSnapshot, _ database.ChatMessage) error {
		_, err := tx.Interrupt(chatstate.InterruptInput{Snapshot: snap})
		return err
	}
	for name, tc := range map[string]struct {
		// prepare moves chat B into the state of the path.
		prepare func(*testing.T, forkCLICancelFixture)
		run     func(*testing.T, *chatstate.Tx, *chatstate.ChatSnapshot, database.ChatMessage) error
	}{
		"CancelRequiresAction": {
			run: func(_ *testing.T, tx *chatstate.Tx, snap *chatstate.ChatSnapshot, _ database.ChatMessage) error {
				_, err := tx.CancelRequiresAction(chatstate.CancelRequiresActionInput{Snapshot: snap})
				return err
			},
		},
		"InterruptRequiresAction": {run: interrupt},
		"SendDirect": {
			prepare: func(t *testing.T, b forkCLICancelFixture) {
				store.force(t, b.chat.ID, func(p *database.UpdateChatExecutionStateParams) {
					p.Status = database.ChatStatusWaiting
					p.RequiresActionDeadlineAt = sql.NullTime{}
				})
			},
			run: send(chatstate.BusyBehaviorSteer),
		},
		"Edit": {
			run: func(t *testing.T, tx *chatstate.Tx, snap *chatstate.ChatSnapshot, user database.ChatMessage) error {
				raw, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText("edited")})
				require.NoError(t, err)
				_, err = tx.EditMessage(chatstate.EditMessageInput{
					Snapshot: snap, MessageID: user.ID, CreatedBy: store.user.ID, Content: raw,
				})
				return err
			},
		},
		"Promote": {
			prepare: func(t *testing.T, b forkCLICancelFixture) {
				require.NoError(t, store.send(t, b.chat.ID, chatstate.BusyBehaviorQueue))
				store.force(t, b.chat.ID, func(p *database.UpdateChatExecutionStateParams) {
					p.Status = database.ChatStatusError
					p.RequiresActionDeadlineAt = sql.NullTime{}
				})
			},
			run: send(chatstate.BusyBehaviorQueue),
		},
		"UnownedInterrupt": {
			prepare: func(t *testing.T, b forkCLICancelFixture) {
				store.force(t, b.chat.ID, func(p *database.UpdateChatExecutionStateParams) {
					p.Status = database.ChatStatusRunning
					p.WorkerID, p.RunnerID = uuid.NullUUID{}, uuid.NullUUID{}
					p.RequiresActionDeadlineAt = sql.NullTime{}
				})
			},
			run: interrupt,
		},
		"Reconcile": {
			prepare: func(t *testing.T, b forkCLICancelFixture) {
				store.force(t, b.chat.ID, func(p *database.UpdateChatExecutionStateParams) { p.Archived = true })
			},
			run: func(_ *testing.T, tx *chatstate.Tx, snap *chatstate.ChatSnapshot, _ database.ChatMessage) error {
				_, err := tx.ReconcileInvalidState(chatstate.ReconcileInvalidStateInput{Snapshot: snap})
				return err
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, user := store.userFixture(t, store.dynamicChat)
			b := store.cancelFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, b)
			}
			wantA, wantB := store.reload(t, a.chat.ID), store.reload(t, b.chat.ID)
			wantPendingA := store.pendingState(t, a.msg)
			wantPendingB := store.pendingState(t, b.msg)
			historyA, historyB := len(store.history(t, a.chat.ID)), len(store.history(t, b.chat.ID))
			queuedA, queuedB := store.queued(t, a.chat.ID), store.queued(t, b.chat.ID)
			snapB := store.snapshot(t, b.chat.ID)

			err := store.update(t, a.chat.ID, func(tx *chatstate.Tx, _ *chatstate.ChatSnapshot) error {
				return tc.run(t, tx, snapB, user)
			})

			require.ErrorIs(t, err, chatstate.ErrInvalidState)
			require.ErrorContains(t, err, "another chat")
			a.requireUnchanged(t, wantA, wantPendingA)
			b.requireUnchanged(t, wantB, wantPendingB)
			require.Len(t, store.history(t, a.chat.ID), historyA)
			require.Len(t, store.history(t, b.chat.ID), historyB)
			require.Equal(t, queuedA, store.queued(t, a.chat.ID))
			require.Equal(t, queuedB, store.queued(t, b.chat.ID))
			require.Equal(t, 1, store.rows(t, a.chat.ID))
			require.Equal(t, 1, store.rows(t, b.chat.ID))
			require.Equal(t, 1, store.markers(t, a.chat.ID))
			require.Equal(t, 1, store.markers(t, b.chat.ID))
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
	require.Zero(t, store.markers(t, chat.ID))
}
