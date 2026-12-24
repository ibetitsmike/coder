package chatd

import (
	"context"
	"database/sql"
	"errors"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// ErrForkClientPendingUnavailable is the conflict of a chat parked on a
// client pending call that cannot be shown or answered: its row or marker
// is gone, names another call or input, is claimed by another submission,
// or names a tool the chat no longer declares as a dynamic tool. The chat
// keeps waiting until a cancel, an interrupt or its deadline closes the
// call.
var ErrForkClientPendingUnavailable = xerrors.New("the pending client call cannot be answered")

// forkCLIParkedClientPending reports whether chat waits on a client pending
// call and rebuilds that call from its row. store must be a read snapshot.
// See forkCLIClientPendingParked and forkCLIRebuildClientPending. When the
// chat is parked but the call does not rebuild, it reports parked with an
// error that wraps ErrForkClientPendingUnavailable. No error holds the args.
func forkCLIParkedClientPending(ctx context.Context, store database.Store, chat database.Chat) (forkCLIClientPendingCall, bool, error) {
	lastID, parked, err := forkCLIClientPendingParked(ctx, store, chat)
	if err != nil || !parked {
		return forkCLIClientPendingCall{}, false, err
	}
	pending, err := forkCLIRebuildClientPending(ctx, store, chat, lastID)
	return pending, true, err
}

// forkCLIClientPendingParked reports whether chat waits on a client pending
// call and returns the ID of its last assistant message. A chat is parked
// when it is in requires_action and that message has a pending marker or a
// pending row, as the refusals of chatstate see it. It reads no args.
func forkCLIClientPendingParked(ctx context.Context, store database.Store, chat database.Chat) (int64, bool, error) {
	if chat.Status != database.ChatStatusRequiresAction {
		return 0, false, nil
	}
	last, err := store.GetLastChatMessageByRole(ctx, database.GetLastChatMessageByRoleParams{
		ChatID: chat.ID,
		Role:   database.ChatMessageRoleAssistant,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, xerrors.Errorf("get last assistant message: %w", err)
	}
	has, err := chatstate.ForkHasClientPending(ctx, store, chat.ID, last.ID)
	if err != nil || !has {
		return 0, false, err
	}
	return last.ID, true, nil
}

// forkCLIRebuildClientPending rebuilds the call of a chat parked on
// lastID from its row, as the actor of ctx. The call must be on that
// message, and its tool must still be a declared dynamic tool of the chat
// that is not a shell name. The row records what the preflight decided, so
// this is the only check made again. A call that does not rebuild, also
// because the actor may not read the row, fails with an error that wraps
// ErrForkClientPendingUnavailable.
func forkCLIRebuildClientPending(ctx context.Context, store database.Store, chat database.Chat, lastID int64) (forkCLIClientPendingCall, error) {
	fdb, err := forkdb.From(store)
	if err != nil {
		return forkCLIClientPendingCall{}, xerrors.Errorf("fork queries: %w", err)
	}
	messages, err := store.GetChatMessagesForPromptByChatID(ctx, chat.ID)
	if err != nil {
		return forkCLIClientPendingCall{}, xerrors.Errorf("get chat history: %w", err)
	}
	declared := dynamicToolNamesFromChat(chat)
	pending, err := forkCLIReloadClientPending(ctx, fdb, chat.ID, messages, func(name string) (string, error) {
		if !declared[name] || forkCLIShellToolNames[name] {
			return "", xerrors.New("the pending row's tool is not a declared dynamic tool")
		}
		return name, nil
	})
	if err != nil {
		return forkCLIClientPendingCall{}, errors.Join(ErrForkClientPendingUnavailable, err)
	}
	if pending.AssistantMessageID != lastID {
		return forkCLIClientPendingCall{}, errors.Join(ErrForkClientPendingUnavailable,
			xerrors.New("the pending call is not on the last assistant message"))
	}
	return pending, nil
}

// forkSubmitClientPending routes the results of SubmitToolResults to
// submitClientPending when the chat is parked on a client pending call. It
// reports false, and SubmitToolResults runs as before, when the read
// snapshot shows no parked call, the chat is archived, or the snapshot
// fails before it shows one: the refusals of chatstate still keep that path
// off a client pending call. A parked chat checks the assistant message ID
// of the submission first, so a stale ID is a mismatch before any claim or
// hook, and then requires the call to rebuild. Validation errors, an
// archived chat and ErrForkCLIClientPendingClosed return as they are. Any
// other refusal of a transition, such as a submission that lost to another
// one, wraps ErrForkClientPendingUnavailable.
func (p *Server) forkSubmitClientPending(ctx context.Context, opts SubmitToolResultsOptions) (bool, error) {
	var pending forkCLIClientPendingCall
	var parked bool
	err := p.newChatMachine(opts.ChatID).ReadSnapshot(func(store database.Store) error {
		chat, err := store.GetChatByID(ctx, opts.ChatID)
		if err != nil {
			return xerrors.Errorf("load chat: %w", err)
		}
		if chat.Archived {
			return nil
		}
		var reloadErr error
		pending, parked, reloadErr = forkCLIParkedClientPending(ctx, store, chat)
		if !parked {
			return nil
		}
		if err := chatstate.ForkCheckToolResultsMessage(ctx, store, chat.ID, opts.AssistantMessageID); err != nil {
			return err
		}
		return reloadErr
	})
	if !parked {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	results := make([]chatstate.ToolResultInput, 0, len(opts.Results))
	for _, result := range opts.Results {
		results = append(results, chatstate.ToolResultInput{
			ToolCallID: result.ToolCallID,
			Output:     result.Output,
			IsError:    result.IsError,
		})
	}
	_, err = p.submitClientPending(ctx, forkCLIClientPendingSubmission{
		ChatID:        opts.ChatID,
		Pending:       pending,
		CreatedBy:     opts.UserID,
		ModelConfigID: opts.ModelConfigID,
		Results:       results,
		Post:          p.forkCLIClientPendingPost(),
	})
	var invalid *ToolResultValidationError
	var refused *chatstate.TransitionError
	switch {
	case err == nil,
		errors.As(err, &invalid),
		errors.Is(err, ErrChatArchived),
		errors.Is(err, ErrForkCLIClientPendingClosed):
		return true, err
	case errors.As(err, &refused):
		return true, errors.Join(ErrForkClientPendingUnavailable, err)
	default:
		return true, err
	}
}

// forkStreamViewer is the actor that subscribed to a stream. The loop reads
// as chatd, so the subscriber is kept to decide who sees a parked call.
type forkStreamViewer struct {
	actor rbac.Subject
	ok    bool
}

func forkStreamViewerFrom(ctx context.Context) forkStreamViewer {
	actor, ok := dbauthz.ActorFromContext(ctx)
	return forkStreamViewer{actor: actor, ok: ok}
}

// ownerContext returns ctx with the viewer as its actor when the viewer
// owns chat.
func (v forkStreamViewer) ownerContext(ctx context.Context, chat database.Chat) (context.Context, bool) {
	if !v.ok || v.actor.ID != chat.OwnerID.String() {
		return nil, false
	}
	//nolint:gocritic // The stream reads as chatd; the row of a parked call must be read as the subscriber so dbauthz requires update access.
	return dbauthz.As(ctx, v.actor), true
}

// forkActionRequired is the action_required payload of a requires_action
// chat. A chat parked on a client pending call lists that call as the
// client runs it: the dynamic tool of its row, the provider call ID, the
// args of the row and its assistant message. The history and the model
// keep the bash call. Only the owner of the chat sees the call, and only
// when its own authorization may update the chat, as dbauthz requires to
// read the row. Every other subscriber, and a parked call that does not
// rebuild, gets a payload that lists no call, so the client answers
// nothing and the chat waits for its deadline. Any other chat gets the
// payload of actionRequiredFromHistory.
func (l *streamLoop) forkActionRequired(ctx context.Context, tx database.Store, chat database.Chat, history []database.ChatMessage) (*codersdk.ChatStreamActionRequired, error) {
	lastID, parked, err := forkCLIClientPendingParked(ctx, tx, chat)
	if err != nil {
		return nil, xerrors.Errorf("load pending client call for stream: %w", err)
	}
	if !parked {
		return l.actionRequiredFromHistory(chat, history)
	}
	ownerCtx, owner := l.forkViewer.ownerContext(ctx, chat)
	if !owner {
		return forkActionRequiredWithMessage(nil, 0), nil
	}
	pending, err := forkCLIRebuildClientPending(ownerCtx, tx, chat, lastID)
	if errors.Is(err, ErrForkClientPendingUnavailable) || dbauthz.IsNotAuthorizedError(err) {
		l.logger.Info(ctx, "pending client call cannot be shown",
			slog.F("chat_id", chat.ID),
			slog.Error(err),
		)
		return forkActionRequiredWithMessage(nil, 0), nil
	}
	if err != nil {
		return nil, xerrors.Errorf("load pending client call for stream: %w", err)
	}
	return forkActionRequiredWithMessage([]codersdk.ChatStreamToolCall{{
		ToolCallID: pending.Client.ToolCallID,
		ToolName:   pending.Client.ToolName,
		Args:       pending.Client.Args,
	}}, pending.AssistantMessageID), nil
}
