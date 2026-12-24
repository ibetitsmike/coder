package chatd

import (
	"cmp"
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// claim runs claimClientPending on the chat of the fixture with chatID as
// the chat of the binding.
func (c forkCLICancelFixture) claim(t *testing.T, chatID uuid.UUID, pending forkCLIClientPendingCall) (uuid.UUID, error) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	machine := chatstate.NewChatMachine(c.store.db, c.store.ps, c.chat.ID)
	claimID, _, err := claimClientPending(ctx, machine, chatID, pending)
	return claimID, err
}

// forkCLIFinish is one finishClientPending call of a test.
type forkCLIFinish struct {
	chatID        uuid.UUID
	pending       forkCLIClientPendingCall
	claimID       uuid.UUID
	modelConfigID uuid.UUID
	results       []chatstate.ToolResultInput
	hookEffects   []chatstate.Message
	lastError     pqtype.NullRawMessage
}

// finishInput is a finish of the call of pending under claimID with one
// successful result, on the chat of the fixture.
func (c forkCLICancelFixture) finishInput(pending forkCLIClientPendingCall, claimID uuid.UUID) forkCLIFinish {
	return forkCLIFinish{
		chatID: c.chat.ID, pending: pending, claimID: claimID, modelConfigID: c.store.model.ID,
		results: []chatstate.ToolResultInput{c.result(`"done"`, false)},
	}
}

func (c forkCLICancelFixture) finish(t *testing.T, in forkCLIFinish) (database.Chat, error) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	machine := chatstate.NewChatMachine(c.store.db, c.store.ps, c.chat.ID)
	return finishClientPending(ctx, machine, in.chatID, in.pending, in.claimID, c.store.user.ID,
		in.modelConfigID, in.results, in.hookEffects, in.lastError)
}

// claimed claims the call of the fixture and returns the call and the
// claim ID.
func (c forkCLICancelFixture) claimed(t *testing.T) (forkCLIClientPendingCall, uuid.UUID) {
	t.Helper()
	pending := c.pending(t)
	claimID, err := c.claim(t, c.chat.ID, pending)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, claimID)
	return pending, claimID
}

