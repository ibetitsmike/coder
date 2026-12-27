package forkdb_test

import (
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func TestUpsertChatOrganizationRunawaySettings(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)
	org := dbgen.Organization(t, db, database.Organization{})
	value := func(v int32) sql.NullInt32 { return sql.NullInt32{Int32: v, Valid: true} }
	full := forkdb.UpsertChatOrganizationRunawaySettingsParams{
		OrganizationID: org.ID, Mode: sql.NullString{String: "off", Valid: true},
		SameResultHint: value(2), SameResultPause: value(3), SameFailureHint: value(4), SameFailurePause: value(5),
		SameFailureSlowHint: value(6), SameFailureSlowPause: value(7), NoNewCommandHint: value(199), NoNewCommandPause: value(200),
		MaxChatsPerRootChat: value(1), MaxChatsPerUser: value(2), MaxWorkspacesPerRootChat: value(3), MaxWorkspacesPerUser: value(10000),
	}
	requireStored := func(want forkdb.UpsertChatOrganizationRunawaySettingsParams) {
		_, err := fdb.UpsertChatOrganizationRunawaySettings(ctx, want)
		require.NoError(t, err)
		got, err := fdb.GetChatOrganizationRunawaySettings(ctx, org.ID)
		require.NoError(t, err)
		require.Equal(t, forkdb.ChatOrganizationRunawaySetting{
			OrganizationID: org.ID, Mode: want.Mode,
			SameResultHint: want.SameResultHint, SameResultPause: want.SameResultPause, SameFailureHint: want.SameFailureHint, SameFailurePause: want.SameFailurePause,
			SameFailureSlowHint: want.SameFailureSlowHint, SameFailureSlowPause: want.SameFailureSlowPause, NoNewCommandHint: want.NoNewCommandHint, NoNewCommandPause: want.NoNewCommandPause,
			MaxChatsPerRootChat: want.MaxChatsPerRootChat, MaxChatsPerUser: want.MaxChatsPerUser, MaxWorkspacesPerRootChat: want.MaxWorkspacesPerRootChat, MaxWorkspacesPerUser: want.MaxWorkspacesPerUser,
			UpdatedAt: got.UpdatedAt,
		}, got)
	}
	requireStored(full)
	requireStored(forkdb.UpsertChatOrganizationRunawaySettingsParams{OrganizationID: org.ID})
	_, err := fdb.GetChatOrganizationRunawaySettings(ctx, uuid.New())
	require.ErrorIs(t, err, sql.ErrNoRows)

	for name, invalid := range map[string]forkdb.UpsertChatOrganizationRunawaySettingsParams{
		"mode":  {Mode: sql.NullString{String: "stop", Valid: true}},
		"range": {SameResultHint: value(1)},
		"order": {SameFailureHint: value(9), SameFailurePause: value(9)},
		"limit": {MaxChatsPerUser: value(0)},
	} {
		invalid.OrganizationID = org.ID
		_, err := fdb.UpsertChatOrganizationRunawaySettings(ctx, invalid)
		require.True(t, database.IsCheckViolation(err), "%s: %v", name, err)
	}
}
