package chatstate

// This file is fork code: it ties the staged attachments of the
// fork-staged-attachments experiment to the owner message that holds them,
// in the transaction that queues, edits or inserts that message.

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

// ErrStagedFilesUnavailable reports a staged attachment that is missing,
// expired, still uploading or held by another message.
var ErrStagedFilesUnavailable = xerrors.New("staged attachment unavailable")

// ErrStagedFilesDisabled reports a content edit of a queued or sent message
// that holds staged attachments while the experiment is off. The client cannot
// show those files then, so the edit would remove them unseen.
var ErrStagedFilesDisabled = xerrors.New("staged attachments are disabled")

// forkStagedFilePartType is the message part type of a staged attachment.
const forkStagedFilePartType = string(codersdk.ChatMessagePartTypeForkStagedFile)

// forkHoldsStagedFiles reports whether stored message content has a staged
// attachment part. Content that does not parse counts as holding one, so
// its files are still removed or promoted.
func forkHoldsStagedFiles(content []byte) bool {
	if !bytes.Contains(content, []byte(forkStagedFilePartType)) {
		return false
	}
	var parts []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(content, &parts); err != nil {
		return true
	}
	for _, part := range parts {
		if part.Type == forkStagedFilePartType {
			return true
		}
	}
	return false
}

// forkQueueStagedFiles gives the staged files to a queued message.
func (tx *Tx) forkQueueStagedFiles(queuedMessageID int64, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	queued, err := fdb.QueueChatStagedFiles(tx.ctx, forkdb.QueueChatStagedFilesParams{
		QueuedMessageID: queuedMessageID,
		ChatID:          tx.chatID,
		Ids:             ids,
	})
	if err != nil {
		return xerrors.Errorf("queue staged files: %w", err)
	}
	if len(queued) != len(ids) {
		return ErrStagedFilesUnavailable
	}
	return nil
}

