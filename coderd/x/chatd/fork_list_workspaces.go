package chatd

// This file is fork code: it holds the list_workspaces tool of the
// fork-workspace-reuse experiment and the rules that say which existing
// workspaces a chat may use instead of a new one.

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

const (
	listWorkspacesToolName = "list_workspaces"
	// forkWorkspaceReadLimit bounds one read, forkWorkspaceShowLimit one result.
	forkWorkspaceReadLimit = 100
	forkWorkspaceShowLimit = 25
)

// How the workspaces that a chat may use match a query.
const (
	forkWorkspaceMatchUnique    = "unique"
	forkWorkspaceMatchAmbiguous = "ambiguous"
	forkWorkspaceMatchNone      = "none"
	// Not every match was read or shown.
	forkWorkspaceMatchIncomplete = "incomplete"
	// The query is the exact name of a workspace that the chat cannot use.
	// Similar names are not offered in its place.
	forkWorkspaceMatchUnavailable = "unavailable"
	// The query is the exact name of workspaces of several owners, and the
	// chat cannot use all of them.
	forkWorkspaceMatchNeedsOwner = "needs_owner"
)

// The next steps of a result. None of them says why a workspace is missing.
const (
	// forkWorkspaceAttachStep is the one place that says how a chat gets an
	// existing workspace.
	forkWorkspaceAttachStep = "Call request_workspace with its id and owner/name to ask the user for it. "

	forkWorkspaceNextBound       = "This chat already has a workspace, current_workspace_id. Keep using it. Another workspace does not replace it."
	forkWorkspaceNextUnique      = "One workspace matches. " + forkWorkspaceAttachStep + "Do not create a workspace instead."
	forkWorkspaceNextAmbiguous   = "Several workspaces match. Ask the user which one to use and do not choose one yourself. " + forkWorkspaceAttachStep + "Do not create a workspace instead."
	forkWorkspaceNextNone        = "No workspace that this chat can use matches. Tell the user, and ask before you create one."
	forkWorkspaceNextUnavailable = "This chat cannot use the workspace that the query names, and the reason is not shown. Tell the user, and ask before you use another one or create one. Do not offer a similar name in its place."
	forkWorkspaceNextNeedsOwner  = "Workspaces of several owners have this name, and this chat cannot use all of them, so a listed one may not be the one meant. Ask the user for the owner and pass owner/name as query."
	forkWorkspaceNextNarrow      = "Not every match is listed. Ask the user for the exact name or owner/name and pass it as query. Do not choose one yourself and do not create a workspace."
	forkWorkspaceNextPartial     = "Not every workspace is listed. Ask the user which one to use and pass its name as query. Do not create a workspace because none of these fits."
	forkWorkspaceNextChoose      = "If one of these fits the task, use it instead of a new workspace. " + forkWorkspaceAttachStep
	forkWorkspaceNextEmpty       = "This chat can use no existing workspace. If the task needs one, use list_templates and create_workspace."
)

type forkListWorkspacesArgs struct {
	Query string `json:"query,omitempty" description:"Optional workspace name, part of a name, or owner/name."`
}

type forkListedWorkspace struct {
	ID       uuid.UUID                `json:"id"`
	Name     string                   `json:"name"`
	Owner    string                   `json:"owner"`
	Shared   bool                     `json:"shared,omitempty"`
	Template string                   `json:"template"`
	Status   codersdk.WorkspaceStatus `json:"status"`
}

type forkListWorkspacesResult struct {
	Workspaces         []forkListedWorkspace `json:"workspaces"`
	Complete           bool                  `json:"complete"`
	Match              string                `json:"match,omitempty"`
	CurrentWorkspaceID *uuid.UUID            `json:"current_workspace_id,omitempty"`
	NextStep           string                `json:"next_step"`
}

// workspaceReuseEnabled reports whether chat gets list_workspaces and
// request_workspace. Only a root chat does.
func (p *Server) workspaceReuseEnabled(chat database.Chat) bool {
	return p.experiments.Enabled(codersdk.ExperimentForkWorkspaceReuse) && !chat.ParentChatID.Valid && !isExploreSubagentMode(chat.Mode)
}

