package chattool

// This file is fork code: it lets a chat ask to attach an existing workspace,
// behind the fork-workspace-reuse experiment. A request pins the workspace
// ID and owner/name the chat listed. The user confirms it unless their
// organization allows and they chose to skip confirmation, and every
// attachment checks eligibility, identity and policy again.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// RequestWorkspaceAttachmentToolName is the name of the tool that asks to
// attach an existing workspace to a chat.
const RequestWorkspaceAttachmentToolName = "request_workspace_attachment"

// WorkspaceAttachmentResultPrefix starts the message that tells a chat the
// answer to its attachment request. The tool call ID and a colon follow it.
const WorkspaceAttachmentResultPrefix = "Workspace attachment result for " + RequestWorkspaceAttachmentToolName + " call "

var (
	// ErrChatWorkspaceBound is the error for attaching a workspace to a chat
	// that already has another one. A chat's workspace is never swapped.
	ErrChatWorkspaceBound = xerrors.New("this chat already has a workspace, and a chat's workspace is never swapped")
	// ErrWorkspaceAttachmentTargetChanged is the error for a workspace whose
	// ID, owner or name no longer match the request, such as a renamed
	// workspace or a new workspace with the old name.
	ErrWorkspaceAttachmentTargetChanged = xerrors.New("the workspace no longer matches the requested workspace_id and owner/name, so it was not attached. " +
		"Call " + ListWorkspacesToolName + " again and ask the user")
	// ErrWorkspaceAttachmentNotPending is the error for answering a request
	// that was answered another way, or replaced.
	ErrWorkspaceAttachmentNotPending = xerrors.New("this attachment request was already answered or was replaced, so it can no longer be answered")
	// ErrWorkspaceAttachmentMismatch is the error for an answer that names
	// another workspace than the request it answers, such as an answer to a
	// request the user was not shown.
	ErrWorkspaceAttachmentMismatch = xerrors.New("the answer names another workspace than the attachment request")
	// ErrWorkspaceAttachmentPending is the error create_workspace returns
	// while an attachment request waits for the user's answer.
	ErrWorkspaceAttachmentPending = xerrors.New("a " + RequestWorkspaceAttachmentToolName + " request is waiting for the user's answer. " +
		"Do not create a workspace now. End your turn and wait for the answer, or for the user to ask for a new workspace")
	// ErrWorkspaceCreationInProgress is the error for a request made while
	// create_workspace runs in the same turn.
	ErrWorkspaceCreationInProgress = xerrors.New("create_workspace is running for this chat. " +
		"Wait for its result, and do not ask to attach a workspace while one is being created")
)

// Next steps of a request_workspace_attachment result.
const (
	NextStepAttachmentAttached = "The workspace is attached to this chat. Use it for the task."
	NextStepAttachmentDenied   = "The user did not attach this workspace. Do not request it again or create a workspace " +
		"unless the user asks. Ask the user how to continue."
	NextStepAttachmentRefused = "The workspace was not attached: it is no longer eligible for this chat, no longer matches the request, " +
		"or the chat already has a workspace. Call " + ListWorkspacesToolName + " again and ask the user."
	NextStepAttachmentSuperseded = "This request was replaced by a later request or a later message and can no longer be answered. " +
		"Follow the user's latest message."
)

// nextStepAttachmentPending is the next step of a request that waits for
// the user.
func nextStepAttachmentPending(toolCallID string) string {
	return "The user must confirm this attachment in the chat. Tell the user which workspace you asked to attach, " +
		"by owner/name and template, and end your turn. Their answer arrives as a message that starts with \"" +
		WorkspaceAttachmentResultPrefix + toolCallID + ":\". " +
		"Do not create a workspace or request another attachment while you wait."
}

// WorkspaceAttachmentTarget is the workspace a request names: the ID the
// chat listed and the owner and name it had then.
type WorkspaceAttachmentTarget struct {
	WorkspaceID   uuid.UUID
	OwnerID       uuid.UUID
	OwnerUsername string
	Name          string
}

