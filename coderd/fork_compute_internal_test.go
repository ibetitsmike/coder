package coderd

import (
	"encoding/json"
	"testing"

	"github.com/ammario/tlru"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func TestForkComputeGatewayRevocation(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	db, _ := dbtestutil.NewDB(t)
	org := dbgen.Organization(t, db, database.Organization{})
	store, err := forkdb.From(db)
	require.NoError(t, err)
	c := computeAPI{
		API:             &API{Options: &Options{Database: db}},
		gatewayCatalogs: tlru.New[uuid.UUID](tlru.ConstantCost[gatewayCatalog], 1),
	}
	arg := forkdb.CompareAndSwapComputeCatalogParams{
		OrganizationID: org.ID,
		Catalog:        json.RawMessage(`{"bindings":[{"operation":"app.view"}]}`),
	}
	arg.Revision, err = store.CompareAndSwapComputeCatalog(ctx, arg)
	require.NoError(t, err)
	before, err := c.gatewayCatalog(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, before.Bindings, 1)

	arg.Catalog = json.RawMessage(`{"bindings":[]}`)
	_, err = store.CompareAndSwapComputeCatalog(ctx, arg)
	require.NoError(t, err)
	after, err := c.gatewayCatalog(ctx, org.ID)
	require.NoError(t, err)
	require.Empty(t, after.Bindings)
}
