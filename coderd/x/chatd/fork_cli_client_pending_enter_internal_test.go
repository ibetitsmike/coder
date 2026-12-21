package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

const forkCLIEnterCommand = `coder tool sdk_tool --json '{"name":"` + forkCLIPrivateArg + `","count":2}'`

// forkCLIEnterFixture is a running chat whose last step is one bash call
// that preflightShell admitted as a client control action.
type forkCLIEnterFixture struct {
	f       forkCLIPreflightFixture
	chat    database.Chat
	call    fantasy.ToolCallContent
	msg     database.ChatMessage
	plan    forkCLIShellPlan
	input   chatWorkerTaskStartInput
	machine *chatstate.ChatMachine
}

// dynamicChat is a chat that declares the SDK tool, as a chat created with
// client tools does.
func (p *forkCLIPendingDB) dynamicChat(t *testing.T, sdk *forkCLISDKTool) database.Chat {
	t.Helper()
	raw, err := json.Marshal([]codersdk.DynamicTool{sdk.tool})
	require.NoError(t, err)
	return dbgen.Chat(t, p.db, database.Chat{
		OrganizationID: p.org.ID, OwnerID: p.user.ID, LastModelConfigID: p.model.ID,
		DynamicTools: pqtype.NullRawMessage{RawMessage: raw, Valid: true},
	})
}

// run makes a new worker and runner own the chat as running and returns the
// task input on the current history of the chat.
func (p *forkCLIPendingDB) run(t *testing.T, chatID uuid.UUID) chatWorkerTaskStartInput {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	worker, runner := uuid.New(), uuid.New()
	_, err := p.db.UpdateChatExecutionState(ctx, database.UpdateChatExecutionStateParams{
		ID:       chatID,
		Status:   database.ChatStatusRunning,
		WorkerID: uuid.NullUUID{UUID: worker, Valid: true},
		RunnerID: uuid.NullUUID{UUID: runner, Valid: true},
	})
	require.NoError(t, err)
	chat := p.reload(t, chatID)
	return chatWorkerTaskStartInput{ChatID: chatID, WorkerID: worker, RunnerID: runner, HistoryVersion: chat.HistoryVersion}
}

func (p *forkCLIPendingDB) reload(t *testing.T, chatID uuid.UUID) database.Chat {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	chat, err := p.db.GetChatByID(ctx, chatID)
	require.NoError(t, err)
	return chat
}

// row is the pending row of msg, or false when it has none.
func (p *forkCLIPendingDB) row(t *testing.T, msg database.ChatMessage) (forkdb.ChatClientPendingCall, bool) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	row, err := p.fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{ChatID: msg.ChatID, AssistantMessageID: msg.ID})
	if errors.Is(err, sql.ErrNoRows) {
		return forkdb.ChatClientPendingCall{}, false
	}
	require.NoError(t, err)
	return row, true
}

func (p *forkCLIPendingDB) enterFixture(t *testing.T) forkCLIEnterFixture {
	t.Helper()
	sdk := newForkCLISDKTool()
	return p.enterFixtureOn(t, sdk, p.dynamicChat(t, sdk))
}

// enterFixtureOn is enterFixture on chat, which declares sdk.
func (p *forkCLIPendingDB) enterFixtureOn(t *testing.T, sdk *forkCLISDKTool, chat database.Chat) forkCLIEnterFixture {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIPendingChatFixture(t, sdk, nil, chat)
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
	msg := p.assistant(t, chat.ID, call)
	plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellDetached, call)
	require.Equal(t, forkCLIControlClient, plan.Decision.Route, "the case must start from an admitted client action")
	return forkCLIEnterFixture{
		f: f, chat: chat, call: call, msg: msg, plan: plan,
		input:   p.run(t, chat.ID),
		machine: chatstate.NewChatMachine(p.db, p.ps, chat.ID),
	}
}

func (e forkCLIEnterFixture) enter(ctx context.Context) (database.Chat, error) {
	return e.f.snap.enterClientPending(ctx, e.machine, e.input, e.msg.ID, e.call, e.plan)
}

