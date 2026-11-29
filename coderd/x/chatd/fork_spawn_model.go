package chatd

// This file is fork code: spawn_agent takes an optional model argument, a
// slug, a display name or an alias of a spawnable model with an optional
// ":effort" suffix, or auto or inherit, behind the fork-agent-definitions
// experiment. appendForkTools wraps the upstream spawn_agent tool with
// forkSpawnModelTool, which resolves the value into the overrides
// resolveExplicitSpawnOverrides already handles and puts them on the
// context. Upstream ignores the extra field, so with the experiment off the
// tool schema and behavior are exactly as on main.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/schema"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
	"github.com/coder/coder/v2/codersdk"
)

// forkSpawnModelArgs is the optional model argument forkSpawnModelTool adds
// to spawn_agent.
type forkSpawnModelArgs struct {
	Model string `json:"model,omitempty" description:"Optional model for the child, instead of model_config_id: a slug, a display name or an alias from list_subagent_models, with an optional :effort suffix such as claude-opus-5-5:high, or auto (the default model chain) or inherit (this chat's current model and effort). Conflicts with model_config_id. Ignored when model_config_id is set."`
}

// spawnModelOverride is the resolved value of a spawn_agent model argument.
// The tool carries it on the context, and resolveExplicitSpawnOverrides
// applies it as the model_config_id and reasoning_effort arguments.
type spawnModelOverride struct {
	modelConfigID   uuid.UUID
	reasoningEffort *string
}

type spawnModelOverrideKey struct{}

// spawnModelOverrideOf returns the spawn model override on ctx, if any.
func spawnModelOverrideOf(ctx context.Context) (spawnModelOverride, bool) {
	override, ok := ctx.Value(spawnModelOverrideKey{}).(spawnModelOverride)
	return override, ok
}

// withSpawnModelOverride stores override on ctx for one spawn_agent call.
func withSpawnModelOverride(ctx context.Context, override spawnModelOverride) context.Context {
	return context.WithValue(ctx, spawnModelOverrideKey{}, override)
}

// forkSpawnModelTool is spawn_agent with the model option.
type forkSpawnModelTool struct {
	fantasy.AgentTool
	server *Server
	chat   database.Chat
}

// withForkSpawnModel replaces the spawn_agent tool in tools, if there is
// one, with forkSpawnModelTool.
func (p *Server) withForkSpawnModel(tools []fantasy.AgentTool, chat database.Chat) []fantasy.AgentTool {
	if !p.agentDefinitionsEnabled() {
		return tools
	}
	for i, tool := range tools {
		if tool.Info().Name == spawnAgentToolName {
			tools[i] = forkSpawnModelTool{AgentTool: tool, server: p, chat: chat}
		}
	}
	return tools
}

func (t forkSpawnModelTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Description += " Set model to run the child on a specific model without model_config_id: a slug, a display name or an alias from " +
		listSubagentModelsToolName + ", with an optional :effort suffix such as claude-opus-5-5:high, or auto for the default " +
		"model chain, or inherit for this chat's current model and effort. model and model_config_id conflict."
	info.Parameters = maps.Clone(info.Parameters)
	maps.Copy(info.Parameters, schema.ToParameters(schema.Generate(reflect.TypeFor[forkSpawnModelArgs]())))
	return info
}

