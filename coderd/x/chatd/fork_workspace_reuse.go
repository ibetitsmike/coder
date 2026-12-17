package chatd

// This file is fork code: it lets a chat find the existing workspaces it may
// use and ask to attach one instead of creating a workspace, behind the
// fork-workspace-reuse experiment. The eligibility rules live in
// chattool.WorkspaceReuse.

import (
	"sync"

	"charm.land/fantasy"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// ForkWorkspaceReuse returns the eligibility rules for chat. The project
// template rules apply when fork-project-templates is on too. An answer to
// an attachment request uses it, so it checks the same things the chat did.
func (p *Server) ForkWorkspaceReuse(chat database.Chat) chattool.WorkspaceReuse {
	return chattool.WorkspaceReuse{
		DB:             p.db,
		Authorizer:     p.forkAuthorizer,
		OrganizationID: chat.OrganizationID,
		OwnerID:        chat.OwnerID,
		TemplatePolicy: p.forkProjectTemplatePolicy(chat),
	}
}

// ForkPublishChatUpdated tells watchers of chat that it changed, such as
// after an attachment request bound its workspace.
func (p *Server) ForkPublishChatUpdated(chat database.Chat) {
	p.publishChatPubsubEvent(chat, codersdk.ChatWatchEventKindStatusChange, nil)
}

// withForkWorkspaceReuse gives a chat that may create a workspace the
// list_workspaces and request_workspace_attachment tools, tells
// create_workspace to call them first, and holds create_workspace back while
// a request waits for the user. mu is the turn's workspace mutex, and
// selectWorkspace switches the turn to a workspace the request bound.
func (p *Server) withForkWorkspaceReuse(tools []fantasy.AgentTool, chat database.Chat, mu *sync.Mutex, selectWorkspace func(database.Chat)) []fantasy.AgentTool {
	if p.forkAuthorizer == nil {
		return tools
	}
	reuse := p.ForkWorkspaceReuse(chat)
	guard := &chattool.WorkspaceAttachmentGuard{ChatID: chat.ID, Reuse: reuse, WorkspaceMu: mu}
	found := false
	for i, tool := range tools {
		if tool.Info().Name == "create_workspace" {
			tools[i] = chattool.WithWorkspaceReuseHint(tool, guard)
			found = true
		}
	}
	if !found {
		return tools
	}
	return append(tools,
		chattool.ListWorkspaces(chattool.ListWorkspacesOptions{
			ChatID: chat.ID,
			Reuse:  reuse,
		}),
		chattool.RequestWorkspaceAttachment(chattool.RequestWorkspaceAttachmentOptions{
			ChatID:      chat.ID,
			Reuse:       reuse,
			WorkspaceMu: mu,
			OnChatUpdated: func(updated database.Chat) {
				if selectWorkspace != nil {
					selectWorkspace(updated)
				}
				p.publishChatPubsubEvent(updated, codersdk.ChatWatchEventKindStatusChange, nil)
			},
		}),
	)
}