// forkCLIHookEffects converts post_tool_use results to messages as
// SubmitToolResults does.
func forkCLIHookEffects(t *testing.T, modelConfigID uuid.UUID) []chatstate.Message {
	t.Helper()
	messages, err := chathooks.EventMessagesForResults([]*chathooks.Result{
		{ModelContext: "hook context"},
		{UserMessage: "hook notice"},
	}, modelConfigID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	return messages
}

// TestForkCLIClientPendingPost claims the parked call and finishes it. The
// claim writes only the claim ID on the marker. The finish writes the bash
// result under the provider ID, then the hook effects, deletes the row and
// the marker, and returns the chat to running, or parks it in error with
// the last error. No hook runs in either.
func TestForkCLIClientPendingPost(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, fixture := range map[string]func(*testing.T) forkCLICancelFixture{
		"Client":      store.cancelFixture,
		"BashDynamic": store.collisionCancelFixture,
	} {
		t.Run(name+"Running", func(t *testing.T) {
			t.Parallel()
			c := fixture(t)
			before := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)

			pending, claimID := c.claimed(t)

			// Update bumps the snapshot version once; nothing else moves.
			after := store.reload(t, c.chat.ID)
			require.Equal(t, before.SnapshotVersion+1, after.SnapshotVersion)
			after.SnapshotVersion = before.SnapshotVersion
			requireForkCLISameState(t, before, after)
			require.Equal(t, before.LastError, after.LastError)
			require.Empty(t, store.results(t, c.chat.ID))
			got := store.pendingState(t, c.msg)
			require.Equal(t, uuid.NullUUID{UUID: claimID, Valid: true}, got.marker.PostClaimID)
			got.marker.PostClaimID = uuid.NullUUID{}
			require.Equal(t, wantPending, got)

			in := c.finishInput(pending, claimID)
			in.modelConfigID = uuid.Nil
			_, err := c.finish(t, in)

			require.NoError(t, err)
			c.requireCompleted(t, store, before, `"done"`, false)
			history := store.history(t, c.chat.ID)
			last := history[len(history)-1]
			require.Equal(t, database.ChatMessageRoleTool, last.Role)
			require.Equal(t, uuid.NullUUID{UUID: store.model.ID, Valid: true}, last.ModelConfigID)
		})
		t.Run(name+"ErrorWithEffects", func(t *testing.T) {
			t.Parallel()
			c := fixture(t)
			before := store.reload(t, c.chat.ID)
			pending, claimID := c.claimed(t)
			lastError := pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"message":"post_tool_use failed"}`), Valid: true}
			in := c.finishInput(pending, claimID)
			in.results = []chatstate.ToolResultInput{c.result(`"failed"`, true)}
			in.hookEffects = forkCLIHookEffects(t, store.model.ID)
			in.lastError = lastError

			_, err := c.finish(t, in)

			require.NoError(t, err)
			chat := store.reload(t, c.chat.ID)
			require.Equal(t, database.ChatStatusError, chat.Status)
			require.False(t, chat.RequiresActionDeadlineAt.Valid)
			require.Equal(t, before.WorkerID, chat.WorkerID)
			require.Equal(t, before.RunnerID, chat.RunnerID)
			require.True(t, chat.LastError.Valid)
			require.JSONEq(t, string(lastError.RawMessage), string(chat.LastError.RawMessage))
			results := store.results(t, c.chat.ID)
			require.Len(t, results, 1)
			require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
			require.Equal(t, forkCLIBashToolName, results[0].ToolName)
			require.True(t, results[0].IsError)
			require.Zero(t, store.rows(t, c.chat.ID))
			require.Zero(t, store.markers(t, c.chat.ID))
			require.Len(t, c.f.consumer.recorded(), 1)
			requireForkCLINoneRan(t, c.f.tools)

			// The prompt read drops user only messages and the chat read drops
			// model only ones, so merge both by ID.
			visible, err := store.db.GetChatMessagesByChatID(testutil.Context(t, testutil.WaitShort), database.GetChatMessagesByChatIDParams{ChatID: c.chat.ID})
			require.NoError(t, err)
			byID := map[int64]database.ChatMessage{}
			for _, m := range append(store.history(t, c.chat.ID), visible...) {
				byID[m.ID] = m
			}
			history := make([]database.ChatMessage, 0, len(byID))
			for _, m := range byID {
				history = append(history, m)
			}
			slices.SortFunc(history, func(a, b database.ChatMessage) int { return cmp.Compare(a.ID, b.ID) })
			require.GreaterOrEqual(t, len(history), 3)
			tail := history[len(history)-3:]
			require.Equal(t, database.ChatMessageRoleTool, tail[0].Role)
			require.Equal(t, database.ChatMessageRoleUser, tail[1].Role)
			require.Equal(t, database.ChatMessageVisibilityModel, tail[1].Visibility)
			require.Equal(t, database.ChatMessageRoleSystem, tail[2].Role)
			require.Equal(t, database.ChatMessageVisibilityUser, tail[2].Visibility)
			for i, want := range []codersdk.ChatMessagePart{
				codersdk.ChatMessageText("hook context"),
				{Type: codersdk.ChatMessagePartTypeHookNotice, Text: "hook notice"},
			} {
				parts, err := chatprompt.ParseContent(tail[i+1])
				require.NoError(t, err)
				require.Len(t, parts, 1)
				require.Equal(t, want.Type, parts[0].Type)
				require.Equal(t, want.Text, parts[0].Text)
			}
		})
	}
}

// TestForkCLIClientPendingPostClaimRejects fails the claim closed with no
// write when the submission is not the parked call, the row is gone, the
// call is claimed, the claim has no ID or the chat is archived.
func TestForkCLIClientPendingPostClaimRejects(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, tc := range map[string]struct {
		mutate func(*testing.T, forkCLICancelFixture, *forkCLIClientPendingCall, *uuid.UUID)
		want   error
		msg    string
	}{
		"OtherChat": {mutate: func(_ *testing.T, _ forkCLICancelFixture, _ *forkCLIClientPendingCall, chatID *uuid.UUID) {
			*chatID = uuid.New()
		}, want: chatstate.ErrInvalidState, msg: "another chat"},
		"OtherDigest": {mutate: func(_ *testing.T, _ forkCLICancelFixture, p *forkCLIClientPendingCall, _ *uuid.UUID) {
			p.Persisted.Input = `{"command":"other"}`
		}, want: chatstate.ErrInvalidState, msg: "not the submitted call"},
		"OtherArgs": {mutate: func(_ *testing.T, _ forkCLICancelFixture, p *forkCLIClientPendingCall, _ *uuid.UUID) {
			p.Client.Args = `{"name":"other"}`
		}, want: chatstate.ErrInvalidState, msg: "not the submitted call"},
		"MissingRow": {mutate: func(t *testing.T, c forkCLICancelFixture, _ *forkCLIClientPendingCall, _ *uuid.UUID) {
			c.store.deleteRow(t, c.pendingParams())
		}, want: chatstate.ErrInvalidState, msg: "has no row"},
		"Claimed": {mutate: func(t *testing.T, c forkCLICancelFixture, p *forkCLIClientPendingCall, _ *uuid.UUID) {
			_, err := c.claim(t, c.chat.ID, *p)
			require.NoError(t, err)
		}, want: chatstate.ErrInvalidState, msg: "is claimed"},
		// A defensive check: no archive path leaves a parked chat archived,
		// so the test forces the flag.
		"Archived": {mutate: func(t *testing.T, c forkCLICancelFixture, _ *forkCLIClientPendingCall, _ *uuid.UUID) {
			store.force(t, c.chat.ID, func(params *database.UpdateChatExecutionStateParams) { params.Archived = true })
		}, want: ErrChatArchived},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			pending := c.pending(t)
			chatID := c.chat.ID
			tc.mutate(t, c, &pending, &chatID)
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)

			claimID, err := c.claim(t, chatID, pending)

			require.ErrorIs(t, err, tc.want)
			if tc.msg != "" {
				require.ErrorContains(t, err, tc.msg)
			}
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			require.Equal(t, uuid.Nil, claimID)
			c.requireUnchanged(t, want, wantPending)
		})
	}
	t.Run("NilID", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		pending := c.pending(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)

		err := store.update(t, c.chat.ID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
			return tx.ForkClaimClientPending(chatstate.ForkClaimClientPendingInput{
				Snapshot: snapshot, ChatID: c.chat.ID, AssistantMessageID: pending.AssistantMessageID,
				ProviderCallID:      pending.Client.ToolCallID,
				OriginalInputDigest: forkCLIClientPendingDigest(pending.Persisted.Input),
				ToolName:            pending.Client.ToolName, Args: pending.Client.Args,
			})
		})

		require.ErrorIs(t, err, chatstate.ErrInvalidState)
		require.ErrorContains(t, err, "has no ID")
		c.requireUnchanged(t, want, wantPending)
	})
}

// TestForkCLIClientPendingPostFinishRejects fails the finish closed with no
// write when the call has no claim or another claim, the row is gone, the
// submission is not the parked call, the results are not valid or the chat
// is archived. The claim stays as it was, and no error holds the args.
func TestForkCLIClientPendingPostFinishRejects(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, tc := range map[string]struct {
		claim  bool
		mutate func(*testing.T, forkCLICancelFixture, *forkCLIFinish)
		want   error
		msg    string
	}{
		"NoClaim": {mutate: func(*testing.T, forkCLICancelFixture, *forkCLIFinish) {}, want: chatstate.ErrInvalidState, msg: "is not claimed"},
		"OtherClaim": {claim: true, mutate: func(_ *testing.T, _ forkCLICancelFixture, in *forkCLIFinish) {
			in.claimID = uuid.New()
		}, want: chatstate.ErrInvalidState, msg: "another claim"},
		"NilClaim": {claim: true, mutate: func(_ *testing.T, _ forkCLICancelFixture, in *forkCLIFinish) {
			in.claimID = uuid.Nil
		}, want: chatstate.ErrInvalidState, msg: "another claim"},
		"MissingRow": {claim: true, mutate: func(t *testing.T, c forkCLICancelFixture, _ *forkCLIFinish) {
			c.store.deleteRow(t, c.pendingParams())
		}, want: chatstate.ErrInvalidState, msg: "has no row"},
		"OtherChat": {claim: true, mutate: func(_ *testing.T, _ forkCLICancelFixture, in *forkCLIFinish) {
			in.chatID = uuid.New()
		}, want: chatstate.ErrInvalidState, msg: "another chat"},
		"OtherDigest": {claim: true, mutate: func(_ *testing.T, _ forkCLICancelFixture, in *forkCLIFinish) {
			in.pending.Persisted.Input = `{"command":"other"}`
		}, want: chatstate.ErrInvalidState, msg: "not the submitted call"},
		"OtherArgs": {claim: true, mutate: func(_ *testing.T, _ forkCLICancelFixture, in *forkCLIFinish) {
			in.pending.Client.Args = `{"name":"other"}`
		}, want: chatstate.ErrInvalidState, msg: "not the submitted call"},
		"NoResult": {claim: true, mutate: func(_ *testing.T, _ forkCLICancelFixture, in *forkCLIFinish) {
			in.results = nil
		}, want: chatstate.ErrToolResultMissing},
		// A defensive check: no archive path keeps the claim and the row, so
		// the test forces the flag. TestForkCLIClientPendingRecoveryArchive
		// covers the archive that ArchiveChat runs.
		"Archived": {claim: true, mutate: func(t *testing.T, c forkCLICancelFixture, _ *forkCLIFinish) {
			store.force(t, c.chat.ID, func(params *database.UpdateChatExecutionStateParams) { params.Archived = true })
		}, want: ErrChatArchived},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			pending := c.pending(t)
			in := c.finishInput(pending, uuid.New())
			if tc.claim {
				_, in.claimID = c.claimed(t)
			}
			in.hookEffects = forkCLIHookEffects(t, store.model.ID)
			in.lastError = pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"message":"failed"}`), Valid: true}
			tc.mutate(t, c, &in)
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)
			require.Equal(t, tc.claim, wantPending.marker.PostClaimID.Valid)

			_, err := c.finish(t, in)

			require.ErrorIs(t, err, tc.want)
			if tc.msg != "" {
				require.ErrorContains(t, err, tc.msg)
			}
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			c.requireUnchanged(t, want, wantPending)
			require.Equal(t, want.LastError, store.reload(t, c.chat.ID).LastError)
		})
	}
}

