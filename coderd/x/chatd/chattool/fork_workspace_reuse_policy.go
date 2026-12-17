package chattool

// This file is fork code: it holds the workspace reuse confirmation policy
// of the fork-workspace-reuse experiment.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// WorkspaceReuseConfirmation is the confirmation policy that applies when a
// chat of a member asks to attach an existing workspace.
type WorkspaceReuseConfirmation struct {
	// Mandated is true when the organization requires confirmation.
	Mandated bool
	// SkipRequested is true when the member opted out of confirmation.
	SkipRequested bool
}

// Required reports whether the member must confirm an attachment. An
// organization mandate wins over the member's opt-out, and confirmation is
// on when neither is set.
func (c WorkspaceReuseConfirmation) Required() bool {
	return c.Mandated || !c.SkipRequested
}

// LoadWorkspaceReuseConfirmation reads the confirmation policy of userID in
// organizationID. A missing row is the default: no mandate and no opt-out.
// Read it again right before an attachment, because either side can change
// it at any time.
func LoadWorkspaceReuseConfirmation(ctx context.Context, db forkdb.Store, organizationID, userID uuid.UUID) (WorkspaceReuseConfirmation, error) {
	orgPolicy, err := db.GetChatOrganizationWorkspaceReusePolicy(ctx, organizationID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return WorkspaceReuseConfirmation{}, xerrors.Errorf("get organization workspace reuse policy: %w", err)
	}
	pref, err := db.GetChatMemberWorkspaceReusePreference(ctx, forkdb.GetChatMemberWorkspaceReusePreferenceParams{
		OrganizationID: organizationID,
		UserID:         userID,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return WorkspaceReuseConfirmation{}, xerrors.Errorf("get member workspace reuse preference: %w", err)
	}
	return WorkspaceReuseConfirmation{
		Mandated:      orgPolicy.RequireConfirmation,
		SkipRequested: pref.SkipConfirmation,
	}, nil
}
