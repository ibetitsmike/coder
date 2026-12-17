package coderd

// This file is fork code: it accepts the fork-staged-file message parts of
// the fork-staged-attachments experiment. The send and queued-edit paths
// hand the staged files to chatd, which ties them to the owner message in
// the transaction that stores it.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpapi/httperror"
	"github.com/coder/coder/v2/codersdk"
)

// forkStagedFileInputPart converts a fork-staged-file input part. The file
// must be a staged file of the chat. chatd checks its state when it stores
// the message.
func forkStagedFileInputPart(
	ctx context.Context,
	db database.Store,
	chatID uuid.UUID,
	part codersdk.ChatInputPart,
	fieldName string,
	i int,
) (codersdk.ChatMessagePart, *codersdk.Response) {
	if chatID == uuid.Nil {
		return codersdk.ChatMessagePart{}, &codersdk.Response{
			Message: "Invalid input part.",
			Detail:  fmt.Sprintf("%s[%d].fork-staged-file requires an existing chat.", fieldName, i),
		}
	}
	if part.FileID == uuid.Nil {
		return codersdk.ChatMessagePart{}, &codersdk.Response{
			Message: "Invalid input part.",
			Detail:  fmt.Sprintf("%s[%d].file_id is required for fork-staged-file parts.", fieldName, i),
		}
	}
	fdb, err := forkdb.From(db)
	if err != nil {
		return codersdk.ChatMessagePart{}, &codersdk.Response{
			Message: "Internal error.",
			Detail:  fmt.Sprintf("Failed to retrieve staged file for %s[%d].", fieldName, i),
		}
	}
	file, err := fdb.GetChatStagedFile(ctx, forkdb.GetChatStagedFileParams{ID: part.FileID, ChatID: chatID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || httpapi.Is404Error(err) {
			return codersdk.ChatMessagePart{}, &codersdk.Response{
				Message: "Invalid input part.",
				Detail:  fmt.Sprintf("%s[%d].file_id references a staged file that does not exist in this chat.", fieldName, i),
			}
		}
		return codersdk.ChatMessagePart{}, &codersdk.Response{
			Message: "Internal error.",
			Detail:  fmt.Sprintf("Failed to retrieve staged file for %s[%d].", fieldName, i),
		}
	}
	return codersdk.ChatMessageForkStagedFile(file.ID, file.Name), nil
}

// forkIsStagedFilePart reports whether createChatInputFromParts converts the
// part into a staged file. It matches the type the same way, trimmed and in
// any case, so no staged part gets past the checks below.
func forkIsStagedFilePart(part codersdk.ChatInputPart) bool {
	return strings.ToLower(strings.TrimSpace(string(part.Type))) == string(codersdk.ChatInputPartTypeForkStagedFile)
}

// forkStagedFileIDs returns the staged files that the input parts attach.
// It runs before the parts are converted, so it rejects them while the
// experiment is off before any staged file is read. It rejects a file
// attached twice.
func (api *API) forkStagedFileIDs(content []codersdk.ChatInputPart) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	seen := make(map[uuid.UUID]struct{})
	for _, part := range content {
		if !forkIsStagedFilePart(part) {
			continue
		}
		if !api.Experiments.Enabled(codersdk.ExperimentForkStagedAttachments) {
			return nil, httperror.NewResponseError(http.StatusBadRequest, codersdk.Response{
				Message: "Staged attachments are disabled.",
				Detail:  fmt.Sprintf("The %q experiment is not enabled.", codersdk.ExperimentForkStagedAttachments),
			})
		}
		if _, ok := seen[part.FileID]; ok {
			return nil, httperror.NewResponseError(http.StatusBadRequest, codersdk.Response{
				Message: "Invalid input part.",
				Detail:  "A staged file can be attached only once.",
			})
		}
		seen[part.FileID] = struct{}{}
		ids = append(ids, part.FileID)
	}
	return ids, nil
}

// forkStagedFilesDisabledEditError explains a queued message edit that
// chatd refused because the message holds staged files while the
// experiment is off. The message, its files and their bytes stay as they
// were.
func forkStagedFilesDisabledEditError(err error) error {
	return httperror.WrapResponseError(http.StatusConflict, codersdk.Response{
		Message: "This queued message holds staged attachments and cannot be edited while they are disabled.",
		Detail: fmt.Sprintf("This client cannot show the attachments, so an edit could remove them unseen. "+
			"The message is unchanged. Enable the %q experiment to edit it, or remove it from the queue.", codersdk.ExperimentForkStagedAttachments),
	}, err)
}

// forkRejectStagedFileParts rejects staged files in an edit of a stored
// message, which cannot take new attachments.
func forkRejectStagedFileParts(content []codersdk.ChatInputPart) error {
	for _, part := range content {
		if forkIsStagedFilePart(part) {
			return httperror.NewResponseError(http.StatusBadRequest, codersdk.Response{
				Message: "Invalid input part.",
				Detail:  "An edited message cannot attach staged files. Send them in a new message.",
			})
		}
	}
	return nil
}
