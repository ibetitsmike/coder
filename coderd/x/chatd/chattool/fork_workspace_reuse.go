package chattool

// This file is fork code: it finds the existing workspaces a chat may use
// instead of creating one, behind the fork-workspace-reuse experiment.
// WorkspaceReuse holds the eligibility rules, so listing a workspace and
// attaching it check the same things.

import (
	"context"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/codersdk"
)

// ListWorkspacesToolName is the name of the tool that lists the workspaces a
// chat may use.
const ListWorkspacesToolName = "list_workspaces"

// listWorkspacesCandidateLimit bounds the workspaces one list reads.
const listWorkspacesCandidateLimit = 100

// WorkspaceMatch says how the workspaces a chat may use match a query.
type WorkspaceMatch string

const (
	// WorkspaceMatchUnique is exactly one eligible workspace.
	WorkspaceMatchUnique WorkspaceMatch = "unique"
	// WorkspaceMatchAmbiguous is more than one eligible workspace.
	WorkspaceMatchAmbiguous WorkspaceMatch = "ambiguous"
	// WorkspaceMatchNone is no eligible workspace.
	WorkspaceMatchNone WorkspaceMatch = "none"
)

// Next steps of a list_workspaces result.
const (
	NextStepWorkspaceBound = "This chat already has a workspace, current_workspace_id. Keep using it. " +
		"Existing workspaces are never swapped in for a chat's workspace."
	NextStepReuseUnique = "Exactly one eligible workspace matches the query. Tell the user its name, owner and template, " +
		"and ask them to attach it to this chat. Do not create a new workspace instead."
	NextStepReuseAmbiguous = "More than one eligible workspace matches the query. Ask the user which one to attach. " +
		"Do not choose one yourself and do not create a new workspace."
	NextStepReuseUnavailable = "No eligible workspace matches the query. Tell the user, with the reasons in unavailable if any, " +
		"and ask before you create a new workspace."
	NextStepReuseChoose = "If one of these workspaces fits the task, ask the user to attach it to this chat instead of creating a new workspace. " +
		"A project default template alone is no reason to create one."
	NextStepReuseNone = "No existing workspace is eligible for this chat. Tell the user before you create one with create_workspace."
)

// ErrWorkspaceNotEligible is the error for a workspace the chat cannot use
// that the chat owner cannot see either, so it names no reason.
var ErrWorkspaceNotEligible = xerrors.New("workspace not found or not eligible for this chat")

// Reasons the chat cannot use a workspace its owner can see.
const (
	workspaceIneligibleOrganization  = "it is in a different organization than this chat"
	workspaceIneligibleDormant       = "it is dormant"
	workspaceIneligibleDeleting      = "it is being deleted"
	workspaceIneligibleSSH           = "the chat owner cannot connect to it"
	workspaceIneligibleProject       = "this chat's project does not allow its template"
	workspaceIneligibleProjectAccess = "this chat's project limits its templates, but the chat owner can no longer use the project"
)

// WorkspaceReuse decides which existing workspaces a chat may use. A
// workspace is eligible when it is not deleted, belongs to the chat's
// organization, is owned by the chat owner or shared with them, the chat owner
// may connect to it, and the chat's project allows its template. Access an
// administrator has to every workspace does not make one eligible.
type WorkspaceReuse struct {
	DB             database.Store
	Authorizer     rbac.Authorizer
	OrganizationID uuid.UUID
	OwnerID        uuid.UUID
	// TemplatePolicy loads the chat's project template policy. Nil applies
	// none.
	TemplatePolicy TemplatePolicyFn
}

// WorkspaceCandidate is a workspace owned by or shared with the chat owner.
type WorkspaceCandidate struct {
	Workspace database.Workspace
	// Status is the status of the latest build.
	Status codersdk.WorkspaceStatus
	// Ineligible is why the chat cannot use the workspace, or empty.
	Ineligible string
}

// WorkspaceCandidates are the workspaces the chat owner can see and the
// policy they were checked against.
type WorkspaceCandidates struct {
	Candidates []WorkspaceCandidate
	Policy     TemplatePolicy
	// Truncated is true when the owner may have more workspaces than were
	// read.
	Truncated bool
}

