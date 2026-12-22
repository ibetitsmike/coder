package chatd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	"charm.land/fantasy"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
)

// enterClientPending parks the chat of a generation task in requires_action
// on one bash call that preflightShell admitted as a client control action.
// It is the atomic entry of that state: in one machine.Update it fences the
// locked chat on the task's ownership and history version, binds the row
// with clientPendingRow on the transaction's store, inserts the row and its
// marker and enters requires_action through chatstate's
// ForkEnterClientPending, so a failure at any step rolls back the row, the
// marker and the state together.
//
// The inserts never overwrite. When the assistant message holds a row or a
// marker already, it is read back: the same call, tool, args and digest is
// a retry and anything else is a conflict that fails. A retry while the
// chat already requires action changes nothing, so it keeps the deadline
// of the first entry. A chat that requires action without the row or the
// marker fails, and its inserts roll back. A marker without its row means
// the payload was deleted, so the entry fails and does not insert the
// payload again. Errors hold no args, and the caller classifies them: a
// fence error wraps errTaskExpectedExit as on the direct path. It publishes
// no watch event and routes nothing. The generation step parks through
// forkGenerateClientPending, which commits the step in the same
// transaction; this entry is for a step the store holds already.
func (s *forkCLISnapshot) enterClientPending(ctx context.Context, machine *chatstate.ChatMachine, input chatWorkerTaskStartInput, assistantMessageID int64, call fantasy.ToolCallContent, plan forkCLIShellPlan) (database.Chat, error) {
	if err := s.pendingChat(input.ChatID); err != nil {
		return database.Chat{}, err
	}
	return machine.Update(ctx, func(tx *chatstate.Tx, store database.Store, snapshot *chatstate.ChatSnapshot) error {
		if snapshot.Chat.ID != input.ChatID {
			return xerrors.New("the machine is not for the chat of the task")
		}
		retry := snapshot.Chat.Status == database.ChatStatusRequiresAction
		status := database.ChatStatusRunning
		if retry {
			status = database.ChatStatusRequiresAction
		}
		if _, err := verifyLockedTaskFence(snapshot, input, status, taskFenceOptions{requireHistory: true}); err != nil {
			return xerrors.Errorf("verify task fence: %w", err)
		}
		now, err := store.GetDatabaseNow(ctx)
		if err != nil {
			return xerrors.Errorf("get db now: %w", err)
		}
		params, err := s.clientPendingRow(ctx, store, input.ChatID, assistantMessageID, call, plan, now)
		if err != nil {
			return err
		}
		fdb, err := forkdb.From(store)
		if err != nil {
			return xerrors.Errorf("fork queries: %w", err)
		}
		return forkCLIInsertClientPending(ctx, tx, fdb, snapshot, params, retry)
	})
}

// forkCLIParkRefusalError is an entry of requires_action that the rows of the
// chat refuse: a conflicting row or marker, a marker without its row, a
// retry without one of them, or a transition that finds no pending call.
// The store did not fail, so trying the same entry again fails the same
// way. A store error is never one.
type forkCLIParkRefusalError struct{ err error }

func (e *forkCLIParkRefusalError) Error() string { return e.err.Error() }
func (e *forkCLIParkRefusalError) Unwrap() error { return e.err }

func forkCLIRefusePark(message string) error {
	return &forkCLIParkRefusalError{err: xerrors.New(message)}
}

// forkCLIInsertClientPending inserts the row of params and its marker and
// enters requires_action, in the transaction of tx. retry is set when the
// locked chat requires action already, and then it inserts and changes
// nothing but checks that both exist.
func forkCLIInsertClientPending(ctx context.Context, tx *chatstate.Tx, fdb forkdb.Store, snapshot *chatstate.ChatSnapshot, params forkdb.InsertChatClientPendingCallParams, retry bool) error {
	_, err := fdb.InsertChatClientPendingCall(ctx, params)
	freshRow := err == nil
	switch {
	case err == nil:
		if retry {
			return forkCLIRefusePark("the chat requires action without the pending row")
		}
	case errors.Is(err, sql.ErrNoRows):
		row, err := fdb.GetChatClientPendingCall(ctx, forkdb.GetChatClientPendingCallParams{
			ChatID:             params.ChatID,
			AssistantMessageID: params.AssistantMessageID,
		})
		if err != nil {
			return xerrors.Errorf("get the pending row: %w", err)
		}
		if !forkCLISamePendingRow(row, params) {
			return forkCLIRefusePark("the call has a conflicting pending row")
		}
	default:
		return xerrors.Errorf("insert the pending row: %w", err)
	}
	freshMarker, err := forkCLIInsertPendingMarker(ctx, fdb, params)
	if err != nil {
		return err
	}
	switch {
	case freshRow && !freshMarker:
		return forkCLIRefusePark("the call has a pending marker without its row")
	case retry && freshMarker:
		return forkCLIRefusePark("the chat requires action without the pending marker")
	case retry:
		return nil
	}
	if _, err := tx.ForkEnterClientPending(chatstate.EnterRequiresActionInput{Snapshot: snapshot}); err != nil {
		err = xerrors.Errorf("tx.ForkEnterClientPending: %w", err)
		var transition *chatstate.TransitionError
		if errors.As(err, &transition) {
			return &forkCLIParkRefusalError{err: err}
		}
		return err
	}
	return nil
}

// forkCLIInsertPendingMarker inserts the marker of the row that params
// records and reports whether it inserted one. A marker that the message
// holds already must name the same call and digest, or it fails as a
// conflict.
func forkCLIInsertPendingMarker(ctx context.Context, fdb forkdb.Store, params forkdb.InsertChatClientPendingCallParams) (bool, error) {
	_, err := fdb.InsertChatClientPendingMarker(ctx, forkdb.InsertChatClientPendingMarkerParams{
		Now:                 params.Now,
		ChatID:              params.ChatID,
		AssistantMessageID:  params.AssistantMessageID,
		ProviderCallID:      params.ProviderCallID,
		OriginalInputDigest: params.OriginalInputDigest,
	})
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, xerrors.Errorf("insert the pending marker: %w", err)
	}
	marker, err := fdb.GetChatClientPendingMarker(ctx, forkdb.GetChatClientPendingMarkerParams{
		ChatID:             params.ChatID,
		AssistantMessageID: params.AssistantMessageID,
	})
	if err != nil {
		return false, xerrors.Errorf("get the pending marker: %w", err)
	}
	if marker.ProviderCallID != params.ProviderCallID ||
		!bytes.Equal(marker.OriginalInputDigest, params.OriginalInputDigest) {
		return false, forkCLIRefusePark("the call has a conflicting pending marker")
	}
	return false, nil
}

// forkCLISamePendingRow reports whether row records the call that params
// would insert. dbcrypt encrypts each insert with a new nonce, so it compares
// the args that the read decrypted, not the stored bytes or the key ID.
func forkCLISamePendingRow(row forkdb.ChatClientPendingCall, params forkdb.InsertChatClientPendingCallParams) bool {
	return row.ChatID == params.ChatID &&
		row.AssistantMessageID == params.AssistantMessageID &&
		row.ProviderCallID == params.ProviderCallID &&
		row.ToolName == params.ToolName &&
		row.Args == params.Args &&
		bytes.Equal(row.OriginalInputDigest, params.OriginalInputDigest)
}