// exactRow is the row that enterClientPending inserts for the fixture.
func (p *forkCLIPendingDB) exactRow(t *testing.T, e forkCLIEnterFixture) forkdb.InsertChatClientPendingCallParams {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	now, err := p.db.GetDatabaseNow(ctx)
	require.NoError(t, err)
	params, err := e.f.snap.clientPendingRow(ctx, p.db, e.chat.ID, e.msg.ID, e.call, e.plan, now)
	require.NoError(t, err)
	return params
}

// requireForkCLISameState fails unless the execution state of the chat,
// its deadline and its snapshot version are those of want.
func requireForkCLISameState(t *testing.T, want, got database.Chat) {
	t.Helper()
	require.Equal(t, want.Status, got.Status)
	require.Equal(t, want.WorkerID, got.WorkerID)
	require.Equal(t, want.RunnerID, got.RunnerID)
	require.Equal(t, want.RequiresActionDeadlineAt.Valid, got.RequiresActionDeadlineAt.Valid)
	require.True(t, want.RequiresActionDeadlineAt.Time.Equal(got.RequiresActionDeadlineAt.Time))
	require.Equal(t, want.SnapshotVersion, got.SnapshotVersion)
	require.Equal(t, want.HistoryVersion, got.HistoryVersion)
}

// TestForkCLIClientPendingEnter inserts the row and enters requires_action
// in one transaction, keeps the owner of the task, sets the database
// deadline and reloads the call that clientPending built. An exact retry
// changes neither the row nor the deadline.
func TestForkCLIClientPendingEnter(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	e := store.enterFixture(t)
	before, err := store.db.GetDatabaseNow(ctx)
	require.NoError(t, err)

	got, err := e.enter(ctx)
	require.NoError(t, err)

	after, err := store.db.GetDatabaseNow(ctx)
	require.NoError(t, err)
	chat := store.reload(t, e.chat.ID)
	require.Equal(t, chat, got)
	require.Equal(t, database.ChatStatusRequiresAction, chat.Status)
	require.Equal(t, uuid.NullUUID{UUID: e.input.WorkerID, Valid: true}, chat.WorkerID)
	require.Equal(t, uuid.NullUUID{UUID: e.input.RunnerID, Valid: true}, chat.RunnerID)
	require.Equal(t, e.input.HistoryVersion, chat.HistoryVersion)
	require.True(t, chat.RequiresActionDeadlineAt.Valid)
	require.False(t, chat.RequiresActionDeadlineAt.Time.Before(before.Add(5*time.Minute)))
	require.False(t, chat.RequiresActionDeadlineAt.Time.After(after.Add(5*time.Minute)))

	row, ok := store.row(t, e.msg)
	require.True(t, ok)
	require.Equal(t, e.call.ToolCallID, row.ProviderCallID)
	require.Equal(t, "sdk_tool", row.ToolName)
	marker, ok := store.marker(t, e.msg)
	require.True(t, ok)
	require.Equal(t, e.call.ToolCallID, marker.ProviderCallID)
	require.Equal(t, row.OriginalInputDigest, marker.OriginalInputDigest)
	history := store.history(t, e.chat.ID)
	inMemory, err := e.f.snap.clientPending(forkCLIPendingHistory(t, []fantasy.ToolCallContent{e.call}), e.call, e.plan)
	require.NoError(t, err)
	reloaded, err := e.f.snap.reloadClientPending(ctx, store.fdb, e.chat.ID, history)
	require.NoError(t, err)
	require.Equal(t, forkCLIClientPendingCall{AssistantMessageID: e.msg.ID, Client: inMemory, Persisted: forkCLIPersistedCall(t, history)}, reloaded)

	// The exact retry keeps the state, the deadline, the row and the
	// marker. Its Update still bumps the snapshot version.
	retried, err := e.enter(ctx)
	require.NoError(t, err)
	require.Equal(t, chat.SnapshotVersion+1, retried.SnapshotVersion)
	chat.SnapshotVersion = retried.SnapshotVersion
	requireForkCLISameState(t, chat, retried)
	again, ok := store.row(t, e.msg)
	require.True(t, ok)
	require.Equal(t, row, again)
	markerAgain, ok := store.marker(t, e.msg)
	require.True(t, ok)
	require.Equal(t, marker, markerAgain)

	// The hooks ran once, in preflightShell, and nothing ran on the server.
	require.Len(t, e.f.consumer.recorded(), 1)
	requireForkCLINoneRan(t, e.f.tools)
}