func (t forkSpawnModelTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args struct {
		spawnAgentArgs
		forkSpawnModelArgs
	}
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid parameters: %s", err)), nil
	}
	model := strings.TrimSpace(args.Model)
	if model == "" || strings.EqualFold(model, "auto") {
		// auto and an absent model keep the default model chain.
		return t.AgentTool.Run(ctx, call)
	}
	if args.ModelConfigID != "" {
		return fantasy.NewTextErrorResponse("model and model_config_id conflict; set only one"), nil
	}
	if strings.EqualFold(model, "inherit") {
		// inherit runs the child on this chat's current model and effort,
		// so a subagent model setting cannot replace it.
		parent, err := t.server.loadSubagentSpawnParentChat(ctx, func() database.Chat { return t.chat })
		if err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		if parent.LastModelConfigID == uuid.Nil {
			return fantasy.NewTextErrorResponse("inherit has no model: this chat has no model config"), nil
		}
		override := spawnModelOverride{modelConfigID: parent.LastModelConfigID}
		if parent.LastReasoningEffort.Valid {
			effort := string(parent.LastReasoningEffort.ChatReasoningEffort)
			override.reasoningEffort = &effort
		}
		return t.AgentTool.Run(withSpawnModelOverride(ctx, override), call)
	}
	override, err := t.server.resolveSpawnModel(ctx, t.chat, model, strings.TrimSpace(args.ReasoningEffort))
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	return t.AgentTool.Run(withSpawnModelOverride(ctx, override), call)
}

// resolveSpawnModel resolves a spawn_agent model value into the model config
// and reasoning effort of the child. Values without an :effort suffix take
// the effort from the value's rank: a slug such as claude-opus-5-5-xhigh
// carries xhigh. auto and inherit are handled by the caller and the hook.
func (p *Server) resolveSpawnModel(
	ctx context.Context,
	chat database.Chat,
	rawModel string,
	rawEffort string,
) (spawnModelOverride, error) {
	parent, err := p.loadSubagentSpawnParentChat(ctx, func() database.Chat { return chat })
	if err != nil {
		return spawnModelOverride{}, err
	}
	value, effort, hasEffort := splitSpawnModelEffort(rawModel)
	if !hasEffort && rawEffort != "" {
		if !chatprovider.IsValidReasoningEffort(strings.ToLower(rawEffort)) {
			return spawnModelOverride{}, xerrors.Errorf(
				"invalid reasoning_effort: must be one of %s",
				strings.Join(codersdk.ChatModelReasoningEffortValues(), ", "),
			)
		}
		effort = strings.ToLower(rawEffort)
	}

	//nolint:gocritic // Chatd reads model configuration for the chat owner.
	chatdCtx := dbauthz.AsChatd(ctx)
	models, err := p.listSpawnableModelConfigs(ctx, parent.OwnerID, parent.OrganizationID)
	if err != nil {
		return spawnModelOverride{}, xerrors.Errorf("list spawnable model configs: %w", err)
	}

	var matches []database.ChatModelConfig
	for _, model := range models {
		if spawnModelValueMatches(model, value) {
			config, err := p.spawnModelConfig(chatdCtx, model)
			if err != nil {
				return spawnModelOverride{}, err
			}
			matches = append(matches, config)
		}
	}
	if len(matches) == 0 {
		matches, err = p.resolveSpawnModelAliases(chatdCtx, parent, models, value)
		if err != nil {
			return spawnModelOverride{}, err
		}
	}
	switch len(matches) {
	case 0:
		return spawnModelOverride{}, xerrors.Errorf(
			"unknown model %q; pass a slug, a display name or an alias from %s",
			value, listSubagentModelsToolName,
		)
	case 1:
		if effort == "" {
			effort = spawnModelEffortOf(matches[0].Model, value)
		}
		if effort != "" && !chatprovider.IsValidReasoningEffort(effort) {
			return spawnModelOverride{}, xerrors.Errorf(
				"invalid reasoning effort %q: must be one of %s",
				effort, strings.Join(codersdk.ChatModelReasoningEffortValues(), ", "),
			)
		}
		override := spawnModelOverride{modelConfigID: matches[0].ID}
		if effort != "" {
			override.reasoningEffort = &effort
		}
		return override, nil
	}
	labels := make([]string, 0, len(matches))
	for _, match := range matches {
		labels = append(labels, fmt.Sprintf("%s (%s)", match.DisplayName, match.ID))
	}
	return spawnModelOverride{}, xerrors.Errorf(
		"model %q matches several models: %s; pass one of their model_config_id values instead",
		value, strings.Join(labels, ", "),
	)
}

