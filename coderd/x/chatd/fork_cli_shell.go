package chatd

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
)

// forkCLIShell is the server's shell state of the step's workspace. It
// reads only what the server already knows: the chat's binding, the latest
// build of the bound workspace and the agent row the step loaded. It dials
// nothing and runs no probe. A chat with no workspace costs no query, and a
// bound chat costs one.
func (p *Server) forkCLIShell(ctx context.Context, workspace *turnWorkspaceContext) forkCLIShellState {
	chat := workspace.currentChatSnapshot()
	if !chat.WorkspaceID.Valid {
		return forkCLIShellDetached
	}
	// The query skips a deleted workspace, which leaves the chat with no
	// workspace to run in.
	build, err := p.db.GetLatestWorkspaceBuildWithStatusByWorkspaceID(ctx, chat.WorkspaceID.UUID)
	if errors.Is(err, sql.ErrNoRows) {
		return forkCLIShellDetached
	}
	if err != nil {
		p.logger.Warn(ctx, "load the latest build for the shell state",
			slog.F("chat_id", chat.ID), slog.Error(err))
		return forkCLIShellUnknown
	}
	var agent *database.WorkspaceAgent
	if loaded, ok := workspace.loadedAgent(chat.WorkspaceID); ok {
		agent = &loaded
	}
	return forkCLIShellOf(build, agent, p.clock.Now(), p.agentInactiveDisconnectTimeout)
}

// forkCLIShellOf maps the latest build and the bound agent to a shell
// state. A build that has not succeeded, an agent the step could not load
// (nil) and an agent that is not connected are all unknown, so the shell is
// used only when the server last saw it work.
func forkCLIShellOf(
	build database.GetLatestWorkspaceBuildWithStatusByWorkspaceIDRow,
	agent *database.WorkspaceAgent,
	now time.Time,
	inactiveTimeout time.Duration,
) forkCLIShellState {
	if build.JobStatus != database.ProvisionerJobStatusSucceeded {
		return forkCLIShellUnknown
	}
	switch build.Transition {
	case database.WorkspaceTransitionStop:
		return forkCLIShellStopped
	case database.WorkspaceTransitionDelete:
		return forkCLIShellDetached
	case database.WorkspaceTransitionStart:
		if agent != nil && agent.Status(now, inactiveTimeout).Status == database.WorkspaceAgentStatusConnected {
			return forkCLIShellReady
		}
	}
	return forkCLIShellUnknown
}

// loadedAgent returns the agent row the step loaded for workspaceID, without
// a query.
func (c *turnWorkspaceContext) loadedAgent(workspaceID uuid.NullUUID) (database.WorkspaceAgent, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.agentLoaded || !nullUUIDEqual(c.cachedWorkspaceID, workspaceID) {
		return database.WorkspaceAgent{}, false
	}
	return c.agent, true
}
