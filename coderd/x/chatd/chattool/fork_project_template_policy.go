package chattool

// This file is fork code: it applies a chat project's template settings to
// the workspaces of the project's chats, behind the fork-project-templates
// experiment. TemplatePolicy holds the eligibility rules, so every path that
// gives a chat a workspace can share them.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
)

var (
	errTemplateNotAllowed = xerrors.New("this chat's project does not allow that template; " +
		"use list_templates to find the templates it allows")
	errTemplateProjectUnusable = xerrors.New("this chat's project limits its templates, but the chat owner can no longer use the project; " +
		"move the chat out of the project or ask the project owner to share it")
)

// TemplatePolicyFn loads the template policy of one chat. It reads live on
// every call, so a change to the chat's project, the project's templates or
// the owner's access applies to the next call.
type TemplatePolicyFn func(ctx context.Context) (TemplatePolicy, error)

// TemplatePolicy is the template rule a chat's project sets for the chat's
// workspaces, as the chat owner sees it. The zero value applies no rule.
type TemplatePolicy struct {
	// InProject is true when the chat belongs to a project.
	InProject bool
	// Usable is false when the chat owner can no longer use the project.
	// Then Templates is empty and the project's templates never apply.
	Usable bool
	// Limit restricts the chat to the project's templates.
	Limit bool
	// Templates is the project's template configuration, read as the chat
	// owner.
	Templates ProjectTemplates
}

// LoadTemplatePolicy returns the policy that project sets for the chats of
// ownerID, who can use the project. Templates are read as ownerID, so
// attachments never grant access to a template.
func LoadTemplatePolicy(ctx context.Context, db database.Store, project database.ChatProject, ownerID uuid.UUID) (TemplatePolicy, error) {
	policy := TemplatePolicy{
		InProject: true,
		Usable:    true,
		Limit:     project.LimitTemplates,
	}
	if !policy.Applies() {
		return policy, nil
	}
	ownerCtx, err := asOwner(ctx, db, ownerID)
	if err != nil {
		return TemplatePolicy{}, err
	}
	policy.Templates, err = LoadProjectTemplates(ownerCtx, db, project)
	if err != nil {
		return TemplatePolicy{}, err
	}
	return policy, nil
}

// UnusableTemplatePolicy returns the policy for a chat whose owner can no
// longer use project.
func UnusableTemplatePolicy(project database.ChatProject) TemplatePolicy {
	return TemplatePolicy{InProject: true, Limit: project.LimitTemplates}
}

// Applies reports whether the policy changes how the chat chooses a
// template. A chat outside a project, or in one without a limit, keeps the
// behavior it has without the policy.
func (p TemplatePolicy) Applies() bool {
	return p.InProject && p.Limit
}

// Allows returns nil when the chat may use the template. Its error explains
// the refusal without naming a template the owner cannot read.
func (p TemplatePolicy) Allows(templateID uuid.UUID) error {
	switch {
	case !p.Applies():
		return nil
	case !p.Usable:
		return errTemplateProjectUnusable
	case !p.Templates.Allows(templateID):
		return errTemplateNotAllowed
	}
	return nil
}

// loadListTemplatePolicy loads the policy for list_templates and drops the
// templates it does not allow. A nil load applies no policy.
func loadListTemplatePolicy(ctx context.Context, load TemplatePolicyFn, templates []database.Template) (TemplatePolicy, []database.Template, error) {
	if load == nil {
		return TemplatePolicy{}, templates, nil
	}
	policy, err := load(ctx)
	if err != nil {
		return TemplatePolicy{}, nil, xerrors.Errorf("load project template policy: %w", err)
	}
	return policy, slices.DeleteFunc(templates, func(t database.Template) bool {
		return policy.Allows(t.ID) != nil
	}), nil
}

// annotateListResult tells the model the project's rules.
func (p TemplatePolicy) annotateListResult(result map[string]any) {
	switch {
	case !p.Applies():
	case !p.Usable:
		result["project_template_policy"] = "The chat owner can no longer use this chat's project, which limits its templates, so no template is available. " +
			"Move the chat out of the project or ask the project owner to share it."
		result[NextStepField] = NextStepNoTemplates
	default:
		result["project_template_policy"] = "This chat's project allows only its own templates, and only those are listed."
	}
}

// templatePolicyTool wraps a tool that names a template in its template_id
// argument and refuses the templates the chat's project does not allow. An
// input without a valid template_id passes to the tool, which reports it.
type templatePolicyTool struct {
	fantasy.AgentTool
	load TemplatePolicyFn
}

// WithCreateWorkspaceTemplatePolicy wraps a create_workspace tool so it
// refuses templates the chat's project does not allow. The policy is loaded
// on every call, so the template is rechecked even when the chat names one
// it chose earlier.
func WithCreateWorkspaceTemplatePolicy(tool fantasy.AgentTool, load TemplatePolicyFn) fantasy.AgentTool {
	return templatePolicyTool{AgentTool: tool, load: load}
}

// WithReadTemplateTemplatePolicy wraps a read_template tool so it refuses
// templates the chat's project does not allow.
func WithReadTemplateTemplatePolicy(tool fantasy.AgentTool, load TemplatePolicyFn) fantasy.AgentTool {
	return templatePolicyTool{AgentTool: tool, load: load}
}

func (t templatePolicyTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args struct {
		TemplateID string `json:"template_id"`
	}
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return t.AgentTool.Run(ctx, call)
	}
	templateID, err := uuid.Parse(strings.TrimSpace(args.TemplateID))
	if err != nil {
		return t.AgentTool.Run(ctx, call)
	}
	policy, err := t.load(ctx)
	if err != nil {
		return fantasy.NewTextErrorResponse(xerrors.Errorf("load project template policy: %w", err).Error()), nil
	}
	if err := policy.Allows(templateID); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	return t.AgentTool.Run(ctx, call)
}
