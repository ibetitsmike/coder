package chatd

// This file is fork code: it lets a chat find the existing workspaces it may
// use instead of creating one, behind the fork-workspace-reuse experiment.
// The eligibility rules live in chattool.WorkspaceReuse.

import (
	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
)

// forkWorkspaceReuse returns the eligibility rules for chat. The project
// template rules apply when fork-project-templates is on too.
func (p *Server) forkWorkspaceReuse(chat database.Chat) chattool.WorkspaceReuse {
	return chattool.WorkspaceReuse{
		DB:             p.db,
		Authorizer:     p.forkAuthorizer,
		OrganizationID: chat.OrganizationID,
		OwnerID:        chat.OwnerID,
		TemplatePolicy: p.forkProjectTemplatePolicy(chat),
	}
}

// withForkWorkspaceReuse gives a chat that may create a workspace the
// list_workspaces tool, and tells create_workspace to call it first.
func (p *Server) withForkWorkspaceReuse(tools []fantasy.AgentTool, chat database.Chat) []fantasy.AgentTool {
	if p.forkAuthorizer == nil {
		return tools
	}
	found := false
	for i, tool := range tools {
		if tool.Info().Name == "create_workspace" {
			tools[i] = chattool.WithWorkspaceReuseHint(tool)
			found = true
		}
	}
	if !found {
		return tools
	}
	return append(tools, chattool.ListWorkspaces(chattool.ListWorkspacesOptions{
		ChatID: chat.ID,
		Reuse:  p.forkWorkspaceReuse(chat),
	}))
}
