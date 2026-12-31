package chatd

// This file is fork code: the fork-child-defaults experiment. A general or
// explore child that no explicit model and no model override sets runs on the
// parent turn's model with the parent turn's reasoning effort. Upstream the
// child gets no effort, so it falls back to the model default even when the
// user picked another effort for the parent. The effort is copied only onto
// the parent turn's own model, so it never lands on a model it was not chosen
// for, and the model call still moves it to the nearest level that the user
// can select for the model. The spawn_agent result names the model and the
// effort that the child runs on.

import (
	"cmp"
	"context"
	"encoding/json"

	"charm.land/fantasy"
	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
	"github.com/coder/coder/v2/codersdk"
)

func (p *Server) childDefaultsEnabled() bool {
	return p.experiments.Enabled(codersdk.ExperimentForkChildDefaults)
}

// forkChildTurnDefaults returns the options of a general child that no
// explicit model and no model override sets: the parent turn's model and
// effort. With the experiment off it returns no options, so the child keeps
// the parent's last model and the model default effort.
func (p *Server) forkChildTurnDefaults(turnParent database.Chat, currentModelConfigID uuid.UUID) childSubagentChatOptions {
	if !p.childDefaultsEnabled() || currentModelConfigID == uuid.Nil {
		return childSubagentChatOptions{}
	}
	return childSubagentChatOptions{
		modelConfigIDOverride:   &currentModelConfigID,
		reasoningEffortOverride: chatRequestedEffort(turnParent),
	}
}

// forkExploreTurnEffort returns the effort of an explore child that no
// explicit model sets. A resolved model override keeps its own effort. With
// no override the child runs on the parent turn's model, so it takes the
// parent turn's effort.
func (p *Server) forkExploreTurnEffort(turnParent database.Chat, resolvedModelConfigID uuid.UUID, resolvedReasoningEffort *string) *string {
	if !p.childDefaultsEnabled() || resolvedModelConfigID != uuid.Nil {
		return resolvedReasoningEffort
	}
	return chatRequestedEffort(turnParent)
}

// forkChildModelSpawnTool adds the child's model and reasoning effort to a
// spawn_agent result.
type forkChildModelSpawnTool struct {
	fantasy.AgentTool
	server *Server
}

// withForkChildModelSpawn replaces the spawn_agent tool in tools, if there
// is one, with forkChildModelSpawnTool. It must wrap the replay-safe spawn: a
// replay builds its result from the child chat and runs nothing inside that
// wrapper.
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
	model, effort, err := t.server.forkChildModel(ctx, childID)
	if err != nil {
		// The child runs, so the spawn succeeded without these fields.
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

// forkChildModel returns the name of the model of a child chat and the
// effort its model call uses, or nil without one. The chat row holds the
// effort the spawn chose. The rest are the steps of newModelCall, which
// TestForkChildDefaults compares with the child's model request.
func (p *Server) forkChildModel(ctx context.Context, childID uuid.UUID) (string, *string, error) {
	child, err := p.db.GetChatByID(ctx, childID)
	if err != nil {
		return "", nil, err
	}
	config, err := p.resolveModelConfig(ctx, child)
	if err != nil {
		return "", nil, err
	}
	options, err := parseModelConfigOptions(config.Options)
	if err != nil {
		return "", nil, err
	}
	provider, err := p.gatewayProviderForConfig(ctx, config)
	if err != nil {
		return "", nil, err
	}
	options = chatprovider.DropReasoningSettingsWhenOff(chatprovider.MoveReasoningModelOverride(options, provider.Type, config.Model))
	efforts := chatprovider.ReasoningEffortsForModel(provider.Type, config.Model, options)
	return cmp.Or(config.DisplayName, config.Model), efforts.Resolve(chatRequestedEffort(child)), nil
}