// TestForkCLIClientPendingPostClaimed keeps a claimed call away from the
// ordinary completion and from reloadClientPending, so only the finish of
// the claim answers it.
func TestForkCLIClientPendingPostClaimed(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("Complete", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		pending, _ := c.claimed(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)

		_, err := c.complete(t, c.chat.ID, pending, store.model.ID, c.result(`"done"`, false))

		require.ErrorIs(t, err, chatstate.ErrInvalidState)
		require.ErrorContains(t, err, "is claimed")
		require.NotContains(t, err.Error(), forkCLIPrivateArg)
		c.requireUnchanged(t, want, wantPending)
	})
	t.Run("Reload", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		c.claimed(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)
		ctx := testutil.Context(t, testutil.WaitShort)

		_, err := c.f.snap.reloadClientPending(ctx, store.fdb, c.chat.ID, store.history(t, c.chat.ID))

		require.ErrorContains(t, err, "claimed")
		require.NotContains(t, err.Error(), forkCLIPrivateArg)
		c.requireUnchanged(t, want, wantPending)
	})
}

// TestForkCLIClientPendingPostRollback leaves the marker unclaimed when the
// transaction of the claim fails, and keeps the claim, the row, the marker
// and the state when the transaction of the finish fails after the finish
// or when its insert fails after the deletes.
func TestForkCLIClientPendingPostRollback(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("AfterClaim", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)
		pending := c.pending(t)
		failed := xerrors.New("fail after the claim")

		err := store.update(t, c.chat.ID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
			if err := tx.ForkClaimClientPending(chatstate.ForkClaimClientPendingInput{
				Snapshot: snapshot, ChatID: c.chat.ID, AssistantMessageID: pending.AssistantMessageID,
				ProviderCallID:      pending.Client.ToolCallID,
				OriginalInputDigest: forkCLIClientPendingDigest(pending.Persisted.Input),
				ToolName:            pending.Client.ToolName, Args: pending.Client.Args,
				ClaimID: uuid.New(),
			}); err != nil {
				return err
			}
			return failed
		})

		require.ErrorIs(t, err, failed)
		c.requireUnchanged(t, want, wantPending)
		require.False(t, store.pendingState(t, c.msg).marker.PostClaimID.Valid)
		_, err = c.claim(t, c.chat.ID, pending)
		require.NoError(t, err)
	})
	for name, lastError := range map[string]pqtype.NullRawMessage{
		"Running": {},
		"Error":   {RawMessage: json.RawMessage(`{"message":"failed"}`), Valid: true},
	} {
		t.Run("AfterFinish"+name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			pending, claimID := c.claimed(t)
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)
			failed := xerrors.New("fail after the finish")

			err := store.update(t, c.chat.ID, func(tx *chatstate.Tx, snapshot *chatstate.ChatSnapshot) error {
				if _, err := tx.ForkFinishClientPending(chatstate.ForkFinishClientPendingInput{
					Snapshot: snapshot, CreatedBy: store.user.ID, ModelConfigID: store.model.ID,
					ChatID: c.chat.ID, AssistantMessageID: pending.AssistantMessageID,
					ProviderCallID:      pending.Client.ToolCallID,
					OriginalInputDigest: forkCLIClientPendingDigest(pending.Persisted.Input),
					ToolName:            pending.Client.ToolName, Args: pending.Client.Args,
					ClaimID:     claimID,
					Results:     []chatstate.ToolResultInput{c.result(`"done"`, false)},
					HookEffects: forkCLIHookEffects(t, store.model.ID),
					LastError:   lastError,
				}); err != nil {
					return err
				}
				return failed
			})

			require.ErrorIs(t, err, failed)
			c.requireUnchanged(t, want, wantPending)
			require.Equal(t, want.LastError, store.reload(t, c.chat.ID).LastError)
		})
	}
	t.Run("InsertFails", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		pending, claimID := c.claimed(t)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)
		in := c.finishInput(pending, claimID)
		// No model config has this ID, so the insert of the result
		// violates chat_messages_model_config_id_fkey after the deletes.
		in.modelConfigID = uuid.New()

		_, err := c.finish(t, in)

		require.ErrorContains(t, err, "insert tool result")
		c.requireUnchanged(t, want, wantPending)
		require.Equal(t, 1, store.rows(t, c.chat.ID))
		require.Equal(t, 1, store.markers(t, c.chat.ID))
	})
}

