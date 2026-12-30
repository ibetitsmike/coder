package forkdb_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

// TestUpsertChatOrganizationRunawaySettings tests the constraints of the table.
// TestForkOrganizationRunawaySettings stores and replaces every column.
func TestUpsertChatOrganizationRunawaySettings(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	ctx := testutil.Context(t, testutil.WaitShort)
	org := dbgen.Organization(t, db, database.Organization{})
	value := func(v int32) sql.NullInt32 { return sql.NullInt32{Int32: v, Valid: true} }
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
