package chatd

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkCLICancelFixture is a chat that enterClientPending parked in
// requires_action on its pending row.
type forkCLICancelFixture struct {
	forkCLIEnterFixture
	store   *forkCLIPendingDB
	starter *taskStarter
}

func (p *forkCLIPendingDB) cancelFixture(t *testing.T) forkCLICancelFixture {
	t.Helper()
	return p.cancelFixtureFrom(t, p.enterFixture(t))
}

// collisionCancelFixture is cancelFixture on a chat that also declares a
// client tool named bash, which the chat API does not reserve.
func (p *forkCLIPendingDB) collisionCancelFixture(t *testing.T) forkCLICancelFixture {
	t.Helper()
	sdk := newForkCLISDKTool()
	return p.cancelFixtureFrom(t, p.enterFixtureOn(t, sdk, p.bashDynamicChat(t, sdk.tool)))
}

// bashDynamicChat is a chat that declares tools and a client tool named
// bash.
func (p *forkCLIPendingDB) bashDynamicChat(t *testing.T, tools ...codersdk.DynamicTool) database.Chat {
	t.Helper()
	tools = append(tools, codersdk.DynamicTool{Name: forkCLIBashToolName, InputSchema: json.RawMessage(`{"type":"object"}`)})
	raw, err := json.Marshal(tools)
	require.NoError(t, err)
	return dbgen.Chat(t, p.db, database.Chat{
		OrganizationID: p.org.ID, OwnerID: p.user.ID, LastModelConfigID: p.model.ID,
		DynamicTools: pqtype.NullRawMessage{RawMessage: raw, Valid: true},
	})
}

func (p *forkCLIPendingDB) cancelFixtureFrom(t *testing.T, e forkCLIEnterFixture) forkCLICancelFixture {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitLong)
	_, err := e.enter(ctx)
	require.NoError(t, err)
	_, ok := p.row(t, e.msg)
	require.True(t, ok)
	_, ok = p.marker(t, e.msg)
	require.True(t, ok)
	f := &workerTestFixture{db: p.db, pubsub: newRecordingPubsub(p.ps), user: p.user, org: p.org, model: p.model}
	return forkCLICancelFixture{forkCLIEnterFixture: e, store: p, starter: newTestTaskStarter(t, f, newTaskSideEffectRecorder())}
}

// expire moves the deadline of the chat into the past.
func (c forkCLICancelFixture) expire(t *testing.T) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	chat := c.store.reload(t, c.chat.ID)
	_, err := c.store.db.UpdateChatExecutionState(ctx, database.UpdateChatExecutionStateParams{
		ID: chat.ID, Status: chat.Status, WorkerID: chat.WorkerID, RunnerID: chat.RunnerID, LastError: chat.LastError,
		RequiresActionDeadlineAt: sql.NullTime{Time: time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond), Valid: true},
	})
	require.NoError(t, err)
}

// timeoutInput is the task input of the requires action timeout of the
// chat as it is now.
func (c forkCLICancelFixture) timeoutInput(t *testing.T) chatWorkerTaskStartInput {
	t.Helper()
	chat := c.store.reload(t, c.chat.ID)
	return chatWorkerTaskStartInput{
		ChatID: chat.ID, WorkerID: chat.WorkerID.UUID, RunnerID: chat.RunnerID.UUID,
		HistoryVersion: chat.HistoryVersion, Status: chat.Status, RequiresActionDeadlineAt: chat.RequiresActionDeadlineAt,
	}
}

func (c forkCLICancelFixture) timeout(t *testing.T) error {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitLong)
	return c.starter.StartRequiresActionTimeout(ctx, c.timeoutInput(t))
}

func (c forkCLICancelFixture) interrupt(t *testing.T) (chatstate.InterruptResult, error) {
	t.Helper()
	return forkCLIInterrupt(t, c.store, c.chat.ID)
}

func forkCLIInterrupt(t *testing.T, store *forkCLIPendingDB, chatID uuid.UUID) (chatstate.InterruptResult, error) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	var result chatstate.InterruptResult
	_, err := chatstate.NewChatMachine(store.db, store.ps, chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		var err error
		result, err = tx.Interrupt(chatstate.InterruptInput{Snapshot: snapshot})
		return err
	})
	return result, err
}

