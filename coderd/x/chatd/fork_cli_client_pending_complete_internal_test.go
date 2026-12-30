package chatd

import (
	"database/sql"
	"encoding/json"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/testutil"
)

// pending is the call that reloadClientPending rebuilds for the fixture, as
// a client would see it.
func (c forkCLICancelFixture) pending(t *testing.T) forkCLIClientPendingCall {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	got, err := c.f.snap.reloadClientPending(ctx, c.store.fdb, c.chat.ID, c.store.history(t, c.chat.ID))
	require.NoError(t, err)
	return got
}

// complete runs completeClientPending on the chat of the fixture with
// chatID as the chat of the binding.
func (c forkCLICancelFixture) complete(t *testing.T, chatID uuid.UUID, pending forkCLIClientPendingCall, modelConfigID uuid.UUID, results ...chatstate.ToolResultInput) (database.Chat, error) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	machine := chatstate.NewChatMachine(c.store.db, c.store.ps, c.chat.ID)
	return completeClientPending(ctx, machine, chatID, pending, c.store.user.ID, modelConfigID, results)
}

func (c forkCLICancelFixture) result(output string, isError bool) chatstate.ToolResultInput {
	return chatstate.ToolResultInput{ToolCallID: c.call.ToolCallID, Output: json.RawMessage(output), IsError: isError}
}

// pendingParams names the pending call of the fixture for the row and
// marker helpers, which read only the chat, the message and the call.
func (c forkCLICancelFixture) pendingParams() forkdb.InsertChatClientPendingCallParams {
	return forkdb.InsertChatClientPendingCallParams{
		ChatID: c.chat.ID, AssistantMessageID: c.msg.ID, ProviderCallID: c.call.ToolCallID,
	}
}

// requireCompleted fails unless the chat runs on the same worker and runner
// without a deadline, holds one result for the bash call under its provider
// ID with output and isError, has no row and no marker, and the hooks of
// the call ran once, in preflightShell, and nothing ran.
func (c forkCLICancelFixture) requireCompleted(t *testing.T, store forkCLICleanupDB, before database.Chat, output string, isError bool) {
	t.Helper()
	chat := store.reload(t, c.chat.ID)
	require.Equal(t, database.ChatStatusRunning, chat.Status)
	require.False(t, chat.Archived)
	require.False(t, chat.RequiresActionDeadlineAt.Valid)
	require.Equal(t, before.WorkerID, chat.WorkerID)
	require.Equal(t, before.RunnerID, chat.RunnerID)
	require.Equal(t, before.LastError, chat.LastError)
	results := store.results(t, c.chat.ID)
	require.Len(t, results, 1)
	require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
	require.Equal(t, forkCLIBashToolName, results[0].ToolName)
	require.Equal(t, isError, results[0].IsError)
	require.JSONEq(t, output, string(results[0].Result))
	require.Zero(t, store.rows(t, c.chat.ID))
	require.Zero(t, store.markers(t, c.chat.ID))
	require.Len(t, c.f.consumer.recorded(), 1)
	requireForkCLINoneRan(t, c.f.tools)
}