// forkEditQueuedStagedFiles makes the staged files of a queued row match
// the edit's new content. A file that stays keeps its pin. A removed file
// is deleted and its upload ID is canceled, so neither the file nor a late
// retry of its upload can attach to a later message. Only a row whose
// stored content held a staged part can hold files to remove. While staged
// files are disabled, such a row cannot be edited.
func (tx *Tx) forkEditQueuedStagedFiles(row database.ChatQueuedMessage, input EditQueuedMessageInput) error {
	queuedMessageID, ids := row.ID, input.ForkStagedFileIDs
	if !forkHoldsStagedFiles(row.Content) {
		return tx.forkQueueStagedFiles(queuedMessageID, ids)
	}
	if input.ForkStagedFilesDisabled {
		return ErrStagedFilesDisabled
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	// The upload IDs lock before the files, in the order that a reserve
	// or cancel of an upload takes them.
	if _, err := fdb.CancelChatStagedFileUploadsRemovedFromQueuedMessage(tx.ctx, forkdb.CancelChatStagedFileUploadsRemovedFromQueuedMessageParams{
		ChatID:          tx.chatID,
		QueuedMessageID: queuedMessageID,
		KeepIds:         ids,
	}); err != nil {
		return xerrors.Errorf("cancel removed staged uploads: %w", err)
	}
	if _, err := fdb.DeleteChatStagedFilesRemovedFromQueuedMessage(tx.ctx, forkdb.DeleteChatStagedFilesRemovedFromQueuedMessageParams{
		ChatID:          tx.chatID,
		QueuedMessageID: queuedMessageID,
		KeepIds:         ids,
	}); err != nil {
		return xerrors.Errorf("delete removed staged files: %w", err)
	}
	return tx.forkQueueStagedFiles(queuedMessageID, ids)
}

// forkSubmitStagedFiles gives the staged files of each inserted message to
// that message. A message promoted from the queue takes the files its
// queued row held. A file that expired while queued stays behind, so the
// promotion still succeeds. Only a queued row whose content held a staged
// part can hold files.
func (tx *Tx) forkSubmitStagedFiles(messages []Message, inserted []database.InsertChatMessagesRow) error {
	var fdb forkdb.Store
	for i, m := range messages {
		promote := m.QueuedMessageID.Valid && forkHoldsStagedFiles(m.Content.RawMessage)
		if !promote && (m.QueuedMessageID.Valid || len(m.ForkStagedFileIDs) == 0) {
			continue
		}
		if len(inserted) != len(messages) {
			return xerrors.Errorf("submit staged files: inserted %d messages, want %d", len(inserted), len(messages))
		}
		if fdb == nil {
			var err error
			fdb, err = forkdb.From(tx.store)
			if err != nil {
				return xerrors.Errorf("fork queries: %w", err)
			}
		}
		if promote {
			if _, err := fdb.PromoteQueuedChatStagedFiles(tx.ctx, forkdb.PromoteQueuedChatStagedFilesParams{
				MessageID:       inserted[i].ID,
				ChatID:          tx.chatID,
				QueuedMessageID: m.QueuedMessageID.Int64,
			}); err != nil {
				return xerrors.Errorf("promote staged files: %w", err)
			}
			continue
		}
		submitted, err := fdb.SubmitChatStagedFiles(tx.ctx, forkdb.SubmitChatStagedFilesParams{
			MessageID: inserted[i].ID,
			ChatID:    tx.chatID,
			Ids:       m.ForkStagedFileIDs,
		})
		if err != nil {
			return xerrors.Errorf("submit staged files: %w", err)
		}
		if len(submitted) != len(m.ForkStagedFileIDs) {
			return ErrStagedFilesUnavailable
		}
	}
	return nil
}

// forkEditRemoveStagedFiles removes the staged files that an edit of a
// message in the history drops, before the edit changes anything. A
// removed file is deleted and its upload ID is canceled, so a late retry
// of its upload stores nothing. While staged files are disabled, a message
// that holds them cannot be edited.
func (tx *Tx) forkEditRemoveStagedFiles(target database.ChatMessage, input EditMessageInput) error {
	if !forkHoldsStagedFiles(target.Content.RawMessage) {
		return nil
	}
	if input.ForkStagedFilesDisabled {
		return ErrStagedFilesDisabled
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	// The upload IDs lock before the files, in the order that a reserve
	// or cancel of an upload takes them.
	if _, err := fdb.CancelChatStagedFileUploadsRemovedFromMessage(tx.ctx, forkdb.CancelChatStagedFileUploadsRemovedFromMessageParams{
		ChatID:    tx.chatID,
		MessageID: target.ID,
		KeepIds:   input.ForkStagedFileIDs,
	}); err != nil {
		return xerrors.Errorf("cancel removed staged uploads: %w", err)
	}
	if _, err := fdb.DeleteChatStagedFilesRemovedFromMessage(tx.ctx, forkdb.DeleteChatStagedFilesRemovedFromMessageParams{
		ChatID:    tx.chatID,
		MessageID: target.ID,
		KeepIds:   input.ForkStagedFileIDs,
	}); err != nil {
		return xerrors.Errorf("delete removed staged files: %w", err)
	}
	return nil
}

// forkEditKeepStagedFiles gives the staged files of an edit to the message
// that replaced the edited one. A file that the edited message held moves
// with its state, pin and delivered location. The edit discarded the
// message from Coder that gave the path of a delivered file, so it returns
// a new one for each, for the caller to insert after the replacement.
func (tx *Tx) forkEditKeepStagedFiles(target database.ChatMessage, replacement database.ChatMessage, ids []uuid.UUID) ([]Message, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return nil, xerrors.Errorf("fork queries: %w", err)
	}
	var moved []forkdb.ChatStagedFile
	if forkHoldsStagedFiles(target.Content.RawMessage) {
		moved, err = fdb.MoveChatStagedFilesToMessage(tx.ctx, forkdb.MoveChatStagedFilesToMessageParams{
			ToMessageID:   replacement.ID,
			ChatID:        tx.chatID,
			FromMessageID: target.ID,
			Ids:           ids,
		})
		if err != nil {
			return nil, xerrors.Errorf("move staged files: %w", err)
		}
	}
	movedIDs := make(map[uuid.UUID]struct{}, len(moved))
	for _, file := range moved {
		movedIDs[file.ID] = struct{}{}
	}
	added := make([]uuid.UUID, 0, len(ids)-len(moved))
	for _, id := range ids {
		if _, ok := movedIDs[id]; !ok {
			added = append(added, id)
		}
	}
	if len(added) > 0 {
		submitted, err := fdb.SubmitChatStagedFiles(tx.ctx, forkdb.SubmitChatStagedFilesParams{
			MessageID: replacement.ID,
			ChatID:    tx.chatID,
			Ids:       added,
		})
		if err != nil {
			return nil, xerrors.Errorf("submit staged files: %w", err)
		}
		if len(submitted) != len(added) {
			return nil, ErrStagedFilesUnavailable
		}
	}
	slices.SortFunc(moved, func(a, b forkdb.ChatStagedFile) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})
	var references []Message
	for _, file := range moved {
		if file.State != string(codersdk.ForkChatStagedFileStateDelivered) || !file.DeliveredWorkspaceID.Valid {
			continue
		}
		content, err := chatprompt.ForkStagedFileDeliveryContent(file.DeliveredWorkspaceID.UUID, file.DeliveredPath, file.Name, file.SizeBytes, file.MediaType)
		if err != nil {
			return nil, xerrors.Errorf("marshal staged file reference: %w", err)
		}
		references = append(references, Message{
			Role:           database.ChatMessageRoleUser,
			Content:        content,
			Visibility:     database.ChatMessageVisibilityBoth,
			ModelConfigID:  replacement.ModelConfigID,
			ContentVersion: chatprompt.CurrentContentVersion,
		})
	}
	return references, nil
}
