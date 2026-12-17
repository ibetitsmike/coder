package chatd

// This file is fork code: the fork-child-defaults experiment. A spawn_agent
// result names the model and the reasoning effort the child runs on, so the
// UI and the model see the effective values. The effort is the one the
// child's model call sends: the child's requested effort, else the model
// default, clamped to the model's maximum, and none when reasoning is off.

import (
	"context"
	"encoding/json"

	"charm.land/fantasy"

	"cdr.dev/slog/v3"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
)

// forkChildModelSpawnTool adds the child's model and reasoning effort to a
// spawn_agent result.
type forkChildModelSpawnTool struct {
	fantasy.AgentTool
	server *Server
}

// withForkChildModelSpawn replaces the spawn_agent tool in tools, if there
// is one, with forkChildModelSpawnTool. It wraps the replay-safe spawn, so a
// replayed call reports the child's model too.
func (p *Server) withForkChildModelSpawn(tools []fantasy.AgentTool) []fantasy.AgentTool {
	if !p.childDefaultsEnabled() {
		return tools
	}
	for i, tool := range tools {
		if tool.Info().Name == spawnAgentToolName {
			tools[i] = forkChildModelSpawnTool{AgentTool: tool, server: p}
		}
	}
	return tools
}

func (t forkChildModelSpawnTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	resp, err := t.AgentTool.Run(ctx, call)
	if err != nil || resp.IsError {
		return resp, err
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(resp.Content), &result); err != nil {
		return resp, nil
	}
	rawChatID, _ := result["chat_id"].(string)
	childID, err := parseSubagentToolChatID(rawChatID)
	if err != nil {
		return resp, nil
	}
	child, err := t.server.db.GetChatByID(ctx, childID)
	if err != nil {
		t.server.logger.Warn(ctx, "read spawned subagent for its model",
			slog.F("child_chat_id", childID), slog.Error(err))
		return resp, nil
	}
	model, effort, err := t.server.forkChildEffectiveModel(ctx, child)
	if err != nil {
		t.server.logger.Warn(ctx, "resolve model of spawned subagent",
			slog.F("child_chat_id", childID), slog.Error(err))
		return resp, nil
	}
	result["model"] = model
	if effort != nil {
		result["reasoning_effort"] = *effort
	}
	content, err := json.Marshal(result)
	if err != nil {
		return resp, nil
	}
	resp.Content = string(content)
	return resp, nil
}

// forkChildEffectiveModel returns the name of the model the child's next
// model call uses, its display name when it has one, and the reasoning
// effort that call sends. It follows resolveModelCallSource and
// newModelCall.
func (p *Server) forkChildEffectiveModel(ctx context.Context, child database.Chat) (string, *string, error) {
	config, err := p.resolveModelConfig(ctx, child)
	if err != nil {
		return "", nil, err
	}
	options, err := parseModelConfigOptions(config.Options)
	if err != nil {
		return "", nil, err
	}
	var providerType database.AIProviderType
	if config.AIProviderID.Valid {
		//nolint:gocritic // Provider summaries hold no secret.
		provider, err := p.db.GetAIProviderSummaryByID(dbauthz.AsAIProviderMetadataReader(ctx), config.AIProviderID.UUID)
		if err != nil {
			return "", nil, err
		}
		providerType = provider.Type
	}
	options = chatprovider.MoveReasoningModelOverride(options, providerType, config.Model)
	options = chatprovider.DropReasoningSettingsWhenOff(options)
	model := config.DisplayName
	if model == "" {
		model = config.Model
	}
	return model, chatprovider.ResolveReasoningEffort(chatRequestedEffort(child), options.ReasoningEffort), nil
}