func forkCLICancel(t *testing.T, store *forkCLIPendingDB, chatID uuid.UUID) (chatstate.CancelRequiresActionResult, error) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	var result chatstate.CancelRequiresActionResult
	_, err := chatstate.NewChatMachine(store.db, store.ps, chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		var err error
		result, err = tx.CancelRequiresAction(chatstate.CancelRequiresActionInput{Snapshot: snapshot})
		return err
	})
	return result, err
}

// results returns the tool results of the history of the chat.
func (p *forkCLIPendingDB) results(t *testing.T, chatID uuid.UUID) []codersdk.ChatMessagePart {
	t.Helper()
	var out []codersdk.ChatMessagePart
	for _, msg := range p.history(t, chatID) {
		if msg.Role != database.ChatMessageRoleTool {
			continue
		}
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			if part.Type == codersdk.ChatMessagePartTypeToolResult {
				out = append(out, part)
			}
		}
	}
	return out
}

// requireCanceled fails unless the chat runs without a deadline, holds one
// error result for the bash call under its provider ID, no row and no
// marker, and the hooks of the call ran once, in preflightShell, and
// nothing ran.
func (c forkCLICancelFixture) requireCanceled(t *testing.T, reason string) {
	t.Helper()
	chat := c.store.reload(t, c.chat.ID)
	require.Equal(t, database.ChatStatusRunning, chat.Status)
	require.False(t, chat.RequiresActionDeadlineAt.Valid)
	results := c.store.results(t, c.chat.ID)
	require.Len(t, results, 1)
	require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
	require.Equal(t, forkCLIBashToolName, results[0].ToolName)
	require.True(t, results[0].IsError)
	wantResult, err := json.Marshal(reason)
	require.NoError(t, err)
	require.JSONEq(t, string(wantResult), string(results[0].Result))
	require.Equal(t, forkCLIPendingState{}, c.store.pendingState(t, c.msg))
	require.Len(t, c.f.consumer.recorded(), 1)
	requireForkCLINoneRan(t, c.f.tools)
}

// requireUnchanged fails unless the chat still requires action on its row
// and its marker as they were, with no result.
func (c forkCLICancelFixture) requireUnchanged(t *testing.T, want database.Chat, wantPending forkCLIPendingState) {
	t.Helper()
	requireForkCLISameState(t, want, c.store.reload(t, c.chat.ID))
	require.Empty(t, c.store.results(t, c.chat.ID))
	got := c.store.pendingState(t, c.msg)
	require.True(t, got.hasRow || got.hasMarker)
	require.Equal(t, wantPending, got)
	require.Len(t, c.f.consumer.recorded(), 1)
	requireForkCLINoneRan(t, c.f.tools)
}

// TestForkCLIClientPendingCancelTimeout cancels the pending call when its
// deadline passes. The chat runs again with one error result for the call
// and no row, and a second timeout and a late entry change nothing.
func TestForkCLIClientPendingCancelTimeout(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	c := store.cancelFixture(t)
	c.expire(t)
	stale := c.timeoutInput(t)

	require.NoError(t, c.timeout(t))
	c.requireCanceled(t, "Tool execution timed out")

	ctx := testutil.Context(t, testutil.WaitLong)
	err := c.starter.StartRequiresActionTimeout(ctx, stale)
	require.ErrorIs(t, err, errTaskExpectedExit)
	_, err = c.enter(ctx)
	require.Error(t, err)
	_, err = c.interrupt(t)
	require.NoError(t, err)
	require.Len(t, store.results(t, c.chat.ID), 1)
	require.Equal(t, forkCLIPendingState{}, store.pendingState(t, c.msg))
}

