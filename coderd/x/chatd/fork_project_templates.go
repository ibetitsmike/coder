package chatd

// This file is fork code: it reads the template settings of a chat's project
// (fork-project-templates). The rules are in chattool.ForkTemplatePolicy.

import (
	"cmp"
	"context"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

var errForkTemplatePolicy = xerrors.New("the template settings of this chat's project could not be read; try again, or tell the user")

// forkTemplatePolicy returns the function that reads the template policy of
// chat, or nil while the experiment is off. A subagent follows the project of
// its root chat. A failed read is an error, so a limit never fails open,
// and only the log has its cause, because the model reads the error.
func (p *Server) forkTemplatePolicy(chat database.Chat) chattool.ForkTemplatePolicyFn {
	if !p.experiments.Enabled(codersdk.ExperimentForkProjectTemplates) {
		return nil
	}
	return func(ctx context.Context) (policy chattool.ForkTemplatePolicy, err error) {
		defer func() {
			if err != nil {
				p.logger.Warn(ctx, "read project template settings", slog.F("chat_id", chat.ID), slog.Error(err))
				err = errForkTemplatePolicy
			}
		}()
		//nolint:gocritic // Finds the project. The templates are read as the chat owner.
		chatdCtx := dbauthz.AsChatd(ctx)
		root, err := p.db.GetChatByID(chatdCtx, cmp.Or(chat.RootChatID.UUID, chat.ID))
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
		//nolint:gocritic // An owner without access sees no template, and the limit holds.
		templates, err := chattool.LoadProjectTemplates(dbauthz.As(ctx, owner), p.db, project)
		if err != nil {
			return chattool.ForkTemplatePolicy{}, err
		}
		return chattool.ForkTemplatePolicy{ProjectTemplates: templates, DefaultSet: project.DefaultTemplateID.Valid}, nil
	}
}

// checkForkSpawnTemplate refuses to copy a workspace of a forbidden template
// for a subagent. The model did not choose it, so the default does not matter.
func (p *Server) checkForkSpawnTemplate(ctx context.Context, parent database.Chat, templateID uuid.UUID) error {
	load := p.forkTemplatePolicy(parent)
	if load == nil {
		return nil
	}
	policy, err := load(ctx)
	if err != nil {
		return err
	}
	if err := policy.Check(templateID); err != nil {
		return forkSpawnFailure(spawnInvalidArgument, "isolation", nil, err)
	}
	return nil
}