// TestForkCLIClientPendingComplete answers the parked call with the result
// of the client. One bash result under the provider ID keeps the output and
// the error flag, the row is gone, the chat runs again on its owner, and
// the queue stays. modelConfigID defaults to the last model of the chat.
func TestForkCLIClientPendingComplete(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, tc := range map[string]struct {
		fixture func(*testing.T) forkCLICancelFixture
		output  string
		isError bool
	}{
		"Client":      {fixture: store.cancelFixture, output: `{"output":"done","exit_code":0}`},
		"ClientError": {fixture: store.cancelFixture, output: `"the client failed"`, isError: true},
		"BashDynamic": {fixture: store.collisionCancelFixture, output: `"done"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := tc.fixture(t)
			before := store.reload(t, c.chat.ID)

			_, err := c.complete(t, c.chat.ID, c.pending(t), uuid.Nil, c.result(tc.output, tc.isError))

			require.NoError(t, err)
			c.requireCompleted(t, store, before, tc.output, tc.isError)
			history := store.history(t, c.chat.ID)
			last := history[len(history)-1]
			require.Equal(t, database.ChatMessageRoleTool, last.Role)
			require.Equal(t, uuid.NullUUID{UUID: store.user.ID, Valid: true}, last.CreatedBy)
			require.Equal(t, uuid.NullUUID{UUID: store.model.ID, Valid: true}, last.ModelConfigID)
		})
	}
	t.Run("KeepsQueue", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		before := store.reload(t, c.chat.ID)
		ctx := testutil.Context(t, testutil.WaitShort)
		queued, err := store.db.InsertChatQueuedMessageWithCreator(ctx, database.InsertChatQueuedMessageWithCreatorParams{
			ChatID: c.chat.ID, Content: json.RawMessage(`[{"type":"text","text":"next"}]`),
			CreatedBy: store.user.ID, BusyBehavior: database.ChatBusyBehaviorQueue,
		})
		require.NoError(t, err)

		_, err = c.complete(t, c.chat.ID, c.pending(t), store.model.ID, c.result(`"done"`, false))

		require.NoError(t, err)
		c.requireCompleted(t, store, before, `"done"`, false)
		left, err := store.db.GetChatQueuedMessages(ctx, c.chat.ID)
		require.NoError(t, err)
		require.Len(t, left, 1)
		require.Equal(t, queued.ID, left[0].ID)
	})
}

// TestForkCLIClientPendingCompleteRollback keeps the row with the state
// when the transaction fails after the completion, and when the insert of
// the result fails after the row delete.
func TestForkCLIClientPendingCompleteRollback(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("AfterComplete", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)
		pending := c.pending(t)
		ctx := testutil.Context(t, testutil.WaitShort)
		failed := xerrors.New("fail after the completion")

		_, err := chatstate.NewChatMachine(store.db, store.ps, c.chat.ID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
			if _, err := tx.ForkCompleteClientPending(chatstate.ForkCompleteClientPendingInput{
				Snapshot: snapshot, CreatedBy: store.user.ID, ModelConfigID: store.model.ID,
				ChatID: c.chat.ID, AssistantMessageID: pending.AssistantMessageID,
				ProviderCallID:      pending.Client.ToolCallID,
				OriginalInputDigest: forkCLIClientPendingDigest(pending.Persisted.Input),
				ToolName:            pending.Client.ToolName, Args: pending.Client.Args,
				Results: []chatstate.ToolResultInput{c.result(`"done"`, false)},
			}); err != nil {
				return err
			}
			return failed
		})

		require.ErrorIs(t, err, failed)
		c.requireUnchanged(t, want, wantPending)
	})
	t.Run("InsertFails", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)

		// No model config has this ID, so the insert of the result
		// violates chat_messages_model_config_id_fkey after the delete.
		_, err := c.complete(t, c.chat.ID, c.pending(t), uuid.New(), c.result(`"done"`, false))

		require.ErrorContains(t, err, "insert tool result")
		c.requireUnchanged(t, want, wantPending)
		require.Equal(t, 1, store.rows(t, c.chat.ID))
		require.Equal(t, 1, store.markers(t, c.chat.ID))
	})
}

// TestForkCLIClientPendingCompleteRejects fails closed with no write when
// the submission is not the parked call, its results are not one valid
// result for it, the row or the marker is stale or gone, or the chat is
// archived. None
// falls back to the dynamic completion, and no error holds the args.
func TestForkCLIClientPendingCompleteRejects(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	type rejectCase struct {
		mutate  func(*testing.T, forkCLICancelFixture, *forkCLIClientPendingCall, *uuid.UUID)
		results func(forkCLICancelFixture) []chatstate.ToolResultInput
		want    error
	}
	one := func(c forkCLICancelFixture) []chatstate.ToolResultInput {
		return []chatstate.ToolResultInput{c.result(`"done"`, false)}
	}
	keep := func(*testing.T, forkCLICancelFixture, *forkCLIClientPendingCall, *uuid.UUID) {}
	cases := map[string]rejectCase{
		"OtherCallID": {mutate: func(_ *testing.T, _ forkCLICancelFixture, p *forkCLIClientPendingCall, _ *uuid.UUID) {
			p.Client.ToolCallID = "call_else"
		}, results: one, want: chatstate.ErrInvalidState},
		"OtherDigest": {mutate: func(_ *testing.T, _ forkCLICancelFixture, p *forkCLIClientPendingCall, _ *uuid.UUID) {
			p.Persisted.Input = `{"command":"other"}`
		}, results: one, want: chatstate.ErrInvalidState},
		"OtherTool": {mutate: func(_ *testing.T, _ forkCLICancelFixture, p *forkCLIClientPendingCall, _ *uuid.UUID) {
			p.Client.ToolName = "other_tool"
		}, results: one, want: chatstate.ErrInvalidState},
		"OtherArgs": {mutate: func(_ *testing.T, _ forkCLICancelFixture, p *forkCLIClientPendingCall, _ *uuid.UUID) {
			p.Client.Args = `{"name":"other"}`
		}, results: one, want: chatstate.ErrInvalidState},
		"OtherMessage": {mutate: func(_ *testing.T, _ forkCLICancelFixture, p *forkCLIClientPendingCall, _ *uuid.UUID) {
			p.AssistantMessageID++
		}, results: one, want: chatstate.ErrInvalidState},
		"OtherChat": {mutate: func(_ *testing.T, _ forkCLICancelFixture, _ *forkCLIClientPendingCall, chatID *uuid.UUID) {
			*chatID = uuid.New()
		}, results: one, want: chatstate.ErrInvalidState},
		"StaleRow": {mutate: func(t *testing.T, c forkCLICancelFixture, _ *forkCLIClientPendingCall, _ *uuid.UUID) {
			c.store.replaceRow(t, c.store.exactRow(t, c.forkCLIEnterFixture), func(p *forkdb.InsertChatClientPendingCallParams) {
				p.OriginalInputDigest = forkCLIDigest("other")
			})
		}, results: one, want: chatstate.ErrInvalidState},
		"StaleMarker": {mutate: func(t *testing.T, c forkCLICancelFixture, _ *forkCLIClientPendingCall, _ *uuid.UUID) {
			c.store.replaceMarker(t, c.store.exactRow(t, c.forkCLIEnterFixture), func(p *forkdb.InsertChatClientPendingCallParams) {
				p.OriginalInputDigest = forkCLIDigest("other")
			})
		}, results: one, want: chatstate.ErrInvalidState},
		"MarkerOtherCall": {mutate: func(t *testing.T, c forkCLICancelFixture, _ *forkCLIClientPendingCall, _ *uuid.UUID) {
			c.store.replaceMarker(t, c.store.exactRow(t, c.forkCLIEnterFixture), func(p *forkdb.InsertChatClientPendingCallParams) {
				p.ProviderCallID = "call_else"
			})
		}, results: one, want: chatstate.ErrInvalidState},
		"NoResult": {mutate: keep, results: func(forkCLICancelFixture) []chatstate.ToolResultInput {
			return nil
		}, want: chatstate.ErrToolResultMissing},
		"InvalidJSON": {mutate: keep, results: func(c forkCLICancelFixture) []chatstate.ToolResultInput {
			return []chatstate.ToolResultInput{c.result(`{"output":`, false)}
		}, want: chatstate.ErrToolResultInvalidJSON},
		"Duplicate": {mutate: keep, results: func(c forkCLICancelFixture) []chatstate.ToolResultInput {
			return []chatstate.ToolResultInput{c.result(`"done"`, false), c.result(`"again"`, false)}
		}, want: chatstate.ErrToolResultDuplicate},
		"UnexpectedID": {mutate: keep, results: func(c forkCLICancelFixture) []chatstate.ToolResultInput {
			return []chatstate.ToolResultInput{c.result(`"done"`, false), {ToolCallID: "call_else", Output: json.RawMessage(`"x"`)}}
		}, want: chatstate.ErrToolResultUnexpected},
		"Archived": {mutate: func(t *testing.T, c forkCLICancelFixture, _ *forkCLIClientPendingCall, _ *uuid.UUID) {
			store.force(t, c.chat.ID, func(params *database.UpdateChatExecutionStateParams) { params.Archived = true })
		}, results: one, want: ErrChatArchived},
	}
	for name, tc := range cases {
		for fixtureName, fixture := range map[string]func(*testing.T) forkCLICancelFixture{
			"Client":      store.cancelFixture,
			"BashDynamic": store.collisionCancelFixture,
		} {
			t.Run(name+fixtureName, func(t *testing.T) {
				t.Parallel()
				c := fixture(t)
				pending := c.pending(t)
				chatID := c.chat.ID
				tc.mutate(t, c, &pending, &chatID)
				want := store.reload(t, c.chat.ID)
				wantPending := store.pendingState(t, c.msg)

				_, err := c.complete(t, chatID, pending, store.model.ID, tc.results(c)...)

				require.ErrorIs(t, err, tc.want)
				require.NotContains(t, err.Error(), forkCLIPrivateArg)
				c.requireUnchanged(t, want, wantPending)
			})
		}
	}
	// Missing deletes the row or the marker after the client loaded the
	// call, as dbcrypt delete does to the row. The other half stays, so the
	// completion fails on what is gone and writes nothing.
	for name, tc := range map[string]struct {
		drop func(*testing.T, forkCLICancelFixture)
		want string
	}{
		"MissingRow": {drop: func(t *testing.T, c forkCLICancelFixture) {
			c.store.deleteRow(t, c.pendingParams())
		}, want: "the pending client call has no row"},
		"MissingMarker": {drop: func(t *testing.T, c forkCLICancelFixture) {
			c.store.deleteMarker(t, c.pendingParams())
		}, want: "the pending client call has no marker"},
	} {
		for fixtureName, fixture := range map[string]func(*testing.T) forkCLICancelFixture{
			"Client":      store.cancelFixture,
			"BashDynamic": store.collisionCancelFixture,
		} {
			t.Run(name+fixtureName, func(t *testing.T) {
				t.Parallel()
				c := fixture(t)
				pending := c.pending(t)
				tc.drop(t, c)
				want := store.reload(t, c.chat.ID)
				wantPending := store.pendingState(t, c.msg)

				_, err := c.complete(t, c.chat.ID, pending, store.model.ID, one(c)...)

				require.ErrorIs(t, err, chatstate.ErrInvalidState)
				require.ErrorContains(t, err, tc.want)
				c.requireUnchanged(t, want, wantPending)
			})
		}
	}
}

// TestForkCLIClientPendingCompleteOnce writes one result for the call
// whatever closes it first: a second completion, a timeout or an
// interrupt after the completion add nothing, and a completion after a
// cancel or an interrupt fails.
func TestForkCLIClientPendingCompleteOnce(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("CompleteTwice", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		before := store.reload(t, c.chat.ID)
		pending := c.pending(t)
		_, err := c.complete(t, c.chat.ID, pending, store.model.ID, c.result(`"done"`, false))
		require.NoError(t, err)

		_, err = c.complete(t, c.chat.ID, pending, store.model.ID, c.result(`"again"`, false))

		require.Error(t, err)
		c.requireCompleted(t, store, before, `"done"`, false)
	})
	t.Run("TimeoutAfter", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		before := store.reload(t, c.chat.ID)
		c.expire(t)
		stale := c.timeoutInput(t)
		_, err := c.complete(t, c.chat.ID, c.pending(t), store.model.ID, c.result(`"done"`, false))
		require.NoError(t, err)

		ctx := testutil.Context(t, testutil.WaitLong)
		require.ErrorIs(t, c.starter.StartRequiresActionTimeout(ctx, stale), errTaskExpectedExit)

		c.requireCompleted(t, store, before, `"done"`, false)
	})
	t.Run("InterruptAfter", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		_, err := c.complete(t, c.chat.ID, c.pending(t), store.model.ID, c.result(`"done"`, false))
		require.NoError(t, err)

		result, err := c.interrupt(t)

		require.NoError(t, err)
		require.Empty(t, result.CancellationMessages)
		results := store.results(t, c.chat.ID)
		require.Len(t, results, 1)
		require.False(t, results[0].IsError)
		require.Zero(t, store.rows(t, c.chat.ID))
		require.Zero(t, store.markers(t, c.chat.ID))
	})
	for name, closeFirst := range map[string]func(*testing.T, forkCLICancelFixture) error{
		"AfterCancel": func(t *testing.T, c forkCLICancelFixture) error {
			_, err := forkCLICancel(t, c.store, c.chat.ID)
			return err
		},
		"AfterInterrupt": func(t *testing.T, c forkCLICancelFixture) error {
			_, err := c.interrupt(t)
			return err
		},
		"AfterTimeout": func(t *testing.T, c forkCLICancelFixture) error {
			c.expire(t)
			return c.timeout(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			pending := c.pending(t)
			require.NoError(t, closeFirst(t, c))
			want := store.reload(t, c.chat.ID)

			_, err := c.complete(t, c.chat.ID, pending, store.model.ID, c.result(`"done"`, false))

			require.Error(t, err)
			requireForkCLISameState(t, want, store.reload(t, c.chat.ID))
			results := store.results(t, c.chat.ID)
			require.Len(t, results, 1)
			require.True(t, results[0].IsError)
			require.Zero(t, store.rows(t, c.chat.ID))
			require.Zero(t, store.markers(t, c.chat.ID))
		})
	}
}

// TestForkCLIClientPendingCompleteRace races two completions, and a
// completion and an interrupt. The chat lock lets one of them close the
// call, once.
func TestForkCLIClientPendingCompleteRace(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("TwoCompletions", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		pending := c.pending(t)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = c.complete(t, c.chat.ID, pending, store.model.ID, c.result(`"done"`, false))
			}()
		}
		wg.Wait()

		require.True(t, (errs[0] == nil) != (errs[1] == nil), "exactly one completion must win: %v", errs)
		require.Len(t, store.results(t, c.chat.ID), 1)
		require.Zero(t, store.rows(t, c.chat.ID))
		require.Zero(t, store.markers(t, c.chat.ID))
	})
	t.Run("CompletionAndInterrupt", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		pending := c.pending(t)
		var completeErr, interruptErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, completeErr = c.complete(t, c.chat.ID, pending, store.model.ID, c.result(`"done"`, false))
		}()
		go func() {
			defer wg.Done()
			_, interruptErr = c.interrupt(t)
		}()
		wg.Wait()

		require.NoError(t, interruptErr)
		results := store.results(t, c.chat.ID)
		require.Len(t, results, 1)
		require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
		require.Equal(t, completeErr != nil, results[0].IsError)
		require.Zero(t, store.rows(t, c.chat.ID))
		require.Zero(t, store.markers(t, c.chat.ID))
	})
}

// TestForkCLIClientPendingCompleteDirect keeps CompleteRequiresAction off a
// call with a row or a marker, even on a chat that declares a client tool
// named bash, and keeps the direct completion of a dynamic bash call with
// neither. A marker without its row, as after dbcrypt delete, still refuses
// the direct completion, so a deleted row never turns the call dynamic.
func TestForkCLIClientPendingCompleteDirect(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	direct := func(t *testing.T, chatID uuid.UUID, callID string) error {
		t.Helper()
		return store.update(t, chatID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.CompleteRequiresAction(chatstate.CompleteRequiresActionInput{
				Snapshot: snapshot, CreatedBy: store.user.ID, ModelConfigID: store.model.ID,
				Results: []chatstate.ToolResultInput{{ToolCallID: callID, Output: json.RawMessage(`"done"`)}},
			})
			return err
		})
	}
	for name, fixture := range map[string]func(*testing.T) forkCLICancelFixture{
		"Client":      store.cancelFixture,
		"BashDynamic": store.collisionCancelFixture,
	} {
		for dropName, drop := range map[string]func(*testing.T, forkCLICancelFixture){
			"":           func(*testing.T, forkCLICancelFixture) {},
			"RowDeleted": func(t *testing.T, c forkCLICancelFixture) { c.store.deleteRow(t, c.pendingParams()) },
			"MarkerDeleted": func(t *testing.T, c forkCLICancelFixture) {
				c.store.deleteMarker(t, c.pendingParams())
			},
		} {
			t.Run(name+dropName, func(t *testing.T) {
				t.Parallel()
				c := fixture(t)
				drop(t, c)
				want := store.reload(t, c.chat.ID)
				wantPending := store.pendingState(t, c.msg)

				err := direct(t, c.chat.ID, c.call.ToolCallID)

				require.ErrorIs(t, err, chatstate.ErrInvalidState)
				require.ErrorContains(t, err, "completes only through its row")
				c.requireUnchanged(t, want, wantPending)
			})
		}
	}
	t.Run("HistoricalBashDynamic", func(t *testing.T) {
		t.Parallel()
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

		require.NoError(t, direct(t, chat.ID, call.ToolCallID))

		results := store.results(t, chat.ID)
		require.Len(t, results, 1)
		require.Equal(t, call.ToolCallID, results[0].ToolCallID)
		require.Equal(t, forkCLIBashToolName, results[0].ToolName)
		require.False(t, results[0].IsError)
		require.Equal(t, database.ChatStatusRunning, store.reload(t, chat.ID).Status)
		require.Zero(t, store.rows(t, chat.ID))
		require.Zero(t, store.markers(t, chat.ID))
	})
}

// TestForkCLIClientPendingCompleteForeignSnapshot passes the snapshot of
// chat B to a transaction that locked chat A. The reads would follow B and
// the writes would go to A, so the entry, the completion and the direct
// guard fail with ErrInvalidState and both chats stay as they were.
func TestForkCLIClientPendingCompleteForeignSnapshot(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	snapshot := store.snapshot
	t.Run("Complete", func(t *testing.T) {
		t.Parallel()
		a, b := store.cancelFixture(t), store.cancelFixture(t)
		wantA, wantB := store.reload(t, a.chat.ID), store.reload(t, b.chat.ID)
		wantPendingA := store.pendingState(t, a.msg)
		wantPendingB := store.pendingState(t, b.msg)
		pending := b.pending(t)
		snapB := snapshot(t, b.chat.ID)

		err := store.update(t, a.chat.ID, func(tx *chatstate.Tx, _ *chatstate.ChatSnapshot) error {
			_, err := tx.ForkCompleteClientPending(chatstate.ForkCompleteClientPendingInput{
				Snapshot: snapB, CreatedBy: store.user.ID, ModelConfigID: store.model.ID,
				ChatID:              b.chat.ID,
				AssistantMessageID:  pending.AssistantMessageID,
				ProviderCallID:      pending.Client.ToolCallID,
				OriginalInputDigest: forkCLIClientPendingDigest(pending.Persisted.Input),
				ToolName:            pending.Client.ToolName,
				Args:                pending.Client.Args,
				Results:             []chatstate.ToolResultInput{b.result(`"done"`, false)},
			})
			return err
		})

		require.ErrorIs(t, err, chatstate.ErrInvalidState)
		require.ErrorContains(t, err, "another chat")
		a.requireUnchanged(t, wantA, wantPendingA)
		b.requireUnchanged(t, wantB, wantPendingB)
	})
	t.Run("Enter", func(t *testing.T) {
		t.Parallel()
		a, b := store.cancelFixture(t), store.cancelFixture(t)
		store.force(t, b.chat.ID, func(p *database.UpdateChatExecutionStateParams) {
			p.Status = database.ChatStatusRunning
			p.RequiresActionDeadlineAt = sql.NullTime{}
		})
		wantA, wantB := store.reload(t, a.chat.ID), store.reload(t, b.chat.ID)
		wantPendingA := store.pendingState(t, a.msg)
		wantPendingB := store.pendingState(t, b.msg)
		snapB := snapshot(t, b.chat.ID)

		err := store.update(t, a.chat.ID, func(tx *chatstate.Tx, _ *chatstate.ChatSnapshot) error {
			_, err := tx.ForkEnterClientPending(chatstate.EnterRequiresActionInput{Snapshot: snapB})
			return err
		})

		require.ErrorIs(t, err, chatstate.ErrInvalidState)
		require.ErrorContains(t, err, "another chat")
		a.requireUnchanged(t, wantA, wantPendingA)
		b.requireUnchanged(t, wantB, wantPendingB)
	})
	t.Run("Direct", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		a := store.cancelFixture(t)
		chat := store.bashDynamicChat(t)
		call := forkCLIBashCall(`{"command":"echo hi"}`)
		store.assistant(t, chat.ID, call)
		store.run(t, chat.ID)
		_, err := chatstate.NewChatMachine(store.db, store.ps, chat.ID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
			_, err := tx.EnterRequiresAction(chatstate.EnterRequiresActionInput{Snapshot: snapshot})
			return err
		})
		require.NoError(t, err)
		wantA, wantB := store.reload(t, a.chat.ID), store.reload(t, chat.ID)
		wantPendingA := store.pendingState(t, a.msg)
		snapB := snapshot(t, chat.ID)

		err = store.update(t, a.chat.ID, func(tx *chatstate.Tx, _ *chatstate.ChatSnapshot) error {
			_, err := tx.CompleteRequiresAction(chatstate.CompleteRequiresActionInput{
				Snapshot: snapB, CreatedBy: store.user.ID, ModelConfigID: store.model.ID,
				Results: []chatstate.ToolResultInput{{ToolCallID: call.ToolCallID, Output: json.RawMessage(`"done"`)}},
			})
			return err
		})

		require.ErrorIs(t, err, chatstate.ErrInvalidState)
		require.ErrorContains(t, err, "another chat")
		a.requireUnchanged(t, wantA, wantPendingA)
		requireForkCLISameState(t, wantB, store.reload(t, chat.ID))
		require.Empty(t, store.results(t, chat.ID))
	})
}