// CheckTarget returns the workspace when the chat may use it and it still has
// the target's ID, owner and name. A renamed workspace, or another workspace
// with the target's name, is not the target.
func (r WorkspaceReuse) CheckTarget(ctx context.Context, target WorkspaceAttachmentTarget) (WorkspaceCandidate, error) {
	candidate, err := r.eligibleCandidate(ctx, target.WorkspaceID)
	if err != nil {
		return WorkspaceCandidate{}, err
	}
	w := candidate.Workspace
	if w.OwnerID != target.OwnerID ||
		!strings.EqualFold(w.OwnerUsername, target.OwnerUsername) ||
		!strings.EqualFold(w.Name, target.Name) {
		return WorkspaceCandidate{}, ErrWorkspaceAttachmentTargetChanged
	}
	return candidate, nil
}

// Attach binds the target to the chat after it checks the target again. Run
// it in a transaction, with r.DB the transaction and ctx the chat owner's.
// A chat bound to the target already is left as it is, and a chat bound to
// another workspace returns ErrChatWorkspaceBound.
func (r WorkspaceReuse) Attach(ctx context.Context, chatID uuid.UUID, target WorkspaceAttachmentTarget) (database.Chat, error) {
	chat, err := r.DB.GetChatByIDForUpdate(ctx, chatID)
	if err != nil {
		return database.Chat{}, xerrors.Errorf("lock chat: %w", err)
	}
	if chat.WorkspaceID.Valid {
		if chat.WorkspaceID.UUID == target.WorkspaceID {
			return chat, nil
		}
		return database.Chat{}, ErrChatWorkspaceBound
	}
	if _, err := r.CheckTarget(ctx, target); err != nil {
		return database.Chat{}, err
	}
	return r.bind(ctx, chatID, target.WorkspaceID)
}

func (r WorkspaceReuse) bind(ctx context.Context, chatID, workspaceID uuid.UUID) (database.Chat, error) {
	chat, err := r.DB.UpdateChatWorkspaceBinding(ctx, database.UpdateChatWorkspaceBindingParams{
		ID:          chatID,
		WorkspaceID: uuid.NullUUID{UUID: workspaceID, Valid: true},
		// The turn resolves the build and agent, as after a manual bind.
		BuildID: uuid.NullUUID{},
		AgentID: uuid.NullUUID{},
	})
	if err != nil {
		return database.Chat{}, xerrors.Errorf("bind workspace: %w", err)
	}
	return chat, nil
}

// nameAmbiguous reports whether the chat owner sees another workspace with
// the bare name of w, or more workspaces than one read returns. A request
// for such a name is confirmed even when the member skips confirmation.
func (r WorkspaceReuse) nameAmbiguous(ctx context.Context, w database.Workspace) (bool, error) {
	found, err := r.Search(ctx, w.Name)
	if err != nil {
		return false, err
	}
	if found.Truncated {
		return true, nil
	}
	for _, c := range found.Candidates {
		if c.Workspace.ID != w.ID && strings.EqualFold(c.Workspace.Name, w.Name) {
			return true, nil
		}
	}
	return false, nil
}

// lastUserMessageID returns the ID of the chat's newest message a person
// wrote, or 0. An attachment outcome or other system input has no author,
// so it does not make a request stale.
func lastUserMessageID(ctx context.Context, fdb forkdb.Store, chatID uuid.UUID) (int64, error) {
	id, err := fdb.GetLastAuthoredChatUserMessageID(ctx, chatID)
	if err != nil {
		return 0, xerrors.Errorf("get last user message: %w", err)
	}
	return id, nil
}

// supersedePending supersedes the pending request of chatID, if any.
func supersedePending(ctx context.Context, fdb forkdb.Store, organizationID, chatID uuid.UUID) error {
	err := fdb.SupersedePendingChatWorkspaceAttachmentRequests(ctx, forkdb.SupersedePendingChatWorkspaceAttachmentRequestsParams{
		OrganizationID: organizationID,
		ChatID:         chatID,
	})
	if err != nil {
		return xerrors.Errorf("supersede attachment requests: %w", err)
	}
	return nil
}