// TestForkCLIClientPendingEnterExactRow enters requires_action on a
// running chat whose message holds the exact row already, with or without
// its marker, as after a crash between two attempts of the same task, and
// keeps what it holds.
func TestForkCLIClientPendingEnterExactRow(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	for _, withMarker := range []bool{false, true} {
		name := "RowOnly"
		if withMarker {
			name = "RowAndMarker"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			e := store.enterFixture(t)
			params := store.exactRow(t, e)
			first, err := store.fdb.InsertChatClientPendingCall(ctx, params)
			require.NoError(t, err)
			var firstMarker forkdb.ChatClientPendingMarker
			if withMarker {
				firstMarker, err = store.fdb.InsertChatClientPendingMarker(ctx, forkCLIMarkerParams(params))
				require.NoError(t, err)
			}

			got, err := e.enter(ctx)
			require.NoError(t, err)
			require.Equal(t, database.ChatStatusRequiresAction, got.Status)
			row, ok := store.row(t, e.msg)
			require.True(t, ok)
			require.Equal(t, first, row)
			marker, ok := store.marker(t, e.msg)
			require.True(t, ok)
			require.Equal(t, e.call.ToolCallID, marker.ProviderCallID)
			require.Equal(t, first.OriginalInputDigest, marker.OriginalInputDigest)
			if withMarker {
				require.Equal(t, firstMarker, marker)
			}
		})
	}
}