func (p *Server) listWorkspacesTool(chat database.Chat) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		listWorkspacesToolName,
		"List the existing workspaces that this chat can use instead of a new one. "+
			"They are in this chat's organization, belong to the chat owner or are shared with them, "+
			"can be reached by the owner over SSH, are not dormant or being deleted, "+
			"and use a template that agents and this chat's project may use. "+
			"The result does not mention any other workspace. "+
			"To check a workspace that the user or the project instructions name, pass its name as query. "+
			"Follow the "+chattool.NextStepField+" field in the result. The call changes nothing.",
		func(ctx context.Context, args forkListWorkspacesArgs, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			result, err := p.listWorkspaces(ctx, chat, strings.TrimSpace(args.Query))
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return toolJSONResponse(result), nil
		},
	)
}

func (p *Server) listWorkspaces(ctx context.Context, chat database.Chat, query string) (forkListWorkspacesResult, error) {
	owner, err := p.chatOwnerSubject(ctx, chat.OwnerID)
	if err != nil {
		return forkListWorkspacesResult{}, err
	}
	//nolint:gocritic // The chat owner's permissions decide what the chat sees.
	ctx = dbauthz.As(ctx, owner)

	var filter database.GetWorkspacesParams
	ownerName, name, hasOwner := strings.Cut(query, "/")
	if hasOwner {
		filter.OwnerUsernames = []string{strings.ToLower(ownerName)}
	} else {
		name = query
	}
	filter.Name = name
	found, complete, err := p.forkWorkspaceCandidates(ctx, p.db, chat, filter)
	if err != nil {
		return forkListWorkspacesResult{}, err
	}
	// One owner can have more matches than one read returns, but only one
	// workspace of this exact name.
	if hasOwner && !complete {
		exact, err := p.db.GetWorkspaceByOwnerIDAndName(ctx, database.GetWorkspaceByOwnerIDAndNameParams{OwnerID: found[0].OwnerID, Name: name})
		if err != nil && !httpapi.Is404Error(err) {
			return forkListWorkspacesResult{}, xerrors.Errorf("get workspace: %w", err)
		}
		if err == nil {
			only, _, err := p.forkWorkspaceCandidates(ctx, p.db, chat, database.GetWorkspacesParams{WorkspaceIds: []uuid.UUID{exact.ID}})
			if err != nil {
				return forkListWorkspacesResult{}, err
			}
			if len(only) > 0 {
				found, complete = only, true
			}
		}
	}
	// An exact name counts also when the chat cannot use the workspace, so a
	// similar name does not take its place.
	isExact := func(c forkWorkspaceCandidate) bool { return strings.EqualFold(c.Name, name) }
	exact := query != "" && slices.ContainsFunc(found, isExact)
	named := 0
	result := forkListWorkspacesResult{Workspaces: []forkListedWorkspace{}, Complete: complete}
	for _, c := range found {
		if exact && !isExact(c) {
			continue
		}
		named++
		if !c.usable {
			continue
		}
		if len(result.Workspaces) == forkWorkspaceShowLimit {
			result.Complete = false
			break
		}
		result.Workspaces = append(result.Workspaces, c.listed(chat))
	}

	usable := len(result.Workspaces)
	switch {
	case query == "" && !result.Complete:
		result.NextStep = forkWorkspaceNextPartial
	case query == "" && usable == 0:
		result.NextStep = forkWorkspaceNextEmpty
	case query == "":
		result.NextStep = forkWorkspaceNextChoose
	case !result.Complete:
		result.Match, result.NextStep = forkWorkspaceMatchIncomplete, forkWorkspaceNextNarrow
	case exact && usable == 0:
		result.Match, result.NextStep = forkWorkspaceMatchUnavailable, forkWorkspaceNextUnavailable
	case exact && usable < named:
		result.Match, result.NextStep = forkWorkspaceMatchNeedsOwner, forkWorkspaceNextNeedsOwner
	case usable == 0:
		result.Match, result.NextStep = forkWorkspaceMatchNone, forkWorkspaceNextNone
	case usable == 1:
		result.Match, result.NextStep = forkWorkspaceMatchUnique, forkWorkspaceNextUnique
	default:
		result.Match, result.NextStep = forkWorkspaceMatchAmbiguous, forkWorkspaceNextAmbiguous
	}

	// The turn may have created a workspace since it read the chat.
	bound, err := boundWorkspace(ctx, p.db, chat.ID)
	if err != nil {
		return forkListWorkspacesResult{}, err
	}
	if bound.Valid {
		result.CurrentWorkspaceID, result.NextStep = &bound.UUID, forkWorkspaceNextBound
	}
	return result, nil
}

