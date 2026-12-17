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
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/schema"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
	"github.com/coder/coder/v2/codersdk"
)

// spawnModelEffortNone is the explicit none effort forkApplySpawnModelOverride
// stores when inherit pins a child to a parent chat that sets no effort, so a
// custom agent definition's own effort cannot replace it.
const spawnModelEffortNone = codersdk.ChatModelReasoningEffortNone

// forkSpawnModelArgs is the optional model argument forkSpawnModelTool adds
// to spawn_agent.
type forkSpawnModelArgs struct {
	Model string `json:"model,omitempty" description:"Optional model for the child, instead of model_config_id: a slug, a display name or an alias from list_subagent_models, with an optional :effort suffix such as claude-opus-5-5:high, or auto (the default model chain) or inherit (this chat's current model and effort). model and model_config_id are mutually exclusive; set only one."`
}

// spawnModelOverride is the resolved value of a spawn_agent model argument.
// The tool carries it on the context, and resolveExplicitSpawnOverrides
// applies it as the model_config_id and reasoning_effort arguments.
type spawnModelOverride struct {
	modelConfigID uuid.UUID
	// reasoningEffort nil and clearReasoningEffort true pins the child to no
	// effort, so an agent definition's own effort cannot replace an inherited
	// one that the parent chat does not set.
	reasoningEffort      *string
	clearReasoningEffort bool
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

// forkApplySpawnModelOverride writes a resolved spawn model override into
// spawn_agent's args, so resolveExplicitSpawnOverrides applies it as the
// model_config_id and reasoning_effort arguments. An explicit reasoning_effort
// argument wins over the override.
func forkApplySpawnModelOverride(ctx context.Context, args *spawnAgentArgs) {
	override, ok := spawnModelOverrideOf(ctx)
	if !ok {
		return
	}
	if strings.TrimSpace(args.ReasoningEffort) == "" && override.reasoningEffort != nil {
		args.ReasoningEffort = *override.reasoningEffort
	}
	if override.clearReasoningEffort && strings.TrimSpace(args.ReasoningEffort) == "" {
		args.ReasoningEffort = spawnModelEffortNone
	}
	args.ModelConfigID = override.modelConfigID.String()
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
		"model chain, or inherit for this chat's current model and effort. model and model_config_id are mutually exclusive; set only one."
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
		return t.server.forkSpawnErrorResponse(ctx, spawnInvalidArgument("", nil, fmt.Sprintf("invalid parameters: %s", err))), nil
	}
	if args.ModelConfigID != "" && strings.TrimSpace(args.Model) != "" {
		return t.server.forkSpawnErrorResponse(ctx, spawnInvalidArgument("model", nil, "model and model_config_id conflict; set only one")), nil
	}
	model := strings.TrimSpace(args.Model)
	if model == "" || strings.EqualFold(model, "auto") {
		// auto and an absent model keep the default model chain.
		return t.AgentTool.Run(ctx, call)
	}
	if strings.EqualFold(model, "inherit") {
		// inherit runs the child on this chat's current model and effort,
		// so a subagent model setting cannot replace it.
		parent, err := t.server.loadSubagentSpawnParentChat(ctx, func() database.Chat { return t.chat })
		if err != nil {
			return t.server.forkSpawnErrorResponse(ctx, err), nil
		}
		if parent.LastModelConfigID == uuid.Nil {
			const message = "inherit has no model: this chat has no model config"
			return t.server.forkSpawnErrorResponse(ctx, spawnModelUnavailable("model", message, xerrors.New(message))), nil
		}
		override := spawnModelOverride{modelConfigID: parent.LastModelConfigID}
		if parent.LastReasoningEffort.Valid {
			effort := string(parent.LastReasoningEffort.ChatReasoningEffort)
			override.reasoningEffort = &effort
		} else {
			// The parent sets no effort. A custom agent definition sets its
			// own when the override leaves effort unset, so clear it.
			override.clearReasoningEffort = true
		}
		return t.AgentTool.Run(withSpawnModelOverride(ctx, override), call)
	}
	override, err := t.server.resolveSpawnModel(ctx, t.chat, model, strings.TrimSpace(args.ReasoningEffort))
	if err != nil && t.server.forkSpawnFailuresActive(ctx) {
		// Fork: resolveSpawnModel types its actionable errors, and
		// classifySpawnFailure masks the rest.
		return t.server.forkSpawnErrorResponse(ctx, err), nil
	}
	if err != nil {
		// A resolver failure can carry wrapped database error text, which
		// list_subagent_models masks. Unknown-model and effort errors stay
		// actionable; everything else is masked the same way.
		if strings.Contains(err.Error(), "unknown model") ||
			strings.Contains(err.Error(), "reasoning") ||
			strings.Contains(err.Error(), "alias of several models") ||
			strings.Contains(err.Error(), "matches several models") {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
		t.server.logger.Warn(ctx, "failed to resolve spawn_agent model",
			slog.F("chat_id", t.chat.ID), slog.Error(err))
		return fantasy.NewTextErrorResponse("internal error resolving model; pass model_config_id instead"), nil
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
	value, peeledEffort, hasEffort := splitSpawnModelEffort(rawModel)
	effort := ""
	// The whole value is tried first: a configured model ID that itself ends
	// in a valid effort token, such as vendor:model:high, is matched exactly,
	// and the suffix is peeled only when the whole value matches nothing.
	values := []string{rawModel}
	if hasEffort {
		values = append(values, value)
	}
	if rawEffort != "" {
		// An explicit reasoning_effort argument wins over a value suffix,
		// even when the suffix is invalid for the matched model.
		if !chatprovider.IsValidReasoningEffort(strings.ToLower(rawEffort)) {
			return spawnModelOverride{}, spawnInvalidArgument("reasoning_effort", codersdk.ChatModelReasoningEffortValues(),
				"invalid reasoning_effort: must be one of "+
					strings.Join(codersdk.ChatModelReasoningEffortValues(), ", "),
			)
		}
		if !hasEffort {
			// The suffix was not peeled because it names no valid effort:
			// an explicit effort replaces that trailing segment, so with
			// "claude-opus-5-5-xhigh:turbo" the slug resolves. An identifier
			// that itself contains colons, such as the Bedrock form
			// anthropic.claude-opus-4-6-v1:0, is matched whole first, and
			// the truncation only applies when the whole value matches
			// nothing.
			values = append(values, truncateSpawnModelSuffix(rawModel))
		}
		effort = strings.ToLower(rawEffort)
	}

	//nolint:gocritic // Chatd reads model configuration for the chat owner.
	chatdCtx := dbauthz.AsChatd(ctx)
	models, err := p.listSpawnableModelConfigs(ctx, parent.OwnerID, parent.OrganizationID)
	if err != nil {
		return spawnModelOverride{}, xerrors.Errorf("list spawnable model configs: %w", err)
	}

	// Match the value the way resolveCustomAgentModel matches an agent
	// definition's model: by model config ID, then model, then display name,
	// then alias, so the two resolvers share one precedence. Aliases are only
	// the fallback: a model or display name that another config lists as an
	// alias resolves through the alias resolver instead. The whole value is
	// tried before any peeled or truncated form, so an identifier that
	// itself contains colons, including one that ends in an effort token,
	// keeps its full value when it names a model.
	var match *database.ChatModelConfig
	var ambiguous []string
	var matchedValue string
	for _, candidate := range values {
		match, ambiguous, err = matchSpawnModelValue(chatdCtx, p, parent, models, candidate)
		if err != nil {
			return spawnModelOverride{}, err
		}
		if match != nil || len(ambiguous) > 0 {
			matchedValue = candidate
			break
		}
	}
	if len(ambiguous) > 0 {
		return spawnModelOverride{}, spawnInvalidArgument("model", nil, fmt.Sprintf(
			"model %q matches several models: %s; pass model_config_id from %s instead",
			value, strings.Join(ambiguous, ", "), listSubagentModelsToolName,
		))
	}
	if match == nil {
		message := fmt.Sprintf(
			"unknown model %q; pass a slug, a display name or an alias from %s",
			value, listSubagentModelsToolName,
		)
		return spawnModelOverride{}, spawnModelUnavailable("model", message, xerrors.New(message))
	}
	if effort == "" {
		if hasEffort && matchedValue == value {
			// The peeled candidate matched, so its suffix is the effort.
			effort = peeledEffort
		} else {
			effort = spawnModelEffortOf(match.Model, matchedValue)
		}
	}
	if effort != "" && !chatprovider.IsValidReasoningEffort(effort) {
		return spawnModelOverride{}, spawnInvalidArgument("reasoning_effort", codersdk.ChatModelReasoningEffortValues(), fmt.Sprintf(
			"invalid reasoning effort %q: must be one of %s",
			effort, strings.Join(codersdk.ChatModelReasoningEffortValues(), ", "),
		))
	}
	override := spawnModelOverride{modelConfigID: match.ID}
	if effort != "" {
		override.reasoningEffort = &effort
	}
	return override, nil
}

// matchSpawnModelValue matches one candidate value against the spawnable
// models: by model config ID, then model, then display name, then alias. When
// several usable configs share the primary key that matched, it returns them
// as ambiguous, so the caller errors instead of letting row order pick the
// child's model.
func matchSpawnModelValue(
	chatdCtx context.Context,
	p *Server,
	parent database.Chat,
	models []map[string]any,
	value string,
) (*database.ChatModelConfig, []string, error) {
	var matches []database.ChatModelConfig
	for _, key := range []string{"model_config_id", "model", "display_name"} {
		for _, model := range models {
			entry, _ := model[key].(string)
			if !strings.EqualFold(entry, value) {
				continue
			}
			config, err := p.spawnModelConfig(chatdCtx, model)
			if err != nil {
				return nil, nil, err
			}
			matches = append(matches, config)
		}
		if len(matches) > 0 {
			break
		}
	}
	switch len(matches) {
	case 1:
		return &matches[0], nil, nil
	case 0:
		// Fall through to the alias resolver.
	default:
		// Several usable configs share this key. Row order must not pick
		// the child's model; model_config_id names one.
		ambiguous := make([]string, 0, len(matches))
		for _, match := range matches {
			ambiguous = append(ambiguous, fmt.Sprintf("%s (%s)", match.Model, match.ID))
		}
		return nil, ambiguous, nil
	}
	aliasMatch, err := p.resolveSpawnModelAliases(chatdCtx, parent, models, value)
	if err != nil {
		return nil, nil, err
	}
	if aliasMatch.ID != uuid.Nil {
		return &aliasMatch, nil, nil
	}
	return nil, nil, nil
}

// splitSpawnModelEffort splits an optional :effort suffix from a spawn model
// value. It splits at the final colon and peels the suffix only when the
// trailing segment names a valid effort, so an identifier that contains
// colons keeps its full value, and a Bedrock model ARN with a trailing
// effort, such as arn:aws:bedrock:...:0:high, keeps the ARN and peels high.
// The peeled suffix is validated against the matched config's reasoning
// efforts later.
func splitSpawnModelEffort(value string) (model string, effort string, hasEffort bool) {
	colon := strings.LastIndex(value, ":")
	if colon < 0 || colon == 0 {
		return value, "", false
	}
	name, effort := value[:colon], value[colon+1:]
	if strings.TrimSpace(name) == "" || !chatprovider.IsValidReasoningEffort(strings.TrimSpace(strings.ToLower(effort))) {
		return value, "", false
	}
	return strings.TrimSpace(name), strings.TrimSpace(strings.ToLower(effort)), true
}

// cutLastColon splits value at its final colon.
func cutLastColon(value string) (before, after string, found bool) {
	colon := strings.LastIndex(value, ":")
	if colon < 0 {
		return value, "", false
	}
	return value[:colon], value[colon+1:], true
}

// truncateSpawnModelSuffix returns the value with its trailing segment
// after the final colon removed, which a caller uses when the whole value
// matched nothing and the trailing segment names no effort: an explicit
// reasoning effort replaces that segment, so "slug:turbo" resolves as slug.
func truncateSpawnModelSuffix(value string) string {
	name, _, found := cutLastColon(value)
	if !found || strings.TrimSpace(name) == "" {
		return value
	}
	return strings.TrimSpace(name)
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

// resolveSpawnModelAliases returns the spawnable model that has value as an
// alias, read as chatd. An alias is unique per AI provider, so when several
// providers use it, the model on the parent chat's AI provider wins, as for
// custom agent definitions. When none of the candidates runs the parent
// chat's model, the ambiguity is an error that lists the candidates, not a
// silent pick of the first row.
func (p *Server) resolveSpawnModelAliases(
	chatdCtx context.Context,
	parent database.Chat,
	models []map[string]any,
	value string,
) (database.ChatModelConfig, error) {
	alias := strings.ToLower(value)
	var matches []database.ChatModelConfig
	for _, model := range models {
		aliases, _ := model["aliases"].([]string)
		if !slices.Contains(aliases, alias) {
			continue
		}
		config, err := p.spawnModelConfig(chatdCtx, model)
		if err != nil {
			return database.ChatModelConfig{}, err
		}
		matches = append(matches, config)
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) == 0 {
		return database.ChatModelConfig{}, nil
	}
	parentModel, err := p.db.GetChatModelConfigByID(chatdCtx, parent.LastModelConfigID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return database.ChatModelConfig{}, xerrors.Errorf("get parent chat model config: %w", err)
	}
	labels := make([]string, 0, len(matches))
	for _, match := range matches {
		if err == nil && match.AIProviderID == parentModel.AIProviderID {
			return match, nil
		}
		labels = append(labels, fmt.Sprintf("%s (%s)", match.Model, match.ID))
	}
	return database.ChatModelConfig{}, spawnInvalidArgument("model", nil, fmt.Sprintf(
		"model %q, an alias of several models, none on the parent chat's AI provider: %s; pass model_config_id from %s instead",
		value, strings.Join(labels, ", "), listSubagentModelsToolName,
	))
}

// spawnModelEffortOf returns the effort a value without an :effort suffix
// carries, from the rank suffix of the value or of the matched config's
// model. An absent or unrecognized suffix returns "". The value wins over
// the config's model, so a slug that names the effort directly, such as
// claude-opus-5-5-xhigh, keeps it even when the config's model has none.
func spawnModelEffortOf(configModel string, value string) string {
	for _, candidate := range []string{strings.ToLower(value), strings.ToLower(configModel)} {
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