// Candidates reads the chat owner's own and shared workspaces in every
// organization and checks each one. workspaceIDs limits the read when not
// empty.
func (r WorkspaceReuse) Candidates(ctx context.Context, workspaceIDs ...uuid.UUID) (WorkspaceCandidates, error) {
	if r.Authorizer == nil {
		return WorkspaceCandidates{}, xerrors.New("workspace reuse has no authorizer")
	}
	ownerCtx, err := asOwner(ctx, r.DB, r.OwnerID)
	if err != nil {
		return WorkspaceCandidates{}, err
	}
	subject, ok := dbauthz.ActorFromContext(ownerCtx)
	if !ok {
		return WorkspaceCandidates{}, xerrors.New("load chat owner subject")
	}
	var templatePolicy TemplatePolicy
	if r.TemplatePolicy != nil {
		templatePolicy, err = r.TemplatePolicy(ctx)
		if err != nil {
			return WorkspaceCandidates{}, xerrors.Errorf("load project template policy: %w", err)
		}
	}
	rows, err := r.DB.GetWorkspaces(ownerCtx, database.GetWorkspacesParams{
		Deleted:      false,
		UserID:       r.OwnerID,
		WorkspaceIds: workspaceIDs,
		Limit:        listWorkspacesCandidateLimit + 1,
	})
	if err != nil {
		return WorkspaceCandidates{}, xerrors.Errorf("list workspaces: %w", err)
	}
	result := WorkspaceCandidates{Policy: templatePolicy}
	if len(rows) > listWorkspacesCandidateLimit {
		rows = rows[:listWorkspacesCandidateLimit]
		result.Truncated = true
	}
	workspaces, err := database.ConvertWorkspaceRows(rows)
	if err != nil {
		return WorkspaceCandidates{}, xerrors.Errorf("convert workspaces: %w", err)
	}
	for i, workspace := range workspaces {
		candidate := WorkspaceCandidate{
			Workspace: workspace,
			Status: codersdk.ConvertWorkspaceStatus(
				codersdk.ProvisionerJobStatus(rows[i].LatestBuildStatus),
				codersdk.WorkspaceTransition(rows[i].LatestBuildTransition),
			),
		}
		candidate.Ineligible = r.ineligible(ctx, subject, templatePolicy, workspace, rows[i].LatestBuildTransition)
		result.Candidates = append(result.Candidates, candidate)
	}
	return result, nil
}

func (r WorkspaceReuse) ineligible(ctx context.Context, subject rbac.Subject, templatePolicy TemplatePolicy, workspace database.Workspace, transition database.WorkspaceTransition) string {
	switch {
	case workspace.OrganizationID != r.OrganizationID:
		return workspaceIneligibleOrganization
	case workspace.DormantAt.Valid:
		return workspaceIneligibleDormant
	case transition == database.WorkspaceTransitionDelete:
		return workspaceIneligibleDeleting
	}
	if err := r.Authorizer.Authorize(ctx, subject, policy.ActionSSH, workspace.RBACObject()); err != nil {
		return workspaceIneligibleSSH
	}
	if err := templatePolicy.Allows(workspace.TemplateID); err != nil {
		if !templatePolicy.Usable {
			return workspaceIneligibleProjectAccess
		}
		return workspaceIneligibleProject
	}
	return ""
}

// Eligible returns the workspace when the chat may use it. The error names
// the reason only when the chat owner can see the workspace.
func (r WorkspaceReuse) Eligible(ctx context.Context, workspaceID uuid.UUID) (database.Workspace, error) {
	found, err := r.Candidates(ctx, workspaceID)
	if err != nil {
		return database.Workspace{}, err
	}
	for _, candidate := range found.Candidates {
		if candidate.Workspace.ID != workspaceID {
			continue
		}
		if candidate.Ineligible != "" {
			return database.Workspace{}, xerrors.Errorf("this chat cannot use workspace %q: %s", candidate.Workspace.Name, candidate.Ineligible)
		}
		return candidate.Workspace, nil
	}
	return database.Workspace{}, ErrWorkspaceNotEligible
}

// ListWorkspacesOptions configures the list_workspaces tool.
type ListWorkspacesOptions struct {
	ChatID uuid.UUID
	Reuse  WorkspaceReuse
}

type listWorkspacesArgs struct {
	Query string `json:"query,omitempty" description:"Optional workspace name, owner/name, owner username or template name to look for, such as a workspace the user or the project instructions named."`
}

type listedWorkspace struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	OwnerUsername          string `json:"owner_username"`
	OwnerName              string `json:"owner_name,omitempty"`
	Shared                 bool   `json:"shared,omitempty"`
	TemplateID             string `json:"template_id"`
	TemplateName           string `json:"template_name"`
	TemplateDisplayName    string `json:"template_display_name,omitempty"`
	Status                 string `json:"status"`
	ProjectDefaultTemplate bool   `json:"project_default_template,omitempty"`
	Unavailable            string `json:"unavailable_reason,omitempty"`
}

// ListWorkspaces returns a tool that lists the existing workspaces the chat
// may use, so the chat can offer one instead of creating a workspace.
func ListWorkspaces(options ListWorkspacesOptions) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		ListWorkspacesToolName,
		"List the existing workspaces this chat may use: the chat owner's own and shared workspaces in this chat's "+
			"organization that the owner can connect to and that this chat's project allows. "+
			"Call it before create_workspace when the chat has no workspace. "+
			"Instructions that name a workspace, including project instructions, are hints: pass the name as query to check it. "+
			"Follow the "+NextStepField+" field in the result.",
		func(ctx context.Context, args listWorkspacesArgs, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			result, err := runListWorkspaces(ctx, options, args)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return toolResponse(result), nil
		},
	)
}

