package chatd

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

const (
	// forkCLIClientPendingHookTimeout bounds each group of post_tool_use
	// hooks of a submission: the client tool's hooks, then the execute
	// hooks. They run after the claim, on a context detached from the
	// request, so a client that goes away does not leave the call claimed
	// and unanswered. Each group gets its own bound, so a client tool hook
	// that uses up its time leaves the execute hooks theirs. The 60 seconds
	// of both stay far below the five minute deadline of requires_action.
	forkCLIClientPendingHookTimeout = 30 * time.Second
	// forkCLIClientPendingFinishTimeout bounds the finish of a claimed
	// submission. It runs on its own detached context, so the call is
	// still answered after the hooks used up their time.
	forkCLIClientPendingFinishTimeout = 30 * time.Second
)

// ErrForkCLIClientPendingClosed is the conflict of a submission whose call
// a cancellation, a timeout, an interrupt or an edit closed while its
// post_tool_use hooks ran. The finish wrote nothing, and the effects of
// the hooks are dropped.
var ErrForkCLIClientPendingClosed = xerrors.New("the pending client call was closed before its result was recorded")

// forkCLIClientPendingPost runs the post_tool_use hooks of the result of
// the client for pending on chat, within their own bounds. It returns the
// results of the hooks that ran and the first error.
type forkCLIClientPendingPost func(ctx context.Context, chat database.Chat, pending forkCLIClientPendingCall, result chatstate.ToolResultInput) ([]*chathooks.Result, error)

// forkCLIClientPendingSubmission is one submission of the results of the
// client for the call that reloadClientPending rebuilt as Pending.
type forkCLIClientPendingSubmission struct {
	ChatID        uuid.UUID
	Pending       forkCLIClientPendingCall
	CreatedBy     uuid.UUID
	ModelConfigID uuid.UUID
	Results       []chatstate.ToolResultInput
	// Post runs the post_tool_use hooks. Nil means hooks are disabled.
	Post forkCLIClientPendingPost
}

// forkCLIClientPendingPost is the post_tool_use hook runner of a client
// bash result on the server's trigger, or nil when hooks are disabled.
// Hooks see the result twice, as they see the call: first as the result of
// the client tool under its own name, then as an execute result. The
// execute hooks run even when the client tool's hooks failed, as they do
// for a server control action. Each group runs within
// forkCLIClientPendingHookTimeout.
func (p *Server) forkCLIClientPendingPost() forkCLIClientPendingPost {
	if !p.hooks.Enabled() {
		return nil
	}
	return forkCLIClientPendingPostWithin(p.hooks, forkCLIClientPendingHookTimeout)
}

// forkCLIClientPendingPostWithin is the runner of forkCLIClientPendingPost
// on trigger, with bound as the timeout of each group of hooks.
func forkCLIClientPendingPostWithin(trigger *chathooks.Trigger, bound time.Duration) forkCLIClientPendingPost {
	return func(ctx context.Context, chat database.Chat, pending forkCLIClientPendingCall, result chatstate.ToolResultInput) ([]*chathooks.Result, error) {
		hooks := forkCLIShellHooks{Hooks: trigger, Chat: chathooks.ChatFor(chat, nil)}
		clientCtx, cancelClient := context.WithTimeout(ctx, bound)
		results, err := hooks.postClientTool(clientCtx, pending, result)
		cancelClient()
		bashCtx, cancelBash := context.WithTimeout(ctx, bound)
		bash, bashErr := hooks.Post(bashCtx, forkCLIClientPendingToolResult(pending, result))
		cancelBash()
		if err == nil {
			err = bashErr
		}
		return append(results, bash...), err
	}
}

