package chatd

// This file is fork code for issue #604. Behind fork-mcp-availability a user
// can send one message without some of the chat's selected MCP servers. The
// message carries one model-only part per left-out server, and every step of
// the turn that message starts leaves those servers out, including Explore
// children it spawns and steps after compaction. The chat's stored selection
// does not change, so the next message uses the servers again. Servers an
// admin forces on are never left out.

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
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

// forkSkipParentTurnMCPServerConfigs drops from an Explore child's snapshot
// the servers its parent's current turn leaves out, so delegating work cannot
// bring them back.
func (p *Server) forkSkipParentTurnMCPServerConfigs(ctx context.Context, parentID uuid.UUID, configs []database.MCPServerConfig) ([]database.MCPServerConfig, error) {
	if len(configs) == 0 || !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return configs, nil
	}
	rows, err := p.db.GetChatMessagesForPromptByChatID(ctx, parentID)
	if err != nil {
		return nil, xerrors.Errorf("get parent prompt for MCP skip: %w", err)
	}
	return p.forkSkipMCPServerConfigs(configs, rows), nil
}

// forkCarryMCPSkip keeps the current turn's skip through compaction.
// Compaction hides the user message that holds the skip parts, so the
// compaction rows get one model-only row with the same parts. Compaction
// also copies pending user messages with their own skip parts, so those
// copies lose them and the carry row is the one note per server. The next
// user message starts a new turn and makes that row stale.
func (p *Server) forkCarryMCPSkip(ctx context.Context, prepared turnEnvironment, messages []chatstate.Message) ([]chatstate.Message, error) {
	if !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return messages, nil
	}
	skip := forkSkippedMCPServerIDs(prepared.PromptRows)
	if len(skip) == 0 {
		return messages, nil
	}
	configs, err := enabledMCPServerConfigsForChatOrg(ctx, p.db, prepared.Chat.OrganizationID, slices.Collect(maps.Keys(skip)))
	if err != nil {
		return nil, err
	}
	var parts []codersdk.ChatMessagePart
	for _, cfg := range configs {
		if cfg.Availability == forkMCPAvailabilityForceOn {
			continue
		}
		parts = append(parts, codersdk.ChatMessagePart{
			Type:              codersdk.ChatMessagePartTypeHookContext,
			MCPServerConfigID: uuid.NullUUID{UUID: cfg.ID, Valid: true},
			Text: fmt.Sprintf("This turn continues without the MCP server `%s`, so its tools stay unavailable until the user sends a new message.",
				forkMCPServerLabel(cfg)),
		})
	}
	if len(parts) == 0 {
		return messages, nil
	}
	content, err := chatprompt.MarshalParts(parts)
	if err != nil {
		return nil, xerrors.Errorf("marshal MCP skip carry: %w", err)
	}
	carry := chatstate.Message{
		Role:           database.ChatMessageRoleUser,
		Content:        content,
		Visibility:     database.ChatMessageVisibilityModel,
		ModelConfigID:  uuid.NullUUID{UUID: prepared.ModelConfigID, Valid: prepared.ModelConfigID != uuid.Nil},
		ContentVersion: chatprompt.CurrentContentVersion,
	}
	// Pending user rows come last. The carry goes before them so the
	// model still reads the newest user message last.
	at := len(messages)
	if prepared.Compaction != nil {
		at = max(0, len(messages)-len(prepared.Compaction.PendingUserRows))
	}
	out := slices.Insert(slices.Clone(messages), at, carry)
	for i := at + 1; i < len(out); i++ {
		if out[i], err = forkStripMCPSkipParts(out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// forkStripMCPSkipParts drops the skip parts of msg. A message that holds
// nothing else stays as it is.
func forkStripMCPSkipParts(msg chatstate.Message) (chatstate.Message, error) {
	parts, err := chatprompt.ParseContent(database.ChatMessage{Content: msg.Content, ContentVersion: msg.ContentVersion})
	if err != nil {
		return msg, xerrors.Errorf("parse pending row for MCP skip: %w", err)
	}
	kept := slices.DeleteFunc(parts, func(part codersdk.ChatMessagePart) bool {
		return part.Type == codersdk.ChatMessagePartTypeHookContext && part.MCPServerConfigID.Valid
	})
	if len(kept) == len(parts) || len(kept) == 0 {
		return msg, nil
	}
	if msg.Content, err = chatprompt.MarshalParts(kept); err != nil {
		return msg, xerrors.Errorf("marshal pending row without MCP skip: %w", err)
	}
	msg.ContentVersion = chatprompt.CurrentContentVersion
	return msg, nil
}

// forkSkippedMCPServerIDs returns the server IDs of the skip parts of the
// latest user prompt in rows. After compaction rows hold no user prompt,
// and the latest carry row from forkCarryMCPSkip stands in for it.
func forkSkippedMCPServerIDs(rows []database.ChatMessage) map[uuid.UUID]struct{} {
	if index := lastUserPromptIndex(rows); index >= 0 {
		skip, _ := forkMCPSkipParts(rows[index])
		return skip
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		if row.Deleted || row.Compressed || row.Role != database.ChatMessageRoleUser || row.Visibility != database.ChatMessageVisibilityModel {
			continue
		}
		if skip, only := forkMCPSkipParts(row); len(skip) > 0 && only {
			return skip
		}
	}
	return nil
}

// forkMCPSkipParts returns the server IDs of the skip parts of row, and
// whether row holds nothing else.
func forkMCPSkipParts(row database.ChatMessage) (map[uuid.UUID]struct{}, bool) {
	parts, err := chatprompt.ParseContent(row)
	if err != nil {
		return nil, false
	}
	var skip map[uuid.UUID]struct{}
	only := true
	for _, part := range parts {
		if part.Type != codersdk.ChatMessagePartTypeHookContext || !part.MCPServerConfigID.Valid {
			only = false
			continue
		}
		if skip == nil {
			skip = make(map[uuid.UUID]struct{})
		}
		skip[part.MCPServerConfigID.UUID] = struct{}{}
	}
	return skip, only
}
