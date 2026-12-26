package chatd

// This file is fork code: it reads the template settings of a chat's project
// for the workspace tools, behind the fork-project-templates experiment. The
// rules are in chattool.ForkTemplatePolicy.

import (
	"context"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// forkTemplatePolicy returns the function that reads the template policy of
// chat, or nil while the experiment is off. A subagent follows the project of
// its root chat. A failed read is an error, so a limit never fails open.
func (p *Server) forkTemplatePolicy(chat database.Chat) chattool.ForkTemplatePolicyFn {
	if !p.experiments.Enabled(codersdk.ExperimentForkProjectTemplates) {
		return nil
	}
	return func(ctx context.Context) (chattool.ForkTemplatePolicy, error) {
		//nolint:gocritic // Finds the project. The templates are read as the chat owner.
		chatdCtx := dbauthz.AsChatd(ctx)
		id := chat.ID
		if chat.RootChatID.Valid {
			id = chat.RootChatID.UUID
		}
		root, err := p.db.GetChatByID(chatdCtx, id)
		if err != nil {
			return chattool.ForkTemplatePolicy{}, xerrors.Errorf("get chat: %w", err)
		}
		if !root.ProjectID.Valid {
			return chattool.ForkTemplatePolicy{}, nil
		}
		project, err := p.db.GetChatProjectByID(chatdCtx, root.ProjectID.UUID)
		if err != nil {
			return chattool.ForkTemplatePolicy{}, xerrors.Errorf("get chat project: %w", err)
		}
		owner, err := p.chatOwnerSubject(ctx, chat.OwnerID)
		if err != nil {
			return chattool.ForkTemplatePolicy{}, err
		}
		//nolint:gocritic // The owner's access decides which templates count. An
		// owner who lost access to the project sees none, and the limit holds.
		templates, err := chattool.LoadProjectTemplates(dbauthz.As(ctx, owner), p.db, project)
		if err != nil {
			return chattool.ForkTemplatePolicy{}, err
		}
		return chattool.ForkTemplatePolicy{ProjectTemplates: templates, DefaultSet: project.DefaultTemplateID.Valid}, nil
	}
}

// checkForkSpawnTemplate refuses to copy a workspace for a subagent of parent
// when the project does not allow its template. The model did not choose the
// template, so it needs no reason and the project default does not replace it.
func (p *Server) checkForkSpawnTemplate(ctx context.Context, parent database.Chat, templateID uuid.UUID) error {
	load := p.forkTemplatePolicy(parent)
	if load == nil {
		return nil
	}
	policy, err := load(ctx)
	if err != nil {
		return xerrors.Errorf("load project templates: %w", err)
	}
	if err := policy.Check(templateID); err != nil {
		return forkSpawnFailure(spawnInvalidArgument, "isolation", nil, err)
	}
	return nil
}