// TestForkCLIClientPendingCancelFutureDeadline keeps the chat, its deadline
// and its row while the deadline is ahead.
func TestForkCLIClientPendingCancelFutureDeadline(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	c := store.cancelFixture(t)
	want := store.reload(t, c.chat.ID)
	wantPending := store.pendingState(t, c.msg)
	ctx := testutil.Context(t, testutil.WaitLong)
	machine := chatstate.NewChatMachine(store.db, store.ps, c.chat.ID)

	err := c.starter.cancelRequiresAction(ctx, machine, c.timeoutInput(t), "Tool execution timed out")

	require.ErrorIs(t, err, errTaskExpectedExit)
	c.requireUnchanged(t, want, wantPending)
}

// TestForkCLIClientPendingCancelInterrupt cancels the pending call when the
// user interrupts the chat, and a second interrupt adds no result.
func TestForkCLIClientPendingCancelInterrupt(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	c := store.cancelFixture(t)

	result, err := c.interrupt(t)
	require.NoError(t, err)
	require.True(t, result.Interrupted)
	require.Len(t, result.CancellationMessages, 1)
	c.requireCanceled(t, "Tool execution interrupted by user")

	_, err = c.interrupt(t)
	require.NoError(t, err)
	require.Len(t, store.results(t, c.chat.ID), 1)
	require.ErrorIs(t, c.timeout(t), errTaskExpectedExit)
	require.Len(t, store.results(t, c.chat.ID), 1)
}

// TestForkCLIClientPendingCancelRace races the timeout and an interrupt.
// The chat lock lets one of them cancel the call, once.
func TestForkCLIClientPendingCancelRace(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	c := store.cancelFixture(t)
	c.expire(t)
	input := c.timeoutInput(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	var wg sync.WaitGroup
	var timeoutErr, interruptErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		timeoutErr = c.starter.StartRequiresActionTimeout(ctx, input)
	}()
	go func() {
		defer wg.Done()
		_, interruptErr = c.interrupt(t)
	}()
	wg.Wait()

	require.NoError(t, interruptErr)
	if timeoutErr != nil {
		require.ErrorIs(t, timeoutErr, errTaskExpectedExit)
	}
	results := store.results(t, c.chat.ID)
	require.Len(t, results, 1)
	require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
	require.Equal(t, forkCLIPendingState{}, store.pendingState(t, c.msg))
	require.Len(t, c.f.consumer.recorded(), 1)
	requireForkCLINoneRan(t, c.f.tools)
}

// TestForkCLIClientPendingCancelRollback rolls the result and the row
// delete back with the state when the transaction fails after the cancel.
func TestForkCLIClientPendingCancelRollback(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	for name, transition := range map[string]func(*chatstate.Tx, *chatstate.ChatSnapshot) error{
		"Cancel": func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.CancelRequiresAction(chatstate.CancelRequiresActionInput{Snapshot: snapshot})
			return err
		},
		"Interrupt": func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.Interrupt(chatstate.InterruptInput{Snapshot: snapshot})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)
			ctx := testutil.Context(t, testutil.WaitShort)
			failed := xerrors.New("fail after the cancel")
			_, err := chatstate.NewChatMachine(store.db, store.ps, c.chat.ID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
				if err := transition(tx, snapshot); err != nil {
					return err
				}
				return failed
			})
			require.ErrorIs(t, err, failed)
			c.requireUnchanged(t, want, wantPending)
		})
	}
}

// TestForkCLIClientPendingCancelMissingRow cancels the call when its row or
// its marker is gone, as after dbcrypt deleted the encrypted rows, so the
// chat does not stay in requires_action. The cancel deletes the half that
// is left.
func TestForkCLIClientPendingCancelMissingRow(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	drops := map[string]func(*testing.T, forkCLICancelFixture){
		"Row": func(t *testing.T, c forkCLICancelFixture) {
			store.deleteRow(t, store.exactRow(t, c.forkCLIEnterFixture))
		},
		"Marker": func(t *testing.T, c forkCLICancelFixture) {
			store.deleteMarker(t, store.exactRow(t, c.forkCLIEnterFixture))
		},
	}
	for name, drop := range drops {
		t.Run(name+"Timeout", func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			drop(t, c)
			c.expire(t)
			require.NoError(t, c.timeout(t))
			c.requireCanceled(t, "Tool execution timed out")
		})
		t.Run(name+"Interrupt", func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			drop(t, c)
			_, err := c.interrupt(t)
			require.NoError(t, err)
			c.requireCanceled(t, "Tool execution interrupted by user")
		})
	}
}

