package chatd

// This file is fork code for issue #604. Behind fork-mcp-availability it
// tells the user and the model which selected or required MCP servers did
// not connect for a turn. The reason comes from a fixed list and never from
// the server's own error text, which can echo a response, a URL or a token.

import (
	"cmp"
	"strings"
	"time"
	"unicode"

	"charm.land/fantasy"
	"github.com/google/uuid"

	aidmcp "github.com/coder/coder/v2/aibridge/mcp"
	"github.com/coder/coder/v2/coderd/database"
	stringutil "github.com/coder/coder/v2/coderd/util/strings"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

const (
	forkAvailabilityNoticeHeader = "These MCP servers did not connect, so their tools are not available in this turn:"

	forkAvailabilityReasonSignIn  = "sign-in expired or missing. Reconnect it from the MCP menu."
	forkAvailabilityReasonInvalid = "its configuration is invalid."
	forkAvailabilityReasonTimeout = "it did not respond in time."
	forkAvailabilityReasonFailed  = "it could not connect."
)

// forkUnavailableMCPServer is one server that did not connect. text is
// "`name`: reason". slug is sanitized as in the names of its tools.
type forkUnavailableMCPServer struct{ slug, text string }

type forkUnavailableMCPServers []forkUnavailableMCPServer

// forkMCPAvailability returns the servers of configs that did not connect in
// this step, and prompt with a system note that names them. configs holds
// only the servers the user selected and those an admin requires. Each step
// decides again, so both go away once a server connects.
func (p *Server) forkMCPAvailability(
	prompt []fantasy.Message,
	configs []database.MCPServerConfig,
	tokens []database.MCPServerUserToken,
	summaries []mcpclient.ConnectSummary,
) ([]fantasy.Message, forkUnavailableMCPServers) {
	if !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return prompt, nil
	}
	servers := forkFindUnavailableMCPServers(configs, tokens, summaries, p.clock.Now())
	if len(servers) == 0 {
		return prompt, nil
	}
	return chatprompt.InsertSystem(prompt, forkAvailabilityNoticeHeader+"\n"+servers.list()+
		"Do not claim results from these servers. If the task needs one of them, tell the user that it is not available and why."), servers
}

func (s forkUnavailableMCPServers) list() string {
	var lines strings.Builder
	for _, server := range s {
		_, _ = lines.WriteString("- " + server.text + "\n")
	}
	return lines.String()
}

// withNotice puts the user's notice before schemaNotice, the other notice of
// the step. A turn shows one availability notice, so a later step whose
// servers differ adds none.
func (s forkUnavailableMCPServers) withNotice(messages []database.ChatMessage, schemaNotice string) string {
	if len(s) == 0 {
		return schemaNotice
	}
	for _, msg := range messages[currentTurnStartIndex(messages):] {
		if forkIsSchemaNotice(msg, forkAvailabilityNoticeHeader) {
			return schemaNotice
		}
	}
	return strings.TrimSpace(forkAvailabilityNoticeHeader + "\n\n" + s.list() + "\n" + schemaNotice)
}

// unknownTool is the error for a `coder tool` name the turn does not have.
// It names the server when the tool belongs to one that did not connect, and
// is message otherwise.
func (s forkUnavailableMCPServers) unknownTool(name, message string) *forkclitool.Error {
	for _, server := range s {
		if strings.HasPrefix(name, server.slug+"__") {
			return forkclitool.NewError(forkclitool.ErrorUnavailable,
				"the tools of this MCP server are not available in this turn: "+server.text)
		}
	}
	return forkclitool.NewError(forkclitool.ErrorUnknownTool, message)
}

// forkFindUnavailableMCPServers returns each server of configs whose connect
// summary shows a failure, in the order of configs.
func forkFindUnavailableMCPServers(configs []database.MCPServerConfig, tokens []database.MCPServerUserToken, summaries []mcpclient.ConnectSummary, now time.Time) forkUnavailableMCPServers {
	outcomes := make(map[uuid.UUID]mcpclient.ConnectOutcome, len(summaries))
	for _, summary := range summaries {
		outcomes[summary.ConfigID] = summary.Outcome
	}
	tokenByID := make(map[uuid.UUID]database.MCPServerUserToken, len(tokens))
	for _, tok := range tokens {
		tokenByID[tok.MCPServerConfigID] = tok
	}
	var servers forkUnavailableMCPServers
	for _, cfg := range configs {
		outcome := outcomes[cfg.ID]
		if outcome == mcpclient.ConnectOutcomeError || outcome == mcpclient.ConnectOutcomeTimeout {
			reason := forkAvailabilityReason(cfg, tokenByID[cfg.ID], outcome, now)
			servers = append(servers, forkUnavailableMCPServer{slug: aidmcp.SanitizeToolName(cfg.Slug), text: "`" + forkMCPServerLabel(cfg) + "`: " + reason})
		}
	}
	return servers
}

// forkAvailabilityReason picks the fixed reason for one failed server. tok is
// the zero value when the user has no token for it.
func forkAvailabilityReason(cfg database.MCPServerConfig, tok database.MCPServerUserToken, outcome mcpclient.ConnectOutcome, now time.Time) string {
	if _, err := mcpclient.ServerFromConfig(cfg); err != nil {
		return forkAvailabilityReasonInvalid
	}
	if cfg.AuthType == "oauth2" && (tok.AccessToken == "" || tok.OauthRefreshFailureReason != "" ||
		tok.Expiry.Valid && !tok.Expiry.Time.After(now)) {
		return forkAvailabilityReasonSignIn
	}
	if outcome == mcpclient.ConnectOutcomeTimeout {
		return forkAvailabilityReasonTimeout
	}
	return forkAvailabilityReasonFailed
}

// forkMCPServerLabel is the name an admin gave the server, cut to one short
// line that cannot break out of the code span it is shown in.
func forkMCPServerLabel(cfg database.MCPServerConfig) string {
	name := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '`' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, cfg.DisplayName))
	return cmp.Or(stringutil.Truncate(name, 80, stringutil.TruncateWithEllipsis), cfg.Slug)
}
