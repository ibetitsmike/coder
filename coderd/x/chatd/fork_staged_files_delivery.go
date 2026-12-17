package chatd

// This file is fork code: it delivers the staged files of the
// fork-staged-attachments experiment to the workspace of their chat. Each
// replica runs one deliverer. A pass lists the bound chats with files to
// deliver, leases one file at a time, uploads its bytes to the workspace
// under a name that holds the file ID, and then appends one message from
// Coder with a reference to the path the agent returned. The message, the
// delivered state and the release of the bytes commit in one transaction
// under the chat row lock, after a last check of the binding, so the model
// only sees a path that holds the file. The message starts no turn, and a
// file waits while the chat runs one, so a turn never sees its history
// change.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/quartz"
)

const (
	// stagedFileDeliveryInterval is how often the deliverer looks for
	// files to deliver.
	stagedFileDeliveryInterval = 10 * time.Second
	// stagedFileDeliveryBatch is how many chats one list returns.
	stagedFileDeliveryBatch = 100
	// maxStagedFileAttempts is how many claims a file gets before a
	// failure is final.
	maxStagedFileAttempts = 5
	// stagedFileAttemptTimeout bounds one attempt, so an agent that stops
	// answering cannot hold the lease of a file, and the files of its chat,
	// for ever.
	stagedFileAttemptTimeout = 15 * time.Minute
)

// ErrStagedFileAccessDenied is returned by a ForkStagedFileTargetFunc when
// the chat owner may no longer use the workspace of the chat. It fails the
// files of the chat for good.
var ErrStagedFileAccessDenied = xerrors.New("the chat owner cannot use the workspace of the chat")

var (
	errStagedFileRebound = xerrors.New("the chat changed workspaces before the file was delivered")
	// errStagedFileNotReady reports a chat that cannot take a file now.
	errStagedFileNotReady = xerrors.New("the chat cannot take the file yet")
	// errStagedFileMessageRemoved reports a file whose message was edited
	// away or removed, so the file no longer belongs to the chat history.
	errStagedFileMessageRemoved = xerrors.New("the message with the staged file was edited or removed")
	errStagedFileAttemptTimeout = xerrors.New("the staged file delivery attempt timed out")
)

// ForkStagedFileTargetFunc returns the agent that receives the staged files
// of chat, which is bound to a workspace. It returns
// ErrStagedFileAccessDenied when the chat owner may not use the workspace,
// and any other error when the workspace is not ready.
type ForkStagedFileTargetFunc func(ctx context.Context, chat database.Chat) (agentID uuid.UUID, err error)

