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

// listWorkspacesCandidateLimit bounds the workspaces one read returns.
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
	// WorkspaceMatchIncomplete is a query that matched more workspaces than
	// one read returns, so the matches are not known.
	WorkspaceMatchIncomplete WorkspaceMatch = "incomplete"
	// WorkspaceMatchUnavailable is a query that names a workspace exactly,
	// but the chat cannot use it. Workspaces whose names only contain the
	// query are not offered in its place.
	WorkspaceMatchUnavailable WorkspaceMatch = "unavailable"
	// WorkspaceMatchNeedsOwner is a bare name that names more than one
	// workspace exactly, and the chat cannot use some of them. Only the
	// eligible ones are listed, and none is the one meant until the user
	// names its owner.
	WorkspaceMatchNeedsOwner WorkspaceMatch = "needs_owner"
)

// WorkspaceUnavailableExplanation says why a workspace may be missing from
// list_workspaces without naming the workspace or the reason, since the
// chat must not learn about workspaces it cannot use.
const WorkspaceUnavailableExplanation = "A workspace is not listed when it is in another organization, " +
	"is dormant or being deleted, the chat owner cannot connect to it, or this chat's project does not allow its template. " +
	"Which reason applies to a workspace is not shown."

// Next steps of a list_workspaces result.
const (
	NextStepWorkspaceBound = "This chat already has a workspace, current_workspace_id. Keep using it. " +
		"Existing workspaces are never swapped in for a chat's workspace."
	NextStepReuseUnique = "Exactly one eligible workspace matches the query. Tell the user its name, owner and template, " +
		"and ask to attach it with " + RequestWorkspaceAttachmentToolName + ", passing its id as workspace_id and owner_username/name as workspace. " +
		"Do not create a new workspace instead."
	NextStepReuseAmbiguous = "More than one eligible workspace matches the query. Ask the user which one to attach, " +
		"then call " + RequestWorkspaceAttachmentToolName + " with its id and owner_username/name. " +
		"Do not choose one yourself and do not create a new workspace."
	NextStepReuseUnavailable = "No eligible workspace matches the query. Tell the user, explain with unavailable_explanation " +
		"why a workspace they expect may be missing, and ask before you create a new workspace."
	NextStepReuseNamedUnavailable = "The workspace the query names cannot be used by this chat. Tell the user, " +
		"explain with unavailable_explanation why, and ask whether they want another workspace before you list others or create one. " +
		"Do not offer a workspace with a similar name as the one they named."
	NextStepReuseNeedsOwner = "The name in the query names more than one workspace, and this chat cannot use all of them, " +
		"so the listed workspace may not be the one meant. Ask the user which owner's workspace they mean and pass owner/name as query. " +
		"Do not ask to attach a listed workspace until the user names its owner, and do not create a new workspace."
	NextStepReuseIncompleteQuery = "More workspaces match the query than one list returns, so these results are incomplete. " +
		"Ask the user for the exact workspace name or owner/name and pass it as query. " +
		"Do not choose one yourself and do not create a new workspace."
	NextStepReuseIncomplete = "The chat owner has more workspaces than one list returns, so these results are incomplete. " +
		"Ask the user which workspace to use and pass its name or owner/name as query. " +
		"Do not create a new workspace because none listed fits."
	NextStepReuseChoose = "If one of these workspaces fits the task, ask to attach it with " + RequestWorkspaceAttachmentToolName +
		", passing its id and owner_username/name, instead of creating a new workspace. " +
		"A project default template alone is no reason to create one."
	NextStepReuseNone = "No existing workspace is eligible for this chat. Tell the user before you create one with create_workspace."
)

// ErrWorkspaceNotEligible is the error for a workspace the chat cannot use.
// It names neither the workspace nor the reason.
var ErrWorkspaceNotEligible = xerrors.New("workspace not found or not eligible for this chat. " + WorkspaceUnavailableExplanation)