// TestForkCLIClientPendingEnterRejects changes nothing when the fence, the
// identity of the call or the row does not hold. A failure after the
// insert rolls the row back with the state.
func TestForkCLIClientPendingEnterRejects(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	conflict := func(p *forkdb.InsertChatClientPendingCallParams) {
		p.Args = `{"name":"other","count":1}`
	}
	cases := []struct {
		name string
		// setup changes the fixture before the entry and reports whether
		// the message holds a row that the entry must keep.
		setup     func(t *testing.T, e *forkCLIEnterFixture) bool
		wantErr   string
		fenceExit bool
	}{
		{name: "StaleHistory", wantErr: "history version mismatch", fenceExit: true, setup: func(_ *testing.T, e *forkCLIEnterFixture) bool {
			e.input.HistoryVersion--
			return false
		}},
		// An edit or a new turn grants the chat a new history epoch.
		{name: "NewHistoryEpoch", wantErr: "history version mismatch", fenceExit: true, setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			_, err := e.machine.Update(ctx, func(_ *chatstate.Tx, tx database.Store, snapshot *chatstate.ChatSnapshot) error {
				chat := snapshot.Chat
				_, err := tx.UpdateChatExecutionState(ctx, database.UpdateChatExecutionStateParams{
					ID: chat.ID, Status: chat.Status, WorkerID: chat.WorkerID, RunnerID: chat.RunnerID, GrantHistoryEpoch: true,
				})
				return err
			})
			require.NoError(t, err)
			require.NotEqual(t, e.input.HistoryVersion, store.reload(t, e.chat.ID).HistoryVersion)
			return false
		}},
		{name: "OtherWorker", wantErr: "not owned by task", fenceExit: true, setup: func(_ *testing.T, e *forkCLIEnterFixture) bool {
			e.input.WorkerID = uuid.New()
			return false
		}},
		{name: "OtherRunner", wantErr: "not owned by task", fenceExit: true, setup: func(_ *testing.T, e *forkCLIEnterFixture) bool {
			e.input.RunnerID = uuid.New()
			return false
		}},
		{name: "Archived", wantErr: "chat archived", fenceExit: true, setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			chat := store.reload(t, e.chat.ID)
			_, err := store.db.UpdateChatExecutionState(ctx, database.UpdateChatExecutionStateParams{
				ID: chat.ID, Status: chat.Status, Archived: true, WorkerID: chat.WorkerID, RunnerID: chat.RunnerID,
			})
			require.NoError(t, err)
			return false
		}},
		{name: "OtherChatInput", wantErr: "not the chat of the snapshot", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			e.input.ChatID = store.chat(t).ID
			return false
		}},
		{name: "OtherChatMachine", wantErr: "the machine is not for the chat of the task", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			other := store.chat(t)
			store.run(t, other.ID)
			e.machine = chatstate.NewChatMachine(store.db, store.ps, other.ID)
			return false
		}},
		{name: "OtherMessage", wantErr: "the last step is not the assistant message of the call", setup: func(_ *testing.T, e *forkCLIEnterFixture) bool {
			e.msg.ID++
			return false
		}},
		{name: "OtherCall", wantErr: "the persisted call is not the call", setup: func(_ *testing.T, e *forkCLIEnterFixture) bool {
			e.call.ToolCallID = "call_else"
			return false
		}},
		// The chat requires action, but its message holds no row. The
		// insert succeeds and rolls back with the transaction.
		{name: "RequiresActionWithoutRow", wantErr: "the chat requires action without the pending row", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			chat := store.reload(t, e.chat.ID)
			_, err := store.db.UpdateChatExecutionState(ctx, database.UpdateChatExecutionStateParams{
				ID: chat.ID, Status: database.ChatStatusRequiresAction, WorkerID: chat.WorkerID, RunnerID: chat.RunnerID,
				RequiresActionDeadlineAt: sql.NullTime{Time: time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond), Valid: true},
			})
			require.NoError(t, err)
			return false
		}},
		{name: "ConflictWhileRunning", wantErr: "the call has a conflicting pending row", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			params := store.exactRow(t, *e)
			conflict(&params)
			_, err := store.fdb.InsertChatClientPendingCall(ctx, params)
			require.NoError(t, err)
			return true
		}},
		{name: "ConflictingDigest", wantErr: "the call has a conflicting pending row", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			params := store.exactRow(t, *e)
			params.OriginalInputDigest = forkCLIDigest("other")
			_, err := store.fdb.InsertChatClientPendingCall(ctx, params)
			require.NoError(t, err)
			return true
		}},
		{name: "ConflictingTool", wantErr: "the call has a conflicting pending row", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			params := store.exactRow(t, *e)
			params.ToolName = "other_tool"
			_, err := store.fdb.InsertChatClientPendingCall(ctx, params)
			require.NoError(t, err)
			return true
		}},
		// The first entry succeeded and the row changed afterwards. The
		// retry neither overwrites it nor extends the deadline.
		{name: "ConflictWhileRequiresAction", wantErr: "the call has a conflicting pending row", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			_, err := e.enter(ctx)
			require.NoError(t, err)
			store.replaceRow(t, store.exactRow(t, *e), conflict)
			return true
		}},
		// dbcrypt deleted the payload and kept the marker. The entry does
		// not insert the payload again, and its insert rolls back.
		{name: "PayloadDeletedWhileRunning", wantErr: "the call has a pending marker without its row", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			params := store.exactRow(t, *e)
			store.insertPending(t, params)
			store.deleteRow(t, params)
			return false
		}},
		{name: "PayloadDeletedWhileRequiresAction", wantErr: "the chat requires action without the pending row", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			_, err := e.enter(ctx)
			require.NoError(t, err)
			store.deleteRow(t, store.exactRow(t, *e))
			return false
		}},
		// The retry does not insert a marker that the first entry lost.
		{name: "RequiresActionWithoutMarker", wantErr: "the chat requires action without the pending marker", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			_, err := e.enter(ctx)
			require.NoError(t, err)
			store.deleteMarker(t, store.exactRow(t, *e))
			return true
		}},
		{name: "ConflictingMarkerWhileRunning", wantErr: "the call has a conflicting pending marker", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			params := store.exactRow(t, *e)
			store.insertPending(t, params)
			store.replaceMarker(t, params, func(p *forkdb.InsertChatClientPendingCallParams) {
				p.OriginalInputDigest = forkCLIDigest("other")
			})
			return true
		}},
		{name: "ConflictingMarkerWhileRequiresAction", wantErr: "the call has a conflicting pending marker", setup: func(t *testing.T, e *forkCLIEnterFixture) bool {
			ctx := testutil.Context(t, testutil.WaitShort)
			_, err := e.enter(ctx)
			require.NoError(t, err)
			store.replaceMarker(t, store.exactRow(t, *e), func(p *forkdb.InsertChatClientPendingCallParams) {
				p.ProviderCallID = "call_else"
			})
			return true
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			e := store.enterFixture(t)
			msg := e.msg
			keep := tc.setup(t, &e)
			want := store.reload(t, e.chat.ID)
			wantRow, hadRow := store.row(t, msg)
			require.Equal(t, keep, hadRow)
			wantMarker, hadMarker := store.marker(t, msg)

			_, err := e.enter(ctx)

			require.ErrorContains(t, err, tc.wantErr)
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			require.Equal(t, tc.fenceExit, errors.Is(err, errTaskExpectedExit), err.Error())
			requireForkCLISameState(t, want, store.reload(t, e.chat.ID))
			gotRow, hasRow := store.row(t, msg)
			require.Equal(t, hadRow, hasRow)
			require.Equal(t, wantRow, gotRow)
			gotMarker, hasMarker := store.marker(t, msg)
			require.Equal(t, hadMarker, hasMarker)
			require.Equal(t, wantMarker, gotMarker)
			require.Len(t, e.f.consumer.recorded(), 1)
			requireForkCLINoneRan(t, e.f.tools)
		})
	}
}