// RequestWorkspaceAttachmentOptions configures the
// request_workspace_attachment tool.
type RequestWorkspaceAttachmentOptions struct {
	ChatID uuid.UUID
	Reuse  WorkspaceReuse
	// WorkspaceMu serializes the request with create_workspace in a turn.
	WorkspaceMu *sync.Mutex
	// Guard is the guard of the turn's create_workspace. The request fails
	// while the guard lets a creation run.
	Guard *WorkspaceAttachmentGuard
	// OnChatUpdated runs after the tool binds the workspace.
	OnChatUpdated func(database.Chat)
}

type requestWorkspaceAttachmentArgs struct {
	WorkspaceID string `json:"workspace_id" description:"The id of the workspace from list_workspaces."`
	Workspace   string `json:"workspace" description:"The workspace as owner_username/name, exactly as list_workspaces returned it."`
}

// RequestWorkspaceAttachment returns a tool that asks to attach an existing
// workspace to the chat. The user confirms the request unless confirmation is
// off for them and the workspace name is unambiguous.
func RequestWorkspaceAttachment(options RequestWorkspaceAttachmentOptions) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		RequestWorkspaceAttachmentToolName,
		"Ask to attach an existing workspace from "+ListWorkspacesToolName+" to this chat, instead of creating a workspace. "+
			"Pass the workspace's id and its owner_username/name exactly as listed. "+
			"The user usually confirms the attachment, so the result may be pending. "+
			"Follow the "+NextStepField+" field in the result.",
		func(ctx context.Context, args requestWorkspaceAttachmentArgs, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			result, err := runRequestWorkspaceAttachment(ctx, options, args, call.ID)
			if err != nil {
				return fantasy.NewTextErrorResponse(workspaceAttachmentErrorText(err)), nil
			}
			return toolResponse(result), nil
		},
	)
}

