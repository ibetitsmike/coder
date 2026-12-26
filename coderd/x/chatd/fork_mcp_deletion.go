package chatd

// This file is fork code for issue #604. Behind fork-mcp-availability it
// tells each chat that selected an MCP server when an admin deletes the
// server's config. The delete removes the config's ID from the chats, so
// nothing else tells the user why the tools are gone.

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

const forkMCPDeletionRetryInterval = 10 * time.Second

var errForkChatInTurn = xerrors.New("the chat is in a turn")

// ForkNotifyMCPServerDeleted posts the deletion notice of cfg on chatIDs in
// the background. The caller has committed the delete. A chat in a turn gets
// its notice after the turn. A notice that fails is logged and skipped.
func (p *Server) ForkNotifyMCPServerDeleted(ctx context.Context, cfg database.MCPServerConfig, chatIDs []uuid.UUID) {
	logger := p.logger.With(slog.F("mcp_server_config_id", cfg.ID))
	notifyCtx, stop := p.inflightContext(ctx)
	//nolint:gocritic // The notices go to chats of many users.
	notifyCtx = dbauthz.AsChatd(notifyCtx)
	if err := p.goInflight(func() {
		defer stop()
		p.postMCPServerDeletedNotices(notifyCtx, logger, cfg, slices.Clone(chatIDs))
	}); err != nil {
		stop()
		logger.Error(context.WithoutCancel(ctx), "failed to schedule MCP server deleted notices", slog.Error(err))
	}
}

func (p *Server) postMCPServerDeletedNotices(ctx context.Context, logger slog.Logger, cfg database.MCPServerConfig, chatIDs []uuid.UUID) {
	for {
		chatIDs = slices.DeleteFunc(chatIDs, func(chatID uuid.UUID) bool {
			err := p.postMCPServerDeletedNotice(ctx, cfg, chatID)
			if xerrors.Is(err, errForkChatInTurn) {
				return false
			}
			if err != nil {
				logger.Warn(ctx, "post MCP server deleted notice", slog.F("chat_id", chatID), slog.Error(err))
			}
			return true
		})
		if len(chatIDs) == 0 {
			return
		}
		timer := p.clock.NewTimer(forkMCPDeletionRetryInterval, "chatd", "mcp-deletion-notice")
		select {
		case <-ctx.Done():
			timer.Stop()
			logger.Warn(ctx, "server stopped before the MCP server deleted notices were posted", slog.F("chat_ids", chatIDs))
			return
		case <-timer.C:
		}
	}
}

// postMCPServerDeletedNotice posts the notice on one chat, unless the chat
// was archived since the delete. It returns errForkChatInTurn for a chat in
// a turn, because a new message would cancel the turn's work and restart it.
func (p *Server) postMCPServerDeletedNotice(ctx context.Context, cfg database.MCPServerConfig, chatID uuid.UUID) error {
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText(fmt.Sprintf(
		"An administrator deleted the MCP server `%s`, so its tools are no longer available in this chat.", forkMCPServerLabel(cfg)))})
	if err != nil {
		return xerrors.Errorf("marshal notice: %w", err)
	}
	_, err = p.newChatMachine(chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, snapshot *chatstate.ChatSnapshot) error {
		chat := snapshot.Chat
		if chat.Archived {
			return nil
		}
		switch chat.Status {
		case database.ChatStatusRunning, database.ChatStatusInterrupting, database.ChatStatusRequiresAction:
			return errForkChatInTurn
		}
		return tx.ForkAppendNotice(chatstate.Message{
			Role:           database.ChatMessageRoleSystem,
			Content:        content,
			Visibility:     database.ChatMessageVisibilityUser,
			ModelConfigID:  uuid.NullUUID{UUID: chat.LastModelConfigID, Valid: chat.LastModelConfigID != uuid.Nil},
			ContentVersion: chatprompt.CurrentContentVersion,
		})
	})
	return err
}
