package chatd

// This file is fork code for issue #604. Behind fork-mcp-availability a user
// can send a message without some of the chat's MCP servers. The message
// stores the server IDs, so every step of the turn it starts leaves them
// out, and the next message has them again.

import (
	"context"
	"slices"

	"github.com/google/uuid"

	aidmcp "github.com/coder/coder/v2/aibridge/mcp"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

const forkMCPAvailabilityForceOn = "force_on"

type forkSkippedMCPServersKey struct{}

// ForkWithSkippedMCPServers returns ctx marked so that the user message a
// request on it creates, sends or edits leaves the MCP servers ids out of
// its turn. The turn ignores an ID that is not an enabled, optional server
// of the chat's organization.
func (p *Server) ForkWithSkippedMCPServers(ctx context.Context, ids []uuid.UUID) context.Context {
	if len(ids) == 0 || !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return ctx
	}
	return context.WithValue(ctx, forkSkippedMCPServersKey{}, ids)
}

// forkAddMCPSkips appends one skip part per ID that ctx leaves out. The
// part has no text, so the model reads it only in a turn that drops the
// server, where forkSkipMCPServers fills it.
func forkAddMCPSkips(ctx context.Context, parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	ids, _ := ctx.Value(forkSkippedMCPServersKey{}).([]uuid.UUID)
	for _, id := range ids {
		parts = append(parts, codersdk.ChatMessagePart{
			Type:              codersdk.ChatMessagePartTypeHookContext,
			MCPServerConfigID: uuid.NullUUID{UUID: id, Valid: true},
		})
	}
	return parts
}

// forkSkipMCPServers drops the servers that the latest user prompt of rows
// leaves out from configs, the enabled servers of the step, except those an
// admin requires. It returns the dropped servers, and rows with the note for
// the model in that prompt. It does not modify configs or rows.
func (p *Server) forkSkipMCPServers(configs []database.MCPServerConfig, rows []database.ChatMessage) ([]database.MCPServerConfig, []database.ChatMessage, forkUnavailableMCPServers) {
	index := lastUserPromptIndex(rows)
	if index < 0 || len(configs) == 0 || !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return configs, rows, nil
	}
	parts, err := chatprompt.ParseContent(rows[index])
	if err != nil {
		// The prompt conversion of the step reports the same error.
		return configs, rows, nil
	}
	kept := slices.Clone(configs)
	var skipped forkUnavailableMCPServers
	for i, part := range parts {
		if part.Type != codersdk.ChatMessagePartTypeHookContext || !part.MCPServerConfigID.Valid {
			continue
		}
		at := slices.IndexFunc(kept, func(cfg database.MCPServerConfig) bool {
			return cfg.ID == part.MCPServerConfigID.UUID && cfg.Availability != forkMCPAvailabilityForceOn
		})
		if at < 0 {
			continue
		}
		name := "`" + forkMCPServerLabel(kept[at]) + "`"
		parts[i].Text = "The user sent this message without the MCP server " + name + ", so its tools are not available while you answer it."
		skipped = append(skipped, forkUnavailableMCPServer{
			slug: aidmcp.SanitizeToolName(kept[at].Slug),
			text: name + ": the user left it out for this message.",
		})
		kept = slices.Delete(kept, at, at+1)
	}
	if len(skipped) == 0 {
		return configs, rows, nil
	}
	rows = slices.Clone(rows)
	if content, err := chatprompt.MarshalParts(parts); err == nil {
		rows[index].Content = content
	}
	return kept, rows, skipped
}
