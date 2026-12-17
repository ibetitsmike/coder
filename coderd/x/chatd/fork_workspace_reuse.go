package chatd

// This file is fork code: it lets a chat find the existing workspaces it may
// use and ask to attach one instead of creating a workspace, behind the
// fork-workspace-reuse experiment. The eligibility rules live in
// chattool.WorkspaceReuse.

import (
	"context"
	"errors"
	"sync"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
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
		TemplatePolicy: p.forkProjectTemplatePolicyLoader(chat),
	}
}

// ForkDecideWorkspaceAttachment answers an attachment request of chat. A
// new answer, its binding and its outcome commit in one chat transition:
// the outcome is a model-visible user message and a user-visible system
// notice, neither with an author, and they start a turn so the chat
// continues. A chat that is not idle returns chatstate.ErrForkChatNotIdle
// and changes nothing. A repeated answer returns the stored outcome and
// posts nothing.
func (p *Server) ForkDecideWorkspaceAttachment(ctx context.Context, chat database.Chat, answer chattool.WorkspaceAttachmentAnswer) (chattool.WorkspaceAttachmentDecision, error) {
	var (
		decision chattool.WorkspaceAttachmentDecision
		stale    bool
	)
	updated, err := p.newChatMachine(chat.ID).Update(ctx, func(tx *chatstate.Tx, store database.Store, snapshot *chatstate.ChatSnapshot) error {
		reuse := p.ForkWorkspaceReuse(snapshot.Chat)
		reuse.DB = store
		deliver := func(_ database.Store, row forkdb.ChatWorkspaceAttachmentRequest) error {
			messages, err := forkWorkspaceAttachmentOutcomeMessages(snapshot.Chat, row)
			if err != nil {
				return err
			}
			_, err = tx.ForkStartUnauthoredTurn(messages)
			return err
		}
		var err error
		decision, err = chattool.DecideWorkspaceAttachment(ctx, reuse, chat.ID, answer, deliver)
		if errors.Is(err, chattool.ErrWorkspaceAttachmentNotPending) {
			// Commit what the answer found, such as superseding a stale
			// request, and report it after.
			stale = true
			return nil
		}
		return err
	})
	if err != nil {
		if decision.Changed && p.forkWorkspaceAttachmentCommitted(chat, decision.Request) {
			// The transition committed and a later step, such as the
			// publication, failed. The answer stands, so report it.
			p.logger.Warn(ctx, "workspace attachment answer committed with an error",
				slog.F("chat_id", chat.ID), slog.Error(err))
			return decision, nil
		}
		return chattool.WorkspaceAttachmentDecision{}, err
	}
	if stale {
		return chattool.WorkspaceAttachmentDecision{}, chattool.ErrWorkspaceAttachmentNotPending
	}
	if decision.Changed {
		p.publishChatPubsubEvent(updated, codersdk.ChatWatchEventKindStatusChange, nil)
	}
	return decision, nil
}

// forkWorkspaceAttachmentCommitted reports whether the stored request has
// the status of want, so an answer that returned an error still committed.
func (p *Server) forkWorkspaceAttachmentCommitted(chat database.Chat, want forkdb.ChatWorkspaceAttachmentRequest) bool {
	//nolint:gocritic // A read of a row the answer just wrote, to tell whether it committed.
	ctx := dbauthz.AsChatd(context.Background())
	fdb, err := forkdb.From(p.db)
	if err != nil {
		return false
	}
	row, err := fdb.GetChatWorkspaceAttachmentRequest(ctx, forkdb.GetChatWorkspaceAttachmentRequestParams{
		OrganizationID: chat.OrganizationID,
		ChatID:         chat.ID,
		ToolCallID:     want.ToolCallID,
	})
	return err == nil && row.Status == want.Status
}

// forkWorkspaceAttachmentOutcomeMessages returns the outcome messages of an
// answer: the result the model reads and the notice the user sees. Neither
// has an author, so neither reads as a message the owner typed.
func forkWorkspaceAttachmentOutcomeMessages(chat database.Chat, row forkdb.ChatWorkspaceAttachmentRequest) ([]chatstate.Message, error) {
	modelConfigID := uuid.NullUUID{UUID: chat.LastModelConfigID, Valid: chat.LastModelConfigID != uuid.Nil}
	message := func(role database.ChatMessageRole, visibility database.ChatMessageVisibility, text string) (chatstate.Message, error) {
		content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText(text)})
		if err != nil {
			return chatstate.Message{}, xerrors.Errorf("marshal attachment outcome: %w", err)
		}
		return chatstate.Message{
			Role:           role,
			Content:        content,
			Visibility:     visibility,
			ModelConfigID:  modelConfigID,
			ContentVersion: chatprompt.CurrentContentVersion,
		}, nil
	}
	outcome, err := message(database.ChatMessageRoleUser, database.ChatMessageVisibilityModel, chattool.WorkspaceAttachmentOutcome(row))
	if err != nil {
		return nil, err
	}
	notice, err := message(database.ChatMessageRoleSystem, database.ChatMessageVisibilityUser, chattool.WorkspaceAttachmentNotice(row))
	if err != nil {
		return nil, err
	}
	return []chatstate.Message{outcome, notice}, nil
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
			Guard:       guard,
			OnChatUpdated: func(updated database.Chat) {
				if selectWorkspace != nil {
					selectWorkspace(updated)
				}
				p.publishChatPubsubEvent(updated, codersdk.ChatWatchEventKindStatusChange, nil)
			},
		}),
	)
}
