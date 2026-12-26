package chatd

// This file is fork code: it holds the save_chat_file tool of the
// fork-chat-stored-files experiment. The tool copies a chat file into the
// workspace over the agent route of the direct upload, so the agent picks the
// same folder, never replaces a file and leaves none behind after a failure.

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
	"github.com/coder/coder/v2/coderd/x/forkchatfiles"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const saveChatFileToolName = "save_chat_file"

type saveChatFileArgs struct {
	FileID string `json:"file_id" description:"ID of a file that the user attached to this chat or to a parent chat."`
}

type saveChatFileResult struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

func (p *Server) saveChatFileTool(chatID uuid.UUID, getBinding func(context.Context) (workspaceBinding, error)) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		saveChatFileToolName,
		"Save a file that the user attached to the chat into the workspace. "+
			"The result has the absolute path and the size. You cannot choose the folder, so move the file in the shell if you need it elsewhere. "+
			"Nothing is overwritten: a second call saves a second copy, such as name_2.zip.",
		func(ctx context.Context, args saveChatFileArgs, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			fileID, err := uuid.Parse(args.FileID)
			if err != nil {
				return fantasy.NewTextErrorResponse("file_id must be the UUID of a chat file"), nil
			}
			saved, err := p.saveChatFile(ctx, chatID, fileID, getBinding)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return toolJSONResponse(saved), nil
		},
	)
}

// saveChatFile connects first and checks after that, because a connection can
// take long and everything it checks can change meanwhile.
func (p *Server) saveChatFile(ctx context.Context, chatID, fileID uuid.UUID, getBinding func(context.Context) (workspaceBinding, error)) (saveChatFileResult, error) {
	binding, err := getBinding(ctx)
	if err != nil {
		return saveChatFileResult{}, err
	}
	chat, err := p.db.GetChatByID(ctx, chatID)
	if err != nil {
		return saveChatFileResult{}, xerrors.Errorf("get chat: %w", err)
	}
	if !chat.WorkspaceID.Valid || chat.WorkspaceID.UUID != binding.workspaceID {
		return saveChatFileResult{}, xerrors.New("the workspace of this chat changed, and nothing was saved. Try again")
	}
	owner, err := p.chatOwnerSubject(ctx, chat.OwnerID)
	if err != nil {
		return saveChatFileResult{}, err
	}
	//nolint:gocritic // The chat owner's permissions decide on the file and the workspace.
	ownerCtx := dbauthz.As(ctx, owner)
	workspace, err := p.db.GetWorkspaceByID(ownerCtx, binding.workspaceID)
	if err != nil && !httpapi.Is404Error(err) {
		return saveChatFileResult{}, xerrors.Errorf("get workspace: %w", err)
	}
	if err != nil || workspace.Deleted || p.forkMayUpload == nil || !p.forkMayUpload(ownerCtx, workspace) {
		return saveChatFileResult{}, xerrors.New("the owner of this chat may not write files into its workspace")
	}
	info, err := p.savableChatFile(ctx, ownerCtx, chat, fileID)
	if err != nil {
		return saveChatFileResult{}, err
	}
	reader, err := forkchatfiles.NewReader(ownerCtx, p.db, info)
	if err != nil {
		return saveChatFileResult{}, err
	}
	name, err := chatfiles.SanitizeWorkspaceUploadName(info.Name)
	if err != nil {
		name = "attachment"
	}
	saved, err := binding.conn.UploadChatFile(ctx, workspacesdk.UploadChatFileRequest{ChatID: chat.ID.String(), Name: name, Body: reader})
	if agentErr, ok := errors.AsType[*codersdk.Error](err); ok && agentErr.StatusCode() == http.StatusNotFound {
		return saveChatFileResult{}, xerrors.New("the workspace agent does not support chat file uploads. Restart the workspace to update its agent, then try again")
	}
	if err != nil {
		return saveChatFileResult{}, xerrors.Errorf("nothing was saved: %w", err)
	}
	return saveChatFileResult{Path: saved.Path, Name: saved.Name, Size: saved.Size}, nil
}

// savableChatFile returns the file when the owner may read it and chat or one
// of its ancestors links it. A parent names the ID of its file in the prompt
// of a child. Another chat of the owner has no such reason, so its files stay
// out of reach.
func (p *Server) savableChatFile(ctx, ownerCtx context.Context, chat database.Chat, fileID uuid.UUID) (forkdb.GetChatFileInfoRow, error) {
	fdb, err := forkdb.From(p.db)
	if err != nil {
		return forkdb.GetChatFileInfoRow{}, xerrors.Errorf("fork queries: %w", err)
	}
	info, err := fdb.GetChatFileInfo(ownerCtx, fileID)
	if httpapi.Is404Error(err) {
		return info, xerrors.Errorf("chat file %s does not exist. A chat keeps a limited number of files, so it may have been deleted. Ask the user to attach it again", fileID)
	}
	if err != nil {
		return info, xerrors.Errorf("get chat file: %w", err)
	}
	ancestors, err := walkAncestorChatIDs(ctx, p.db, p.nestedSubagentsEnabled(), chat)
	if err != nil {
		return info, err
	}
	for _, id := range append([]string{chat.ID.String()}, ancestors...) {
		files, err := p.db.GetChatFileMetadataByChatID(ownerCtx, uuid.MustParse(id))
		if err != nil {
			return info, xerrors.Errorf("get the files of chat %s: %w", id, err)
		}
		if slices.ContainsFunc(files, func(file database.GetChatFileMetadataByChatIDRow) bool { return file.ID == fileID }) {
			return info, nil
		}
	}
	return info, xerrors.Errorf("chat file %s is not attached to this chat or a parent chat", fileID)
}
