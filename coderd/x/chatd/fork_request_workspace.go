package chatd

// This file is fork code: it holds the request_workspace tool of the
// fork-workspace-reuse experiment and the answer of the user. The request
// waits in the row that also holds the question of a child agent, so a chat
// has one at most, and the next message of the user retires it.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

const requestWorkspaceToolName = "request_workspace"

// forkWorkspaceReuseNote is guidance for a turn that has both tools and no
// workspace. The chat looks only for a workspace that someone named, because a
// request ends the turn and would stop a chat that no user watches.
const forkWorkspaceReuseNote = "This chat has no workspace. When the user or the project instructions name an existing one, " +
	"run `coder tool list_workspaces --query <name>` before you look for a template or create a workspace, and follow its next_step. " +
	"A name in the project instructions is a preference, not the user's approval: request_workspace asks the user. " +
	"When this chat cannot use the named workspace, tell the user, and do not create a workspace in its place unless they then ask for one."

var (
	// ErrWorkspaceRequestNotPending refuses an answer to a request that was
	// answered, replaced or retired, or whose turn still runs.
	ErrWorkspaceRequestNotPending = xerrors.New("the workspace request is not pending")
	// ErrWorkspaceRequestRefused refuses an approval when the chat cannot use
	// the workspace any more. It does not say why.
	ErrWorkspaceRequestRefused = xerrors.New("the chat cannot use the requested workspace")
)

type requestWorkspaceArgs struct {
	WorkspaceID string `json:"workspace_id" description:"The id of a workspace in the result of list_workspaces."`
	Name        string `json:"name" description:"The owner and name of the same workspace, as owner/name."`
}

// workspaceRequest is the one element of the stored question.
type workspaceRequest struct {
	Workspace codersdk.ChatWorkspaceChoice `json:"workspace"`
}

func (p *Server) requestWorkspaceTool(chat database.Chat) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		requestWorkspaceToolName,
		"Ask the user to let this chat use an existing workspace that "+listWorkspacesToolName+" returned. "+
			"The user sees the workspace and approves or declines. "+
			"Your turn ends after the call, and the answer arrives as your next user message. "+
			"Only an approval changes the workspace of the chat. A chat that has a workspace cannot ask for another one.",
		func(ctx context.Context, args requestWorkspaceArgs, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			request, err := p.requestWorkspace(ctx, chat, args, call.ID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return toolJSONResponse(map[string]any{
				"workspace": request.Workspace,
				"status":    "The user sees the request. Your turn ends now, and the answer arrives as your next user message.",
			}), nil
		},
	)
}

func (p *Server) requestWorkspace(ctx context.Context, chat database.Chat, args requestWorkspaceArgs, callID string) (workspaceRequest, error) {
	id, err := uuid.Parse(args.WorkspaceID)
	if err != nil {
		return workspaceRequest{}, xerrors.New("workspace_id must be the id of a workspace in the result of list_workspaces")
	}
	owner, err := p.chatOwnerSubject(ctx, chat.OwnerID)
	if err != nil {
		return workspaceRequest{}, err
	}
	//nolint:gocritic // The chat owner's permissions decide what the chat can use.
	ownerCtx := dbauthz.As(ctx, owner)
	bound, err := boundWorkspace(ownerCtx, p.db, chat.ID)
	if err != nil {
		return workspaceRequest{}, err
	}
	if bound.Valid {
		return workspaceRequest{}, xerrors.New(forkWorkspaceNextBound)
	}
	workspace, ok, err := p.usableWorkspace(ownerCtx, p.db, chat, id)
	if err != nil {
		return workspaceRequest{}, err
	}
	if !ok || !strings.EqualFold(workspace.Owner+"/"+workspace.Name, args.Name) {
		return workspaceRequest{}, xerrors.New("this chat can use no workspace with this workspace_id and name; call list_workspaces and pass the id and owner/name of one result")
	}
	request := workspaceRequest{Workspace: workspace}
	question, err := json.Marshal([]workspaceRequest{request})
	if err != nil {
		return workspaceRequest{}, xerrors.Errorf("encode the request: %w", err)
	}
	if err := p.recordDescendantQuestion(ctx, chat.ID, callID, question, false); err != nil {
		p.logger.Error(ctx, "record workspace request", slog.F("chat_id", chat.ID), slog.Error(err))
		return workspaceRequest{}, xerrors.New("the request could not be stored; try again")
	}
	return request, nil
}