// Reasons the chat cannot use a workspace in its organization. They stay
// internal: the chat only sees WorkspaceUnavailableExplanation.
const (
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
	// TemplatePolicy loads the chat's project template policy from DB. Nil
	// applies none.
	TemplatePolicy TemplatePolicyLoader
}

// TemplatePolicyLoader loads the template policy of one chat from db. A
// WorkspaceReuse passes its DB, so a check that runs in a transaction reads
// the policy on the transaction too.
type TemplatePolicyLoader func(ctx context.Context, db database.Store) (TemplatePolicy, error)

// WorkspaceCandidate is a workspace in the chat's organization owned by or
// shared with the chat owner.
type WorkspaceCandidate struct {
	Workspace database.Workspace
	// Status is the status of the latest build.
	Status codersdk.WorkspaceStatus
	// Ineligible is why the chat cannot use the workspace, or empty. It is
	// never shown to the chat.
	Ineligible string
}

// WorkspaceCandidates are the workspaces read and the policy they were
// checked against.
type WorkspaceCandidates struct {
	Candidates []WorkspaceCandidate
	Policy     TemplatePolicy
	// Truncated is true when a read returned its limit, so more workspaces
	// may match than were read.
	Truncated bool
}

// workspaceFilter narrows one read of the chat owner's workspaces.
type workspaceFilter struct {
	ids            []uuid.UUID
	name           string
	ownerUsernames []string
	templateNames  []string
}

// Candidates reads the chat owner's own and shared workspaces in the chat's
// organization and checks each one. workspaceIDs limits the read when not
// empty.
func (r WorkspaceReuse) Candidates(ctx context.Context, workspaceIDs ...uuid.UUID) (WorkspaceCandidates, error) {
	return r.readCandidates(ctx, workspaceFilter{ids: workspaceIDs})
}

// Search reads the workspaces query may name: owner/name reads the owner's
// workspaces whose name contains name, anything else reads names that
// contain it, an exact owner username and an exact template name.
func (r WorkspaceReuse) Search(ctx context.Context, query string) (WorkspaceCandidates, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	if owner, name, ok := strings.Cut(q, "/"); ok {
		return r.readCandidates(ctx, workspaceFilter{name: name, ownerUsernames: []string{owner}})
	}
	return r.readCandidates(ctx,
		workspaceFilter{name: q},
		workspaceFilter{ownerUsernames: []string{q}},
		workspaceFilter{templateNames: []string{q}},
	)
}

func (r WorkspaceReuse) readCandidates(ctx context.Context, filters ...workspaceFilter) (WorkspaceCandidates, error) {
	if r.Authorizer == nil {
		return WorkspaceCandidates{}, xerrors.New("workspace reuse has no authorizer")
	}
	// A nil organization would read every organization.
	if r.OrganizationID == uuid.Nil {
		return WorkspaceCandidates{}, xerrors.New("workspace reuse has no organization")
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
		templatePolicy, err = r.TemplatePolicy(ctx, r.DB)
		if err != nil {
			return WorkspaceCandidates{}, xerrors.Errorf("load project template policy: %w", err)
		}
	}
	result := WorkspaceCandidates{Policy: templatePolicy}
	seen := map[uuid.UUID]bool{}
	for _, filter := range filters {
		rows, err := r.DB.GetWorkspaces(ownerCtx, database.GetWorkspacesParams{
			Deleted:        false,
			UserID:         r.OwnerID,
			RequesterID:    r.OwnerID,
			OrganizationID: r.OrganizationID,
			WorkspaceIds:   filter.ids,
			Name:           filter.name,
			OwnerUsernames: filter.ownerUsernames,
			TemplateNames:  filter.templateNames,
			Limit:          listWorkspacesCandidateLimit + 1,
		})
		if err != nil {
			return WorkspaceCandidates{}, xerrors.Errorf("list workspaces: %w", err)
		}
		if len(rows) > listWorkspacesCandidateLimit {
			rows = rows[:listWorkspacesCandidateLimit]
			result.Truncated = true
		}
		workspaces, err := database.ConvertWorkspaceRows(rows)
		if err != nil {
			return WorkspaceCandidates{}, xerrors.Errorf("convert workspaces: %w", err)
		}
		for i, workspace := range workspaces {
			if seen[workspace.ID] {
				continue
			}
			seen[workspace.ID] = true
			result.Candidates = append(result.Candidates, WorkspaceCandidate{
				Workspace: workspace,
				Status: codersdk.ConvertWorkspaceStatus(
					codersdk.ProvisionerJobStatus(rows[i].LatestBuildStatus),
					codersdk.WorkspaceTransition(rows[i].LatestBuildTransition),
				),
				Ineligible: r.ineligible(ctx, subject, templatePolicy, workspace, rows[i].LatestBuildTransition),
			})
		}
	}
	return result, nil
}

