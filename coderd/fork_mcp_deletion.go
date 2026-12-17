package coderd

// This file is fork code for issue #604. Behind fork-mcp-availability it
// finds the chats that selected an MCP server config before the config is
// deleted, and tells them once the delete commits.

import (
	"context"

	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// forkMCPServerDeletion carries the chats of one MCP server config delete
// from the transaction to the response.
type forkMCPServerDeletion struct {
	api   *API
	chats []forkdb.GetChatsByMCPServerConfigIDRow
}

func (api *API) forkMCPServerDeletion() *forkMCPServerDeletion {
	return &forkMCPServerDeletion{api: api}
}

// collect reads the chats that selected the config in tx, before the delete
// trigger removes its ID from them. An error before the query only loses the
// notices, so it is logged. A failed query aborts tx, so the delete fails
// with it and the admin can retry.
func (d *forkMCPServerDeletion) collect(ctx context.Context, tx database.Store, configID uuid.UUID) {
	d.chats = nil
	if d.api.chatDaemon == nil || !d.api.Experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return
	}
	ftx, err := forkdb.From(tx)
	if err == nil {
		//nolint:gocritic // The chats belong to many users; only their IDs leave this call.
		d.chats, err = ftx.GetChatsByMCPServerConfigID(dbauthz.AsSystemRestricted(ctx), configID)
	}
	if err != nil {
		d.api.Logger.Warn(ctx, "list chats of deleted MCP server config",
			slog.F("mcp_server_config_id", configID), slog.Error(err))
	}
}

// notify posts the deletion notice on the collected chats.
func (d *forkMCPServerDeletion) notify(ctx context.Context, cfg database.MCPServerConfig) {
	if d.api.chatDaemon == nil {
		return
	}
	d.api.chatDaemon.ForkNotifyMCPServerDeleted(ctx, cfg, d.chats)
}