// TestForkCLIClientPendingCancelMismatch fails closed when the row or the
// marker names another call or input: nothing is written and the deadline
// stays. The timeout error is not marked retryable, but the retry wrapper
// of the worker still retries it; TestForkCLIClientPendingRecoveryMismatch
// shows that loop.
func TestForkCLIClientPendingCancelMismatch(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	mutations := map[string]func(*testing.T, forkdb.InsertChatClientPendingCallParams){
		"OtherCall": func(t *testing.T, params forkdb.InsertChatClientPendingCallParams) {
			store.replaceRow(t, params, func(p *forkdb.InsertChatClientPendingCallParams) { p.ProviderCallID = "call_else" })
		},
		"OtherDigest": func(t *testing.T, params forkdb.InsertChatClientPendingCallParams) {
			store.replaceRow(t, params, func(p *forkdb.InsertChatClientPendingCallParams) { p.OriginalInputDigest = forkCLIDigest("other") })
		},
		"MarkerOtherCall": func(t *testing.T, params forkdb.InsertChatClientPendingCallParams) {
			store.replaceMarker(t, params, func(p *forkdb.InsertChatClientPendingCallParams) { p.ProviderCallID = "call_else" })
		},
		"MarkerOtherDigest": func(t *testing.T, params forkdb.InsertChatClientPendingCallParams) {
			store.replaceMarker(t, params, func(p *forkdb.InsertChatClientPendingCallParams) { p.OriginalInputDigest = forkCLIDigest("other") })
		},
	}
	for name, mutate := range mutations {
		t.Run(name+"Timeout", func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			mutate(t, store.exactRow(t, c.forkCLIEnterFixture))
			c.expire(t)
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)

			err := c.timeout(t)

			require.ErrorIs(t, err, chatstate.ErrInvalidState)
			require.False(t, errors.Is(err, errTaskExpectedExit))
			var retryable taskRetryableError
			require.False(t, errors.As(err, &retryable))
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			c.requireUnchanged(t, want, wantPending)
		})
		t.Run(name+"Interrupt", func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			mutate(t, store.exactRow(t, c.forkCLIEnterFixture))
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)

			_, err := c.interrupt(t)

			require.ErrorIs(t, err, chatstate.ErrInvalidState)
			c.requireUnchanged(t, want, wantPending)
		})
	}
}