// usableWorkspace returns the workspace id when the rules let chat use it.
// ctx must act as the chat owner.
func (p *Server) usableWorkspace(ctx context.Context, db database.Store, chat database.Chat, id uuid.UUID) (codersdk.ChatWorkspaceChoice, bool, error) {
	found, _, err := p.forkWorkspaceCandidates(ctx, db, chat, database.GetWorkspacesParams{WorkspaceIds: []uuid.UUID{id}})
	if err != nil || len(found) == 0 || !found[0].usable {
		return codersdk.ChatWorkspaceChoice{}, false, err
	}
	return found[0].listed(chat), true, nil
}

// AnswerWorkspaceRequest answers the pending request of the chat. ctx must act
// as the chat owner. An approval checks every rule again under the row
// lock of the chat and binds the workspace in the transaction that sends the
// answer, so a failure changes nothing and sends nothing.
func (p *Server) AnswerWorkspaceRequest(ctx context.Context, chat database.Chat, answer codersdk.ChatWorkspaceRequestAnswer) error {
	text := "I decline the request."
	if answer.Approve {
		text = "I approve the request. The requested workspace is now the workspace of this chat."
	}
	_, err := p.SendMessage(ctx, SendMessageOptions{
		ChatID:       chat.ID,
		CreatedBy:    chat.OwnerID,
		Content:      []codersdk.ChatMessagePart{codersdk.ChatMessageText(chatstate.QuestionAnswerPrefix + answer.ToolCallID + ":\n" + text)},
		BusyBehavior: SendMessageBusyBehaviorQueue,
		BeforeSend: func(store database.Store, snapshot *chatstate.ChatSnapshot) error {
			request, err := pendingWorkspaceRequest(ctx, store, snapshot.Chat)
			if err == nil && request.ToolCallID != answer.ToolCallID {
				err = ErrWorkspaceRequestNotPending
			}
			if err != nil || !answer.Approve {
				return err
			}
			return p.bindRequestedWorkspace(ctx, store, snapshot.Chat, request.Workspace)
		},
	})
	return err
}

// PendingWorkspaceRequest returns the request that waits for the user, or
// ErrWorkspaceRequestNotPending.
func (p *Server) PendingWorkspaceRequest(ctx context.Context, chat database.Chat) (codersdk.ChatWorkspaceRequest, error) {
	return pendingWorkspaceRequest(ctx, p.db, chat)
}

// pendingWorkspaceRequest reads the request that waits for the user. The chat
// must be idle, because a running turn can still create a workspace.
func pendingWorkspaceRequest(ctx context.Context, store database.Store, chat database.Chat) (codersdk.ChatWorkspaceRequest, error) {
	fdb, err := forkdb.From(store)
	if err != nil {
		return codersdk.ChatWorkspaceRequest{}, xerrors.Errorf("fork queries: %w", err)
	}
	question, err := fdb.GetPendingChatDescendantQuestion(ctx, chat.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return codersdk.ChatWorkspaceRequest{}, ErrWorkspaceRequestNotPending
	}
	if err != nil {
		return codersdk.ChatWorkspaceRequest{}, xerrors.Errorf("get pending request: %w", err)
	}
	var requests []workspaceRequest
	if chat.Status != database.ChatStatusWaiting ||
		json.Unmarshal(question.Questions, &requests) != nil || len(requests) != 1 || requests[0].Workspace.ID == uuid.Nil {
		return codersdk.ChatWorkspaceRequest{}, ErrWorkspaceRequestNotPending
	}
	return codersdk.ChatWorkspaceRequest{ToolCallID: question.ToolCallID, Workspace: requests[0].Workspace}, nil
}

func (p *Server) bindRequestedWorkspace(ctx context.Context, store database.Store, chat database.Chat, requested codersdk.ChatWorkspaceChoice) error {
	bound, err := boundWorkspace(ctx, store, chat.ID)
	if err != nil {
		return err
	}
	workspace, ok, err := p.usableWorkspace(ctx, store, chat, requested.ID)
	if err != nil {
		return err
	}
	// The user approved this owner and this name.
	if bound.Valid || !ok || workspace.Owner != requested.Owner || workspace.Name != requested.Name {
		return ErrWorkspaceRequestRefused
	}
	_, err = store.UpdateChatWorkspaceBinding(ctx, database.UpdateChatWorkspaceBindingParams{
		ID:          chat.ID,
		WorkspaceID: uuid.NullUUID{UUID: workspace.ID, Valid: true},
		BuildID:     uuid.NullUUID{},
		AgentID:     uuid.NullUUID{},
	})
	if err != nil {
		return xerrors.Errorf("bind workspace: %w", err)
	}
	return nil
}
