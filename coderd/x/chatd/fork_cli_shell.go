package chatd

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
)

// forkCLIShell is the server's shell state of the step's workspace. It
// reads only the chat's binding and the latest build of the bound
// workspace. It dials nothing and runs no probe, so a ready state only
// means the server expects a shell. The connection decides the rest, with
// the errors native tools give. A chat with no workspace costs no query,
// and a bound chat costs one. A failed read fails the step, which retries.
func (p *Server) forkCLIShell(ctx context.Context, workspace *turnWorkspaceContext) (forkCLIShellState, error) {
	chat := workspace.currentChatSnapshot()
	if !chat.WorkspaceID.Valid {
		return forkCLIShellDetached, nil
	}
	// The query skips a deleted workspace, which leaves the chat with no
	// workspace to run in.
	build, err := p.db.GetLatestWorkspaceBuildWithStatusByWorkspaceID(ctx, chat.WorkspaceID.UUID)
	if errors.Is(err, sql.ErrNoRows) {
		return forkCLIShellDetached, nil
	}
	if err != nil {
		return forkCLIShellUnknown, xerrors.Errorf("load the latest build for the shell state: %w", err)
	}
	return forkCLIShellOf(build, chat.AgentID), nil
}

// forkCLIAgentOS is the operating system of the agent row the turn loaded
// for the chat's current workspace, or "" when the turn has not loaded it.
// It reads only the turn's cache, so it costs no query and dials nothing.
func (c *turnWorkspaceContext) forkCLIAgentOS() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.agentLoaded || !nullUUIDEqual(c.cachedWorkspaceID, c.currentChatSnapshot().WorkspaceID) {
		return ""
	}
	return c.agent.OperatingSystem
}

// forkCLIShellOf maps the latest build to a shell state. A succeeded start
// is ready whatever the agent row says. A failed or canceled build is ready
// when the chat is bound to an agent, because native tools still dial that
// agent, and failed otherwise.
func forkCLIShellOf(build database.GetLatestWorkspaceBuildWithStatusByWorkspaceIDRow, agentID uuid.NullUUID) forkCLIShellState {
	switch build.JobStatus {
	case database.ProvisionerJobStatusSucceeded:
		switch build.Transition {
		case database.WorkspaceTransitionStart:
			return forkCLIShellReady
		case database.WorkspaceTransitionStop:
			return forkCLIShellStopped
		case database.WorkspaceTransitionDelete:
			return forkCLIShellDetached
		}
	case database.ProvisionerJobStatusPending, database.ProvisionerJobStatusRunning, database.ProvisionerJobStatusCanceling:
		return forkCLIShellBuilding
	case database.ProvisionerJobStatusFailed, database.ProvisionerJobStatusCanceled:
		if agentID.Valid {
			return forkCLIShellReady
		}
		return forkCLIShellBuildFailed
	}
	return forkCLIShellUnknown
}
