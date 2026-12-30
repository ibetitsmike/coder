package chatstate

// This file is fork code: the claim and the finish of a client pending call
// whose post_tool_use hooks run between them (#724). A submission claims
// the call with a server generated ID, dispatches its hooks only after that
// claim committed, and finishes with the result and the hook effects under
// the same claim. SubmitToolResults reaches both through chatd's
// submitClientPending, though nothing in production parks a call yet. A claim is never
// cleared, taken over or retried: the cancellations of
// forkPendingToolCancellations and forkDropClientPending still close a
// claimed call, and a finish after them is refused.

import (
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// ForkClaimClientPendingInput configures [Tx.ForkClaimClientPending].
// ChatID, AssistantMessageID, ProviderCallID, OriginalInputDigest, ToolName
// and Args are the binding of [ForkCompleteClientPendingInput]. ClaimID is
// the new server generated ID of the submission.
type ForkClaimClientPendingInput struct {
	Snapshot *ChatSnapshot

	ChatID              uuid.UUID
	AssistantMessageID  int64
	ProviderCallID      string
	OriginalInputDigest []byte
	ToolName            string
	Args                string

	ClaimID uuid.UUID
}

// ForkClaimClientPending claims the client pending call of the input for
// one submission before its post_tool_use hooks run. It applies the matrix
// of [Tx.CompleteRequiresAction], so the chat must be unarchived and in
// requires_action, and it checks the locked chat, the call, the marker and
// the row as [Tx.ForkCompleteClientPending] does. A nil claim ID and a
// marker that holds a claim already are refused. It then writes the claim
// with ClaimChatClientPendingMarkerPost, which also requires the row to
// name the call and digest of the marker. A claim that writes no row is
// refused with [ErrInvalidState]. It writes nothing else: the state, the
// deadline and the history stay as they are. The claim exists only once
// the transaction commits, so the caller may dispatch hooks only after the
// Update that ran it returned nil. No error holds the args.
func (tx *Tx) ForkClaimClientPending(input ForkClaimClientPendingInput) error {
	_, from, pending, err := tx.forkRequireClientPendingBinding(input.Snapshot, forkClientPendingBinding{
		chatID:              input.ChatID,
		assistantMessageID:  input.AssistantMessageID,
		providerCallID:      input.ProviderCallID,
		originalInputDigest: input.OriginalInputDigest,
		toolName:            input.ToolName,
		args:                input.Args,
	})
	if err != nil {
		return err
	}
	invalid := func(message string) error {
		return newTransitionErrorWithCause(TransitionCompleteRequiresAction, from, ErrInvalidState, message)
	}
	if input.ClaimID == uuid.Nil {
		return invalid("the claim of the pending client call has no ID")
	}
	if pending.marker.PostClaimID.Valid {
		return invalid("the pending client call is claimed")
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	claimed, err := fdb.ClaimChatClientPendingMarkerPost(tx.ctx, forkdb.ClaimChatClientPendingMarkerPostParams{
		PostClaimID:         input.ClaimID,
		ChatID:              tx.chatID,
		AssistantMessageID:  pending.messageID,
		ProviderCallID:      pending.call.ToolCallID,
		OriginalInputDigest: pending.marker.OriginalInputDigest,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return invalid("the pending client call was not claimed")
	}
	if err != nil {
		return xerrors.Errorf("claim the pending client call: %w", err)
	}
	if !claimed.PostClaimID.Valid || claimed.PostClaimID.UUID != input.ClaimID {
		return invalid("the pending client call has another claim")
	}
	return nil
}

// ForkFinishClientPendingInput configures [Tx.ForkFinishClientPending].
// The binding is that of [ForkCompleteClientPendingInput], and ClaimID is
// the ID that a committed [Tx.ForkClaimClientPending] wrote. HookEffects are
// the messages of the post_tool_use hooks that ran, inserted after the tool
// result, including those of the hooks that ran before an error. A valid
// LastError parks the chat in error with it; otherwise the chat returns to
// running.
type ForkFinishClientPendingInput struct {
	Snapshot *ChatSnapshot

	CreatedBy     uuid.UUID
	ModelConfigID uuid.UUID

	ChatID              uuid.UUID
	AssistantMessageID  int64
	ProviderCallID      string
	OriginalInputDigest []byte
	ToolName            string
	Args                string

	ClaimID uuid.UUID

	Results     []ToolResultInput
	HookEffects []Message
	LastError   pqtype.NullRawMessage
}

// ForkFinishClientPending answers the client pending call that
// [Tx.ForkClaimClientPending] claimed. It checks the locked chat, the call,
// the marker and the row as [Tx.ForkCompleteClientPending] does, and the
// marker must hold the claim of the input. A missing row, a marker with no
// claim or with another claim, and invalid results fail before any write.
// It then deletes the row and the marker, inserts the tool result under the
// bash name and the provider call ID followed by the hook effects, and
// returns the chat to running. With a valid LastError it then applies
// [Tx.FinishError] from that running state, so the chat lands in error
// with no deadline. All of it commits or rolls back together in the
// transaction of the caller. It runs no hook. No error holds the args.
func (tx *Tx) ForkFinishClientPending(input ForkFinishClientPendingInput) (CompleteRequiresActionResult, error) {
	chat, from, pending, err := tx.forkRequireClientPendingBinding(input.Snapshot, forkClientPendingBinding{
		chatID:              input.ChatID,
		assistantMessageID:  input.AssistantMessageID,
		providerCallID:      input.ProviderCallID,
		originalInputDigest: input.OriginalInputDigest,
		toolName:            input.ToolName,
		args:                input.Args,
	})
	if err != nil {
		return CompleteRequiresActionResult{}, err
	}
	invalid := func(message string) error {
		return newTransitionErrorWithCause(TransitionCompleteRequiresAction, from, ErrInvalidState, message)
	}
	switch {
	case !pending.marker.PostClaimID.Valid:
		return CompleteRequiresActionResult{}, invalid("the pending client call is not claimed")
	case input.ClaimID == uuid.Nil || pending.marker.PostClaimID.UUID != input.ClaimID:
		return CompleteRequiresActionResult{}, invalid("the pending client call has another claim")
	}
	result, err := tx.forkAnswerClientPending(chat, from, pending, input.CreatedBy, input.ModelConfigID, input.Results, input.HookEffects)
	if err != nil {
		return CompleteRequiresActionResult{}, err
	}
	if input.LastError.Valid {
		if _, err := tx.FinishError(FinishErrorInput{LastError: input.LastError}); err != nil {
			return CompleteRequiresActionResult{}, xerrors.Errorf("finish error: %w", err)
		}
	}
	return result, nil
}