// TestForkCLIClientPendingPostClose closes a claimed call with the
// synthetic cancellations, which run no post_tool_use hook, and with an
// edit that deletes it. A finish of the claim after them is refused and
// changes nothing.
func TestForkCLIClientPendingPostClose(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, tc := range map[string]struct {
		close  func(*testing.T, forkCLICancelFixture) error
		reason string
	}{
		"Cancel": {close: func(t *testing.T, c forkCLICancelFixture) error {
			_, err := forkCLICancel(t, c.store, c.chat.ID)
			return err
		}, reason: "Tool execution timed out"},
		"Interrupt": {close: func(t *testing.T, c forkCLICancelFixture) error {
			_, err := c.interrupt(t)
			return err
		}, reason: "Tool execution interrupted by user"},
		"Timeout": {close: func(t *testing.T, c forkCLICancelFixture) error {
			c.expire(t)
			return c.timeout(t)
		}, reason: "Tool execution timed out"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			pending, claimID := c.claimed(t)

			require.NoError(t, tc.close(t, c))
			c.requireCanceled(t, tc.reason)
			want := store.reload(t, c.chat.ID)
			wantHistory := store.history(t, c.chat.ID)

			_, err := c.finish(t, c.finishInput(pending, claimID))

			require.Error(t, err)
			require.NotContains(t, err.Error(), forkCLIPrivateArg)
			requireForkCLISameState(t, want, store.reload(t, c.chat.ID))
			require.Equal(t, wantHistory, store.history(t, c.chat.ID))
			c.requireCanceled(t, tc.reason)
		})
	}
	t.Run("Edit", func(t *testing.T) {
		t.Parallel()
		c, user := store.userFixture(t, store.dynamicChat)
		pending, claimID := c.claimed(t)

		require.NoError(t, store.edit(t, user))
		require.Equal(t, database.ChatStatusRunning, store.reload(t, c.chat.ID).Status)
		c.requireDropped(t, store, 0)
		want := store.reload(t, c.chat.ID)
		wantHistory := store.history(t, c.chat.ID)

		_, err := c.finish(t, c.finishInput(pending, claimID))

		require.Error(t, err)
		requireForkCLISameState(t, want, store.reload(t, c.chat.ID))
		require.Equal(t, wantHistory, store.history(t, c.chat.ID))
		c.requireDropped(t, store, 0)
	})
}