// TestForkCLIClientPendingCancelBashDynamic checks the row and the marker
// before the dynamic shortcut. On a chat that also declares a client tool
// named bash, a call with a row or a marker is canceled once and loses
// both, a stale row or marker fails closed, and a direct dynamic bash call
// with neither keeps the upstream cancellation.
func TestForkCLIClientPendingCancelBashDynamic(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	t.Run("Timeout", func(t *testing.T) {
		t.Parallel()
		c := store.collisionCancelFixture(t)
		c.expire(t)
		require.NoError(t, c.timeout(t))
		c.requireCanceled(t, "Tool execution timed out")
	})
	t.Run("Interrupt", func(t *testing.T) {
		t.Parallel()
		c := store.collisionCancelFixture(t)
		result, err := c.interrupt(t)
		require.NoError(t, err)
		require.Len(t, result.CancellationMessages, 1)
		c.requireCanceled(t, "Tool execution interrupted by user")
	})
	staleDigest := func(p *forkdb.InsertChatClientPendingCallParams) { p.OriginalInputDigest = forkCLIDigest("other") }
	t.Run("StaleDigestTimeout", func(t *testing.T) {
		t.Parallel()
		c := store.collisionCancelFixture(t)
		store.replaceRow(t, store.exactRow(t, c.forkCLIEnterFixture), staleDigest)
		c.expire(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)

		err := c.timeout(t)

		require.ErrorIs(t, err, chatstate.ErrInvalidState)
		require.NotContains(t, err.Error(), forkCLIPrivateArg)
		c.requireUnchanged(t, want, wantPending)
	})
	t.Run("StaleDigestInterrupt", func(t *testing.T) {
		t.Parallel()
		c := store.collisionCancelFixture(t)
		store.replaceRow(t, store.exactRow(t, c.forkCLIEnterFixture), staleDigest)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)

		_, err := c.interrupt(t)

		require.ErrorIs(t, err, chatstate.ErrInvalidState)
		c.requireUnchanged(t, want, wantPending)
	})
	t.Run("StaleMarkerInterrupt", func(t *testing.T) {
		t.Parallel()
		c := store.collisionCancelFixture(t)
		store.replaceMarker(t, store.exactRow(t, c.forkCLIEnterFixture), staleDigest)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)

		_, err := c.interrupt(t)

		require.ErrorIs(t, err, chatstate.ErrInvalidState)
		c.requireUnchanged(t, want, wantPending)
	})
	// The marker alone still routes the call to the client pending
	// cancellation when dbcrypt deleted the payload.
	t.Run("PayloadDeletedTimeout", func(t *testing.T) {
		t.Parallel()
		c := store.collisionCancelFixture(t)
		store.deleteRow(t, store.exactRow(t, c.forkCLIEnterFixture))
		c.expire(t)
		require.NoError(t, c.timeout(t))
		c.requireCanceled(t, "Tool execution timed out")
	})
	t.Run("PayloadDeletedInterrupt", func(t *testing.T) {
		t.Parallel()
		c := store.collisionCancelFixture(t)
		store.deleteRow(t, store.exactRow(t, c.forkCLIEnterFixture))
		result, err := c.interrupt(t)
		require.NoError(t, err)
		require.Len(t, result.CancellationMessages, 1)
		c.requireCanceled(t, "Tool execution interrupted by user")
	})

	// enterDirect parks a chat that declares bash on the direct dynamic
	// path, with no row.
	enterDirect := func(t *testing.T) (database.Chat, fantasy.ToolCallContent) {
		t.Helper()
		ctx := testutil.Context(t, testutil.WaitShort)
		chat := store.bashDynamicChat(t)
		call := forkCLIBashCall(`{"command":"echo hi"}`)
		store.assistant(t, chat.ID, call)
		store.run(t, chat.ID)
		_, err := chatstate.NewChatMachine(store.db, store.ps, chat.ID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.EnterRequiresAction(chatstate.EnterRequiresActionInput{Snapshot: snapshot})
			return err
		})
		require.NoError(t, err)
		return chat, call
	}
	requireDirectCanceled := func(t *testing.T, chat database.Chat, call fantasy.ToolCallContent, n int) {
		t.Helper()
		require.Equal(t, 1, n)
		results := store.results(t, chat.ID)
		require.Len(t, results, 1)
		require.Equal(t, call.ToolCallID, results[0].ToolCallID)
		require.Equal(t, forkCLIBashToolName, results[0].ToolName)
		require.True(t, results[0].IsError)
		require.Equal(t, database.ChatStatusRunning, store.reload(t, chat.ID).Status)
	}
	t.Run("DirectCancel", func(t *testing.T) {
		t.Parallel()
		chat, call := enterDirect(t)
		result, err := forkCLICancel(t, store, chat.ID)
		require.NoError(t, err)
		requireDirectCanceled(t, chat, call, len(result.CancellationMessages))
	})
	t.Run("DirectInterrupt", func(t *testing.T) {
		t.Parallel()
		chat, call := enterDirect(t)
		result, err := forkCLIInterrupt(t, store, chat.ID)
		require.NoError(t, err)
		requireDirectCanceled(t, chat, call, len(result.CancellationMessages))
	})
}

