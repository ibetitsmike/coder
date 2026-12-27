package chatd

// This file holds the organization settings of the fork-runaway-guard
// experiment: the mode and the thresholds of the loop detection, and the
// creation limits.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// EffectiveRunawaySettings returns the default settings, replaced by each one
// that row sets.
func EffectiveRunawaySettings(row forkdb.ChatOrganizationRunawaySetting) codersdk.ForkRunawaySettingValues {
	settings := codersdk.ForkRunawaySettingValues{
		Mode:                     codersdk.ForkRunawayModeObserve,
		MaxChatsPerRootChat:      100,
		MaxChatsPerUser:          200,
		MaxWorkspacesPerRootChat: 10,
		MaxWorkspacesPerUser:     20,
	}
	switch mode := codersdk.ForkRunawayMode(row.Mode.String); mode {
	case codersdk.ForkRunawayModeOff, codersdk.ForkRunawayModePause:
		settings.Mode = mode
	}
	settings.SameResultHint, settings.SameResultPause = runawayThreshold(row.SameResultHint, row.SameResultPause, 15, 30)
	settings.SameFailureHint, settings.SameFailurePause = runawayThreshold(row.SameFailureHint, row.SameFailurePause, 10, 20)
	settings.SameFailureSlowHint, settings.SameFailureSlowPause = runawayThreshold(row.SameFailureSlowHint, row.SameFailureSlowPause, 30, 60)
	settings.NoNewCommandHint, settings.NoNewCommandPause = runawayThreshold(row.NoNewCommandHint, row.NoNewCommandPause, 50, 100)
	for _, limit := range []struct {
		row     sql.NullInt32
		setting *int32
	}{
		{row.MaxChatsPerRootChat, &settings.MaxChatsPerRootChat},
		{row.MaxChatsPerUser, &settings.MaxChatsPerUser},
		{row.MaxWorkspacesPerRootChat, &settings.MaxWorkspacesPerRootChat},
		{row.MaxWorkspacesPerUser, &settings.MaxWorkspacesPerUser},
	} {
		if limit.row.Valid {
			*limit.setting = limit.row.Int32
		}
	}
	return settings
}

// runawayThreshold returns the thresholds of a rule in force. A stored one
// wins over a default one, so when only one is stored, the default of the
// other one moves to keep the hint below the pause. Defaults can change after
// an organization stored its value.
func runawayThreshold(storedHint, storedPause sql.NullInt32, defaultHint, defaultPause int32) (hint, pause int32) {
	switch {
	case storedHint.Valid && storedPause.Valid:
		return storedHint.Int32, storedPause.Int32
	case storedHint.Valid:
		return storedHint.Int32, max(defaultPause, storedHint.Int32+1)
	case storedPause.Valid:
		return min(defaultHint, storedPause.Int32-1), storedPause.Int32
	}
	return defaultHint, defaultPause
}

// organizationRunawaySettings returns the settings in force in the
// organization, and the defaults with an error when it cannot read them.
func organizationRunawaySettings(ctx context.Context, store database.Store, organizationID uuid.UUID) (codersdk.ForkRunawaySettingValues, error) {
	defaults := EffectiveRunawaySettings(forkdb.ChatOrganizationRunawaySetting{})
	fdb, err := forkdb.From(store)
	if err != nil {
		return defaults, xerrors.Errorf("fork queries: %w", err)
	}
	//nolint:gocritic // Chat owners cannot read organization config, so chatd reads it.
	row, err := fdb.GetChatOrganizationRunawaySettings(dbauthz.AsChatd(ctx), organizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return defaults, nil
	}
	if err != nil {
		return defaults, xerrors.Errorf("get runaway settings of organization %s: %w", organizationID, err)
	}
	return EffectiveRunawaySettings(row), nil
}
