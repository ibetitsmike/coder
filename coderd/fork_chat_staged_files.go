package coderd

import (
	"context"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// forkChatStagedFileTarget returns the agent that receives the staged files
// of chat. It applies the checks of postChatWorkspaceFile as the chat owner:
// the owner must have SSH on the workspace, the latest build must be running
// and the chat agent must be connected. Only a lost permission, a suspended or
// deleted owner or a deleted workspace returns chatd.ErrStagedFileAccessDenied. Every
// other failure leaves the files for a later pass.
func (api *API) forkChatStagedFileTarget(ctx context.Context, chat database.Chat) (uuid.UUID, error) {
	if !chat.WorkspaceID.Valid {
		return uuid.Nil, xerrors.New("the chat has no workspace")
	}
	// The roles of a deleted user stay in place, so its subject alone could
	// still pass the checks below.
	//nolint:gocritic // The deliverer reads the chat owner to act as it.
	ownerRow, err := api.Database.GetUserByID(dbauthz.AsSystemRestricted(ctx), chat.OwnerID)
	if err != nil {
		return uuid.Nil, xerrors.Errorf("read chat owner: %w", err)
	}
	if ownerRow.Deleted {
		return uuid.Nil, xerrors.Errorf("chat owner was deleted: %w", chatd.ErrStagedFileAccessDenied)
	}
	owner, status, err := httpmw.UserRBACSubject(ctx, api.Database, chat.OwnerID, rbac.ScopeAll)
	if err != nil {
		return uuid.Nil, xerrors.Errorf("load chat owner authorization: %w", err)
	}
	if status != database.UserStatusActive {
		return uuid.Nil, xerrors.Errorf("chat owner is %s: %w", status, chatd.ErrStagedFileAccessDenied)
	}
	ctx = dbauthz.As(ctx, owner)

	workspace, err := api.Database.GetWorkspaceByID(ctx, chat.WorkspaceID.UUID)
	if httpapi.Is404Error(err) {
		return uuid.Nil, xerrors.Errorf("read workspace: %w", chatd.ErrStagedFileAccessDenied)
	}
	if err != nil {
		return uuid.Nil, xerrors.Errorf("read workspace: %w", err)
	}
	if err := api.Authorizer.Authorize(ctx, owner, policy.ActionSSH, workspace.RBACObject()); err != nil {
		return uuid.Nil, xerrors.Errorf("ssh to workspace: %w", chatd.ErrStagedFileAccessDenied)
	}
	if workspace.Deleted {
		return uuid.Nil, xerrors.Errorf("workspace was deleted: %w", chatd.ErrStagedFileAccessDenied)
	}

	build, err := api.Database.GetLatestWorkspaceBuildByWorkspaceID(ctx, workspace.ID)
	if err != nil {
		return uuid.Nil, xerrors.Errorf("read latest build: %w", err)
	}
	job, err := api.Database.GetProvisionerJobByID(ctx, build.JobID)
	if err != nil {
		return uuid.Nil, xerrors.Errorf("read build job: %w", err)
	}
	workspaceStatus := codersdk.ConvertWorkspaceStatus(
		codersdk.ProvisionerJobStatus(job.JobStatus),
		codersdk.WorkspaceTransition(build.Transition),
	)
	if workspaceStatus != codersdk.WorkspaceStatusRunning {
		return uuid.Nil, xerrors.Errorf("workspace is %s", workspaceStatus)
	}

	agents, err := api.Database.GetWorkspaceAgentsInLatestBuildByWorkspaceID(ctx, workspace.ID)
	if err != nil {
		return uuid.Nil, xerrors.Errorf("read workspace agents: %w", err)
	}
	if len(agents) == 0 {
		return uuid.Nil, xerrors.New("workspace has no agents")
	}
	agent, err := chatWorkspaceUploadAgent(chat, agents)
	if err != nil {
		return uuid.Nil, xerrors.Errorf("select chat agent: %w", err)
	}
	if agentStatus := agent.Status(dbtime.Now(), api.AgentInactiveDisconnectTimeout); agentStatus.Status != database.WorkspaceAgentStatusConnected {
		return uuid.Nil, xerrors.Errorf("agent is %s", agentStatus.Status)
	}
	return agent.ID, nil
}