// runStagedFileDelivery delivers staged files until ctx is done.
func (p *Server) runStagedFileDelivery(ctx context.Context, store database.Store, clock quartz.Clock) {
	if p.forkStagedFileTarget == nil {
		return
	}
	//nolint:gocritic // The deliverer copies the staged files of every chat.
	ctx = dbauthz.AsChatd(ctx)
	fdb, err := forkdb.From(store)
	if err != nil {
		p.logger.Warn(ctx, "staged file delivery fork queries unavailable", slogError(err))
		return
	}
	ticker := clock.NewTicker(stagedFileDeliveryInterval, "chatd", "staged-files")
	defer ticker.Stop("chatd", "staged-files")
	for {
		p.deliverStagedFiles(ctx, fdb)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// deliverStagedFiles runs one pass over the chats with files to deliver.
// It delivers nothing while the experiment is off, so a file staged before
// it was turned off waits.
func (p *Server) deliverStagedFiles(ctx context.Context, fdb forkdb.Store) {
	if p.forkStagedFileTarget == nil || !p.experiments.Enabled(codersdk.ExperimentForkStagedAttachments) {
		return
	}
	after := uuid.Nil
	for {
		chatIDs, err := fdb.ListChatsWithDeliverableStagedFiles(ctx, forkdb.ListChatsWithDeliverableStagedFilesParams{
			AfterID:    after,
			LimitCount: stagedFileDeliveryBatch,
		})
		if err != nil {
			if ctx.Err() == nil {
				p.logger.Warn(ctx, "list chats with staged files to deliver", slogError(err))
			}
			return
		}
		for _, chatID := range chatIDs {
			if ctx.Err() != nil {
				return
			}
			p.deliverChatStagedFiles(ctx, fdb, chatID)
		}
		if len(chatIDs) < stagedFileDeliveryBatch {
			return
		}
		after = chatIDs[len(chatIDs)-1]
	}
}

// deliverChatStagedFiles delivers the files of one chat, oldest first, and
// stops at the first file that it does not deliver. It reads the chat and
// looks up its target again for each file, so a file never goes to the
// target of an earlier file.
func (p *Server) deliverChatStagedFiles(ctx context.Context, fdb forkdb.Store, chatID uuid.UUID) {
	logger := p.logger.With(slog.F("chat_id", chatID))
	if _, err := fdb.FailMismatchedChatStagedFiles(ctx, chatID); err != nil {
		logger.Warn(ctx, "fail staged files of another workspace", slogError(err))
		return
	}
	for ctx.Err() == nil {
		chat, agentID, err := p.stagedFileTarget(ctx, chatID)
		denied := errors.Is(err, ErrStagedFileAccessDenied)
		if err != nil && !denied {
			logger.Debug(ctx, "chat not ready for staged files", slogError(err))
			return
		}
		file, err := fdb.ClaimChatStagedFile(ctx, forkdb.ClaimChatStagedFileParams{
			ChatID:       chatID,
			AttemptID:    uuid.New(),
			LeaseSeconds: stagedFileLeaseSeconds,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			logger.Warn(ctx, "claim staged file", slogError(err))
			return
		}
		var messageErr error
		file, messageErr = stagedFileClaimLive(ctx, p.db, fdb, file)
		switch {
		case file.TargetWorkspaceID.UUID != chat.WorkspaceID.UUID:
			// The chat was bound again after it was read. The next pass
			// reads it again.
			p.endStagedFileAttempt(ctx, fdb, file, errStagedFileNotReady)
			return
		case denied || file.OwnerID != chat.OwnerID:
			p.endStagedFileAttempt(ctx, fdb, file, ErrStagedFileAccessDenied)
		case errors.Is(messageErr, errStagedFileMessageRemoved):
			p.endStagedFileAttempt(ctx, fdb, file, messageErr)
		case messageErr != nil:
			p.endStagedFileAttempt(ctx, fdb, file, messageErr)
			return
		case !p.deliverStagedFile(ctx, fdb, chat, agentID, file):
			return
		}
	}
}

// stagedFileMessageLive returns errStagedFileMessageRemoved when the
// message that holds file was edited away or removed.
func stagedFileMessageLive(ctx context.Context, store database.Store, file forkdb.ChatStagedFile) error {
	if !file.MessageID.Valid {
		return errStagedFileMessageRemoved
	}
	msg, err := store.GetChatMessageByID(ctx, file.MessageID.Int64)
	if errors.Is(err, sql.ErrNoRows) {
		return errStagedFileMessageRemoved
	}
	if err != nil {
		return xerrors.Errorf("get message of staged file: %w", err)
	}
	if msg.ChatID != file.ChatID || msg.Deleted {
		return errStagedFileMessageRemoved
	}
	return nil
}

// stagedFileClaimLive checks that the message of file, as claimed, is
// live. An edit that keeps the file moves it in the transaction that
// discards its message, so after the discard a read of the file shows the
// message that holds it now. It returns file with that message.
func stagedFileClaimLive(ctx context.Context, store database.Store, fdb forkdb.Store, file forkdb.ChatStagedFile) (forkdb.ChatStagedFile, error) {
	err := stagedFileMessageLive(ctx, store, file)
	if !errors.Is(err, errStagedFileMessageRemoved) {
		return file, err
	}
	current, err := fdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: file.ID, ChatID: file.ChatID})
	if errors.Is(err, sql.ErrNoRows) {
		return file, errStagedFileMessageRemoved
	}
	if err != nil {
		return file, xerrors.Errorf("get staged file: %w", err)
	}
	if current.AttemptID != file.AttemptID || current.MessageID == file.MessageID {
		return file, errStagedFileMessageRemoved
	}
	file.MessageID = current.MessageID
	return file, stagedFileMessageLive(ctx, store, file)
}

// stagedFileTarget reads the chat and returns it with the agent that
// receives its files. It returns errStagedFileNotReady while the chat is
// archived or unbound, chatstate.ErrForkChatBusy while it runs a turn, and
// the error of the target lookup otherwise.
func (p *Server) stagedFileTarget(ctx context.Context, chatID uuid.UUID) (database.Chat, uuid.UUID, error) {
	chat, err := p.db.GetChatByID(ctx, chatID)
	if err != nil {
		return database.Chat{}, uuid.Nil, xerrors.Errorf("get chat with staged files: %w", err)
	}
	if chat.Archived || !chat.WorkspaceID.Valid {
		return chat, uuid.Nil, errStagedFileNotReady
	}
	if chatstate.ClassifyExecutionState(chat, chatstate.QueueState{}, true).IsRunnable() {
		return chat, uuid.Nil, chatstate.ErrForkChatBusy
	}
	agentID, err := p.forkStagedFileTarget(ctx, chat)
	return chat, agentID, err
}

// deliverStagedFile copies file, which this attempt claimed, to agentID
// and publishes it. It reports whether the file was delivered. The attempt
// ends after stagedFileAttemptTimeout, and a later claim tries again.
func (p *Server) deliverStagedFile(ctx context.Context, fdb forkdb.Store, chat database.Chat, agentID uuid.UUID, file forkdb.ChatStagedFile) bool {
	attemptCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := p.clock.AfterFunc(stagedFileAttemptTimeout, func() {
		cancel(errStagedFileAttemptTimeout)
	}, "chatd", "staged-files", "attempt")
	defer timer.Stop("chatd", "staged-files", "attempt")
	stopRenew := p.renewStagedFileLease(attemptCtx, fdb, file, cancel)
	path, err := p.copyStagedFile(attemptCtx, fdb, agentID, file)
	if err == nil {
		err = p.publishStagedFile(attemptCtx, chat.ID, agentID, file, path)
	}
	stopRenew()
	if err == nil {
		return true
	}
	if cause := context.Cause(attemptCtx); errors.Is(cause, errStagedFileLeaseLost) || errors.Is(cause, errStagedFileAttemptTimeout) {
		err = errors.Join(err, cause)
	}
	return p.endStagedFileAttempt(ctx, fdb, file, err)
}

// publishStagedFile checks that the chat owner may still use the workspace,
// then appends the reference to path to the history of the chat as a
// message from Coder. The message starts, steers and resumes no turn. It
// commits with the delivered state and the release of the bytes, under the
// chat row lock, and only while the chat runs no turn, is bound to the
// workspace of the file, still holds the message of the file and the lease
// of this attempt is live.
func (p *Server) publishStagedFile(ctx context.Context, chatID uuid.UUID, agentID uuid.UUID, file forkdb.ChatStagedFile, path string) error {
	workspaceID := file.TargetWorkspaceID.UUID
	chat, current, err := p.stagedFileTarget(ctx, chatID)
	switch {
	case chat.WorkspaceID.Valid && chat.WorkspaceID.UUID != workspaceID:
		return errStagedFileRebound
	case err != nil:
		return err
	case current != agentID:
		return xerrors.New("the workspace agent changed while the file was copied")
	}
	content, err := chatprompt.ForkStagedFileDeliveryContent(workspaceID, path, file.Name, file.SizeBytes, file.MediaType)
	if err != nil {
		return xerrors.Errorf("marshal staged file reference: %w", err)
	}
	_, err = p.updateChat(ctx, chatID, func(tx *chatstate.Tx, store database.Store, snapshot *chatstate.ChatSnapshot) error {
		locked := snapshot.Chat
		switch {
		case !locked.WorkspaceID.Valid || locked.WorkspaceID.UUID != workspaceID:
			return errStagedFileRebound
		case locked.OwnerID != file.OwnerID:
			return ErrStagedFileAccessDenied
		case locked.Archived:
			return errStagedFileNotReady
		}
		txdb, err := forkdb.From(store)
		if err != nil {
			return err
		}
		// An edit discards later messages under the same lock, and may
		// move the file to the message that replaced its own.
		currentFile, err := txdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: file.ID, ChatID: file.ChatID})
		if errors.Is(err, sql.ErrNoRows) {
			return errStagedFileMessageRemoved
		}
		if err != nil {
			return xerrors.Errorf("get staged file: %w", err)
		}
		if err := stagedFileMessageLive(ctx, store, currentFile); err != nil {
			return err
		}
		_, err = txdb.PublishChatStagedFileDelivery(ctx, forkdb.PublishChatStagedFileDeliveryParams{
			WorkspaceID: workspaceID,
			AgentID:     agentID,
			Path:        path,
			ID:          file.ID,
			ChatID:      file.ChatID,
			AttemptID:   file.AttemptID.UUID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return errStagedFileLeaseLost
		}
		if err != nil {
			return xerrors.Errorf("publish staged file delivery: %w", err)
		}
		if _, err := txdb.DeleteChatStagedFileChunks(ctx, forkdb.DeleteChatStagedFileChunksParams{ID: file.ID, ChatID: file.ChatID}); err != nil {
			return xerrors.Errorf("release staged file bytes: %w", err)
		}
		// A busy chat rolls back the delivered state and the release too.
		return tx.ForkAppendCoderMessage(snapshot, chatstate.Message{
			Role:           database.ChatMessageRoleUser,
			Content:        content,
			Visibility:     database.ChatMessageVisibilityBoth,
			ModelConfigID:  uuid.NullUUID{UUID: locked.LastModelConfigID, Valid: locked.LastModelConfigID != uuid.Nil},
			ContentVersion: chatprompt.CurrentContentVersion,
		})
	})
	return err
}

