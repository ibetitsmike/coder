package chatd

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

func TestForkFindUnavailableMCPServers(t *testing.T) {
	t.Parallel()

	const signIn = "`srv`: sign-in expired or missing. Reconnect it from the MCP menu."
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	valid := database.MCPServerUserToken{AccessToken: "synthetic", Expiry: sql.NullTime{Time: now.Add(time.Hour), Valid: true}}
	expired := valid
	expired.Expiry.Time = now
	revoked := valid
	revoked.OauthRefreshFailureReason = "invalid_grant"

	for _, tt := range []struct {
		name    string
		auth    string
		display string
		token   database.MCPServerUserToken
		outcome mcpclient.ConnectOutcome
		want    string
	}{
		{name: "Connected", outcome: mcpclient.ConnectOutcomeConnected},
		{name: "NoTools", outcome: mcpclient.ConnectOutcomeNoTools},
		{name: "Timeout", outcome: mcpclient.ConnectOutcomeTimeout, want: "`srv`: it did not respond in time."},
		{name: "Error", outcome: mcpclient.ConnectOutcomeError, want: "`srv`: it could not connect."},
		{name: "InvalidConfig", auth: "mystery", outcome: mcpclient.ConnectOutcomeError, want: "`srv`: its configuration is invalid."},
		{name: "TokenMissing", auth: "oauth2", outcome: mcpclient.ConnectOutcomeError, want: signIn},
		{name: "TokenExpired", auth: "oauth2", token: expired, outcome: mcpclient.ConnectOutcomeError, want: signIn},
		{name: "TokenRevoked", auth: "oauth2", token: revoked, outcome: mcpclient.ConnectOutcomeError, want: signIn},
		{name: "TokenValid", auth: "oauth2", token: valid, outcome: mcpclient.ConnectOutcomeError, want: "`srv`: it could not connect."},
		{name: "NameStaysInCodeSpan", display: "a`b\nc", outcome: mcpclient.ConnectOutcomeError, want: "`abc`: it could not connect."},
		{name: "LongName", display: strings.Repeat("é", 81), outcome: mcpclient.ConnectOutcomeError, want: "`" + strings.Repeat("é", 79) + "…`: it could not connect."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := database.MCPServerConfig{ID: uuid.New(), Slug: "srv", DisplayName: tt.display, AuthType: tt.auth}
			// The token of another server never counts, and a summary
			// without a config, as of an inline server, is never named.
			other := valid
			other.MCPServerConfigID = uuid.New()
			tokens := []database.MCPServerUserToken{other}
			if tt.token.AccessToken != "" {
				tt.token.MCPServerConfigID = cfg.ID
				tokens = append(tokens, tt.token)
			}
			summaries := []mcpclient.ConnectSummary{
				{ConfigID: uuid.New(), Slug: "inline", Outcome: mcpclient.ConnectOutcomeError},
				{ConfigID: cfg.ID, Slug: "srv", Outcome: tt.outcome, Error: "raw error"},
			}
			var want forkUnavailableMCPServers
			if tt.want != "" {
				want = forkUnavailableMCPServers{{slug: "srv", text: tt.want}}
			}
			require.Equal(t, want, forkFindUnavailableMCPServers([]database.MCPServerConfig{cfg}, tokens, summaries, now))
		})
	}
}

// TestForkAvailabilityNoticeWithSchemaNotice checks a turn that has both
// notices: the first step stores one message, and a later step adds nothing.
func TestForkAvailabilityNoticeWithSchemaNotice(t *testing.T) {
	t.Parallel()

	const schema = "schema notice"
	ctx := testutil.Context(t, testutil.WaitShort)
	servers := forkUnavailableMCPServers{{slug: "srv", text: "`srv`: down."}}
	user := database.ChatMessage{Role: database.ChatMessageRoleUser, Visibility: database.ChatMessageVisibilityBoth}
	env := turnEnvironment{Messages: []database.ChatMessage{user}}

	env.forkSchemaNotice = servers.withNotice(env.Messages, schema)
	require.Equal(t, forkAvailabilityNoticeHeader+"\n\n- `srv`: down.\n\n"+schema, env.forkSchemaNotice)
	rows := (&Server{}).forkWithSchemaNotice(ctx, env, nil)
	require.Len(t, rows, 1)

	env.Messages = append(env.Messages, database.ChatMessage{
		Role: rows[0].Role, Visibility: rows[0].Visibility, Content: rows[0].Content, ContentVersion: rows[0].ContentVersion,
	})
	env.forkSchemaNotice = servers.withNotice(env.Messages, schema)
	require.Empty(t, (&Server{}).forkWithSchemaNotice(ctx, env, nil))
}

// Tool names carry the slug as mcpclient sanitizes it, so a dotted slug must
// still match.
func TestForkUnavailableMCPServersUnknownTool(t *testing.T) {
	t.Parallel()

	cfg := database.MCPServerConfig{ID: uuid.New(), Slug: "awslabs.docs", DisplayName: "AWS"}
	servers := forkFindUnavailableMCPServers([]database.MCPServerConfig{cfg}, nil,
		[]mcpclient.ConnectSummary{{ConfigID: cfg.ID, Outcome: mcpclient.ConnectOutcomeError}}, time.Now())

	require.Equal(t, forkclitool.ErrorUnavailable, servers.unknownTool("awslabs_docs__search", "unknown").Code)
	require.Equal(t, forkclitool.ErrorUnknownTool, servers.unknownTool("other__search", "unknown").Code)
}