// submitClientPending answers the client control action that
// enterClientPending parked with the results of its client.
// SubmitToolResults calls it through forkSubmitClientPending.
//
// It validates the results against the one bash call of in.Pending before
// any write and any hook. With hooks disabled it completes the call in one
// transaction. Otherwise it claims the call, runs the post_tool_use hooks
// on a context detached from ctx, which in.Post bounds, and finishes the
// call under the claim with the result of the client and the effects of
// the hooks. A hook error or an effect that does not convert still
// finishes the call, parked in error with the effects of the hooks that
// ran before the error, or with none when the conversion failed, and
// returns nil: the result of the client is recorded either way.
//
// A failed claim dispatches nothing. A finish that a cancellation, a
// timeout, an interrupt or an edit refused returns
// ErrForkCLIClientPendingClosed and drops the effects. Any other finish
// error, including one that leaves the commit unknown, is returned as is
// and the hooks never run again.
//
// It publishes one status change watch event for the transition that
// moves the chat out of requires_action. The claim changes no status and
// only bumps the snapshot version, so it publishes none.
func (p *Server) submitClientPending(ctx context.Context, in forkCLIClientPendingSubmission) (database.Chat, error) {
	if verr := chatstate.ValidateToolResults(in.Results, map[string]string{
		in.Pending.Client.ToolCallID: forkCLIBashToolName,
	}); verr != nil {
		return database.Chat{}, translateToolResultValidationError(verr)
	}
	machine := p.newChatMachine(in.ChatID)
	if in.Post == nil {
		chat, err := completeClientPending(ctx, machine, in.ChatID, in.Pending, in.CreatedBy, in.ModelConfigID, in.Results)
		if err != nil {
			return database.Chat{}, err
		}
		p.publishChatPubsubEvent(chat, codersdk.ChatWatchEventKindStatusChange, nil)
		return chat, nil
	}

	claimID, claimed, err := claimClientPending(ctx, machine, in.ChatID, in.Pending)
	if err != nil {
		return database.Chat{}, err
	}

	modelConfigID := in.ModelConfigID
	if modelConfigID == uuid.Nil {
		modelConfigID = claimed.LastModelConfigID
	}
	detached := context.WithoutCancel(ctx)
	hookResults, hookErr := in.Post(detached, claimed, in.Pending, in.Results[0])

	effects, convErr := chathooks.EventMessagesForResults(hookResults, modelConfigID)
	if convErr != nil {
		effects = nil
	}
	failure := hookErr
	if failure == nil {
		failure = convErr
	}
	var lastError pqtype.NullRawMessage
	if failure != nil {
		lastError, _ = generationLastError(failure)
		if !lastError.Valid {
			lastError = pqtype.NullRawMessage{RawMessage: json.RawMessage(`{"message":"post_tool_use hooks failed"}`), Valid: true}
		}
	}

	finishCtx, cancelFinish := context.WithTimeout(detached, forkCLIClientPendingFinishTimeout)
	defer cancelFinish()
	chat, err := finishClientPending(finishCtx, machine, in.ChatID, in.Pending, claimID, in.CreatedBy, in.ModelConfigID, in.Results, effects, lastError)
	if err != nil {
		var refused *chatstate.TransitionError
		if errors.As(err, &refused) {
			p.logger.Info(detached, "pending client call closed before its result was recorded",
				slog.F("chat_id", in.ChatID),
				slog.F("claim_id", claimID),
				slog.F("hook_effects", len(effects)),
			)
			return database.Chat{}, ErrForkCLIClientPendingClosed
		}
		return database.Chat{}, err
	}
	p.publishChatPubsubEvent(chat, codersdk.ChatWatchEventKindStatusChange, nil)
	return chat, nil
}

// forkCLIClientPendingToolResult is the result of the client as the
// post_tool_use hooks see it. An error result carries its text, the JSON
// string unquoted or else the raw output, as DynamicPostToolUseMessage
// does. Any other result is the text of its output, as the result of an
// execute call that ran on the server.
func forkCLIClientPendingToolResult(pending forkCLIClientPendingCall, result chatstate.ToolResultInput) fantasy.ToolResultContent {
	out := fantasy.ToolResultContent{
		ToolCallID: pending.Client.ToolCallID,
		ToolName:   forkCLIBashToolName,
	}
	if result.IsError {
		message := string(result.Output)
		var text string
		if err := json.Unmarshal(result.Output, &text); err == nil {
			message = text
		}
		out.Result = fantasy.ToolResultOutputContentError{Error: xerrors.New(message)}
		return out
	}
	out.Result = fantasy.ToolResultOutputContentText{Text: string(result.Output)}
	return out
}
