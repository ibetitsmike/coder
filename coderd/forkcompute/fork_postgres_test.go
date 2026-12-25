package forkcompute_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/forkcompute"
	"github.com/coder/coder/v2/testutil"
)

type postgres struct{ db *sql.DB }

func (postgres) Type() string         { return "postgres/v1" }
func (postgres) Operations() []string { return []string{"select"} }
func (postgres) ValidateProfile(p forkcompute.Profile) error {
	if p.Operator != "dbops" {
		return forkcompute.ErrInvalid
	}
	return nil
}

func (postgres) ValidateInstance(_ forkcompute.Profile, i forkcompute.Instance) error {
	if i.Name != "sales" {
		return forkcompute.ErrInvalid
	}
	return nil
}

func (postgres) ValidateBinding(_ forkcompute.Profile, _ forkcompute.Instance, b forkcompute.Delegation) error {
	if b.Scope != "orders" {
		return forkcompute.ErrInvalid
	}
	return nil
}

func (p postgres) Probe(ctx context.Context, _ forkcompute.Profile, _ forkcompute.Instance) (forkcompute.Observation, error) {
	if err := p.db.PingContext(ctx); err != nil {
		return forkcompute.Observation{}, err
	}
	return forkcompute.Observation{Health: "healthy", ObservedAt: time.Now()}, nil
}

func (p postgres) Execute(w http.ResponseWriter, r *http.Request, g forkcompute.Grant) {
	var value string
	if err := p.db.QueryRowContext(r.Context(), `SELECT value FROM orders WHERE tenant = $1`, g.Instance.OrganizationID).Scan(&value); err != nil {
		http.Error(w, "query failed", 500)
		return
	}
	_, _ = w.Write([]byte(value))
}

func TestPostgresWorkloadLifetime(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	store, _, db := dbtestutil.NewDBWithSQLDB(t)
	org := dbgen.Organization(t, store, database.Organization{})
	publisher := dbgen.User(t, store, database.User{})
	dbgen.OrganizationMember(t, store, database.OrganizationMember{OrganizationID: org.ID, UserID: publisher.ID})
	workload := dbgen.User(t, store, database.User{})
	dbgen.OrganizationMember(t, store, database.OrganizationMember{OrganizationID: org.ID, UserID: workload.ID})
	template := dbgen.Template(t, store, database.Template{OrganizationID: org.ID, CreatedBy: publisher.ID})
	source := dbgen.Workspace(t, store, database.WorkspaceTable{OrganizationID: org.ID, OwnerID: publisher.ID, TemplateID: template.ID})
	_, err := db.ExecContext(ctx, `CREATE TABLE orders (tenant uuid PRIMARY KEY, value text NOT NULL)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO orders VALUES ($1, 'retained')`, org.ID)
	require.NoError(t, err)

	registry := forkcompute.NewRegistry(postgres{db: db})
	catalog := forkcompute.Catalog{}
	profile := forkcompute.Profile{OrganizationID: org.ID, Name: "prod", Version: 1, Type: "postgres/v1", Operator: "dbops"}
	require.NoError(t, catalog.Approve(registry, profile))
	instance := forkcompute.Instance{OrganizationID: org.ID, ID: uuid.New(), Name: "sales", Profile: "prod", Version: 1}
	require.NoError(t, catalog.Connect(registry, instance))
	binding := forkcompute.Binding{ID: uuid.New(), InstanceID: instance.ID, Consumer: workload.ID.String(), Operation: "select", Scope: "orders", ExpiresAt: time.Now().Add(time.Hour)}
	delegation := forkcompute.Delegation{Binding: binding, Membership: "active"}
	require.NoError(t, catalog.Bind(registry, org.ID, delegation))
	a, g, err := catalog.Target(registry, org.ID, instance.ID)
	require.NoError(t, err)
	observation, err := a.Probe(ctx, g.Profile, g.Instance)
	require.NoError(t, err)
	catalog.Observations = map[uuid.UUID]forkcompute.Observation{instance.ID: observation}
	data, err := json.Marshal(catalog)
	require.NoError(t, err)
	catalogs, err := forkdb.From(store)
	require.NoError(t, err)
	_, err = catalogs.CompareAndSwapComputeCatalog(ctx, forkdb.CompareAndSwapComputeCatalogParams{OrganizationID: org.ID, Catalog: data})
	require.NoError(t, err)
	require.NoError(t, store.UpdateWorkspaceDeletedByID(ctx, database.UpdateWorkspaceDeletedByIDParams{ID: source.ID, Deleted: true}))
	require.NoError(t, store.DeleteOrganizationMember(ctx, database.DeleteOrganizationMemberParams{OrganizationID: org.ID, UserID: publisher.ID}))
	row, err := catalogs.GetComputeCatalog(ctx, org.ID)
	require.NoError(t, err)
	var restored forkcompute.Catalog
	require.NoError(t, forkcompute.Decode(row.Catalog, &restored))
	member := func(d forkcompute.Delegation) bool {
		rows, err := store.OrganizationMembers(ctx, database.OrganizationMembersParams{OrganizationID: org.ID, UserID: uuid.MustParse(d.Consumer)})
		return err == nil && len(rows) == 1
	}
	items := restored.Inventory(registry, org.ID, workload.ID, false, member)
	require.Len(t, items, 1)
	require.Equal(t, "healthy", items[0].Health)
	require.Nil(t, items[0].Cost)
	other := dbgen.Organization(t, store, database.Organization{})
	_, _, err = restored.Authorize(registry, other.ID, binding.ID, workload.ID, member)
	require.Error(t, err)
	_, _, err = restored.Authorize(registry, org.ID, binding.ID, publisher.ID, member)
	require.Error(t, err)
	_, _, err = restored.Authorize(forkcompute.NewRegistry(), org.ID, binding.ID, workload.ID, member)
	require.Error(t, err)
	a, g, err = restored.Authorize(registry, org.ID, binding.ID, workload.ID, member)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	a.Execute(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil), g)
	require.Equal(t, "retained", response.Body.String())
	restored.Bindings[0].ExpiresAt = time.Now().Add(-time.Minute)
	_, _, err = restored.Authorize(registry, org.ID, binding.ID, workload.ID, member)
	require.Error(t, err)
	require.Empty(t, restored.Inventory(registry, org.ID, workload.ID, false, member))
	restored.Bindings[0].ExpiresAt = binding.ExpiresAt
	require.NoError(t, restored.Revoke(binding.ID))
	_, _, err = restored.Authorize(registry, org.ID, binding.ID, workload.ID, member)
	require.Error(t, err)
}