func (r WorkspaceReuse) ineligible(ctx context.Context, subject rbac.Subject, templatePolicy TemplatePolicy, workspace database.Workspace, transition database.WorkspaceTransition) string {
	switch {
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

// Eligible returns the workspace when the chat may use it, else
// ErrWorkspaceNotEligible.
func (r WorkspaceReuse) Eligible(ctx context.Context, workspaceID uuid.UUID) (database.Workspace, error) {
	candidate, err := r.eligibleCandidate(ctx, workspaceID)
	if err != nil {
		return database.Workspace{}, err
	}
	return candidate.Workspace, nil
}

func (r WorkspaceReuse) eligibleCandidate(ctx context.Context, workspaceID uuid.UUID) (WorkspaceCandidate, error) {
	found, err := r.Candidates(ctx, workspaceID)
	if err != nil {
		return WorkspaceCandidate{}, err
	}
	for _, candidate := range found.Candidates {
		if candidate.Workspace.ID == workspaceID && candidate.Ineligible == "" {
			return candidate, nil
		}
	}
	return WorkspaceCandidate{}, ErrWorkspaceNotEligible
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
	query := strings.TrimSpace(args.Query)
	var found WorkspaceCandidates
	if query == "" {
		found, err = reuse.Candidates(ctx)
	} else {
		found, err = reuse.Search(ctx, query)
	}
	if err != nil {
		return nil, err
	}
	// The query is matched against every workspace read, eligible or not,
	// so an exact name the chat cannot use is not replaced by a similar one.
	named := found.Candidates
	exact := false
	if query != "" {
		named, exact = matchWorkspaces(named, query)
	}
	eligible := slices.DeleteFunc(slices.Clone(named), func(c WorkspaceCandidate) bool {
		return c.Ineligible != ""
	})
	var match WorkspaceMatch
	if query != "" {
		switch {
		case found.Truncated:
			match = WorkspaceMatchIncomplete
		case exact && len(eligible) == 0:
			match = WorkspaceMatchUnavailable
		case exact && len(eligible) < len(named):
			// An exact owner/name names one workspace, so this is a bare
			// name shared across owners. It is not a unique preference.
			match = WorkspaceMatchNeedsOwner
		case len(eligible) == 0:
			match = WorkspaceMatchNone
		case len(eligible) == 1:
			match = WorkspaceMatchUnique
		default:
			match = WorkspaceMatchAmbiguous
		}
	}

	def, hasDefault := found.Policy.Default(reuse.OrganizationID)
	listed := make([]listedWorkspace, 0, len(eligible))
	for _, c := range eligible {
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
		})
	}
	result := map[string]any{
		"workspaces":              listed,
		"count":                   len(listed),
		"complete":                !found.Truncated,
		"unavailable_explanation": WorkspaceUnavailableExplanation,
	}
	if hasDefault {
		result["project_hint"] = "project_default_template marks the workspaces built from this chat's project default template. " +
			"It is a hint for choosing among them, not a reason to create a workspace."
	}
	if query != "" {
		result["query"] = query
		result["match"] = string(match)
	}

	switch {
	case chat.WorkspaceID.Valid:
		result["current_workspace_id"] = chat.WorkspaceID.UUID.String()
		result[NextStepField] = NextStepWorkspaceBound
	case found.Truncated && query != "":
		result[NextStepField] = NextStepReuseIncompleteQuery
	case found.Truncated:
		result[NextStepField] = NextStepReuseIncomplete
	case match == WorkspaceMatchUnique:
		result[NextStepField] = NextStepReuseUnique
	case match == WorkspaceMatchAmbiguous:
		result[NextStepField] = NextStepReuseAmbiguous
	case match == WorkspaceMatchUnavailable:
		result[NextStepField] = NextStepReuseNamedUnavailable
	case match == WorkspaceMatchNeedsOwner:
		result[NextStepField] = NextStepReuseNeedsOwner
	case match == WorkspaceMatchNone:
		result[NextStepField] = NextStepReuseUnavailable
	case len(listed) > 0:
		result[NextStepField] = NextStepReuseChoose
	default:
		result[NextStepField] = NextStepReuseNone
	}
	return result, nil
}

