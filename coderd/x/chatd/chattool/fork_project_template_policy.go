package chattool

// This file is fork code: it applies the template settings of a chat's
// project to list_templates and create_workspace, behind the
// fork-project-templates experiment.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
)

// NextStepUseProjectDefault is the list_templates next step when the project
// of the chat has a usable default template.
const NextStepUseProjectDefault = "Call create_workspace without template_id to use recommended_template_id, the default template of this chat's project. A different template needs a reason."

// ForkTemplatePolicy is what the project of a chat says about templates, as
// the chat owner sees it. The zero value has no rules.
type ForkTemplatePolicy struct {
	ProjectTemplates
	// DefaultSet is true when the project has a default template, even one
	// the chat owner cannot use. DefaultTemplateID holds only a usable one.
	DefaultSet bool
}

// ForkTemplatePolicyFn reads the policy of one chat. The tools run it on
// every call, so a changed setting applies at once.
type ForkTemplatePolicyFn func(ctx context.Context) (ForkTemplatePolicy, error)

// Check returns an error when the project does not allow the template. The
// error is the same for a template that the owner cannot see and for one that
// does not exist, and it names only templates that the owner can see.
func (p ForkTemplatePolicy) Check(templateID uuid.UUID) error {
	if p.Allows(templateID) {
		return nil
	}
	if len(p.Templates) == 0 {
		return xerrors.New("this chat's project does not allow that template, and the chat owner can use none of the templates it allows; tell the user")
	}
	allowed := make([]string, 0, len(p.Templates))
	for _, template := range p.Templates {
		allowed = append(allowed, fmt.Sprintf("%s (%s)", template.Name, template.ID))
	}
	return xerrors.Errorf("this chat's project does not allow that template; allowed templates: %s", strings.Join(allowed, ", "))
}

// choose returns the template of a new workspace. templateID is uuid.Nil when
// the call names none.
func (p ForkTemplatePolicy) choose(templateID uuid.UUID, reason string) (uuid.UUID, error) {
	switch def := p.DefaultTemplateID; {
	case templateID == uuid.Nil && def.Valid:
		return def.UUID, nil
	case templateID == uuid.Nil && p.DefaultSet:
		return uuid.Nil, xerrors.New("the default template of this chat's project is not available to the chat owner any more; tell the user, or choose a template from list_templates and pass its template_id")
	case templateID == uuid.Nil:
		return uuid.Nil, xerrors.New("template_id is required; use list_templates to find one")
	case !p.Allows(templateID):
		return uuid.Nil, p.Check(templateID)
	case def.Valid && templateID != def.UUID && reason == "":
		return uuid.Nil, xerrors.New("this chat's project has a default template; omit template_id to use it, or pass a reason that says why the task needs a different template")
	}
	return templateID, nil
}

// filterForkTemplates reads the policy, if any, and drops the templates that
// it does not allow.
func filterForkTemplates(ctx context.Context, load ForkTemplatePolicyFn, templates []database.Template) (ForkTemplatePolicy, []database.Template, error) {
	if load == nil {
		return ForkTemplatePolicy{}, templates, nil
	}
	policy, err := load(ctx)
	if err != nil {
		return ForkTemplatePolicy{}, nil, xerrors.Errorf("load project templates: %w", err)
	}
	return policy, slices.DeleteFunc(templates, func(t database.Template) bool { return !policy.Allows(t.ID) }), nil
}

// recommendDefault makes a usable project default the recommendation of a
// list_templates result.
func (p ForkTemplatePolicy) recommendDefault(result map[string]any) {
	if p.DefaultTemplateID.Valid {
		result["recommended_template_id"] = p.DefaultTemplateID.UUID.String()
		result[NextStepField] = NextStepUseProjectDefault
	}
}

type forkTemplatePolicyTool struct {
	fantasy.AgentTool
	load ForkTemplatePolicyFn
}

// WithForkTemplatePolicy makes a create_workspace tool follow the policy that
// load returns. A nil load returns tool unchanged.
func WithForkTemplatePolicy(tool fantasy.AgentTool, load ForkTemplatePolicyFn) fantasy.AgentTool {
	if load == nil {
		return tool
	}
	return forkTemplatePolicyTool{AgentTool: tool, load: load}
}

func (t forkTemplatePolicyTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Description += " If this chat's project has a default template, omit template_id to use it, or pass a reason with a different template_id."
	info.Parameters["reason"] = map[string]any{
		"type":        "string",
		"description": "Why the task needs a template other than the default template of this chat's project. Required for such a template.",
	}
	info.Required = slices.DeleteFunc(slices.Clone(info.Required), func(name string) bool { return name == "template_id" })
	return info
}

func (t forkTemplatePolicyTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	policy, err := t.load(ctx)
	if err != nil {
		return fantasy.NewTextErrorResponse(xerrors.Errorf("load project templates: %w", err).Error()), nil
	}
	if !policy.Limit && !policy.DefaultSet {
		return t.AgentTool.Run(ctx, call)
	}
	var args struct {
		createWorkspaceArgs
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid parameters: %s", err)), nil
	}
	var templateID uuid.UUID
	if raw := strings.TrimSpace(args.TemplateID); raw != "" {
		if templateID, err = uuid.Parse(raw); err != nil {
			return fantasy.NewTextErrorResponse(xerrors.Errorf("invalid template_id: %w", err).Error()), nil
		}
	}
	reason := strings.TrimSpace(args.Reason)
	templateID, err = policy.choose(templateID, reason)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}

	args.TemplateID = templateID.String()
	source := "chosen"
	if policy.DefaultTemplateID.Valid && templateID == policy.DefaultTemplateID.UUID {
		source = "project_default"
		if strings.TrimSpace(args.PresetID) == "" && policy.DefaultPresetID.Valid {
			args.PresetID = policy.DefaultPresetID.UUID.String()
		}
		parameters := map[string]string{}
		maps.Copy(parameters, policy.DefaultParameters)
		maps.Copy(parameters, args.Parameters)
		args.Parameters = parameters
	}
	input, err := json.Marshal(args.createWorkspaceArgs)
	if err != nil {
		return fantasy.ToolResponse{}, xerrors.Errorf("encode create_workspace input: %w", err)
	}
	call.Input = string(input)
	resp, err := t.AgentTool.Run(ctx, call)
	if err != nil || resp.IsError {
		return resp, err
	}

	// The result of an existing workspace or a failed build stays as it is.
	var result map[string]any
	if json.Unmarshal([]byte(resp.Content), &result) != nil || result["created"] != true {
		return resp, nil
	}
	result["template_id"] = args.TemplateID
	result["template_source"] = source
	if reason != "" {
		result["template_reason"] = reason
	}
	if template, ok := policy.Template(templateID); ok {
		result["template_name"] = template.Name
	}
	return toolResponse(result), nil
}
