package chattool

// This file is fork code: it applies a chat project's template settings to
// the workspaces of the project's chats, behind the fork-project-templates
// experiment. TemplatePolicy holds the eligibility rules, so every path that
// gives a chat a workspace can share them.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/schema"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
)

// TemplateChoiceSource says how create_workspace chose its template.
type TemplateChoiceSource string

const (
	// TemplateChoiceProjectDefault is the default template of the chat's
	// project.
	TemplateChoiceProjectDefault TemplateChoiceSource = "project_default"
	// TemplateChoiceOverride is a template other than the project default,
	// chosen with a stated reason.
	TemplateChoiceOverride TemplateChoiceSource = "override"
	// TemplateChoiceChosen is a template the chat chose while no usable
	// project default applied.
	TemplateChoiceChosen TemplateChoiceSource = "chosen"
)

// NextStepUseProjectDefault is the list_templates next step when the chat's
// project default template applies.
const NextStepUseProjectDefault = "Use recommended_template_id, the project default template, with create_workspace. " +
	"A different template needs a template_reason that states why the default does not fit the task."

var (
	errTemplateIDRequired     = xerrors.New("template_id is required; use list_templates to find one")
	errTemplateReasonRequired = xerrors.New("this chat's project sets a default template; omit template_id to use it, " +
		"or pass a template_reason that states why a different template fits the task better")
	errTemplateNotAllowed = xerrors.New("this chat's project does not allow that template; " +
		"use list_templates to find the templates it allows")
	errTemplateProjectUnusable = xerrors.New("this chat's project limits its templates, but the chat owner can no longer use the project; " +
		"move the chat out of the project or ask the project owner to share it")
	errTemplateDefaultUnusableProject = xerrors.New("the chat owner can no longer use this chat's project, so its default template does not apply; " +
		"use list_templates to choose a template and pass its template_id")
	errTemplateDefaultUnavailable = xerrors.New("the default template of this chat's project is not available to the chat owner; " +
		"use list_templates to choose another template and pass its template_id")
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
	// DefaultConfigured is true when the project names a default template,
	// even one the owner cannot read or use.
	DefaultConfigured bool
	// Templates is the project's template configuration, read as the chat
	// owner.
	Templates ProjectTemplates
}