func runRequestWorkspaceAttachment(ctx context.Context, options RequestWorkspaceAttachmentOptions, args requestWorkspaceAttachmentArgs, toolCallID string) (map[string]any, error) {
	reuse := options.Reuse
	ownerCtx, err := asOwner(ctx, reuse.DB, reuse.OwnerID)
	if err != nil {
		return nil, xerrors.Errorf("authorize %s owner: %w", RequestWorkspaceAttachmentToolName, err)
	}
	fdb, err := forkdb.From(reuse.DB)
	if err != nil {
		return nil, err
	}
	key := forkdb.GetChatWorkspaceAttachmentRequestParams{
		OrganizationID: reuse.OrganizationID,
		ChatID:         options.ChatID,
		ToolCallID:     toolCallID,
	}
	// A replayed call returns what the first call stored.
	if stored, err := fdb.GetChatWorkspaceAttachmentRequest(ownerCtx, key); err == nil {
		return workspaceAttachmentResult(stored, ""), nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, xerrors.Errorf("get attachment request: %w", err)
	}

	workspaceID, err := uuid.Parse(strings.TrimSpace(args.WorkspaceID))
	if err != nil {
		return nil, xerrors.Errorf("workspace_id must be the id from %s: %w", ListWorkspacesToolName, err)
	}
	ownerName, name, ok := strings.Cut(strings.TrimSpace(args.Workspace), "/")
	if !ok || ownerName == "" || name == "" || strings.Contains(name, "/") {
		return nil, xerrors.Errorf("workspace must be owner_username/name exactly as %s returned it", ListWorkspacesToolName)
	}

	if options.WorkspaceMu != nil {
		options.WorkspaceMu.Lock()
		defer options.WorkspaceMu.Unlock()
	}
	if options.Guard != nil && options.Guard.creating.Load() > 0 {
		return nil, ErrWorkspaceCreationInProgress
	}
	var (
		stored  forkdb.ChatWorkspaceAttachmentRequest
		status  string
		updated *database.Chat
	)
	err = forkdb.InTx(reuse.DB, func(tx database.Store, ftx forkdb.Store) error {
		txReuse := reuse
		txReuse.DB = tx
		chat, err := tx.GetChatByIDForUpdate(ownerCtx, options.ChatID)
		if err != nil {
			return xerrors.Errorf("lock chat: %w", err)
		}
		// A replay that raced the first call sees its row under the lock.
		if row, err := ftx.GetChatWorkspaceAttachmentRequest(ownerCtx, key); err == nil {
			stored = row
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return xerrors.Errorf("get attachment request: %w", err)
		}
		if chat.WorkspaceID.Valid {
			return ErrChatWorkspaceBound
		}
		candidate, err := txReuse.eligibleCandidate(ownerCtx, workspaceID)
		if err != nil {
			return err
		}
		w := candidate.Workspace
		if !strings.EqualFold(w.OwnerUsername, ownerName) || !strings.EqualFold(w.Name, name) {
			return ErrWorkspaceAttachmentTargetChanged
		}
		ambiguous, err := txReuse.nameAmbiguous(ownerCtx, w)
		if err != nil {
			return err
		}
		confirmation, err := LoadWorkspaceReuseConfirmation(ownerCtx, ftx, reuse.OrganizationID, reuse.OwnerID)
		if err != nil {
			return err
		}
		lastUserID, err := lastUserMessageID(ownerCtx, ftx, options.ChatID)
		if err != nil {
			return err
		}
		// One request waits at a time, so an older one cannot be answered
		// after the chat asked again or attached a workspace itself.
		if err := supersedePending(ownerCtx, ftx, reuse.OrganizationID, options.ChatID); err != nil {
			return err
		}
		params := forkdb.InsertChatWorkspaceAttachmentRequestParams{
			ChatID:                 options.ChatID,
			OrganizationID:         chat.OrganizationID,
			ToolCallID:             toolCallID,
			WorkspaceID:            w.ID,
			WorkspaceOwnerID:       w.OwnerID,
			WorkspaceOwnerUsername: w.OwnerUsername,
			WorkspaceName:          w.Name,
			TemplateName:           w.TemplateName,
			ConfirmationRequired:   confirmation.Required() || ambiguous,
			Status:                 forkdb.ChatWorkspaceAttachmentStatusPending,
			LastUserMessageID:      lastUserID,
		}
		if !params.ConfirmationRequired {
			chat, err := txReuse.bind(ownerCtx, options.ChatID, w.ID)
			if err != nil {
				return err
			}
			updated = &chat
			params.Status = forkdb.ChatWorkspaceAttachmentStatusAttached
			params.DecidedAt = sql.NullTime{Time: dbtime.Now(), Valid: true}
		}
		stored, err = ftx.InsertChatWorkspaceAttachmentRequest(ownerCtx, params)
		if err != nil {
			return xerrors.Errorf("insert attachment request: %w", err)
		}
		status = string(candidate.Status)
		return nil
	}, nil)
	if err != nil {
		return nil, err
	}
	if updated != nil && options.OnChatUpdated != nil {
		options.OnChatUpdated(*updated)
	}
	return workspaceAttachmentResult(stored, status), nil
}

// workspaceAttachmentErrorText is the text of a refused request. A known
// refusal reads as its own error, without the transaction's wrapping.
func workspaceAttachmentErrorText(err error) string {
	for _, known := range []error{
		ErrChatWorkspaceBound,
		ErrWorkspaceNotEligible,
		ErrWorkspaceAttachmentTargetChanged,
		ErrWorkspaceCreationInProgress,
	} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return err.Error()
}

