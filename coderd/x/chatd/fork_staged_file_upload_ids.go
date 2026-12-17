package chatd

// This file is fork code: it gives each staged upload of the
// fork-staged-attachments experiment a client upload ID, so a retry after a
// lost response finds the file that the first request stored, and a cancel
// stops the upload for good.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

var (
	// ErrStagedFileUploadCanceled is an upload ID that a cancel ended.
	ErrStagedFileUploadCanceled = xerrors.New("the staged upload was canceled")
	// ErrStagedFileUploadInProgress is an upload ID whose bytes another
	// request is still receiving.
	ErrStagedFileUploadInProgress = xerrors.New("the staged upload is still in progress")
	// ErrStagedFileUploadMismatch is an upload ID that stored a file with
	// another name, media type or size.
	ErrStagedFileUploadMismatch = xerrors.New("the upload ID belongs to another file")
	// ErrStagedFileUploadSent is an upload ID whose file a message already
	// holds, so a cancel cannot remove it.
	ErrStagedFileUploadSent = xerrors.New("the staged upload was already sent")
)

// ReserveStagedFileUpload is ReserveStagedFile for an upload that the client
// names with uploadID. When uploadID already stored a file, it returns that
// file and existing true, and the caller skips the body. A request whose
// upload ID was canceled, or whose file is still receiving bytes, fails.
func ReserveStagedFileUpload(ctx context.Context, db database.Store, chatID, uploadID uuid.UUID, name, mediaType string, sizeBytes int64) (file forkdb.ChatStagedFile, existing bool, err error) {
	normalized, err := NormalizeStagedMediaType(mediaType)
	if err != nil {
		return forkdb.ChatStagedFile{}, false, &StagedFilePolicyError{Reason: StagedFileReasonMediaType, Message: "The attachment has no valid media type."}
	}
	if sizeBytes < 0 {
		return forkdb.ChatStagedFile{}, false, xerrors.Errorf("negative size %d", sizeBytes)
	}
	err = forkdb.InTx(db, func(_ database.Store, ftx forkdb.Store) error {
		canceled, err := ftx.LockChatStagedFileUpload(ctx, forkdb.LockChatStagedFileUploadParams{ChatID: chatID, UploadID: uploadID})
		if err != nil {
			return xerrors.Errorf("lock staged upload: %w", err)
		}
		if canceled {
			return ErrStagedFileUploadCanceled
		}
		found, err := ftx.GetChatStagedFileByUploadID(ctx, forkdb.GetChatStagedFileByUploadIDParams{ChatID: chatID, UploadID: uploadID})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			file, err = reserveStagedFileInTx(ctx, ftx, chatID, uuid.NullUUID{UUID: uploadID, Valid: true}, name, normalized, sizeBytes)
			return err
		case err != nil:
			return xerrors.Errorf("get staged upload: %w", err)
		case found.Name != name || found.MediaType != normalized || found.SizeBytes != sizeBytes:
			return ErrStagedFileUploadMismatch
		case found.State == "uploading":
			return ErrStagedFileUploadInProgress
		}
		file, existing = found, true
		return nil
	}, nil)
	return file, existing, err
}

// CancelStagedFileUpload ends the upload that the client names with
// uploadID. It deletes the file that the upload stored, unless a message
// already holds it, and it makes every later request with uploadID fail. A
// cancel that arrives before the upload leaves the same mark.
func CancelStagedFileUpload(ctx context.Context, db database.Store, chatID, uploadID uuid.UUID) error {
	return forkdb.InTx(db, func(_ database.Store, ftx forkdb.Store) error {
		if _, err := ftx.LockChatStagedFileUpload(ctx, forkdb.LockChatStagedFileUploadParams{ChatID: chatID, UploadID: uploadID}); err != nil {
			return xerrors.Errorf("lock staged upload: %w", err)
		}
		found, err := ftx.GetChatStagedFileByUploadID(ctx, forkdb.GetChatStagedFileByUploadIDParams{ChatID: chatID, UploadID: uploadID})
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return xerrors.Errorf("get staged upload: %w", err)
		case found.State != "uploading" && found.State != "staged":
			return ErrStagedFileUploadSent
		default:
			// The row lock holds the state, so the delete cannot take a
			// file that a message took meanwhile.
			if _, err := ftx.DeleteChatStagedFile(ctx, forkdb.DeleteChatStagedFileParams{ID: found.ID, ChatID: chatID}); err != nil {
				return xerrors.Errorf("delete staged upload: %w", err)
			}
		}
		if _, err := ftx.CancelChatStagedFileUpload(ctx, forkdb.CancelChatStagedFileUploadParams{ChatID: chatID, UploadID: uploadID}); err != nil {
			return xerrors.Errorf("cancel staged upload: %w", err)
		}
		return nil
	}, nil)
}
