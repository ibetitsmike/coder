package chatd

// This file is fork code for issue #604. Behind fork-mcp-availability a user
// can send one message without some of the chat's selected MCP servers. The
// message carries one model-only part per left-out server, and every step of
// the turn that message starts leaves those servers out. The chat's stored
// selection does not change, so the next message uses the servers again.
// Servers an admin forces on are never left out.

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

const forkMCPAvailabilityForceOn = "force_on"

// forkAppendMCPSkipParts adds one skip part to parts for each ID in skip that
// names an enabled, optional MCP server of the chat's organization. Other IDs
// are dropped.
func (p *Server) forkAppendMCPSkipParts(ctx context.Context, chatID uuid.UUID, parts []codersdk.ChatMessagePart, skip []uuid.UUID) ([]codersdk.ChatMessagePart, error) {
	if len(skip) == 0 || len(parts) == 0 || !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return parts, nil
	}
	chat, err := p.db.GetChatByID(ctx, chatID)
	if err != nil {
		return nil, xerrors.Errorf("load chat for MCP skip: %w", err)
	}
	return p.forkAppendMCPSkipPartsForOrg(ctx, chat.OrganizationID, parts, skip)
}

// forkAppendMCPSkipPartsForOrg is forkAppendMCPSkipParts for a chat that
// does not exist yet.
func (p *Server) forkAppendMCPSkipPartsForOrg(ctx context.Context, organizationID uuid.UUID, parts []codersdk.ChatMessagePart, skip []uuid.UUID) ([]codersdk.ChatMessagePart, error) {
	if len(skip) == 0 || len(parts) == 0 || !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return parts, nil
	}
	configs, err := enabledMCPServerConfigsForChatOrg(ctx, p.db, organizationID, skip)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(parts)
	for _, cfg := range configs {
		if cfg.Availability == forkMCPAvailabilityForceOn {
			continue
		}
		out = append(out, codersdk.ChatMessagePart{
			Type:              codersdk.ChatMessagePartTypeHookContext,
			MCPServerConfigID: uuid.NullUUID{UUID: cfg.ID, Valid: true},
			Text: fmt.Sprintf("The user sent this message without the MCP server `%s`, so its tools are not offered while answering it.",
				forkMCPServerLabel(cfg)),
		})
	}
	return out, nil
}

// forkSkipMCPServerConfigs drops from configs the optional servers that the
// latest user message left out. It reads the message on every step, so a
// server that recovers before the turn runs stays out, and a newer message
// without skip parts brings it back.
func (p *Server) forkSkipMCPServerConfigs(configs []database.MCPServerConfig, promptRows []database.ChatMessage) []database.MCPServerConfig {
	if len(configs) == 0 || !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return configs
	}
	skip := forkSkippedMCPServerIDs(promptRows)
	if len(skip) == 0 {
		return configs
	}
	return slices.DeleteFunc(slices.Clone(configs), func(cfg database.MCPServerConfig) bool {
		_, ok := skip[cfg.ID]
		return ok && cfg.Availability != forkMCPAvailabilityForceOn
	})
}

// forkSkippedMCPServerIDs returns the server IDs of the skip parts of the
// latest user prompt in rows.
func forkSkippedMCPServerIDs(rows []database.ChatMessage) map[uuid.UUID]struct{} {
	index := lastUserPromptIndex(rows)
	if index < 0 {
		return nil
	}
	parts, err := chatprompt.ParseContent(rows[index])
	if err != nil {
		return nil
	}
	var skip map[uuid.UUID]struct{}
	for _, part := range parts {
		if part.Type != codersdk.ChatMessagePartTypeHookContext || !part.MCPServerConfigID.Valid {
			continue
		}
		if skip == nil {
			skip = make(map[uuid.UUID]struct{})
		}
		skip[part.MCPServerConfigID.UUID] = struct{}{}
	}
	return skip
}