// workspaceAttachmentResult is the tool result for a stored request.
// workspaceStatus is the status of the workspace's latest build when the
// call read it, or empty for a replay.
func workspaceAttachmentResult(row forkdb.ChatWorkspaceAttachmentRequest, workspaceStatus string) map[string]any {
	workspace := map[string]any{
		"id":             row.WorkspaceID.String(),
		"name":           row.WorkspaceName,
		"owner_username": row.WorkspaceOwnerUsername,
		"template_name":  row.TemplateName,
	}
	if workspaceStatus != "" {
		workspace["status"] = workspaceStatus
	}
	result := map[string]any{
		"status":                string(row.Status),
		"workspace":             workspace,
		"confirmation_required": row.ConfirmationRequired,
	}
	switch row.Status {
	case forkdb.ChatWorkspaceAttachmentStatusPending:
		result["async"] = true
		result[NextStepField] = nextStepAttachmentPending(row.ToolCallID)
	case forkdb.ChatWorkspaceAttachmentStatusAttached:
		result[NextStepField] = NextStepAttachmentAttached
	case forkdb.ChatWorkspaceAttachmentStatusDenied:
		result[NextStepField] = NextStepAttachmentDenied
	case forkdb.ChatWorkspaceAttachmentStatusRefused:
		result[NextStepField] = NextStepAttachmentRefused
	default:
		result[NextStepField] = NextStepAttachmentSuperseded
	}
	return result
}

// WorkspaceAttachmentAnswer is a user's answer to an attachment request.
// WorkspaceID is the workspace the user was shown, so an answer cannot
// approve a request for another workspace.
type WorkspaceAttachmentAnswer struct {
	ToolCallID  string
	WorkspaceID uuid.UUID
	Approve     bool
}

// WorkspaceAttachmentDecision is the outcome of a user's answer to an
// attachment request.
type WorkspaceAttachmentDecision struct {
	Request forkdb.ChatWorkspaceAttachmentRequest
	// Chat is the chat after the answer bound the workspace, or nil.
	Chat *database.Chat
	// Changed is false when the request already had this answer, so the
	// chat was told before.
	Changed bool
}

// DeliverWorkspaceAttachmentOutcome tells the chat a new answer. It runs in
// the answer's transaction with tx the transaction store, so the answer,
// the binding and the message commit together or not at all.
type DeliverWorkspaceAttachmentOutcome func(tx database.Store, row forkdb.ChatWorkspaceAttachmentRequest) error

