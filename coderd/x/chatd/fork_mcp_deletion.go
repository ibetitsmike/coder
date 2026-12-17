package chatd

// This file is fork code for issue #604. Behind fork-mcp-availability it
// posts a notice on each chat that had selected an MCP server config when an
// admin deletes the config. The delete drops the config's ID from the chats
// without a trace, so the notice tells the user why its tools are gone.

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// forkMCPServerDeletedNotice is the notice for a chat whose server cfg was
// deleted.
func forkMCPServerDeletedNotice(cfg database.MCPServerConfig) string {
	return fmt.Sprintf("An administrator deleted the MCP server `%s`, so its tools are no longer available in this chat.", forkMCPServerLabel(cfg))
}

// ForkNotifyMCPServerDeleted posts the deletion notice of cfg on chats in the
// background. The caller has committed the delete. A chat whose notice fails
// is logged and skipped.
func (p *Server) ForkNotifyMCPServerDeleted(ctx context.Context, cfg database.MCPServerConfig, chats []forkdb.GetChatsByMCPServerConfigIDRow) {
	if !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) || len(chats) == 0 {
		return
	}
	notifyCtx, stop := p.inflightContext(ctx)
	//nolint:gocritic // The notices go to chats of many users.
	notifyCtx = dbauthz.AsChatd(notifyCtx)
	err := p.goInflight(func() {
		defer stop()
		for _, chat := range chats {
			if err := p.postMCPServerDeletedNotice(notifyCtx, cfg, chat); err != nil {
				p.logger.Warn(notifyCtx, "post MCP server deleted notice",
					slog.F("chat_id", chat.ID), slog.F("mcp_server_config_id", cfg.ID), slog.Error(err))
			}
		}
	})
	if err != nil {
		stop()
		p.logger.Error(context.WithoutCancel(ctx), "failed to schedule MCP server deleted notices",
			slog.F("mcp_server_config_id", cfg.ID), slog.Error(err))
	}
}

func (p *Server) postMCPServerDeletedNotice(ctx context.Context, cfg database.MCPServerConfig, chat forkdb.GetChatsByMCPServerConfigIDRow) error {
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText(forkMCPServerDeletedNotice(cfg))})
	if err != nil {
		return xerrors.Errorf("marshal notice: %w", err)
	}
	notice := chatstate.Message{
		Role:           database.ChatMessageRoleSystem,
		Content:        content,
		Visibility:     database.ChatMessageVisibilityUser,
		ModelConfigID:  uuid.NullUUID{UUID: chat.LastModelConfigID, Valid: chat.LastModelConfigID != uuid.Nil},
		ContentVersion: chatprompt.CurrentContentVersion,
	}
	_, err = p.newChatMachine(chat.ID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
		return tx.ForkAppendNotice(notice)
	})
	return err
}
