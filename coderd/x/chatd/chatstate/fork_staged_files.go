package chatstate

// This file is fork code: it ties the staged attachments of the
// fork-staged-attachments experiment to the owner message that holds them,
// in the transaction that queues, edits or inserts that message.

import (
	"bytes"
	"encoding/json"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// ErrStagedFilesUnavailable reports a staged attachment that is missing,
// expired, still uploading or held by another message.
var ErrStagedFilesUnavailable = xerrors.New("staged attachment unavailable")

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

// forkEditQueuedStagedFiles makes the staged files of a queued message
// match its new content. A file that stays keeps its pin. A removed file
// is deleted, so it cannot attach to a later message. oldContent is the
// stored content before the edit; only content that held a staged part can
// hold files to remove.
func (tx *Tx) forkEditQueuedStagedFiles(queuedMessageID int64, oldContent []byte, ids []uuid.UUID) error {
	if !forkHoldsStagedFiles(oldContent) {
		return tx.forkQueueStagedFiles(queuedMessageID, ids)
	}
	fdb, err := forkdb.From(tx.store)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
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
