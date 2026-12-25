package chatd

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// This file is fork code: it stores the file of a tool call under an ID
// derived from the call, so a replay after a server stop finds the file
// that the first run stored.

// forkAttachmentFileID is the ID of the file that the native tool call of
// ctx stores from source. It is false without a stable tool call ID, and
// then each run stores its own file.
//
// The source keeps the files of one call apart. The computer tool names each
// screenshot by its time, so a replay stores the new screenshot, which is
// the one that the model gets.
func forkAttachmentFileID(ctx context.Context, chatID uuid.UUID, source string) (uuid.UUID, bool) {
	toolCallID, ok := workspacesdk.ToolCallIDFromContext(ctx)
	if !ok || toolCallID == uuid.Nil {
		return uuid.Nil, false
	}
	return uuid.NewSHA1(forkCLIFileNamespace, fmt.Appendf(nil, "native:%s/%s/%s", chatID, toolCallID, source)), true
}

// forkStoreAttachmentOnce stores a file of a native tool call under id, and
// returns the stored file, which a previous run of the call may have stored.
func (p *Server) forkStoreAttachmentOnce(ctx context.Context, id uuid.UUID, chat database.Chat, name, mediaType string, data []byte) (chattool.AttachmentMetadata, error) {
	file, err := p.forkStoreFileOnce(ctx, id, chat, name, mediaType, data)
	if err != nil {
		return chattool.AttachmentMetadata{}, err
	}
	return forkAttachmentMetadata(file), nil
}

func forkAttachmentMetadata(file database.ChatFile) chattool.AttachmentMetadata {
	return chattool.AttachmentMetadata{FileID: file.ID, MediaType: file.Mimetype, Name: file.Name, Size: len(file.Data)}
}

// forkStoreFileOnce stores data under id and links it to chat in one
// transaction. A file that already has the ID is kept with its first
// content, because the user may have seen it, and an existing link takes no
// second slot of the attachment limit. The file must have the owner of the
// chat and the organization of its workspace, as a new one gets.
func (p *Server) forkStoreFileOnce(ctx context.Context, id uuid.UUID, chat database.Chat, name, mediaType string, data []byte) (database.ChatFile, error) {
	var file database.ChatFile
	err := forkdb.InTx(p.db, func(tx database.Store, ftx forkdb.Store) error {
		ws, err := tx.GetWorkspaceByID(ctx, chat.WorkspaceID.UUID)
		if err != nil {
			return xerrors.Errorf("resolve workspace: %w", err)
		}
		// A run at the same time waits here until the first one commits.
		if _, err := ftx.InsertChatFileIfAbsent(ctx, forkdb.InsertChatFileIfAbsentParams{
			ID:             id,
			OwnerID:        chat.OwnerID,
			OrganizationID: ws.OrganizationID,
			Name:           name,
			Mimetype:       mediaType,
			Data:           data,
		}); err != nil {
			return xerrors.Errorf("insert chat file: %w", err)
		}
		file, err = tx.GetChatFileByID(ctx, id)
		if err != nil {
			return xerrors.Errorf("read chat file: %w", err)
		}
		if file.OwnerID != chat.OwnerID || file.OrganizationID != ws.OrganizationID {
			return chatstate.ErrChatFileUnavailable
		}
		// A file linked to another chat fails here, so it is never reused.
		return chatstate.LinkFiles(ctx, tx, chat.ID, []uuid.UUID{id}, p.chatLimits.MaxAttachmentsPerChat)
	}, database.DefaultTXOptions().WithID("fork_store_file_once"))
	if err != nil {
		return database.ChatFile{}, err
	}
	return file, nil
}
