package forkdb_test

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func TestCompareAndSwapComputeCatalog(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)
	org := dbgen.Organization(t, db, database.Organization{})
	other := dbgen.Organization(t, db, database.Organization{})
	ctx := testutil.Context(t, testutil.WaitShort)

	arg := forkdb.CompareAndSwapComputeCatalogParams{
		OrganizationID: org.ID,
		Catalog:        json.RawMessage(`{}`),
	}
	rev, err := fdb.CompareAndSwapComputeCatalog(ctx, arg)
	require.NoError(t, err)
	require.Equal(t, int64(1), rev)
	_, err = fdb.GetComputeCatalog(ctx, other.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)

	arg.Catalog = json.RawMessage(`{"instances":["repo"]}`)
	_, err = fdb.CompareAndSwapComputeCatalog(ctx, arg)
	require.ErrorIs(t, err, sql.ErrNoRows, "a second create must conflict")

	arg.Revision = rev
	missing := arg
	missing.OrganizationID = other.ID
	_, err = fdb.CompareAndSwapComputeCatalog(ctx, missing)
	require.ErrorIs(t, err, sql.ErrNoRows, "a matching revision in another organization must not allow an update")

	rev, err = fdb.CompareAndSwapComputeCatalog(ctx, arg)
	require.NoError(t, err)
	require.Equal(t, int64(2), rev)

	current, err := fdb.GetComputeCatalogRevision(ctx, org.ID)
	require.NoError(t, err)
	require.Equal(t, rev, current)
	_, err = fdb.GetComputeCatalogRevision(ctx, other.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)

	stale := arg
	stale.Catalog = json.RawMessage(`{}`)
	_, err = fdb.CompareAndSwapComputeCatalog(ctx, stale)
	require.ErrorIs(t, err, sql.ErrNoRows)

	invalid := arg
	invalid.Revision = rev
	invalid.Catalog = json.RawMessage(`[]`)
	_, err = fdb.CompareAndSwapComputeCatalog(ctx, invalid)
	require.True(t, database.IsCheckViolation(err), "non-object catalog: %v", err)

	got, err := fdb.GetComputeCatalog(ctx, org.ID)
	require.NoError(t, err)
	require.Equal(t, rev, got.Revision)
	require.JSONEq(t, string(arg.Catalog), string(got.Catalog))
}
