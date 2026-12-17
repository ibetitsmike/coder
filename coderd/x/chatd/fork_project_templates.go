package chatd

// This file is fork code: it applies the template settings of a chat's
// project to the workspaces the chat creates, behind the
// fork-project-templates experiment. The rules live in
// chattool.TemplatePolicy.

import (
	"context"
	"database/sql"
	"errors"

	"charm.land/fantasy"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// forkProjectTemplatePolicy returns the loader of chat's project template
// policy, or nil while the experiment is off. The loader reads the chat
// again on every call, so moving the chat to another project applies to the
// next call. A subagent follows the project of its root chat.
func (p *Server) forkProjectTemplatePolicy(chat database.Chat) chattool.TemplatePolicyFn {
	load := p.forkProjectTemplatePolicyLoader(chat)
	if load == nil {
		return nil
	}
	return func(ctx context.Context) (chattool.TemplatePolicy, error) {
		return load(ctx, p.db)
	}
}

// forkProjectTemplatePolicyLoader is forkProjectTemplatePolicy reading from
// the store it is given, so a caller in a transaction reads on it.
func (p *Server) forkProjectTemplatePolicyLoader(chat database.Chat) chattool.TemplatePolicyLoader {
	if !p.experiments.Enabled(codersdk.ExperimentForkProjectTemplates) {
		return nil
	}
	return func(ctx context.Context, db database.Store) (chattool.TemplatePolicy, error) {
		// The chat and its project are read as chatd to find the policy only.
		// Access checks run as the chat owner below.
		chatdCtx := dbauthz.AsChatd(ctx) //nolint:gocritic // see above
		current, err := db.GetChatByID(chatdCtx, chat.ID)
		if err != nil {
			return chattool.TemplatePolicy{}, xerrors.Errorf("get chat: %w", err)
		}
		projectID := current.ProjectID
		if !projectID.Valid && current.RootChatID.Valid && current.RootChatID.UUID != current.ID {
			root, err := db.GetChatByID(chatdCtx, current.RootChatID.UUID)
			if errors.Is(err, sql.ErrNoRows) {
				return chattool.TemplatePolicy{}, nil
			}
			if err != nil {
				return chattool.TemplatePolicy{}, xerrors.Errorf("get root chat: %w", err)
			}
			projectID = root.ProjectID
		}
		if !projectID.Valid {
			return chattool.TemplatePolicy{}, nil
		}
		project, err := db.GetChatProjectByID(chatdCtx, projectID.UUID)
		if errors.Is(err, sql.ErrNoRows) {
			return chattool.TemplatePolicy{}, nil
		}
		if err != nil {
			return chattool.TemplatePolicy{}, xerrors.Errorf("get chat project: %w", err)
		}
		usable, err := ChatProjectUsableBy(ctx, db, project, current.OwnerID)
		if err != nil {
			return chattool.TemplatePolicy{}, err
		}
		if !usable {
			return chattool.UnusableTemplatePolicy(project), nil
		}
		return chattool.LoadTemplatePolicy(ctx, db, project, current.OwnerID)
	}
}

// withForkProjectTemplates applies chat's project template policy to its
// create_workspace and read_template tools. list_templates gets the policy
// where turn_environment.go builds it.
func (p *Server) withForkProjectTemplates(tools []fantasy.AgentTool, chat database.Chat) []fantasy.AgentTool {
	load := p.forkProjectTemplatePolicy(chat)
	if load == nil {
		return tools
	}
	for i, tool := range tools {
		switch tool.Info().Name {
		case "create_workspace":
			tools[i] = chattool.WithCreateWorkspaceTemplatePolicy(tool, p.db, chat.OrganizationID, chat.OwnerID, load)
		case "read_template":
			tools[i] = chattool.WithReadTemplateTemplatePolicy(tool, load)
		}
	}
	return tools
}

// checkForkProjectTemplate refuses a template that chat's project does not
// allow. It checks eligibility only: a workspace copied for a subagent keeps
// the template and parameters of the workspace it copies.
func (p *Server) checkForkProjectTemplate(ctx context.Context, chat database.Chat, source subagentWorkspaceSource) error {
	load := p.forkProjectTemplatePolicy(chat)
	if load == nil {
		return nil
	}
	policy, err := load(ctx)
	if err != nil {
		return xerrors.Errorf("load project template policy: %w", err)
	}
	return policy.Allows(source.TemplateID)
}