// splitSpawnModelEffort splits an optional :effort suffix from a spawn model
// value. A suffix carries no value validation here; resolveSpawnModel
// validates it against the model config's reasoning efforts.
func splitSpawnModelEffort(value string) (model string, effort string, hasEffort bool) {
	name, effort, ok := strings.Cut(value, ":")
	if !ok || strings.TrimSpace(name) == "" {
		return value, "", false
	}
	return strings.TrimSpace(name), strings.TrimSpace(strings.ToLower(effort)), true
}

// spawnModelValueMatches reports whether a spawnable model entry names
// value: its model config ID, its model, its display name or an alias,
// ignoring case. Aliases are checked last so a config whose model or display
// name equals the alias wins.
func spawnModelValueMatches(model map[string]any, value string) bool {
	for _, key := range []string{"model_config_id", "model", "display_name", "aliases"} {
		switch entry := model[key].(type) {
		case string:
			if strings.EqualFold(entry, value) {
				return true
			}
		case []string:
			if slices.ContainsFunc(entry, func(alias string) bool {
				return strings.EqualFold(alias, value)
			}) {
				return true
			}
		}
	}
	return false
}

// spawnModelConfig reads the model config behind a spawnable entry as chatd.
func (p *Server) spawnModelConfig(ctx context.Context, model map[string]any) (database.ChatModelConfig, error) {
	id, _ := model["model_config_id"].(string)
	modelConfigID, err := uuid.Parse(id)
	if err != nil {
		return database.ChatModelConfig{}, xerrors.Errorf("parse model config id %q: %w", id, err)
	}
	config, err := p.db.GetChatModelConfigByID(ctx, modelConfigID)
	if err != nil {
		return database.ChatModelConfig{}, xerrors.Errorf("get model config %s: %w", modelConfigID, err)
	}
	return config, nil
}

// resolveSpawnModelAliases returns the spawnable models that have value as an
// alias, read as chatd. An alias is unique per AI provider, so when several
// providers use it, the model on the parent chat's AI provider wins, as for
// custom agent definitions.
func (p *Server) resolveSpawnModelAliases(
	chatdCtx context.Context,
	parent database.Chat,
	models []map[string]any,
	value string,
) ([]database.ChatModelConfig, error) {
	alias := strings.ToLower(value)
	var matches []database.ChatModelConfig
	for _, model := range models {
		aliases, _ := model["aliases"].([]string)
		if !slices.Contains(aliases, alias) {
			continue
		}
		config, err := p.spawnModelConfig(chatdCtx, model)
		if err != nil {
			return nil, err
		}
		matches = append(matches, config)
	}
	if len(matches) <= 1 {
		return matches, nil
	}
	parentModel, err := p.db.GetChatModelConfigByID(chatdCtx, parent.LastModelConfigID)
	if err != nil {
		return nil, xerrors.Errorf("get parent chat model config: %w", err)
	}
	for _, match := range matches {
		if match.AIProviderID == parentModel.AIProviderID {
			return []database.ChatModelConfig{match}, nil
		}
	}
	return matches, nil
}

// spawnModelEffortOf returns the effort a value without an :effort suffix
// carries, from the rank suffix of the value or of the matched config's
// model. An absent or unrecognized suffix returns "". The value wins over
// the config's model, so a slug that names the effort directly, such as
// claude-opus-5-5-xhigh, keeps it even when the config's model has none.
func spawnModelEffortOf(configModel string, value string) string {
	for _, candidate := range []string{value, configModel} {
		rank := strings.LastIndex(candidate, "-")
		if rank < 0 {
			continue
		}
		suffix := candidate[rank+1:]
		if chatprovider.IsValidReasoningEffort(suffix) {
			return suffix
		}
	}
	return ""
}
