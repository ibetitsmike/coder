package chatd

// This file is fork code: it decides when a chat uses an existing workspace
// without a question (fork-workspace-reuse), and attaches it.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// WorkspaceReuseRequireConfirmationKey is the site config key of
// codersdk.ChatWorkspaceReusePolicy.
const WorkspaceReuseRequireConfirmationKey = "agents_workspace_reuse_require_confirmation"

// WorkspaceReuseConfirmationRequired reports whether an administrator requires
// a confirmation for every workspace.
func WorkspaceReuseConfirmationRequired(ctx context.Context, db database.Store) (bool, error) {
	//nolint:gocritic // Every user may know the policy, and only the system reads runtime config.
	value, err := db.GetRuntimeConfig(dbauthz.AsSystemRestricted(ctx), WorkspaceReuseRequireConfirmationKey)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, xerrors.Errorf("get workspace reuse policy: %w", err)
	}
	return value != "false", nil
}

// skipWorkspaceConfirmation reports whether the chat may use workspace without
// a question: the chat owner owns it and chose that, no administrator requires
// a confirmation, and a message of the user started the turn. A failed read
// asks. ctx must act as the chat owner.
func (p *Server) skipWorkspaceConfirmation(ctx context.Context, chat database.Chat, workspace codersdk.ChatWorkspaceChoice) bool {
	if workspace.Shared {
		return false
	}
	skip, err := func() (bool, error) {
		fdb, err := forkdb.From(p.db)
		if err != nil {
			return false, err
		}
		if skip, err := fdb.GetUserChatWorkspaceReuseSkipConfirmation(ctx, chat.OwnerID); err != nil || !skip {
			return false, err
		}
		if required, err := WorkspaceReuseConfirmationRequired(ctx, p.db); err != nil || required {
			return false, err
		}
		return p.forkUserStartedTurn(ctx, chat.ID)
	}()
	if err != nil {
		p.logger.Error(ctx, "read workspace reuse settings", slog.F("chat_id", chat.ID), slog.Error(err))
	}
	return skip && err == nil
}

// forkUserStartedTurn reports whether the user wrote the newest message that
// started or steered the current turn. Only the server stamps the origin of a
// part, and a message of an automation, a wake-up, another chat or a plugin has
// another one. A message without an origin, as with fork-versioned-parts off,
// does not count.
func (p *Server) forkUserStartedTurn(ctx context.Context, chatID uuid.UUID) (bool, error) {
	var before int64
	for {
		// Newest first, so only a long turn costs more than one page.
		page, err := p.db.GetChatMessagesByChatIDDescPaginated(ctx, database.GetChatMessagesByChatIDDescPaginatedParams{ChatID: chatID, BeforeID: before})
		if err != nil || len(page) == 0 {
			return false, err
		}
		for i := range page {
			if lastUserPromptIndex(page[i:i+1]) == 0 {
				return forkUserWrote(page[i])
			}
		}
		before = page[len(page)-1].ID
	}
}

func forkUserWrote(message database.ChatMessage) (bool, error) {
	parts, err := chatprompt.ParseContent(message)
	if err != nil {
		return false, xerrors.Errorf("parse the message of the turn: %w", err)
	}
	texts := slices.DeleteFunc(parts, func(part codersdk.ChatMessagePart) bool { return part.Type != codersdk.ChatMessagePartTypeText })
	return len(texts) > 0 && !slices.ContainsFunc(texts, func(part codersdk.ChatMessagePart) bool {
		return part.PartOrigin() != codersdk.ChatPartOriginUser
	}), nil
}

// attachWorkspace binds the chat to workspace under the row lock of the chat.
func (p *Server) attachWorkspace(ctx context.Context, chatID uuid.UUID, workspace codersdk.ChatWorkspaceChoice) (updated database.Chat, err error) {
	err = p.db.InTx(func(tx database.Store) error {
		chat, err := tx.GetChatByIDForUpdate(ctx, chatID)
		if err != nil {
			return err
		}
		updated, err = p.bindRequestedWorkspace(ctx, tx, chat, workspace)
		return err
	}, nil)
	return updated, err
}

// forkWorkspaceAttached reports whether result is the stored result of a
// request_workspace call that attached the workspace, so the turn goes on. The
// server writes the outcome, and result must come from a call that it ran.
func forkWorkspaceAttached(tool string, result json.RawMessage) bool {
	var got requestWorkspaceResult
	return tool == requestWorkspaceToolName && json.Unmarshal(result, &got) == nil && got.Outcome == workspaceRequestAttached
}

// forkWorkspacePauses is forkWorkspaceAttached for a bash call. It reads the
// journal, where only the server writes, and not the output of the command.
func forkWorkspacePauses(pause forkCLIControlPause, call forkdb.ChatNestedCall) bool {
	var result forkclitool.CallResult
	if json.Unmarshal(call.Result.RawMessage, &result) != nil {
		return true
	}
	for _, content := range result.Content {
		if forkWorkspaceAttached(pause.invocation.Tool, content.JSON) || forkWorkspaceAttached(pause.invocation.Tool, json.RawMessage(content.Text)) {
			return false
		}
	}
	return true
}