// TestForkCLIClientPendingEnterDirectPath keeps the two entries apart.
// EnterRequiresAction still counts only dynamic tool calls, so a pending
// row opens nothing on it, and ForkEnterClientPending opens only on a row
// that names the sole unanswered bash call of the last assistant message
// and carries the digest of its persisted input.
func TestForkCLIClientPendingEnterDirectPath(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	enterDirect := func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
		_, err := tx.EnterRequiresAction(chatstate.EnterRequiresActionInput{Snapshot: snapshot})
		return err
	}
	enterFork := func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
		_, err := tx.ForkEnterClientPending(chatstate.EnterRequiresActionInput{Snapshot: snapshot})
		return err
	}
	attempt := func(t *testing.T, chatID uuid.UUID, enter func(*chatstate.Tx, *chatstate.ChatSnapshot) error) (database.Chat, error) {
		t.Helper()
		ctx := testutil.Context(t, testutil.WaitShort)
		return chatstate.NewChatMachine(store.db, store.ps, chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
			return enter(tx, snapshot)
		})
	}
	// rowParams is a row of providerCallID on msg with digest.
	rowParams := func(msg database.ChatMessage, providerCallID string, digest []byte) forkdb.InsertChatClientPendingCallParams {
		return forkdb.InsertChatClientPendingCallParams{
			ChatID: msg.ChatID, AssistantMessageID: msg.ID, ProviderCallID: providerCallID,
			ToolName: "sdk_tool", Args: `{"name":"a","count":1}`, OriginalInputDigest: digest, Now: time.Now(),
		}
	}
	// insert inserts the row and the marker of providerCallID on msg.
	insert := func(t *testing.T, msg database.ChatMessage, providerCallID string, digest []byte) {
		t.Helper()
		store.insertPending(t, rowParams(msg, providerCallID, digest))
	}
	// persisted is the digest of the input of callID as the store holds msg.
	persisted := func(t *testing.T, msg database.ChatMessage, callID string) []byte {
		t.Helper()
		for _, m := range store.history(t, msg.ChatID) {
			if m.ID != msg.ID {
				continue
			}
			parts, err := chatprompt.ParseContent(m)
			require.NoError(t, err)
			for _, part := range parts {
				if part.Type == codersdk.ChatMessagePartTypeToolCall && part.ToolCallID == callID {
					return forkCLIDigest(string(part.Args))
				}
			}
		}
		require.FailNow(t, "the message does not hold the call")
		return nil
	}
	// pin inserts the row and the marker of callID with the digest of its
	// persisted input and returns the row.
	pin := func(t *testing.T, msg database.ChatMessage, callID string) forkdb.InsertChatClientPendingCallParams {
		t.Helper()
		params := rowParams(msg, callID, persisted(t, msg, callID))
		store.insertPending(t, params)
		return params
	}
	bashOnly := func(t *testing.T, chat database.Chat) forkdb.InsertChatClientPendingCallParams {
		t.Helper()
		call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
		return pin(t, store.assistant(t, chat.ID, call), call.ToolCallID)
	}
	sdkCall := func() fantasy.ToolCallContent {
		return fantasy.ToolCallContent{ToolCallID: uuid.NewString(), ToolName: "sdk_tool", Input: `{"name":"a","count":1}`}
	}
	otherCall := fantasy.ToolCallContent{ToolCallID: "call_other", ToolName: "read_file", Input: `{"path":"a"}`}

	t.Run("DirectRefusesClientRow", func(t *testing.T) {
		t.Parallel()
		e := store.enterFixture(t)
		store.insertPending(t, store.exactRow(t, e))
		_, err := attempt(t, e.chat.ID, enterDirect)
		require.ErrorContains(t, err, "no pending dynamic tool calls")
		require.Equal(t, database.ChatStatusRunning, store.reload(t, e.chat.ID).Status)
	})
	t.Run("DirectStillEntersDynamic", func(t *testing.T) {
		t.Parallel()
		chat := store.dynamicChat(t, newForkCLISDKTool())
		store.assistant(t, chat.ID, sdkCall())
		store.run(t, chat.ID)
		_, err := attempt(t, chat.ID, enterFork)
		require.ErrorContains(t, err, "no pending client call")
		require.Equal(t, database.ChatStatusRunning, store.reload(t, chat.ID).Status)
		got, err := attempt(t, chat.ID, enterDirect)
		require.NoError(t, err)
		require.Equal(t, database.ChatStatusRequiresAction, got.Status)
	})
	refused := []struct {
		name  string
		setup func(t *testing.T, chat database.Chat)
	}{
		{name: "NoAssistantMessage", setup: func(t *testing.T, chat database.Chat) {
			store.message(t, chat.ID, database.ChatMessageRoleUser, codersdk.ChatMessageText("hi"))
		}},
		{name: "NoRow", setup: func(t *testing.T, chat database.Chat) {
			store.assistant(t, chat.ID, forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand)))
		}},
		{name: "RowForOtherCall", setup: func(t *testing.T, chat database.Chat) {
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
			msg := store.assistant(t, chat.ID, call)
			insert(t, msg, "call_else", persisted(t, msg, call.ToolCallID))
		}},
		{name: "SecondOutstandingCall", setup: func(t *testing.T, chat database.Chat) {
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
			msg := store.assistant(t, chat.ID, call, otherCall)
			pin(t, msg, call.ToolCallID)
		}},
		{name: "SecondDynamicCall", setup: func(t *testing.T, chat database.Chat) {
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
			msg := store.assistant(t, chat.ID, call, sdkCall())
			pin(t, msg, call.ToolCallID)
		}},
		{name: "Answered", setup: func(t *testing.T, chat database.Chat) {
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
			msg := store.assistant(t, chat.ID, call)
			pin(t, msg, call.ToolCallID)
			store.answer(t, chat.ID, call)
		}},
		{name: "RowOnLocalCall", setup: func(t *testing.T, chat database.Chat) {
			pin(t, store.assistant(t, chat.ID, otherCall), otherCall.ToolCallID)
		}},
		{name: "RowOnDynamicCall", setup: func(t *testing.T, chat database.Chat) {
			call := sdkCall()
			pin(t, store.assistant(t, chat.ID, call), call.ToolCallID)
		}},
		{name: "AnsweredSibling", setup: func(t *testing.T, chat database.Chat) {
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
			msg := store.assistant(t, chat.ID, call, otherCall)
			pin(t, msg, call.ToolCallID)
			store.answer(t, chat.ID, otherCall)
		}},
		{name: "WrongDigest", setup: func(t *testing.T, chat database.Chat) {
			// The digest of the input the model sent, which jsonb respaces.
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
			msg := store.assistant(t, chat.ID, call)
			require.NotEqual(t, persisted(t, msg, call.ToolCallID), forkCLIDigest(call.Input))
			insert(t, msg, call.ToolCallID, forkCLIDigest(call.Input))
		}},
		// Both the row and the marker must name the call.
		{name: "RowWithoutMarker", setup: func(t *testing.T, chat database.Chat) {
			store.deleteMarker(t, bashOnly(t, chat))
		}},
		{name: "MarkerWithoutRow", setup: func(t *testing.T, chat database.Chat) {
			store.deleteRow(t, bashOnly(t, chat))
		}},
		{name: "MarkerForOtherInput", setup: func(t *testing.T, chat database.Chat) {
			store.replaceMarker(t, bashOnly(t, chat), func(p *forkdb.InsertChatClientPendingCallParams) {
				p.OriginalInputDigest = forkCLIDigest("other")
			})
		}},
		{name: "RowOnEarlierStep", setup: func(t *testing.T, chat database.Chat) {
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
			msg := store.assistant(t, chat.ID, call)
			pin(t, msg, call.ToolCallID)
			store.answer(t, chat.ID, call)
			store.assistant(t, chat.ID, forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand)))
		}},
		{name: "Deleted", setup: func(t *testing.T, chat database.Chat) {
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
			store.assistant(t, chat.ID, call)
			store.answer(t, chat.ID, call)
			later := store.assistant(t, chat.ID, call)
			pin(t, later, call.ToolCallID)
			store.softDelete(t, later)
		}},
	}
	for _, tc := range refused {
		t.Run("ForkRefuses"+tc.name, func(t *testing.T) {
			t.Parallel()
			chat := store.dynamicChat(t, newForkCLISDKTool())
			tc.setup(t, chat)
			store.run(t, chat.ID)
			want := store.reload(t, chat.ID)
			_, err := attempt(t, chat.ID, enterFork)
			require.Error(t, err)
			if tc.name != "SecondDynamicCall" {
				require.ErrorContains(t, err, "no pending client call")
			}
			requireForkCLISameState(t, want, store.reload(t, chat.ID))
		})
	}
	t.Run("ForkEntersOnRow", func(t *testing.T) {
		t.Parallel()
		chat := store.dynamicChat(t, newForkCLISDKTool())
		bashOnly(t, chat)
		store.run(t, chat.ID)
		got, err := attempt(t, chat.ID, enterFork)
		require.NoError(t, err)
		require.Equal(t, database.ChatStatusRequiresAction, got.Status)
		require.True(t, got.RequiresActionDeadlineAt.Valid)
	})
	t.Run("ForkRefusesNotRunnable", func(t *testing.T) {
		t.Parallel()
		chat := store.dynamicChat(t, newForkCLISDKTool())
		call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand))
		pin(t, store.assistant(t, chat.ID, call), call.ToolCallID)
		want := store.reload(t, chat.ID)
		require.NotEqual(t, database.ChatStatusRunning, want.Status)
		_, err := attempt(t, chat.ID, enterFork)
		require.Error(t, err)
		requireForkCLISameState(t, want, store.reload(t, chat.ID))
	})
}