// LoadTemplatePolicy returns the policy that project sets for the chats of
// ownerID, who can use the project. Templates are read as ownerID, so
// attachments never grant access to a template.
func LoadTemplatePolicy(ctx context.Context, db database.Store, project database.ChatProject, ownerID uuid.UUID) (TemplatePolicy, error) {
	policy := TemplatePolicy{
		InProject:         true,
		Usable:            true,
		Limit:             project.LimitTemplates,
		DefaultConfigured: project.DefaultTemplateID.Valid,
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
	return TemplatePolicy{InProject: true, Limit: project.LimitTemplates, DefaultConfigured: project.DefaultTemplateID.Valid}
}

// Applies reports whether the policy changes how the chat chooses a
// template. A chat outside a project, or in one with neither a limit nor a
// default, keeps the behavior it has without the policy.
func (p TemplatePolicy) Applies() bool {
	return p.InProject && (p.Limit || p.DefaultConfigured)
}

// Allows returns nil when the chat may use the template. Its error explains
// the refusal without naming a template the owner cannot read.
func (p TemplatePolicy) Allows(templateID uuid.UUID) error {
	switch {
	case !p.Applies() || !p.Limit:
		return nil
	case !p.Usable:
		return errTemplateProjectUnusable
	case !p.Templates.Allows(templateID):
		return errTemplateNotAllowed
	}
	return nil
}

// Default returns the project default template when the chat can use it:
// the owner can use the project and read the template, and the template is
// in the chat's organization, is not deprecated and allows agents.
func (p TemplatePolicy) Default(organizationID uuid.UUID) (database.Template, bool) {
	if !p.Applies() || !p.Usable || !p.Templates.DefaultTemplateID.Valid {
		return database.Template{}, false
	}
	template, ok := p.Templates.Template(p.Templates.DefaultTemplateID.UUID)
	if !ok || template.OrganizationID != organizationID || template.Deprecated != "" || !template.AgentsAllowed {
		return database.Template{}, false
	}
	return template, true
}

// TemplateChoice is the template a workspace is created from and why.
type TemplateChoice struct {
	TemplateID uuid.UUID
	Source     TemplateChoiceSource
	// Reason is the chat's stated reason for not using the project default.
	Reason string
	// PresetID and Parameters are the project's defaults for its default
	// template, set only when Source is TemplateChoiceProjectDefault.
	PresetID   uuid.NullUUID
	Parameters map[string]string
}

// Choose resolves the template of a new workspace. templateID is uuid.Nil
// when the chat named none. A usable project default is used when the chat
// names none or names the default; another template then needs a reason.
func (p TemplatePolicy) Choose(organizationID, templateID uuid.UUID, reason string) (TemplateChoice, error) {
	reason = strings.TrimSpace(reason)
	if def, ok := p.Default(organizationID); ok {
		if templateID == uuid.Nil || templateID == def.ID {
			return TemplateChoice{
				TemplateID: def.ID,
				Source:     TemplateChoiceProjectDefault,
				PresetID:   p.Templates.DefaultPresetID,
				Parameters: p.Templates.DefaultParameters,
			}, nil
		}
		if reason == "" {
			return TemplateChoice{}, errTemplateReasonRequired
		}
		if err := p.Allows(templateID); err != nil {
			return TemplateChoice{}, err
		}
		return TemplateChoice{TemplateID: templateID, Source: TemplateChoiceOverride, Reason: reason}, nil
	}
	if templateID == uuid.Nil {
		switch {
		case p.Applies() && p.DefaultConfigured && !p.Usable:
			return TemplateChoice{}, errTemplateDefaultUnusableProject
		case p.Applies() && p.DefaultConfigured:
			return TemplateChoice{}, errTemplateDefaultUnavailable
		default:
			return TemplateChoice{}, errTemplateIDRequired
		}
	}
	if err := p.Allows(templateID); err != nil {
		return TemplateChoice{}, err
	}
	return TemplateChoice{TemplateID: templateID, Source: TemplateChoiceChosen, Reason: reason}, nil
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

// annotateListResult recommends the project default and tells the model the
// project's rules. ranked is every template that matched the query.
func (p TemplatePolicy) annotateListResult(result map[string]any, organizationID uuid.UUID, ranked []rankedTemplate) {
	if !p.Applies() {
		return
	}
	var notes []string
	switch {
	case !p.Usable && p.Limit:
		notes = append(notes, "The chat owner can no longer use this chat's project, which limits its templates, so no template is available.",
			"Move the chat out of the project or ask the project owner to share it.")
		result[NextStepField] = NextStepNoTemplates
	case !p.Usable:
		notes = append(notes, "The chat owner can no longer use this chat's project, so its template settings do not apply.")
	default:
		if p.Limit {
			notes = append(notes, "This chat's project allows only its own templates, and only those are listed.")
		}
		if def, ok := p.Default(organizationID); ok {
			result["project_default_template_id"] = def.ID.String()
			if slices.ContainsFunc(ranked, func(t rankedTemplate) bool { return t.Template.ID == def.ID }) {
				result["recommended_template_id"] = def.ID.String()
				result[NextStepField] = NextStepUseProjectDefault
			} else {
				notes = append(notes, "The project default template, project_default_template_id, did not match the query.",
					"Use it unless it does not fit the task; a different template needs a template_reason.")
			}
		} else if p.DefaultConfigured {
			notes = append(notes, "The default template of this chat's project is not available to the chat owner. Choose another template.")
		}
	}
	if len(notes) > 0 {
		result["project_template_policy"] = strings.Join(notes, " ")
	}
}

// createWorkspacePolicyArgs are the create_workspace arguments the policy
// reads. The tool reads the others.
type createWorkspacePolicyArgs struct {
	TemplateID     string            `json:"template_id,omitempty"`
	TemplateReason string            `json:"template_reason,omitempty" description:"Required when this chat's project sets a default template and template_id names a different one: why the default does not fit the task. It is shown in the transcript."`
	PresetID       string            `json:"preset_id,omitempty"`
	Parameters     map[string]string `json:"parameters,omitempty"`
}

type createWorkspacePolicyTool struct {
	fantasy.AgentTool
	db             database.Store
	organizationID uuid.UUID
	ownerID        uuid.UUID
	load           TemplatePolicyFn
}

// WithCreateWorkspaceTemplatePolicy wraps a create_workspace tool so it
// applies the chat's project template policy. The policy is loaded on every
// call, so the template is rechecked even when the chat names one it chose
// earlier.
func WithCreateWorkspaceTemplatePolicy(tool fantasy.AgentTool, db database.Store, organizationID, ownerID uuid.UUID, load TemplatePolicyFn) fantasy.AgentTool {
	return createWorkspacePolicyTool{AgentTool: tool, db: db, organizationID: organizationID, ownerID: ownerID, load: load}
}

func (t createWorkspacePolicyTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Description += " When this chat's project sets a default template, omit template_id or pass the default to use it," +
		" with the project's preset and parameter defaults; another template needs a template_reason." +
		" A project can also limit chats to its own templates."
	info.Parameters = maps.Clone(info.Parameters)
	generated := schema.ToParameters(schema.Generate(reflect.TypeFor[createWorkspacePolicyArgs]()))
	info.Parameters["template_reason"] = generated["template_reason"]
	info.Required = slices.DeleteFunc(slices.Clone(info.Required), func(name string) bool { return name == "template_id" })
	return info
}

func (t createWorkspacePolicyTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	input := map[string]any{}
	if strings.TrimSpace(call.Input) != "" {
		if err := json.Unmarshal([]byte(call.Input), &input); err != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid parameters: %s", err)), nil
		}
		if input == nil {
			return fantasy.NewTextErrorResponse("invalid parameters: expected a JSON object"), nil
		}
	}
	var args createWorkspacePolicyArgs
	if len(input) > 0 {
		if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid parameters: %s", err)), nil
		}
	}
	templateID := uuid.Nil
	if raw := strings.TrimSpace(args.TemplateID); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return fantasy.NewTextErrorResponse(xerrors.Errorf("invalid template_id: %w", err).Error()), nil
		}
		templateID = parsed
	}
	policy, err := t.load(ctx)
	if err != nil {
		return fantasy.NewTextErrorResponse(xerrors.Errorf("load project template policy: %w", err).Error()), nil
	}
	if !policy.Applies() {
		return t.AgentTool.Run(ctx, call)
	}
	choice, err := policy.Choose(t.organizationID, templateID, args.TemplateReason)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}

	delete(input, "template_reason")
	input["template_id"] = choice.TemplateID.String()
	if choice.Source == TemplateChoiceProjectDefault {
		if strings.TrimSpace(args.PresetID) == "" && choice.PresetID.Valid {
			input["preset_id"] = choice.PresetID.UUID.String()
		}
		if len(choice.Parameters) > 0 {
			parameters := maps.Clone(choice.Parameters)
			maps.Copy(parameters, args.Parameters)
			input["parameters"] = parameters
		}
	}
	rewritten, err := json.Marshal(input)
	if err != nil {
		return fantasy.NewTextErrorResponse(xerrors.Errorf("encode parameters: %w", err).Error()), nil
	}
	call.Input = string(rewritten)

	resp, err := t.AgentTool.Run(ctx, call)
	if err != nil || resp.IsError {
		return resp, err
	}
	return t.withChoice(ctx, resp, policy, choice), nil
}

