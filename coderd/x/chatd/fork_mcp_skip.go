package chatd

// This file is fork code for issue #604. Behind fork-mcp-availability a user
// can send a message without some of the chat's MCP servers. The message
// stores the server IDs, so every step of the turn it starts leaves them
// out, and the next turn has them again. The turn passes the IDs on to the
// summary of a compaction and to the messages it sends to child agents, and
// keeps them when an agent or a workflow writes to the chat meanwhile.

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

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
	return p.forkMarkMCPSkips(ctx, slices.DeleteFunc(slices.Clone(ids), func(id uuid.UUID) bool { return id == uuid.Nil }))
}

// forkKeepingMCPSkips returns ctx marked so that a message no user wrote
// keeps the skips of the turn it arrives in. The mark is a skip part without
// a server. It counts only on a message that waited in the queue, which means
// that the chat was busy: an idle chat starts a new turn, with the servers.
func (p *Server) forkKeepingMCPSkips(ctx context.Context) context.Context {
	return p.forkMarkMCPSkips(ctx, []uuid.UUID{uuid.Nil})
}

func (p *Server) forkMarkMCPSkips(ctx context.Context, ids []uuid.UUID) context.Context {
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
	return forkAppendMCPSkips(parts, ids)
}

func forkAppendMCPSkips(parts []codersdk.ChatMessagePart, ids []uuid.UUID) []codersdk.ChatMessagePart {
	for _, id := range ids {
		parts = append(parts, codersdk.ChatMessagePart{
			Type:              codersdk.ChatMessagePartTypeHookContext,
			MCPServerConfigID: uuid.NullUUID{UUID: id, Valid: true},
		})
	}
	return parts
}

func forkIsMCPSkip(part codersdk.ChatMessagePart) bool {
	return part.Type == codersdk.ChatMessagePartTypeHookContext && part.MCPServerConfigID.Valid
}

// forkMCPSkipIndex returns the index of the row that holds the skip parts of
// the current turn: the latest user prompt that does not keep the skips of
// an earlier one or, when a compaction folded it into a summary, that
// summary. It returns -1 without either.
func forkMCPSkipIndex(rows []database.ChatMessage) int {
	for index := lastUserPromptIndex(rows); index >= 0; index = lastUserPromptIndex(rows[:index]) {
		if !forkKeepsMCPSkips(rows[index]) {
			return index
		}
	}
	return slices.IndexFunc(rows, func(row database.ChatMessage) bool {
		return row.Compressed && row.Role == database.ChatMessageRoleUser
	})
}

// forkKeepsMCPSkips reports whether row has the mark of forkKeepingMCPSkips
// and came from the queue.
func forkKeepsMCPSkips(row database.ChatMessage) bool {
	if !row.QueuedMessageID.Valid {
		return false
	}
	parts, err := chatprompt.ParseContent(row)
	return err == nil && slices.ContainsFunc(parts, func(part codersdk.ChatMessagePart) bool {
		return forkIsMCPSkip(part) && part.MCPServerConfigID.UUID == uuid.Nil
	})
}

// forkWithTurnMCPSkips returns ctx marked so that a message the current turn
// of chatID sends to a child agent leaves out the same servers.
func (p *Server) forkWithTurnMCPSkips(ctx context.Context, chatID uuid.UUID) (context.Context, error) {
	if !p.experiments.Enabled(codersdk.ExperimentForkMCPAvailability) {
		return ctx, nil
	}
	rows, err := p.db.GetChatMessagesForPromptByChatID(ctx, chatID)
	if err != nil {
		return nil, xerrors.Errorf("load prompt for MCP skips: %w", err)
	}
	ids, err := forkTurnMCPSkips(rows)
	if err != nil {
		return nil, err
	}
	return p.ForkWithSkippedMCPServers(ctx, ids), nil
}

// forkTurnMCPSkips returns the servers that the current turn leaves out.
func forkTurnMCPSkips(rows []database.ChatMessage) ([]uuid.UUID, error) {
	index := forkMCPSkipIndex(rows)
	if index < 0 {
		return nil, nil
	}
	parts, err := chatprompt.ParseContent(rows[index])
	if err != nil {
		return nil, xerrors.Errorf("parse MCP skips: %w", err)
	}
	var ids []uuid.UUID
	for _, part := range parts {
		if forkIsMCPSkip(part) && part.MCPServerConfigID.UUID != uuid.Nil {
			ids = append(ids, part.MCPServerConfigID.UUID)
		}
	}
	return ids, nil
}

// forkBuildCompactionMessages builds the rows of a compaction of rows. The
// summary row gets the skip parts of the current turn. The copies of waiting
// user messages lose theirs, which hold a note that is true only in this
// turn.
func forkBuildCompactionMessages(rows []database.ChatMessage, input buildCompactionMessagesInput) (compactionMessagesForCommit, error) {
	out, err := buildCompactionMessages(input)
	if err != nil {
		return out, err
	}
	ids, err := forkTurnMCPSkips(rows)
	if err != nil || len(ids) == 0 {
		return out, err
	}
	for i := range out.Messages {
		msg := &out.Messages[i]
		if msg.Role != database.ChatMessageRoleUser {
			continue
		}
		parts, err := chatprompt.ParseContent(database.ChatMessage{Role: msg.Role, Content: msg.Content, ContentVersion: msg.ContentVersion})
		if err != nil {
			return out, xerrors.Errorf("parse compaction row for MCP skips: %w", err)
		}
		parts = slices.DeleteFunc(parts, forkIsMCPSkip)
		if msg.Compressed {
			parts = forkAppendMCPSkips(parts, ids)
		}
		if msg.Content, err = chatprompt.MarshalParts(parts); err != nil {
			return out, xerrors.Errorf("marshal compaction row with MCP skips: %w", err)
		}
	}
	return out, nil
}

// forkSkipMCPServers drops the servers that the current turn of rows
// leaves out from configs, the enabled servers of the step, except those an
// admin requires. It returns the dropped servers, and rows with the note for
// the model in the row that holds the skips. It does not modify configs or rows.
func (p *Server) forkSkipMCPServers(configs []database.MCPServerConfig, rows []database.ChatMessage) ([]database.MCPServerConfig, []database.ChatMessage, forkUnavailableMCPServers) {
	index := forkMCPSkipIndex(rows)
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
		if !forkIsMCPSkip(part) {
			continue
		}
		at := slices.IndexFunc(kept, func(cfg database.MCPServerConfig) bool {
			return cfg.ID == part.MCPServerConfigID.UUID && cfg.Availability != forkMCPAvailabilityForceOn
		})
		if at < 0 {
			continue
		}
		name := "`" + forkMCPServerLabel(kept[at]) + "`"
		parts[i].Text = "The user left the MCP server " + name + " out of the current turn, so its tools are not available until the turn ends."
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
