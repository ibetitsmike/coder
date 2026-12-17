package chatd

// This file is fork code for issue #604. Behind fork-mcp-availability it
// tells the user and the model which selected or required MCP servers could
// not be used in a step, so a failed server no longer drops out silently.
// The reason comes from a fixed list and never from the server's own error
// text, which can echo responses the user should not see.

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"charm.land/fantasy"
	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
)

const (
	forkAvailabilityNoticeHeader = "These MCP servers are unavailable, so their tools are left out of this step:"

	forkAvailabilityReasonSignIn  = "sign-in expired or missing. Reconnect it from the MCP menu."
	forkAvailabilityReasonInvalid = "its configuration is invalid."
	forkAvailabilityReasonTimeout = "it did not respond in time."
	forkAvailabilityReasonFailed  = "it could not connect or list its tools."

	forkAvailabilityLabelMaxRunes = 80
)

// forkMCPAvailability names each server of configs that failed to connect in
// this step. It adds a system note to prompt for the model and returns the
// notice the user sees. Both are built again on every step, so they go away
// once the server recovers.
func (p *Server) forkMCPAvailability(
	ctx context.Context,
	logger slog.Logger,
	prompt []fantasy.Message,
	configs []database.MCPServerConfig,
	tokens []database.MCPServerUserToken,
	summaries []mcpclient.ConnectSummary,
) ([]fantasy.Message, string) {
	if !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return prompt, ""
	}
	lines := forkUnavailableMCPServers(configs, tokens, summaries, p.clock.Now())
	if len(lines) == 0 {
		return prompt, ""
	}
	logger.Info(ctx, "mcp servers unavailable in this step", slog.F("count", len(lines)))
	list := strings.Join(lines, "\n")
	note := "The following MCP servers are unavailable in this step, so their tools are not offered:\n" +
		list + "\n" +
		"Do not claim results from these servers. If the task needs one of them, tell the user it is unavailable and why."
	return chatprompt.InsertSystem(prompt, note), forkAvailabilityNoticeHeader + "\n\n" + list
}

// forkUnavailableMCPServers returns one "- `name`: reason" line for each
// config whose connect summary shows a failure, in config order.
func forkUnavailableMCPServers(
	configs []database.MCPServerConfig,
	tokens []database.MCPServerUserToken,
	summaries []mcpclient.ConnectSummary,
	now time.Time,
) []string {
	byID := make(map[uuid.UUID]mcpclient.ConnectSummary, len(summaries))
	for _, s := range summaries {
		byID[s.ConfigID] = s
	}
	tokenByID := make(map[uuid.UUID]database.MCPServerUserToken, len(tokens))
	for _, tok := range tokens {
		tokenByID[tok.MCPServerConfigID] = tok
	}
	var lines []string
	for _, cfg := range configs {
		summary, ok := byID[cfg.ID]
		if !ok || summary.Outcome == mcpclient.ConnectOutcomeConnected || summary.Outcome == mcpclient.ConnectOutcomeNoTools {
			continue
		}
		var tok *database.MCPServerUserToken
		if t, ok := tokenByID[cfg.ID]; ok {
			tok = &t
		}
		lines = append(lines, fmt.Sprintf("- `%s`: %s", forkMCPServerLabel(cfg), forkAvailabilityReason(cfg, tok, summary, now)))
	}
	return lines
}

// forkAvailabilityReason picks the fixed reason for one failed server. tok is
// the user's token for the server, or nil when there is none.
func forkAvailabilityReason(cfg database.MCPServerConfig, tok *database.MCPServerUserToken, summary mcpclient.ConnectSummary, now time.Time) string {
	if cfg.AuthType == "oauth2" {
		if tok == nil || tok.OauthRefreshFailureReason != "" || tok.AccessToken == "" ||
			(tok.Expiry.Valid && !tok.Expiry.Time.After(now)) {
			return forkAvailabilityReasonSignIn
		}
	}
	if _, err := mcpclient.ServerFromConfig(cfg); err != nil {
		return forkAvailabilityReasonInvalid
	}
	if summary.Outcome == mcpclient.ConnectOutcomeTimeout {
		return forkAvailabilityReasonTimeout
	}
	return forkAvailabilityReasonFailed
}

// forkMCPServerLabel is the name an admin gave the server, cut to one short
// line that cannot break out of the code span it is shown in.
func forkMCPServerLabel(cfg database.MCPServerConfig) string {
	name := cmp.Or(strings.TrimSpace(cfg.DisplayName), cfg.Slug)
	name = strings.Map(func(r rune) rune {
		if r == '`' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if runes := []rune(name); len(runes) > forkAvailabilityLabelMaxRunes {
		name = string(runes[:forkAvailabilityLabelMaxRunes]) + "..."
	}
	return cmp.Or(name, "unnamed server")
}

// forkJoinNotices joins the non-empty notices of one step.
func forkJoinNotices(notices ...string) string {
	var kept []string
	for _, n := range notices {
		if n != "" {
			kept = append(kept, n)
		}
	}
	return strings.Join(kept, "\n\n")
}