// withChoice adds the chosen template and the reason for an override to the
// result of a created workspace, so the transcript shows them.
func (t createWorkspacePolicyTool) withChoice(ctx context.Context, resp fantasy.ToolResponse, policy TemplatePolicy, choice TemplateChoice) fantasy.ToolResponse {
	var result map[string]any
	if err := json.Unmarshal([]byte(resp.Content), &result); err != nil {
		return resp
	}
	if created, _ := result["created"].(bool); !created {
		return resp
	}
	result["template_id"] = choice.TemplateID.String()
	result["template_source"] = string(choice.Source)
	if choice.Reason != "" {
		result["template_reason"] = choice.Reason
	}
	template, ok := policy.Templates.Template(choice.TemplateID)
	if !ok {
		if ownerCtx, err := asOwner(ctx, t.db, t.ownerID); err == nil {
			if found, err := t.db.GetTemplateByID(ownerCtx, choice.TemplateID); err == nil {
				template, ok = found, true
			}
		}
	}
	if ok {
		result["template_name"] = template.Name
		if display := strings.TrimSpace(template.DisplayName); display != "" {
			result["template_display_name"] = display
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return resp
	}
	resp.Content = string(encoded)
	return resp
}

// templatePolicyTool wraps read_template, which names a template in its
// template_id argument, and refuses the templates the chat's project does not allow. An
// input without a valid template_id passes to the tool, which reports it.
type templatePolicyTool struct {
	fantasy.AgentTool
	load TemplatePolicyFn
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