// TestForkCLIClientPendingCancelDirectPath keeps the cancel and the
// interrupt of a dynamic call as they were, and leaves a local call and a
// second call to the upstream rules.
func TestForkCLIClientPendingCancelDirectPath(t *testing.T) {
	t.Parallel()
	store := newForkCLIPendingDB(t)
	enterDynamic := func(t *testing.T) (database.Chat, fantasy.ToolCallContent) {
		t.Helper()
		ctx := testutil.Context(t, testutil.WaitShort)
		chat := store.dynamicChat(t, newForkCLISDKTool())
		call := fantasy.ToolCallContent{ToolCallID: uuid.NewString(), ToolName: "sdk_tool", Input: `{"name":"a","count":1}`}
		store.assistant(t, chat.ID, call)
		store.run(t, chat.ID)
		_, err := chatstate.NewChatMachine(store.db, store.ps, chat.ID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.EnterRequiresAction(chatstate.EnterRequiresActionInput{Snapshot: snapshot})
			return err
		})
		require.NoError(t, err)
		return chat, call
	}
	// requiresAction parks a chat in requires_action on calls that no
	// entry admits.
	requiresAction := func(t *testing.T, calls ...fantasy.ToolCallContent) database.Chat {
		t.Helper()
		ctx := testutil.Context(t, testutil.WaitShort)
		chat := store.dynamicChat(t, newForkCLISDKTool())
		store.assistant(t, chat.ID, calls...)
		store.run(t, chat.ID)
		chat = store.reload(t, chat.ID)
		_, err := store.db.UpdateChatExecutionState(ctx, database.UpdateChatExecutionStateParams{
			ID: chat.ID, Status: database.ChatStatusRequiresAction, WorkerID: chat.WorkerID, RunnerID: chat.RunnerID,
			RequiresActionDeadlineAt: sql.NullTime{Time: time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond), Valid: true},
		})
		require.NoError(t, err)
		return store.reload(t, chat.ID)
	}
	requireDynamicCanceled := func(t *testing.T, chat database.Chat, call fantasy.ToolCallContent, n int) {
		t.Helper()
		require.Equal(t, 1, n)
		results := store.results(t, chat.ID)
		require.Len(t, results, 1)
		require.Equal(t, call.ToolCallID, results[0].ToolCallID)
		require.Equal(t, "sdk_tool", results[0].ToolName)
		require.True(t, results[0].IsError)
		require.Equal(t, database.ChatStatusRunning, store.reload(t, chat.ID).Status)
	}
	localCall := fantasy.ToolCallContent{ToolCallID: "call_local", ToolName: "read_file", Input: `{"path":"a"}`}

	t.Run("DynamicCancel", func(t *testing.T) {
		t.Parallel()
		chat, call := enterDynamic(t)
		result, err := forkCLICancel(t, store, chat.ID)
		require.NoError(t, err)
		requireDynamicCanceled(t, chat, call, len(result.CancellationMessages))
	})
	t.Run("DynamicInterrupt", func(t *testing.T) {
		t.Parallel()
		chat, call := enterDynamic(t)
		result, err := forkCLIInterrupt(t, store, chat.ID)
		require.NoError(t, err)
		requireDynamicCanceled(t, chat, call, len(result.CancellationMessages))
	})
	others := map[string][]fantasy.ToolCallContent{
		"Local":        {localCall},
		"BashAndLocal": {forkCLIBashCall(forkCLIShellJSON(t, forkCLIEnterCommand)), localCall},
	}
	for name, calls := range others {
		t.Run(name+"Cancel", func(t *testing.T) {
			t.Parallel()
			chat := requiresAction(t, calls...)
			_, err := forkCLICancel(t, store, chat.ID)
			require.ErrorContains(t, err, "no pending dynamic tool calls to cancel")
			requireForkCLISameState(t, chat, store.reload(t, chat.ID))
			require.Empty(t, store.results(t, chat.ID))
		})
		t.Run(name+"Interrupt", func(t *testing.T) {
			t.Parallel()
			chat := requiresAction(t, calls...)
			result, err := forkCLIInterrupt(t, store, chat.ID)
			require.NoError(t, err)
			require.Empty(t, result.CancellationMessages)
			require.Empty(t, store.results(t, chat.ID))
			require.Equal(t, database.ChatStatusRunning, store.reload(t, chat.ID).Status)
		})
	}
}
