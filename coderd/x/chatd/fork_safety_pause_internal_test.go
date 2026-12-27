package chatd

import (
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/provisionerdserver"
)

// TestForkIsUserKey tests which keys count as the user's.
func TestForkIsUserKey(t *testing.T) {
	t.Parallel()
	db, _ := dbtestutil.NewDB(t)
	server := &Server{db: db}
	user := dbgen.User(t, db, database.User{})
	const ios, android = "coder-ios://oauth2/callback", "com.coder.mobile://oauth2/callback"
	for name, tc := range map[string]struct {
		key          database.APIKey
		redirectURIs []string // of its OAuth2 app
		want         bool
		wantErr      bool
	}{
		"Password":     {key: database.APIKey{LoginType: database.LoginTypePassword}, want: true},
		"GitHub":       {key: database.APIKey{LoginType: database.LoginTypeGithub}, want: true},
		"OIDC":         {key: database.APIKey{LoginType: database.LoginTypeOIDC}, want: true},
		"Workspace":    {key: database.APIKey{LoginType: database.LoginTypeOIDC, TokenName: provisionerdserver.WorkspaceSessionTokenName(user.ID, uuid.New())}},
		"Plugin":       {key: database.APIKey{LoginType: database.LoginTypePassword, TokenName: "plugin_1"}},
		"Token":        {key: database.APIKey{LoginType: database.LoginTypeToken}},
		"UnknownType":  {key: database.APIKey{LoginType: database.LoginTypeNone}, wantErr: true},
		"IOSApp":       {key: database.APIKey{LoginType: database.LoginTypeOAuth2ProviderApp}, redirectURIs: []string{ios}, want: true},
		"AndroidApp":   {key: database.APIKey{LoginType: database.LoginTypeOAuth2ProviderApp}, redirectURIs: []string{android}, want: true},
		"OtherApp":     {key: database.APIKey{LoginType: database.LoginTypeOAuth2ProviderApp}, redirectURIs: []string{"http://localhost:1234/callback"}},
		"LongerURI":    {key: database.APIKey{LoginType: database.LoginTypeOAuth2ProviderApp}, redirectURIs: []string{ios + "/2"}},
		"OneMoreURI":   {key: database.APIKey{LoginType: database.LoginTypeOAuth2ProviderApp}, redirectURIs: []string{ios, "http://localhost:1234/callback"}},
		"NoURI":        {key: database.APIKey{LoginType: database.LoginTypeOAuth2ProviderApp}, redirectURIs: []string{}},
		"MissingToken": {key: database.APIKey{LoginType: database.LoginTypeOAuth2ProviderApp}, wantErr: true},
	} {
		tc.key.UserID = user.ID
		key, _ := dbgen.APIKey(t, db, tc.key)
		if tc.redirectURIs != nil {
			app := dbgen.OAuth2ProviderApp(t, db, database.OAuth2ProviderApp{Name: name, RedirectUris: tc.redirectURIs})
			dbgen.OAuth2ProviderAppToken(t, db, database.OAuth2ProviderAppToken{AppID: app.ID, APIKeyID: key.ID, UserID: user.ID, HashPrefix: []byte(key.ID)})
		}
		got, err := server.isUserKey(t.Context(), key)
		require.Equal(t, tc.wantErr, err != nil, "%s: %v", name, err)
		require.Equal(t, tc.want, got, name)
	}
}

// TestForkChatSafetyPaused tests which chats in error are paused.
func TestForkChatSafetyPaused(t *testing.T) {
	t.Parallel()
	paused := func(change func(chat *database.Chat)) bool {
		chat := database.Chat{Status: database.ChatStatusError, LastError: pqtype.NullRawMessage{RawMessage: []byte(`{"kind": "safety_pause"}`), Valid: true}}
		change(&chat)
		return chatSafetyPaused(chat)
	}
	require.True(t, paused(func(*database.Chat) {}))
	require.False(t, paused(func(chat *database.Chat) { chat.Status = database.ChatStatusRunning }))
	require.False(t, paused(func(chat *database.Chat) { chat.Archived = true }))
	require.False(t, paused(func(chat *database.Chat) { chat.LastError = pqtype.NullRawMessage{} }))
	require.False(t, paused(func(chat *database.Chat) { chat.LastError.RawMessage = []byte(`"text"`) }))
	require.False(t, paused(func(chat *database.Chat) {
		chat.ParentChatID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
		chat.Labels = database.StringMap{workflowRunLabel: "run"}
	}), "nobody can continue a workflow step")
}
