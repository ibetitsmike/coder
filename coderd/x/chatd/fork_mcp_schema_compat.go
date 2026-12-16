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
// copy. It returns the notice that names the removed tools, or "".
func (p *Server) forkAdaptMCPSchemas(ctx context.Context, logger slog.Logger, resolved resolvedModelCall, lists ...*[]fantasy.AgentTool) string {
	if !p.experiments.Enabled(codersdk.ExperimentForkMCPSchemaCompat) {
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
	notice := prepared.forkSchemaNotice
	if notice == "" {
		return messages
	}
	for _, msg := range prepared.Messages[currentTurnStartIndex(prepared.Messages):] {
		if msg.Role != database.ChatMessageRoleSystem || msg.Visibility != database.ChatMessageVisibilityUser {
			continue
		}
		parts, err := chatprompt.ParseContent(msg)
		if err == nil && len(parts) == 1 && parts[0].Text == notice {
			return messages
		}
	}
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText(notice)})
	if err != nil {
		p.logger.Warn(ctx, "marshal MCP schema notice", slog.Error(err))
		return messages
	}
	row := chatstate.Message{
		Role:           database.ChatMessageRoleSystem,
		Content:        content,
		Visibility:     database.ChatMessageVisibilityUser,
		ModelConfigID:  uuid.NullUUID{UUID: prepared.ModelConfigID, Valid: prepared.ModelConfigID != uuid.Nil},
		ContentVersion: chatprompt.CurrentContentVersion,
	}
	return append([]chatstate.Message{row}, messages...)
}