// TestForkCLIClientPendingPostRace races two claims and a claim with an
// interrupt. The chat lock lets one claim win and holds its ID on the
// marker, and an interrupt closes the call whether or not it is claimed.
func TestForkCLIClientPendingPostRace(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("TwoClaims", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		pending := c.pending(t)
		ids := make([]uuid.UUID, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ids[i], errs[i] = c.claim(t, c.chat.ID, pending)
			}()
		}
		wg.Wait()

		require.True(t, (errs[0] == nil) != (errs[1] == nil), "exactly one claim must win: %v", errs)
		winner, loser := 0, 1
		if errs[0] != nil {
			winner, loser = 1, 0
		}
		require.ErrorIs(t, errs[loser], chatstate.ErrInvalidState)
		require.Equal(t, uuid.Nil, ids[loser])
		require.Equal(t, uuid.NullUUID{UUID: ids[winner], Valid: true}, store.pendingState(t, c.msg).marker.PostClaimID)

		_, err := c.finish(t, c.finishInput(pending, ids[winner]))
		require.NoError(t, err)
		require.Len(t, store.results(t, c.chat.ID), 1)
		require.Zero(t, store.rows(t, c.chat.ID))
		require.Zero(t, store.markers(t, c.chat.ID))
	})
	t.Run("ClaimAndInterrupt", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		pending := c.pending(t)
		var claimErr, interruptErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, claimErr = c.claim(t, c.chat.ID, pending)
		}()
		go func() {
			defer wg.Done()
			_, interruptErr = c.interrupt(t)
		}()
		wg.Wait()

		require.NoError(t, interruptErr)
		t.Logf("claim: %v", claimErr)
		c.requireCanceled(t, "Tool execution interrupted by user")
	})
}