// matchWorkspaces returns the candidates named by query and whether they
// match exactly: an exact name or owner/name when any match, else a name
// that contains the query, an owner/name whose name contains it, or an exact
// owner username or template name.
func matchWorkspaces(candidates []WorkspaceCandidate, query string) ([]WorkspaceCandidate, bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	exact := slices.DeleteFunc(slices.Clone(candidates), func(c WorkspaceCandidate) bool {
		w := c.Workspace
		name := strings.ToLower(w.Name)
		return name != q && strings.ToLower(w.OwnerUsername)+"/"+name != q
	})
	if len(exact) > 0 {
		return exact, true
	}
	owner, namePart, hasOwner := strings.Cut(q, "/")
	return slices.DeleteFunc(slices.Clone(candidates), func(c WorkspaceCandidate) bool {
		w := c.Workspace
		name := strings.ToLower(w.Name)
		if hasOwner {
			return strings.ToLower(w.OwnerUsername) != owner || !strings.Contains(name, namePart)
		}
		return !strings.Contains(name, q) &&
			strings.ToLower(w.OwnerUsername) != q &&
			strings.ToLower(w.TemplateName) != q
	}), false
}

// workspaceReuseHintTool tells create_workspace to look for an existing
// workspace first, and holds it back while an attachment request waits for
// the user.
type workspaceReuseHintTool struct {
	fantasy.AgentTool
	guard *WorkspaceAttachmentGuard
}

// WithWorkspaceReuseHint adds the list_workspaces step to a create_workspace
// tool's description. A non-nil guard refuses to create a workspace while an
// attachment request of the chat waits for the user's answer.
func WithWorkspaceReuseHint(tool fantasy.AgentTool, guard *WorkspaceAttachmentGuard) fantasy.AgentTool {
	return workspaceReuseHintTool{AgentTool: tool, guard: guard}
}

func (t workspaceReuseHintTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Description += " Call " + ListWorkspacesToolName + " first: when an existing workspace fits the task, " +
		"ask to attach it with " + RequestWorkspaceAttachmentToolName + " instead of creating a new one, and tell the user before you create one."
	return info
}

func (t workspaceReuseHintTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if t.guard != nil {
		waiting, done, err := t.guard.begin(ctx)
		if err != nil {
			return fantasy.NewTextErrorResponse(xerrors.Errorf("check workspace attachment requests: %w", err).Error()), nil
		}
		if waiting {
			return fantasy.NewTextErrorResponse(ErrWorkspaceAttachmentPending.Error()), nil
		}
		defer done()
	}
	return t.AgentTool.Run(ctx, call)
}
