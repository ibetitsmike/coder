package forkdb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

func TestChatUserModelPreferences(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitShort)
	db, _ := dbtestutil.NewDB(t)
	fdb := mustFrom(t, db)

	user := dbgen.User(t, db, database.User{})
	other := dbgen.User(t, db, database.User{})
	orgA := dbgen.Organization(t, db, database.Organization{})
	orgB := dbgen.Organization(t, db, database.Organization{})
	modelA := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgA.ID})
	modelB := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgB.ID})

	setIn := func(org database.Organization, who database.User, model database.ChatModelConfig, value string) error {
		_, err := fdb.UpsertChatUserModelPreference(ctx, forkdb.UpsertChatUserModelPreferenceParams{
			OrganizationID: org.ID,
			UserID:         who.ID,
			ModelConfigID:  model.ID,
			Preference:     value,
			UpdatedAt:      dbtime.Now(),
		})
		return err
	}
	set := func(who database.User, model database.ChatModelConfig, value string) error {
		return setIn(database.Organization{ID: model.OrganizationID}, who, model, value)
	}
	remove := func(org database.Organization, who database.User, model database.ChatModelConfig) {
		require.NoError(t, fdb.DeleteChatUserModelPreference(ctx, forkdb.DeleteChatUserModelPreferenceParams{
			OrganizationID: org.ID,
			UserID:         who.ID,
			ModelConfigID:  model.ID,
		}))
	}
	list := func(who database.User, org database.Organization) []string {
		rows, err := fdb.GetChatUserModelPreferences(ctx, forkdb.GetChatUserModelPreferencesParams{
			UserID:         who.ID,
			OrganizationID: org.ID,
		})
		require.NoError(t, err)
		got := make([]string, 0, len(rows))
		for _, row := range rows {
			got = append(got, row.ModelConfigID.String()+"="+row.Preference)
		}
		return got
	}

	require.NoError(t, set(user, modelA, "favorite"))
	require.NoError(t, set(user, modelB, "hidden"))
	require.NoError(t, set(other, modelA, "hidden"))
	require.Error(t, set(user, modelA, "default"), "only favorite and hidden are stored")

	require.Equal(t, []string{modelA.ID.String() + "=favorite"}, list(user, orgA))
	require.Equal(t, []string{modelB.ID.String() + "=hidden"}, list(user, orgB))
	require.Equal(t, []string{modelA.ID.String() + "=hidden"}, list(other, orgA))
	require.Empty(t, list(other, orgB))

	require.NoError(t, set(user, modelA, "hidden"), "an upsert replaces the preference")
	require.Equal(t, []string{modelA.ID.String() + "=hidden"}, list(user, orgA))

	// A model is stored and deleted only under its own organization.
	require.Error(t, setIn(orgA, user, modelB, "favorite"), "a model of another organization is rejected")
	require.Error(t, setIn(orgB, other, modelA, "favorite"), "a model of another organization is rejected")
	remove(orgA, user, modelB)
	require.Equal(t, []string{modelB.ID.String() + "=hidden"}, list(user, orgB), "a delete under another organization deletes nothing")
	require.Equal(t, []string{modelA.ID.String() + "=hidden"}, list(user, orgA))
	require.Empty(t, list(other, orgB))

	remove(orgA, user, modelA)
	require.Empty(t, list(user, orgA))
	require.Equal(t, []string{modelA.ID.String() + "=hidden"}, list(other, orgA), "a delete touches one user")
	require.Equal(t, []string{modelB.ID.String() + "=hidden"}, list(user, orgB), "a delete touches one organization")
}
