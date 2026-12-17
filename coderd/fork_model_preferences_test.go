package coderd_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/rbac/policy"
	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

func TestForkChatModelPreferences(t *testing.T) {
	t.Parallel()

	newServer := func(t *testing.T) (*codersdk.Client, database.Store, codersdk.CreateFirstUserResponse) {
		t.Helper()
		client, db := coderdtest.NewWithDatabase(t, &coderdtest.Options{
			DeploymentValues: coderdtest.DeploymentValues(t, func(dv *codersdk.DeploymentValues) {
				dv.Experiments = []string{string(codersdk.ExperimentForkModelPreferences)}
			}),
		})
		return client, db, coderdtest.CreateFirstUser(t, client)
	}
	pref := func(id uuid.UUID, value codersdk.ChatModelPreferenceValue) codersdk.ChatModelPreference {
		return codersdk.ChatModelPreference{ModelID: id, Preference: value}
	}
	set := func(value codersdk.ChatModelPreferenceValue) codersdk.UpdateChatModelPreferenceRequest {
		return codersdk.UpdateChatModelPreferenceRequest{Preference: value}
	}
	readOnly := database.ChatACLEntry{Permissions: []policy.Action{policy.ActionRead}}

	t.Run("SetRestoreAndSessions", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, owner := newServer(t)
		orgID := owner.OrganizationID
		favorite := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgID, IsDefault: true})
		hidden := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgID})
		member, memberUser := coderdtest.CreateAnotherUser(t, client, orgID)
		other, _ := coderdtest.CreateAnotherUser(t, client, orgID)

		got, err := member.ChatModelPreferences(ctx, orgID)
		require.NoError(t, err)
		require.NotNil(t, got, "an empty list is not null")
		require.Empty(t, got)

		got, err = member.UpdateChatModelPreference(ctx, orgID, favorite.ID, set(codersdk.ChatModelPreferenceFavorite))
		require.NoError(t, err)
		require.Equal(t, []codersdk.ChatModelPreference{pref(favorite.ID, codersdk.ChatModelPreferenceFavorite)}, got)
		got, err = member.UpdateChatModelPreference(ctx, orgID, hidden.ID, set(codersdk.ChatModelPreferenceHidden))
		require.NoError(t, err)
		want := []codersdk.ChatModelPreference{
			pref(favorite.ID, codersdk.ChatModelPreferenceFavorite),
			pref(hidden.ID, codersdk.ChatModelPreferenceHidden),
		}
		require.ElementsMatch(t, want, got)

		// A second session of the same user, as on another device, reads
		// the same preferences.
		key, err := client.CreateAPIKey(ctx, memberUser.ID.String())
		require.NoError(t, err)
		device := codersdk.New(client.URL)
		device.SetSessionToken(key.Key)
		got, err = device.ChatModelPreferences(ctx, orgID)
		require.NoError(t, err)
		require.ElementsMatch(t, want, got)

		// Another user has their own preferences.
		got, err = other.ChatModelPreferences(ctx, orgID)
		require.NoError(t, err)
		require.Empty(t, got)

		// A preference changes nothing that the catalog or routing uses:
		// the hidden model stays listed and the default stays the default.
		catalog, err := member.ChatModels(ctx, orgID)
		require.NoError(t, err)
		listed := map[uuid.UUID]bool{}
		for _, model := range catalog.Models {
			listed[model.ID] = model.IsDefault
		}
		require.Contains(t, listed, hidden.ID)
		require.True(t, listed[favorite.ID])

		// Favorite and hidden replace each other.
		got, err = device.UpdateChatModelPreference(ctx, orgID, favorite.ID, set(codersdk.ChatModelPreferenceHidden))
		require.NoError(t, err)
		require.ElementsMatch(t, []codersdk.ChatModelPreference{
			pref(favorite.ID, codersdk.ChatModelPreferenceHidden),
			pref(hidden.ID, codersdk.ChatModelPreferenceHidden),
		}, got)

		// Default restores a model, and restoring one twice is fine.
		for range 2 {
			got, err = member.UpdateChatModelPreference(ctx, orgID, hidden.ID, set(codersdk.ChatModelPreferenceDefault))
			require.NoError(t, err)
			require.Equal(t, []codersdk.ChatModelPreference{pref(favorite.ID, codersdk.ChatModelPreferenceHidden)}, got)
		}

		_, err = member.UpdateChatModelPreference(ctx, orgID, favorite.ID, set("pinned"))
		_ = requireSDKError(t, err, http.StatusBadRequest)
		_, err = member.UpdateChatModelPreference(ctx, orgID, favorite.ID, set(""))
		_ = requireSDKError(t, err, http.StatusBadRequest)
		_, err = member.UpdateChatModelPreference(ctx, orgID, uuid.New(), set(codersdk.ChatModelPreferenceFavorite))
		_ = requireSDKError(t, err, http.StatusNotFound)

		got, err = member.ChatModelPreferences(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, []codersdk.ChatModelPreference{pref(favorite.ID, codersdk.ChatModelPreferenceHidden)}, got,
			"rejected writes change nothing")
	})

	t.Run("RemovedModels", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, owner := newServer(t)
		orgID := owner.OrganizationID
		member, memberUser := coderdtest.CreateAnotherUser(t, client, orgID)
		deleted := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgID})
		revoked := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{
			OrganizationID: orgID,
			GroupACL:       database.ChatACL{},
			UserACL:        database.ChatACL{memberUser.ID.String(): readOnly},
		})
		disabled := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgID})

		for id, value := range map[uuid.UUID]codersdk.ChatModelPreferenceValue{
			deleted.ID:  codersdk.ChatModelPreferenceFavorite,
			revoked.ID:  codersdk.ChatModelPreferenceHidden,
			disabled.ID: codersdk.ChatModelPreferenceFavorite,
		} {
			_, err := member.UpdateChatModelPreference(ctx, orgID, id, set(value))
			require.NoError(t, err)
		}

		// The owner removes access the ways an admin can.
		require.NoError(t, client.DeleteChatModel(ctx, orgID, deleted.ID))
		require.NoError(t, client.UpdateChatModelACL(ctx, orgID, revoked.ID, codersdk.UpdateChatModelACLRequest{
			UserRoles: map[string]codersdk.ChatRole{memberUser.ID.String(): codersdk.ChatRoleDeleted},
		}))
		_, err := client.UpdateChatModel(ctx, orgID, disabled.ID, codersdk.UpdateChatModelRequest{Enabled: ptr.Ref(false)})
		require.NoError(t, err)

		// Deleted and revoked models drop out. A disabled model keeps its
		// preference, because an admin can enable it again.
		got, err := member.ChatModelPreferences(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, []codersdk.ChatModelPreference{pref(disabled.ID, codersdk.ChatModelPreferenceFavorite)}, got)
		for _, id := range []uuid.UUID{deleted.ID, revoked.ID} {
			_, err = member.UpdateChatModelPreference(ctx, orgID, id, set(codersdk.ChatModelPreferenceDefault))
			_ = requireSDKError(t, err, http.StatusNotFound)
		}

		// A preference comes back with access to its model.
		require.NoError(t, client.UpdateChatModelACL(ctx, orgID, revoked.ID, codersdk.UpdateChatModelACLRequest{
			UserRoles: map[string]codersdk.ChatRole{memberUser.ID.String(): codersdk.ChatRoleRead},
		}))
		got, err = member.ChatModelPreferences(ctx, orgID)
		require.NoError(t, err)
		require.ElementsMatch(t, []codersdk.ChatModelPreference{
			pref(revoked.ID, codersdk.ChatModelPreferenceHidden),
			pref(disabled.ID, codersdk.ChatModelPreferenceFavorite),
		}, got)
	})

	t.Run("Organizations", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, owner := newServer(t)
		orgID := owner.OrganizationID
		member, memberUser := coderdtest.CreateAnotherUser(t, client, orgID)
		otherOrg := dbgen.Organization(t, db, database.Organization{})
		dbgen.OrganizationMember(t, db, database.OrganizationMember{UserID: memberUser.ID, OrganizationID: otherOrg.ID})
		model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgID})
		otherModel := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{
			OrganizationID: otherOrg.ID,
			GroupACL:       database.ChatACL{},
			UserACL:        database.ChatACL{memberUser.ID.String(): readOnly},
		})
		outsiderOrg := dbgen.Organization(t, db, database.Organization{})

		_, err := member.UpdateChatModelPreference(ctx, orgID, model.ID, set(codersdk.ChatModelPreferenceFavorite))
		require.NoError(t, err)
		got, err := member.UpdateChatModelPreference(ctx, otherOrg.ID, otherModel.ID, set(codersdk.ChatModelPreferenceHidden))
		require.NoError(t, err)
		require.Equal(t, []codersdk.ChatModelPreference{pref(otherModel.ID, codersdk.ChatModelPreferenceHidden)}, got)
		got, err = member.ChatModelPreferences(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, []codersdk.ChatModelPreference{pref(model.ID, codersdk.ChatModelPreferenceFavorite)}, got)

		// A model is set only through the organization it belongs to.
		_, err = member.UpdateChatModelPreference(ctx, orgID, otherModel.ID, set(codersdk.ChatModelPreferenceFavorite))
		_ = requireSDKError(t, err, http.StatusNotFound)
		_, err = member.UpdateChatModelPreference(ctx, orgID, otherModel.ID, set(codersdk.ChatModelPreferenceDefault))
		_ = requireSDKError(t, err, http.StatusNotFound)
		got, err = member.ChatModelPreferences(ctx, otherOrg.ID)
		require.NoError(t, err)
		require.Equal(t, []codersdk.ChatModelPreference{pref(otherModel.ID, codersdk.ChatModelPreferenceHidden)}, got)

		// An organization the caller is not in is not found.
		_, err = member.ChatModelPreferences(ctx, outsiderOrg.ID)
		_ = requireSDKError(t, err, http.StatusNotFound)
	})

	t.Run("ScopedTokens", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db, owner := newServer(t)
		orgID := owner.OrganizationID
		model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: orgID})
		member, _ := coderdtest.CreateAnotherUser(t, client, orgID)
		// Every token can read the organization and its models, so each one
		// differs only in the personal scopes it holds.
		scoped := func(scopes ...codersdk.APIKeyScope) *codersdk.Client {
			t.Helper()
			scopes = append(scopes, codersdk.APIKeyScopeOrganizationRead, codersdk.APIKeyScopeChatModelConfigRead)
			token, err := member.CreateToken(ctx, codersdk.Me, codersdk.CreateTokenRequest{Scopes: scopes})
			require.NoError(t, err)
			c := codersdk.New(client.URL)
			c.SetSessionToken(token.Key)
			return c
		}

		_, err := member.UpdateChatModelPreference(ctx, orgID, model.ID, set(codersdk.ChatModelPreferenceFavorite))
		require.NoError(t, err)
		stored := []codersdk.ChatModelPreference{pref(model.ID, codersdk.ChatModelPreferenceFavorite)}

		// A token that may change the preferences but not read the list
		// that the response returns is refused, and nothing is written.
		writeOnly := scoped(codersdk.APIKeyScopeUserUpdatePersonal)
		for _, value := range []codersdk.ChatModelPreferenceValue{codersdk.ChatModelPreferenceHidden, codersdk.ChatModelPreferenceDefault} {
			_, err = writeOnly.UpdateChatModelPreference(ctx, orgID, model.ID, set(value))
			_ = requireSDKError(t, err, http.StatusForbidden)
			got, err := member.ChatModelPreferences(ctx, orgID)
			require.NoError(t, err)
			require.Equal(t, stored, got, "a refused %s changes nothing", value)
		}
		_, err = writeOnly.ChatModelPreferences(ctx, orgID)
		_ = requireSDKError(t, err, http.StatusForbidden)

		// A token that may only read the list cannot change it.
		readOnlyToken := scoped(codersdk.APIKeyScopeUserReadPersonal)
		got, err := readOnlyToken.ChatModelPreferences(ctx, orgID)
		require.NoError(t, err)
		require.Equal(t, stored, got)
		_, err = readOnlyToken.UpdateChatModelPreference(ctx, orgID, model.ID, set(codersdk.ChatModelPreferenceHidden))
		_ = requireSDKError(t, err, http.StatusForbidden)

		// With both scopes the same token shape succeeds, so the refusals
		// above come from the missing scope alone.
		got, err = scoped(codersdk.APIKeyScopeUserReadPersonal, codersdk.APIKeyScopeUserUpdatePersonal).
			UpdateChatModelPreference(ctx, orgID, model.ID, set(codersdk.ChatModelPreferenceHidden))
		require.NoError(t, err)
		require.Equal(t, []codersdk.ChatModelPreference{pref(model.ID, codersdk.ChatModelPreferenceHidden)}, got)
	})

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()

		ctx := testutil.Context(t, testutil.WaitLong)
		client, db := coderdtest.NewWithDatabase(t, nil)
		owner := coderdtest.CreateFirstUser(t, client)
		model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{OrganizationID: owner.OrganizationID})

		_, err := client.ChatModelPreferences(ctx, owner.OrganizationID)
		_ = requireSDKError(t, err, http.StatusForbidden)
		_, err = client.UpdateChatModelPreference(ctx, owner.OrganizationID, model.ID, set(codersdk.ChatModelPreferenceFavorite))
		_ = requireSDKError(t, err, http.StatusForbidden)
	})
}
