package chatd

// This file checks an ACP launch against its workspace before the chat
// exists (#614).

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/agentselect"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// maxACPLaunchDirectoryBytes is the longest path that Linux takes.
const maxACPLaunchDirectoryBytes = 4096

// PrepareACPLaunch refuses the launch of opts with an ACPLaunchError when the
// workspace cannot run it now. Otherwise it returns opts bound to the
// workspace agent that it checked, so the new chat pins the harnesses of that
// agent, and with a working directory. It returns opts without a launch as
// they are. ctx must carry the chat owner.
func (p *Server) PrepareACPLaunch(ctx context.Context, opts CreateOptions) (CreateOptions, error) {
	if opts.ACPLaunch == nil {
		return opts, nil
	}
	if err := opts.ACPLaunch.validate(opts); err != nil {
		return CreateOptions{}, err
	}
	state, err := p.db.GetLatestWorkspaceBuildWithStatusByWorkspaceID(ctx, opts.WorkspaceID.UUID)
	if errors.Is(err, sql.ErrNoRows) {
		return CreateOptions{}, &ACPLaunchError{Reason: "The workspace is deleted."}
	}
	if err != nil {
		return CreateOptions{}, xerrors.Errorf("get the workspace state for an ACP launch: %w", err)
	}
	switch forkCLIShellOf(state, uuid.NullUUID{}) {
	case forkCLIShellReady:
	case forkCLIShellBuilding:
		return CreateOptions{}, acpLaunchNotReady("The workspace is still building. Wait until it runs, then send the request again.")
	default:
		return CreateOptions{}, acpLaunchNotReady("The workspace does not run. Start it, then send the request again.")
	}
	build, err := p.db.GetLatestWorkspaceBuildByWorkspaceID(ctx, opts.WorkspaceID.UUID)
	if err != nil {
		return CreateOptions{}, xerrors.Errorf("get the build for an ACP launch: %w", err)
	}
	agents, err := p.db.GetWorkspaceAgentsInLatestBuildByWorkspaceID(ctx, opts.WorkspaceID.UUID)
	if err != nil {
		return CreateOptions{}, xerrors.Errorf("get the agents for an ACP launch: %w", err)
	}
	agent, err := agentselect.FindChatAgent(agents)
	if err != nil {
		return CreateOptions{}, &ACPLaunchError{Reason: fmt.Sprintf("The workspace has no agent for the chat: %s.", err)}
	}
	if err := p.acpLaunchAgentReady(agent); err != nil {
		return CreateOptions{}, err
	}
	launch := *opts.ACPLaunch
	launch.WorkingDirectory = cmp.Or(strings.TrimSpace(launch.WorkingDirectory), agent.ExpandedDirectory)
	if !path.IsAbs(launch.WorkingDirectory) && !isWindowsAbs(launch.WorkingDirectory) || len(launch.WorkingDirectory) > maxACPLaunchDirectoryBytes {
		return CreateOptions{}, &ACPLaunchError{Reason: fmt.Sprintf("The working directory must be an absolute path of at most %d bytes.", maxACPLaunchDirectoryBytes)}
	}
	if err := p.checkACPLaunchHarness(ctx, agent.ID, launch); err != nil {
		return CreateOptions{}, err
	}
	opts.ACPLaunch = &launch
	opts.BuildID = uuid.NullUUID{UUID: build.ID, Valid: true}
	opts.AgentID = uuid.NullUUID{UUID: agent.ID, Valid: true}
	return opts, nil
}

func acpLaunchNotReady(reason string) error {
	return &ACPLaunchError{Reason: reason, NotReady: true}
}

// acpLaunchAgentReady refuses an agent that is offline or that still starts.
// Startup scripts that failed do not matter, as for every other tool.
func (p *Server) acpLaunchAgentReady(agent database.WorkspaceAgent) error {
	if status := agent.Status(p.clock.Now(), p.agentInactiveDisconnectTimeout).Status; status != database.WorkspaceAgentStatusConnected {
		return acpLaunchNotReady(fmt.Sprintf("The workspace agent is not connected (%s). Wait until it connects or restart the workspace, then send the request again.", status))
	}
	switch agent.LifecycleState {
	case database.WorkspaceAgentLifecycleStateReady, database.WorkspaceAgentLifecycleStateStartError, database.WorkspaceAgentLifecycleStateStartTimeout:
		return nil
	case database.WorkspaceAgentLifecycleStateCreated, database.WorkspaceAgentLifecycleStateStarting:
		return acpLaunchNotReady("The startup scripts of the workspace still run. Wait until they finish, then send the request again.")
	default:
		return acpLaunchNotReady("The workspace is shutting down. Start it, then send the request again.")
	}
}

// checkACPLaunchHarness refuses a launch whose harness the agent did not
// report as usable, or whose configuration the harness does not offer. The
// agent reports no disabled harness, so that one looks unknown.
func (p *Server) checkACPLaunchHarness(ctx context.Context, agentID uuid.UUID, launch ACPLaunch) error {
	_, _, reported, err := latestAgentSnapshot(ctx, p.db, agentID)
	if err != nil {
		return err
	}
	if !reported {
		return acpLaunchNotReady("The workspace agent has not reported its ACP agents yet. Wait a few seconds, then send the request again.")
	}
	rows, err := p.db.ListWorkspaceAgentContextResources(ctx, agentID)
	if err != nil {
		return xerrors.Errorf("list the ACP agents of the workspace: %w", err)
	}
	resources := make([]database.ChatContextResource, 0, len(rows))
	broken := ""
	for _, row := range rows {
		resources = append(resources, database.ChatContextResource{BodyKind: row.BodyKind, Body: row.Body, Status: row.Status})
		if row.BodyKind == database.WorkspaceAgentContextBodyKindAcpHarness && row.Source == launch.HarnessID && row.Status != database.WorkspaceAgentContextResourceStatusOk {
			broken = row.Error
		}
	}
	harnesses := acpHarnessesFromResources(resources)
	i := slices.IndexFunc(harnesses, func(h workspacesdk.ACPHarness) bool { return h.Slug == launch.HarnessID })
	if i >= 0 {
		if err := validateACPConfig(harnesses[i], launch.Config); err != nil {
			return &ACPLaunchError{Reason: fmt.Sprintf("The ACP agent %q refuses the configuration: %s.", launch.HarnessID, err)}
		}
		return nil
	}
	usable := "The workspace has no usable ACP agent."
	if len(harnesses) > 0 {
		ids := make([]string, 0, len(harnesses))
		for _, harness := range harnesses {
			ids = append(ids, harness.Slug)
		}
		usable = fmt.Sprintf("Usable agents: %s.", strings.Join(ids, ", "))
	}
	if broken != "" {
		return &ACPLaunchError{Reason: fmt.Sprintf("The ACP agent %q does not work: %s. %s", launch.HarnessID, broken, usable)}
	}
	return &ACPLaunchError{Reason: fmt.Sprintf("The ACP agent %q is unknown or turned off. %s", launch.HarnessID, usable)}
}

// keepsACPTools reports whether a chat that starts as agent has the ACP
// tools, which a nil agent has.
func (agent *RootAgent) keepsACPTools() bool {
	if agent == nil {
		return true
	}
	if agent.mode.Valid {
		return false
	}
	if !agent.toolPolicy.Valid {
		return true
	}
	var policy customAgentToolPolicy
	// The names of the tools do not depend on the harness.
	tools := newACPTools(acpToolset{harnesses: make([]workspacesdk.ACPHarness, 1)})
	return json.Unmarshal(agent.toolPolicy.RawMessage, &policy) == nil && policy.keepsACPTools(tools)
}
