package dbpurge_test

import (
	"database/sql"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbpurge"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// TestForkPurgeStoredChatFile checks that the purge also deletes a file that
// only the fork-chat-stored-files experiment accepts.
func TestForkPurgeStoredChatFile(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	clk := quartz.NewMock(t)
	db, _, rawDB := dbtestutil.NewDBWithSQLDB(t)
	require.NoError(t, db.UpsertChatRetentionDays(ctx, 30))
	file, err := db.InsertChatFile(ctx, database.InsertChatFileParams{
		OwnerID:        dbgen.User(t, db, database.User{}).ID,
		OrganizationID: dbgen.Organization(t, db, database.Organization{}).ID,
		Name:           "large.zip",
		Mimetype:       "application/zip",
		Data:           make([]byte, codersdk.MaxChatFileSizeBytes+1),
	})
	require.NoError(t, err)
	_, err = rawDB.ExecContext(ctx, "UPDATE chat_files SET created_at = $1 WHERE id = $2", clk.Now().AddDate(0, 0, -31), file.ID)
	require.NoError(t, err)

	done := awaitDoTick(ctx, t, clk)
	// Close cancels the second tick, which then logs an error.
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true})
	closer := dbpurge.New(ctx, logger, db, &codersdk.DeploymentValues{}, prometheus.NewRegistry(), dbpurge.WithClock(clk))
	defer closer.Close()
	testutil.TryReceive(ctx, t, done)

	_, err = db.GetChatFileByID(ctx, file.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