// DecideWorkspaceAttachment answers a pending attachment request of chatID
// as the chat owner. An answer that names another workspace than the request
// returns ErrWorkspaceAttachmentMismatch and changes nothing. An approval
// attaches the workspace only when it is still eligible and still matches
// the request, and when the chat has no other workspace; otherwise the
// request is refused. A request the user wrote a message after is
// superseded and cannot be answered. Repeating an answer returns the stored
// outcome with Changed false. deliver runs only for a new answer, and its
// error undoes the answer.
func DecideWorkspaceAttachment(ctx context.Context, reuse WorkspaceReuse, chatID uuid.UUID, answer WorkspaceAttachmentAnswer, deliver DeliverWorkspaceAttachmentOutcome) (WorkspaceAttachmentDecision, error) {
	approve := answer.Approve
	toolCallID := answer.ToolCallID
	ownerCtx, err := asOwner(ctx, reuse.DB, reuse.OwnerID)
	if err != nil {
		return WorkspaceAttachmentDecision{}, xerrors.Errorf("authorize chat owner: %w", err)
	}
	var (
		decision WorkspaceAttachmentDecision
		stale    bool
	)
	err = forkdb.InTx(reuse.DB, func(tx database.Store, ftx forkdb.Store) error {
		txReuse := reuse
		txReuse.DB = tx
		// The chat lock orders the answer with the chat's own request
		// and with other answers.
		if _, err := tx.GetChatByIDForUpdate(ownerCtx, chatID); err != nil {
			return xerrors.Errorf("lock chat: %w", err)
		}
		row, err := ftx.GetChatWorkspaceAttachmentRequest(ownerCtx, forkdb.GetChatWorkspaceAttachmentRequestParams{
			OrganizationID: reuse.OrganizationID,
			ChatID:         chatID,
			ToolCallID:     toolCallID,
		})
		if err != nil {
			return xerrors.Errorf("get attachment request: %w", err)
		}
		if answer.WorkspaceID != row.WorkspaceID {
			return ErrWorkspaceAttachmentMismatch
		}
		if row.Status != forkdb.ChatWorkspaceAttachmentStatusPending {
			if approve && (row.Status == forkdb.ChatWorkspaceAttachmentStatusAttached || row.Status == forkdb.ChatWorkspaceAttachmentStatusRefused) ||
				!approve && row.Status == forkdb.ChatWorkspaceAttachmentStatusDenied {
				decision.Request = row
				return nil
			}
			return ErrWorkspaceAttachmentNotPending
		}
		lastUserID, err := lastUserMessageID(ownerCtx, ftx, chatID)
		if err != nil {
			return err
		}
		if lastUserID > row.LastUserMessageID {
			if err := supersedePending(ownerCtx, ftx, reuse.OrganizationID, chatID); err != nil {
				return err
			}
			stale = true
			return nil
		}
		status := forkdb.ChatWorkspaceAttachmentStatusDenied
		if approve {
			chat, err := txReuse.Attach(ownerCtx, chatID, WorkspaceAttachmentTarget{
				WorkspaceID:   row.WorkspaceID,
				OwnerID:       row.WorkspaceOwnerID,
				OwnerUsername: row.WorkspaceOwnerUsername,
				Name:          row.WorkspaceName,
			})
			switch {
			case err == nil:
				status = forkdb.ChatWorkspaceAttachmentStatusAttached
				decision.Chat = &chat
			case errors.Is(err, ErrChatWorkspaceBound),
				errors.Is(err, ErrWorkspaceNotEligible),
				errors.Is(err, ErrWorkspaceAttachmentTargetChanged):
				status = forkdb.ChatWorkspaceAttachmentStatusRefused
			default:
				return err
			}
		}
		decision.Request, err = ftx.DecideChatWorkspaceAttachmentRequest(ownerCtx, forkdb.DecideChatWorkspaceAttachmentRequestParams{
			Status:         status,
			OrganizationID: reuse.OrganizationID,
			ChatID:         chatID,
			ToolCallID:     toolCallID,
		})
		if err != nil {
			return xerrors.Errorf("decide attachment request: %w", err)
		}
		decision.Changed = true
		if deliver != nil {
			if err := deliver(tx, decision.Request); err != nil {
				return err
			}
		}
		return nil
	}, nil)
	if err != nil {
		return WorkspaceAttachmentDecision{}, err
	}
	if stale {
		return WorkspaceAttachmentDecision{}, ErrWorkspaceAttachmentNotPending
	}
	return decision, nil
}

// WorkspaceAttachmentOutcome is the message that tells the chat the answer
// to its request. It starts with WorkspaceAttachmentResultPrefix, so the
// chat and the user can tell it from a message the user typed.
func WorkspaceAttachmentOutcome(row forkdb.ChatWorkspaceAttachmentRequest) string {
	var outcome, nextStep string
	switch row.Status {
	case forkdb.ChatWorkspaceAttachmentStatusAttached:
		outcome, nextStep = "The user approved, and the workspace is attached.", NextStepAttachmentAttached
	case forkdb.ChatWorkspaceAttachmentStatusDenied:
		outcome, nextStep = "The user declined.", NextStepAttachmentDenied
	case forkdb.ChatWorkspaceAttachmentStatusRefused:
		outcome, nextStep = "The user approved, but the workspace was not attached.", NextStepAttachmentRefused
	default:
		outcome, nextStep = "The request was replaced.", NextStepAttachmentSuperseded
	}
	return WorkspaceAttachmentResultPrefix + row.ToolCallID + ":\n" +
		"status: " + string(row.Status) + "\n" +
		"workspace: " + row.WorkspaceOwnerUsername + "/" + row.WorkspaceName + " (id " + row.WorkspaceID.String() + ", template " + row.TemplateName + ")\n" +
		outcome + " " + nextStep
}