// endStagedFileAttempt ends the attempt of file that failed with cause and
// reports whether the file was delivered anyway: a send whose reply was
// lost may have committed. A lost lease leaves the file to the attempt that
// holds it next.
func (p *Server) endStagedFileAttempt(ctx context.Context, fdb forkdb.Store, file forkdb.ChatStagedFile, cause error) bool {
	logger := p.logger.With(slog.F("chat_id", file.ChatID), slog.F("staged_file_id", file.ID))
	current, err := fdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: file.ID, ChatID: file.ChatID})
	if err == nil && current.State == string(codersdk.ForkChatStagedFileStateDelivered) && current.AttemptID == file.AttemptID {
		return true
	}
	if errors.Is(cause, errStagedFileLeaseLost) {
		logger.Info(ctx, "staged file delivery lost its lease", slogError(cause))
		return false
	}
	final := true
	var text string
	switch {
	case errors.Is(cause, errStagedFileRebound):
		text = "The chat changed workspaces before the file was delivered."
	case errors.Is(cause, ErrStagedFileAccessDenied):
		text = "The chat owner can no longer use the workspace of the chat."
	case errors.Is(cause, errStagedFileCorrupt):
		text = "The stored copy of the file is damaged. Upload the file again."
	case errors.Is(cause, errStagedFileMessageRemoved):
		text = "The message with the file was edited or removed."
	case errors.Is(cause, chatstate.ErrForkChatBusy):
		// The copy waits in the workspace until the turn ends. A busy chat
		// never fails a file for good.
		final = false
		text = "Coder copied the file to the workspace and will add it to the chat when the current turn ends."
	case errors.Is(cause, errStagedFileNotReady):
		final = false
		text = "Coder could not copy the file to the workspace yet and will try again."
	case file.Attempts >= maxStagedFileAttempts:
		text = fmt.Sprintf("Coder could not copy the file to the workspace after %d attempts.", file.Attempts)
	default:
		final = false
		text = "Coder could not copy the file to the workspace yet and will try again."
	}
	logger.Warn(ctx, "staged file delivery failed", slog.F("final", final), slogError(cause))
	if _, err := fdb.FailChatStagedFileAttempt(ctx, forkdb.FailChatStagedFileAttemptParams{
		Final:     final,
		Error:     text,
		ID:        file.ID,
		ChatID:    file.ChatID,
		AttemptID: file.AttemptID.UUID,
	}); err != nil {
		logger.Warn(ctx, "record staged file delivery failure", slogError(err))
	}
	return false
}