// boundWorkspace returns the ID of the chat's workspace. It is not valid when
// the chat has none or it was deleted. ctx must act as the chat owner.
func boundWorkspace(ctx context.Context, db database.Store, chatID uuid.UUID) (uuid.NullUUID, error) {
	chat, err := db.GetChatByID(ctx, chatID)
	if err != nil {
		return uuid.NullUUID{}, xerrors.Errorf("get chat: %w", err)
	}
	if !chat.WorkspaceID.Valid {
		return uuid.NullUUID{}, nil
	}
	workspace, err := db.GetWorkspaceByID(ctx, chat.WorkspaceID.UUID)
	if err != nil && !httpapi.Is404Error(err) {
		return uuid.NullUUID{}, xerrors.Errorf("get workspace: %w", err)
	}
	return uuid.NullUUID{UUID: chat.WorkspaceID.UUID, Valid: err == nil && !workspace.Deleted}, nil
}

// forkWorkspaceCandidate is a workspace that the chat owner owns or was given.
type forkWorkspaceCandidate struct {
	database.Workspace
	status codersdk.WorkspaceStatus
	// usable is false when a rule refuses the workspace. The chat may learn
	// that a name it asked for is refused, and never which rule refused it.
	usable bool
}

func (c forkWorkspaceCandidate) listed(chat database.Chat) forkListedWorkspace {
	return forkListedWorkspace{
		ID:       c.ID,
		Name:     c.Name,
		Owner:    c.OwnerUsername,
		Shared:   c.OwnerID != chat.OwnerID,
		Template: c.TemplateName,
		Status:   c.status,
	}
}

// forkWorkspaceCandidates reads the workspaces of filter in the chat's
// organization that the chat owner owns or was given, and applies the rules.
// ctx must act as the chat owner. An administrator can read every workspace,
// so the read names the owner and does not rely on their permissions. It
// returns false when more workspaces match than it read.
func (p *Server) forkWorkspaceCandidates(ctx context.Context, db database.Store, chat database.Chat, filter database.GetWorkspacesParams) ([]forkWorkspaceCandidate, bool, error) {
	filter.UserID, filter.RequesterID = chat.OwnerID, chat.OwnerID
	filter.OrganizationID = chat.OrganizationID
	filter.Limit = forkWorkspaceReadLimit + 1
	rows, err := db.GetWorkspaces(ctx, filter)
	if err != nil {
		return nil, false, xerrors.Errorf("get workspaces: %w", err)
	}
	if len(rows) == 0 {
		return nil, true, nil
	}
	complete := len(rows) <= forkWorkspaceReadLimit
	rows = rows[:min(len(rows), forkWorkspaceReadLimit)]
	workspaces, err := database.ConvertWorkspaceRows(rows)
	if err != nil {
		return nil, false, xerrors.Errorf("convert workspaces: %w", err)
	}

	templateIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		templateIDs = append(templateIDs, row.TemplateID)
	}
	// The same rule as create_workspace: the owner can read the template, and
	// it allows agents.
	templates, err := db.GetTemplatesWithFilter(ctx, database.GetTemplatesWithFilterParams{
		OrganizationID: chat.OrganizationID,
		IDs:            templateIDs,
		AgentsAllowed:  sql.NullBool{Bool: true, Valid: true},
	})
	if err != nil {
		return nil, false, xerrors.Errorf("get templates: %w", err)
	}
	policy, err := p.readForkTemplatePolicy(ctx, db, chat)
	if err != nil {
		return nil, false, err
	}

	candidates := make([]forkWorkspaceCandidate, 0, len(rows))
	for i, workspace := range workspaces {
		transition := rows[i].LatestBuildTransition
		candidates = append(candidates, forkWorkspaceCandidate{
			Workspace: workspace,
			status:    codersdk.ConvertWorkspaceStatus(codersdk.ProvisionerJobStatus(rows[i].LatestBuildStatus), codersdk.WorkspaceTransition(transition)),
			// Nobody has SSH access to a dormant workspace.
			usable: transition != database.WorkspaceTransitionDelete &&
				slices.ContainsFunc(templates, func(t database.Template) bool { return t.ID == workspace.TemplateID }) &&
				policy.Allows(workspace.TemplateID) &&
				p.forkMayUpload != nil && p.forkMayUpload(ctx, workspace),
		})
	}
	return candidates, complete, nil
}
