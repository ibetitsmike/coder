package chatd

// This file is fork code: it reads the workspace reuse policy of an
// administrator (fork-workspace-reuse).

import (
	"context"
	"database/sql"
	"errors"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
)

// WorkspaceReuseRequireConfirmationKey is the site config key of
// codersdk.ChatWorkspaceReusePolicy.
const WorkspaceReuseRequireConfirmationKey = "agents_workspace_reuse_require_confirmation"

// WorkspaceReuseConfirmationRequired reports whether an administrator requires
// a confirmation for every workspace.
func WorkspaceReuseConfirmationRequired(ctx context.Context, db database.Store) (bool, error) {
	//nolint:gocritic // Every user may know the policy, and only the system reads runtime config.
	value, err := db.GetRuntimeConfig(dbauthz.AsSystemRestricted(ctx), WorkspaceReuseRequireConfirmationKey)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, xerrors.Errorf("get workspace reuse policy: %w", err)
	}
	return value != "false", nil
}