func runListWorkspaces(ctx context.Context, options ListWorkspacesOptions, args listWorkspacesArgs) (map[string]any, error) {
	reuse := options.Reuse
	ownerCtx, err := asOwner(ctx, reuse.DB, reuse.OwnerID)
	if err != nil {
		return nil, xerrors.Errorf("authorize list_workspaces owner: %w", err)
	}
	chat, err := reuse.DB.GetChatByID(ownerCtx, options.ChatID)
	if err != nil {
		return nil, xerrors.Errorf("load chat: %w", err)
	}
	found, err := reuse.Candidates(ctx)
	if err != nil {
		return nil, err
	}
	def, hasDefault := found.Policy.Default(reuse.OrganizationID)
	list := func(candidates []WorkspaceCandidate) []listedWorkspace {
		listed := make([]listedWorkspace, 0, len(candidates))
		for _, c := range candidates {
			w := c.Workspace
			listed = append(listed, listedWorkspace{
				ID:                     w.ID.String(),
				Name:                   w.Name,
				OwnerUsername:          w.OwnerUsername,
				OwnerName:              w.OwnerName,
				Shared:                 w.OwnerID != reuse.OwnerID,
				TemplateID:             w.TemplateID.String(),
				TemplateName:           w.TemplateName,
				TemplateDisplayName:    w.TemplateDisplayName,
				Status:                 string(c.Status),
				ProjectDefaultTemplate: hasDefault && w.TemplateID == def.ID,
				Unavailable:            c.Ineligible,
			})
		}
		return listed
	}

	var eligible, ineligible []WorkspaceCandidate
	for _, c := range found.Candidates {
		if c.Ineligible == "" {
			eligible = append(eligible, c)
		} else {
			ineligible = append(ineligible, c)
		}
	}
	result := map[string]any{
		"workspaces": list(eligible),
		"count":      len(eligible),
	}
	if found.Truncated {
		result["truncated"] = true
	}
	if hasDefault {
		result["project_hint"] = "project_default_template marks the workspaces built from this chat's project default template. " +
			"It is a hint for choosing among them, not a reason to create a workspace."
	}

	query := strings.TrimSpace(args.Query)
	var match WorkspaceMatch
	if query != "" {
		matches := matchWorkspaces(eligible, query)
		result["query"] = query
		result["matching_workspace_ids"] = workspaceIDs(matches)
		switch len(matches) {
		case 0:
			match = WorkspaceMatchNone
			if unavailable := matchWorkspaces(ineligible, query); len(unavailable) > 0 {
				result["unavailable"] = list(unavailable)
			}
		case 1:
			match = WorkspaceMatchUnique
		default:
			match = WorkspaceMatchAmbiguous
		}
		result["match"] = string(match)
	}

	switch {
	case chat.WorkspaceID.Valid:
		result["current_workspace_id"] = chat.WorkspaceID.UUID.String()
		result[NextStepField] = NextStepWorkspaceBound
	case match == WorkspaceMatchUnique:
		result[NextStepField] = NextStepReuseUnique
	case match == WorkspaceMatchAmbiguous:
		result[NextStepField] = NextStepReuseAmbiguous
	case match == WorkspaceMatchNone:
		result[NextStepField] = NextStepReuseUnavailable
	case len(eligible) > 0:
		result[NextStepField] = NextStepReuseChoose
	default:
		result[NextStepField] = NextStepReuseNone
	}
	return result, nil
}

// matchWorkspaces returns the candidates named by query: an exact name or
// owner/name when any match, else a name that contains the query or an exact
// owner username or template name.
func matchWorkspaces(candidates []WorkspaceCandidate, query string) []WorkspaceCandidate {
	q := strings.ToLower(strings.TrimSpace(query))
	exact := slices.DeleteFunc(slices.Clone(candidates), func(c WorkspaceCandidate) bool {
		w := c.Workspace
		name := strings.ToLower(w.Name)
		return name != q && strings.ToLower(w.OwnerUsername)+"/"+name != q
	})
	if len(exact) > 0 {
		return exact
	}
	return slices.DeleteFunc(slices.Clone(candidates), func(c WorkspaceCandidate) bool {
		w := c.Workspace
		return !strings.Contains(strings.ToLower(w.Name), q) &&
			strings.ToLower(w.OwnerUsername) != q &&
			strings.ToLower(w.TemplateName) != q &&
			strings.ToLower(strings.TrimSpace(w.TemplateDisplayName)) != q
	})
}

func workspaceIDs(candidates []WorkspaceCandidate) []string {
	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.Workspace.ID.String())
	}
	return ids
}

// workspaceReuseHintTool tells create_workspace to look for an existing
// workspace first.
type workspaceReuseHintTool struct {
	fantasy.AgentTool
}

// WithWorkspaceReuseHint adds the list_workspaces step to a create_workspace
// tool's description.
func WithWorkspaceReuseHint(tool fantasy.AgentTool) fantasy.AgentTool {
	return workspaceReuseHintTool{AgentTool: tool}
}

func (t workspaceReuseHintTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Description += " Call " + ListWorkspacesToolName + " first: when an existing workspace fits the task, " +
		"ask the user to attach it instead of creating a new one, and tell the user before you create one."
	return info
}
