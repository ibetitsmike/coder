package chatd

// This file is fork code for issue #600. Behind fork-mcp-schema-compat it
// offers each MCP tool with an input schema the step's provider accepts, and
// it leaves out a tool whose schema cannot be converted instead of failing
// the whole step. The user sees a notice that names each tool left out.

import (
	"context"
	"fmt"
	"strings"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/forkmcpschema"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkSchemaTool is an MCP tool that keeps the full input schema its server
// listed.
type forkSchemaTool interface {
	ForkInputSchema() map[string]any
	ForkWithModelSchema(properties map[string]any, required []string) fantasy.AgentTool
}

const forkSchemaNoticeHeader = "These MCP tools were left out of this step because their input schemas cannot be converted for this model's provider:"

// forkAdaptMCPSchemas replaces each tool in lists with a copy whose schema
// the provider of resolved accepts, and removes the tools that have no such
// copy. It returns the notice that names the removed tools, or "". A chat
// with the CLI runtime keeps every tool as it is, because its MCP tools are
// `coder tool` commands and their schemas never reach the provider.
func (p *Server) forkAdaptMCPSchemas(ctx context.Context, logger slog.Logger, chat database.Chat, resolved resolvedModelCall, lists ...*[]fantasy.AgentTool) string {
	if !p.experiments.Enabled(codersdk.ExperimentForkMCPSchemaCompat) ||
		p.forkCLITurnSource != nil && !forkCLIComputerUse(chat) {
		return ""
	}
	providers := []string{resolved.resolvedProvider, string(resolved.route.Provider.Type)}
	if resolved.model.Valid() {
		providers = append(providers, resolved.model.Provider())
	}
	family := forkmcpschema.FamilyFor(providers...)
	var skipped []string
	for _, list := range lists {
		kept := make([]fantasy.AgentTool, 0, len(*list))
		for _, tool := range *list {
			adapted, reason := forkAdaptMCPTool(tool, family)
			if reason != "" {
				name := tool.Info().Name
				logger.Warn(ctx, "mcp tool left out of the step, its input schema cannot be converted",
					slog.F("tool_name", name), slog.F("schema_family", family), slog.F("reason", reason))
				skipped = append(skipped, fmt.Sprintf("- `%s`: %s", name, reason))
				continue
			}
			kept = append(kept, adapted)
		}
		*list = kept
	}
	if len(skipped) == 0 {
		return ""
	}
	return forkSchemaNoticeHeader + "\n\n" + strings.Join(skipped, "\n")
}

// forkAdaptMCPTool returns the provider copy of tool, or the reason no copy
// exists. A tool without a full schema is returned unchanged.
func forkAdaptMCPTool(tool fantasy.AgentTool, family forkmcpschema.Family) (fantasy.AgentTool, string) {
	st, ok := tool.(forkSchemaTool)
	if !ok {
		return tool, ""
	}
	schema := st.ForkInputSchema()
	if schema == nil {
		return tool, ""
	}
	if incomplete, _ := schema[workspacesdk.ForkMCPSchemaIncompleteKey].(bool); incomplete {
		return nil, "the workspace agent could not send the full input schema"
	}
	properties, required, err := forkmcpschema.Adapt(schema, family)
	if err != nil {
		return nil, err.Error()
	}
	if required == nil {
		required = []string{}
	}
	return st.ForkWithModelSchema(properties, required), ""
}

// forkWithSchemaNotice puts the step's schema notice before the step's
// messages, unless the current turn already shows the same notice.
func (p *Server) forkWithSchemaNotice(ctx context.Context, prepared turnEnvironment, messages []chatstate.Message) []chatstate.Message {
	row, ok := p.forkSchemaNoticeRow(ctx, prepared)
	if !ok {
		return messages
	}
	return append([]chatstate.Message{row}, messages...)
}

func (p *Server) forkSchemaNoticeRow(ctx context.Context, prepared turnEnvironment) (chatstate.Message, bool) {
	notice := prepared.forkSchemaNotice
	if notice == "" {
		return chatstate.Message{}, false
	}
	for _, msg := range prepared.Messages[currentTurnStartIndex(prepared.Messages):] {
		if forkIsSchemaNotice(msg, notice) {
			return chatstate.Message{}, false
		}
	}
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText(notice)})
	if err != nil {
		p.logger.Warn(ctx, "marshal MCP schema notice", slog.Error(err))
		return chatstate.Message{}, false
	}
	return chatstate.Message{
		Role:           database.ChatMessageRoleSystem,
		Content:        content,
		Visibility:     database.ChatMessageVisibilityUser,
		ModelConfigID:  uuid.NullUUID{UUID: prepared.ModelConfigID, Valid: prepared.ModelConfigID != uuid.Nil},
		ContentVersion: chatprompt.CurrentContentVersion,
	}, true
}

// forkIsSchemaNotice reports whether msg shows notice, alone or in a message
// that joins it with the notice of unavailable servers.
func forkIsSchemaNotice(msg database.ChatMessage, notice string) bool {
	if msg.Role != database.ChatMessageRoleSystem || msg.Visibility != database.ChatMessageVisibilityUser {
		return false
	}
	parts, err := chatprompt.ParseContent(msg)
	return err == nil && len(parts) == 1 && strings.Contains(parts[0].Text, notice)
}

type forkSchemaNoticeKey struct{}

// forkPendingSchemaNotice is the notice of a model step that has not been
// stored yet. afterID is the newest message the step was prepared from.
type forkPendingSchemaNotice struct {
	row     chatstate.Message
	notice  string
	afterID int64
}

// forkWithPendingSchemaNotice carries the step's notice in ctx, so a step
// that ends without committing messages, such as an empty response or a
// failed request, can still store it when it finishes the turn.
func (p *Server) forkWithPendingSchemaNotice(ctx context.Context, prepared turnEnvironment) context.Context {
	row, ok := p.forkSchemaNoticeRow(ctx, prepared)
	if !ok {
		return ctx
	}
	pending := forkPendingSchemaNotice{row: row, notice: prepared.forkSchemaNotice}
	for _, msg := range prepared.Messages {
		pending.afterID = max(pending.afterID, msg.ID)
	}
	return context.WithValue(ctx, forkSchemaNoticeKey{}, pending)
}

// forkCommitPendingSchemaNotice stores the pending notice of ctx in the
// transaction that finishes the turn, unless the step already stored it.
// It only appends a message, so the snapshot stays valid for the finish
// transition.
func forkCommitPendingSchemaNotice(ctx context.Context, tx *chatstate.Tx, store database.Store, snapshot *chatstate.ChatSnapshot) error {
	pending, ok := ctx.Value(forkSchemaNoticeKey{}).(forkPendingSchemaNotice)
	if !ok {
		return nil
	}
	later, err := store.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{
		ChatID:  snapshot.Chat.ID,
		AfterID: pending.afterID,
	})
	if err != nil {
		return xerrors.Errorf("load messages for MCP schema notice: %w", err)
	}
	for _, msg := range later {
		if forkIsSchemaNotice(msg, pending.notice) {
			return nil
		}
	}
	if err := tx.ForkAppendNotice(pending.row); err != nil {
		return xerrors.Errorf("store MCP schema notice: %w", err)
	}
	return nil
}
