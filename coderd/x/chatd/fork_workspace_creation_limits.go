package chatd

// This file holds the workspace creation limits of the fork-runaway-guard
// experiment. No existing row says which chat created a workspace, so each
// creation adds a chat_workspace_creations row in its transaction.

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi/httperror"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

const creationKindWorkspace = "workspace"

var _ httperror.Responder = (*creationLimitError)(nil)

// Response lets create_workspace show the text to the model.
func (e *creationLimitError) Response() (int, codersdk.Response) {
	return http.StatusTooManyRequests, codersdk.Response{Message: e.Error()}
}

// ForkRecordWorkspaceCreation counts workspaceID, which chat creates in tx,
// or refuses it. The caller has bound chat to it in tx, so tx holds the lock
// of the chat's row before it takes the creation lock.
func (p *Server) ForkRecordWorkspaceCreation(ctx context.Context, tx database.Store, chat database.Chat, workspaceID uuid.UUID) error {
	if p == nil || p.creationGuard == nil {
		return nil
	}
	g := p.creationGuard
	if err := tx.AcquireLock(ctx, creationLockID(creationKindWorkspace, chat.OrganizationID, chat.OwnerID)); err != nil {
		return xerrors.Errorf("lock workspace creations: %w", err)
	}
	ftx, err := forkdb.From(tx)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	settings, err := organizationRunawaySettings(ctx, tx, chat.OrganizationID)
	if err != nil {
		return err
	}
	limits := creationLimits{perRootChat: settings.MaxWorkspacesPerRootChat, perUser: settings.MaxWorkspacesPerUser}
	rootChatID := subagentRootChatID(chat)
	hit, err := ftx.GetChatWorkspaceCreationLimitHit(ctx, forkdb.GetChatWorkspaceCreationLimitHitParams{
		OrganizationID: chat.OrganizationID,
		OwnerID:        chat.OwnerID,
		RootChatID:     rootChatID,
		PerRootChat:    limits.perRootChat,
		PerUser:        limits.perUser,
	})
	if err := g.limitError(creationKindWorkspace, limits, hit.Scope, hit.CreatedAt, err); err != nil {
		return err
	}
	if err := ftx.InsertChatWorkspaceCreation(ctx, forkdb.InsertChatWorkspaceCreationParams{
		WorkspaceID:    workspaceID,
		OrganizationID: chat.OrganizationID,
		OwnerID:        chat.OwnerID,
		RootChatID:     rootChatID,
	}); err != nil {
		return xerrors.Errorf("record workspace creation: %w", err)
	}
	return nil
}

// catchCreationLimit is create, but also stores the spawn error of a creation
// limit in limited, because create_workspace returns only its text.
func catchCreationLimit(create chattool.CreateWorkspaceFn, limited *error) chattool.CreateWorkspaceFn {
	return func(ctx context.Context, ownerID, chatID uuid.UUID, req codersdk.CreateWorkspaceRequest) (codersdk.Workspace, database.Chat, error) {
		workspace, chat, err := create(ctx, ownerID, chatID, req)
		if limit, ok := errors.AsType[*creationLimitError](err); ok {
			*limited = forkSpawnFailure(spawnCreationLimit, "isolation", &limit.limit, limit)
		}
		return workspace, chat, err
	}
}