// WorkspaceAttachmentNotice is the notice that shows the user the answer
// to a request in the chat. The model does not see it.
func WorkspaceAttachmentNotice(row forkdb.ChatWorkspaceAttachmentRequest) string {
	workspace := row.WorkspaceOwnerUsername + "/" + row.WorkspaceName
	switch row.Status {
	case forkdb.ChatWorkspaceAttachmentStatusAttached:
		return "Workspace " + workspace + " is attached to this chat."
	case forkdb.ChatWorkspaceAttachmentStatusDenied:
		return "Workspace " + workspace + " was not attached: you declined."
	case forkdb.ChatWorkspaceAttachmentStatusRefused:
		return "Workspace " + workspace + " was not attached: it is no longer eligible for this chat, " +
			"no longer matches the request, or the chat already has a workspace."
	default:
		return "The request to attach workspace " + workspace + " was replaced."
	}
}

// WorkspaceAttachmentGuard holds create_workspace back while an attachment
// request of the chat waits for the user, so the chat does not create a
// workspace in place of the one it asked for. Pass the same guard to
// request_workspace_attachment, which fails while a creation it let through
// runs.
type WorkspaceAttachmentGuard struct {
	ChatID uuid.UUID
	Reuse  WorkspaceReuse
	// WorkspaceMu is the turn's workspace mutex. The guard releases it
	// before create_workspace locks it.
	WorkspaceMu *sync.Mutex
	// creating counts the creations the guard let through that have not
	// finished. It changes and is read under WorkspaceMu, so no request
	// can be stored between the check and the creation.
	creating atomic.Int32
}

// begin reports whether a request waits for the user. A request the user
// wrote a message after is superseded instead: the user answered in their
// own words, so create_workspace may follow them. When nothing waits, the
// caller must call done after the creation finishes.
func (g *WorkspaceAttachmentGuard) begin(ctx context.Context) (waiting bool, done func(), err error) {
	if g.WorkspaceMu != nil {
		g.WorkspaceMu.Lock()
		defer g.WorkspaceMu.Unlock()
	}
	waiting, err = g.waiting(ctx)
	if err != nil || waiting {
		return waiting, nil, err
	}
	g.creating.Add(1)
	return false, func() { g.creating.Add(-1) }, nil
}

func (g *WorkspaceAttachmentGuard) waiting(ctx context.Context) (bool, error) {
	ownerCtx, err := asOwner(ctx, g.Reuse.DB, g.Reuse.OwnerID)
	if err != nil {
		return false, err
	}
	fdb, err := forkdb.From(g.Reuse.DB)
	if err != nil {
		return false, err
	}
	requests, err := fdb.ListChatWorkspaceAttachmentRequests(ownerCtx, forkdb.ListChatWorkspaceAttachmentRequestsParams{
		OrganizationID: g.Reuse.OrganizationID,
		ChatID:         g.ChatID,
	})
	if err != nil {
		return false, xerrors.Errorf("list attachment requests: %w", err)
	}
	var pending *forkdb.ChatWorkspaceAttachmentRequest
	for i := range requests {
		if requests[i].Status == forkdb.ChatWorkspaceAttachmentStatusPending {
			pending = &requests[i]
		}
	}
	if pending == nil {
		return false, nil
	}
	lastUserID, err := lastUserMessageID(ownerCtx, fdb, g.ChatID)
	if err != nil {
		return false, err
	}
	if lastUserID <= pending.LastUserMessageID {
		return true, nil
	}
	if err := supersedePending(ownerCtx, fdb, g.Reuse.OrganizationID, g.ChatID); err != nil {
		return false, err
	}
	return false, nil
}
