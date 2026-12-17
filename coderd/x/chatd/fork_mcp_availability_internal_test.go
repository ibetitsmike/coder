package chatd

// This file is fork code for issue #604: it tests how chatd names the MCP
// servers that are unavailable in a step behind fork-mcp-availability.

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

func TestForkUnavailableMCPServers(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const rawError = "upstream said: secret-body token=abc"
	cfgFor := func(slug, auth string) database.MCPServerConfig {
		return database.MCPServerConfig{ID: uuid.New(), Slug: slug, DisplayName: strings.ToUpper(slug), AuthType: auth, Transport: "streamable_http"}
	}
	failed := func(cfg database.MCPServerConfig, outcome mcpclient.ConnectOutcome) mcpclient.ConnectSummary {
		return mcpclient.ConnectSummary{ConfigID: cfg.ID, Slug: cfg.Slug, Outcome: outcome, Error: rawError}
	}
	token := func(cfg database.MCPServerConfig, mutate func(*database.MCPServerUserToken)) database.MCPServerUserToken {
		tok := database.MCPServerUserToken{MCPServerConfigID: cfg.ID, AccessToken: "synthetic", Expiry: sql.NullTime{Time: now.Add(time.Hour), Valid: true}}
		if mutate != nil {
			mutate(&tok)
		}
		return tok
	}

	tests := []struct {
		name   string
		cfg    database.MCPServerConfig
		tokens func(database.MCPServerConfig) []database.MCPServerUserToken
		// outcome is the connect outcome; "" means the server has no summary.
		outcome mcpclient.ConnectOutcome
		want    string
	}{
		{name: "Connected", cfg: cfgFor("ok", "none"), outcome: mcpclient.ConnectOutcomeConnected},
		{name: "NoTools", cfg: cfgFor("empty", "none"), outcome: mcpclient.ConnectOutcomeNoTools},
		{name: "NotConnected", cfg: cfgFor("skipped", "none")},
		{name: "Timeout", cfg: cfgFor("slow", "none"), outcome: mcpclient.ConnectOutcomeTimeout, want: forkAvailabilityReasonTimeout},
		{name: "Error", cfg: cfgFor("down", "none"), outcome: mcpclient.ConnectOutcomeError, want: forkAvailabilityReasonFailed},
		{name: "InvalidConfig", cfg: cfgFor("bad", "mystery"), outcome: mcpclient.ConnectOutcomeError, want: forkAvailabilityReasonInvalid},
		{name: "OAuthMissingToken", cfg: cfgFor("gh", "oauth2"), outcome: mcpclient.ConnectOutcomeError, want: forkAvailabilityReasonSignIn},
		{
			name: "OAuthExpired", cfg: cfgFor("gh", "oauth2"), outcome: mcpclient.ConnectOutcomeError, want: forkAvailabilityReasonSignIn,
			tokens: func(cfg database.MCPServerConfig) []database.MCPServerUserToken {
				return []database.MCPServerUserToken{token(cfg, func(tok *database.MCPServerUserToken) { tok.Expiry.Time = now.Add(-time.Minute) })}
			},
		},
		{
			name: "OAuthRefreshFailed", cfg: cfgFor("gh", "oauth2"), outcome: mcpclient.ConnectOutcomeError, want: forkAvailabilityReasonSignIn,
			tokens: func(cfg database.MCPServerConfig) []database.MCPServerUserToken {
				return []database.MCPServerUserToken{token(cfg, func(tok *database.MCPServerUserToken) { tok.OauthRefreshFailureReason = "invalid_grant" })}
			},
		},
		{
			name: "OAuthEmptyToken", cfg: cfgFor("gh", "oauth2"), outcome: mcpclient.ConnectOutcomeError, want: forkAvailabilityReasonSignIn,
			tokens: func(cfg database.MCPServerConfig) []database.MCPServerUserToken {
				return []database.MCPServerUserToken{token(cfg, func(tok *database.MCPServerUserToken) { tok.AccessToken = "" })}
			},
		},
		{
			name: "OAuthValidTokenStillFails", cfg: cfgFor("gh", "oauth2"), outcome: mcpclient.ConnectOutcomeError, want: forkAvailabilityReasonFailed,
			tokens: func(cfg database.MCPServerConfig) []database.MCPServerUserToken {
				return []database.MCPServerUserToken{token(cfg, nil)}
			},
		},
		{
			name: "OAuthOtherServerToken", cfg: cfgFor("gh", "oauth2"), outcome: mcpclient.ConnectOutcomeError, want: forkAvailabilityReasonSignIn,
			tokens: func(database.MCPServerConfig) []database.MCPServerUserToken {
				return []database.MCPServerUserToken{token(database.MCPServerConfig{ID: uuid.New()}, nil)}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var tokens []database.MCPServerUserToken
			if tt.tokens != nil {
				tokens = tt.tokens(tt.cfg)
			}
			var summaries []mcpclient.ConnectSummary
			if tt.outcome != "" {
				summaries = append(summaries, failed(tt.cfg, tt.outcome))
			}
			lines := forkUnavailableMCPServers([]database.MCPServerConfig{tt.cfg}, tokens, summaries, now)
			if tt.want == "" {
				require.Empty(t, lines)
				return
			}
			require.Equal(t, []string{"- `" + tt.cfg.DisplayName + "`: " + tt.want}, lines)
			require.NotContains(t, lines[0], "secret-body")
		})
	}
}

func TestForkMCPServerLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  database.MCPServerConfig
		want string
	}{
		{name: "DisplayName", cfg: database.MCPServerConfig{DisplayName: " GitHub ", Slug: "gh"}, want: "GitHub"},
		{name: "SlugFallback", cfg: database.MCPServerConfig{DisplayName: "  ", Slug: "gh"}, want: "gh"},
		{name: "StripsBackticksAndControls", cfg: database.MCPServerConfig{DisplayName: "a`b\nc\x00d", Slug: "gh"}, want: "abcd"},
		{name: "Truncates", cfg: database.MCPServerConfig{DisplayName: strings.Repeat("x", 100)}, want: strings.Repeat("x", forkAvailabilityLabelMaxRunes) + "..."},
		{name: "Unnamed", cfg: database.MCPServerConfig{DisplayName: "```"}, want: "unnamed server"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, forkMCPServerLabel(tt.cfg))
		})
	}
}

func TestForkMCPAvailabilityNotices(t *testing.T) {
	t.Parallel()

	healthy := database.MCPServerConfig{ID: uuid.New(), Slug: "healthy", AuthType: "none"}
	down := database.MCPServerConfig{ID: uuid.New(), Slug: "down", DisplayName: "Down Server", AuthType: "none"}
	configs := []database.MCPServerConfig{healthy, down}
	summaries := []mcpclient.ConnectSummary{
		{ConfigID: healthy.ID, Outcome: mcpclient.ConnectOutcomeConnected},
		{ConfigID: down.ID, Outcome: mcpclient.ConnectOutcomeError, Error: "raw upstream body"},
	}
	prompt := []fantasy.Message{
		{Role: fantasy.MessageRoleSystem, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "base"}}},
		{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "hi"}}},
	}
	newServer := func(experiments codersdk.Experiments) *Server {
		return &Server{experiments: experiments, clock: quartz.NewMock(t)}
	}
	logger := slogtest.Make(t, nil)

	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		got, notice := newServer(nil).forkMCPAvailability(ctx, logger, prompt, configs, nil, summaries)
		require.Equal(t, prompt, got)
		require.Empty(t, notice)
	})

	t.Run("AllHealthy", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		got, notice := newServer(codersdk.Experiments{codersdk.ExperimentForkMCPAvailability}).
			forkMCPAvailability(ctx, logger, prompt, configs, nil, summaries[:1])
		require.Equal(t, prompt, got)
		require.Empty(t, notice)
	})

	t.Run("NamesUnavailableServer", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		got, notice := newServer(codersdk.Experiments{codersdk.ExperimentForkMCPAvailability}).
			forkMCPAvailability(ctx, logger, prompt, configs, nil, summaries)
		require.Equal(t, forkAvailabilityNoticeHeader+"\n\n- `Down Server`: "+forkAvailabilityReasonFailed, notice)
		require.Len(t, got, len(prompt)+1)
		var notes []string
		for _, msg := range got {
			if msg.Role != fantasy.MessageRoleSystem {
				continue
			}
			for _, part := range msg.Content {
				if text, ok := part.(fantasy.TextPart); ok && strings.Contains(text.Text, "MCP servers are unavailable") {
					notes = append(notes, text.Text)
				}
			}
		}
		require.Len(t, notes, 1)
		require.Contains(t, notes[0], "`Down Server`")
		require.NotContains(t, notes[0], "`healthy`")
		require.NotContains(t, notes[0], "raw upstream body")
		require.NotContains(t, notice, "raw upstream body")
	})
}

func TestForkJoinNotices(t *testing.T) {
	t.Parallel()
	require.Empty(t, forkJoinNotices("", ""))
	require.Equal(t, "a", forkJoinNotices("", "a"))
	require.Equal(t, "a\n\nb", forkJoinNotices("a", "", "b"))
}
