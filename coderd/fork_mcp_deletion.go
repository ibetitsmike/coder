package coderd

import (
	"context"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// forkChatsOfMCPServer is fork code for issue #604. It returns the chats to
// tell about the delete of an MCP server config, or none unless
// fork-mcp-availability is on and the chat daemon runs. It reads them in tx,
// before the delete trigger removes the config's ID from them.
func (api *API) forkChatsOfMCPServer(ctx context.Context, tx database.Store, configID uuid.UUID) ([]uuid.UUID, error) {
	if api.chatDaemon == nil || !api.Experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return nil, nil
	}
	fdb, err := forkdb.From(tx)
	if err != nil {
		return nil, xerrors.Errorf("fork queries: %w", err)
	}
	//nolint:gocritic // The chats belong to many users; only their IDs leave this call.
	chatIDs, err := fdb.GetChatIDsByMCPServerConfigID(dbauthz.AsSystemRestricted(ctx), configID)
	if err != nil {
		return nil, xerrors.Errorf("get chats of MCP server config: %w", err)
	}
	return chatIDs, nil
}
