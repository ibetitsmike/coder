package chatd

// This file is fork code: it adds the Task tool behind the fork-task-tool
// experiment, so pstack skills that call Cursor's Task work unchanged. Task
// maps Cursor's fields onto the chatd subagent tools, which it calls through
// the turn's own wrapped tools:
//
//   - description becomes spawn_agent's title, prompt is prompt.
//   - subagent_type: generalPurpose maps to general, explore maps to explore,
//     any other name goes to spawn_agent as it is, so a custom agent type
//     from fork-agent-definitions resolves unchanged and an unknown name gets
//     spawn_agent's error that lists the valid types.
//   - readonly true with no subagent_type maps to explore; readonly true with
//     a writing subagent_type is a tool error; a resume with readonly true is
//     a tool error unless the child is a read-only agent; false or absent
//     leaves the type alone.
//   - model goes through the forkSpawnModelTool resolution of
//     fork_spawn_model.go, so the resolver stays in one place. It needs
//     fork-agent-definitions; with that off Task refuses the field instead of
//     silently dropping it.
//   - run_in_background false or absent spawns and then waits and returns the
//     final reply; true returns the child chat ID at once.
//   - resume sends message_agent to the child and then waits, unless
//     run_in_background is true.
//
// appendForkTools appends Task after every wrapper a turn applies, so fork
// code never edits the spawn_agent, wait_agent or message_agent tools
// themselves. With the experiment off, in a chat that cannot spawn subagents,
// when a tool named Task already exists (an MCP, client or caller-supplied
// tool owns the name), or when the chat's tool policy removes any of the
// subagent tools Task would call, the tool list keeps upstream's tools.

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/schema"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
)

const taskToolName = "Task"

// unbilledToolNamesForChat always returns unbilledSubagentToolNames. The Task
// alias stays server-owned even when DynamicTools claims the name: the turn's
// dynamic-tool collision resolves before dropTaskToolOwnedByLaterSource and
// upstream's built-in precedence keeps forkTaskTool while the caller-supplied
// definition is dropped, so the surviving tool is the parent-side alias and
// its runtime bills to the child, not to the parent.
func unbilledToolNamesForChat(_ database.Chat) map[string]bool {
	return unbilledSubagentToolNames
}

// taskGeneralPurposeType is Cursor's name for the general subagent type.
const taskGeneralPurposeType = "generalPurpose"

// forkTaskArgs is the Cursor Task schema.
type forkTaskArgs struct {
	Prompt string `json:"prompt"`
	// Description is Cursor's short title of the child.
	Description string `json:"description,omitempty"`
	// SubagentType is Cursor's subagent_type: generalPurpose, explore,
	// computer_use or a custom agent type name.
	SubagentType string `json:"subagent_type,omitempty" description:"The child's type: generalPurpose (default, substantial delegated research or implementation), explore (narrow repository-local read-only code discovery), computer_use, or a custom agent type name that spawn_agent lists."`
	// Readonly maps to type explore when subagent_type is absent, and
	// refuses a writing subagent_type.
	Readonly *bool `json:"readonly,omitempty" description:"true restricts the child to read-only work: it maps to type explore and refuses a writing subagent_type. false or absent keeps the subagent_type."`
	// Model resolves like spawn_agent's model argument, through the same
	// forkSpawnModelTool wrapper the turn's spawn_agent carries.
	Model string `json:"model,omitempty" description:"Optional model for the child, instead of model_config_id: a slug, a display name or an alias from list_subagent_models, with an optional :effort suffix such as claude-opus-5-5:high, or auto (the default model chain) or inherit (this chat's current model and effort)."`
	// RunInBackground true returns the child chat ID at once instead of
	// waiting for its final reply.
	RunInBackground *bool `json:"run_in_background,omitempty" description:"true starts the child and returns its chat ID at once; false or absent waits for the child's final reply and returns it."`
	// Resume is the chat ID of a child from an earlier Task or spawn_agent
	// result. It sends prompt as a follow-up message instead of spawning.
	Resume string `json:"resume,omitempty" description:"Chat ID of a child from an earlier Task or spawn_agent result: send prompt to it as a follow-up message instead of spawning a new child, then wait unless run_in_background is true."`
}

// forkTaskTool is the Task alias of spawn_agent. It holds the turn's own
// spawn_agent, wait_agent and message_agent tools, so Task carries the same
// wrapper stack those tools have, including the model resolution of
// fork_spawn_model.go and the replay safety of fork_spawn_replay.go.
type forkTaskTool struct {
	// AgentTool is the turn's spawn_agent, embedded only to inherit its
	// ProviderOptions, which a turn may set.
	fantasy.AgentTool
	spawn   fantasy.AgentTool
	wait    fantasy.AgentTool
	message fantasy.AgentTool
	server  *Server
	chat    database.Chat
}

// forkTaskToolActive reports whether the turn can offer the Task tool:
// the experiment is on and the chat's mode can spawn subagents. The
// replay-safe spawn and message wrappers use it to stay active whenever
// Task can be offered, because Task calls those tools through the turn's
// own wrapped stack.
func (p *Server) forkTaskToolActive(chat database.Chat) bool {
	return p.experiments.Enabled(codersdk.ExperimentForkTaskTool) && subagentModeCanSpawn(chat.Mode)
}

// taskToolOffered reports whether the turn tool list must get Task: the
// experiment is on, the chat's mode can spawn subagents, the turn holds
// spawn_agent (Task returns unchanged when wait_agent or message_agent
// is missing, since a spawn without a wait still returns the child and a
// resume without message_agent errors cleanly), and no tool named Task
// already exists, so an MCP, client or caller-supplied dynamic tool of
// that name keeps the name.
func (p *Server) taskToolOffered(chat database.Chat, tools []fantasy.AgentTool) bool {
	if !p.experiments.Enabled(codersdk.ExperimentForkTaskTool) {
		return false
	}
	if !subagentModeCanSpawn(chat.Mode) {
		return false
	}
	var spawn bool
	hasTask := false
	for _, tool := range tools {
		switch tool.Info().Name {
		case spawnAgentToolName:
			spawn = true
		case taskToolName:
			hasTask = true
		}
	}
	if hasTask {
		return false
	}
	return spawn
}

// appendTaskTool appends the Task tool when it is offered. It holds the
// turn's spawn_agent, wait_agent and message_agent tools; spawn_agent comes
// with every wrapper appendForkTools already applied, so Task's model field
// resolves like spawn_agent's. Caller-supplied dynamic tools with the same
// name keep their name: the exemption in unbilledSubagentToolNames covers
// only the server-owned alias.
func (p *Server) appendTaskTool(tools []fantasy.AgentTool, chat database.Chat) []fantasy.AgentTool {
	if !p.taskToolOffered(chat, tools) {
		return tools
	}
	var spawn, wait, message fantasy.AgentTool
	for _, existing := range tools {
		switch existing.Info().Name {
		case spawnAgentToolName:
			spawn = existing
		case waitAgentToolName:
			wait = existing
		case messageAgentToolName:
			message = existing
		}
	}
	if spawn == nil {
		return tools
	}
	tool := forkTaskTool{AgentTool: spawn, spawn: spawn, wait: wait, message: message, server: p, chat: chat}
	return append(tools, tool)
}

// dropTaskToolOwnedByLaterSource removes the fork-owned Task tool from tools
// when a tool from a later source owns the name: an MCP tool of any server, a
// caller-supplied dynamic tool, or the workflow report placeholder. The fork
// hook ran before those sources joined, so appendTaskTool could not see them
// and the collision would otherwise keep the built-in alias.
func (p *Server) dropTaskToolOwnedByLaterSource(
	ctx context.Context,
	logger slog.Logger,
	tools []fantasy.AgentTool,
	dynamicToolNames map[string]bool,
) []fantasy.AgentTool {
	if !p.experiments.Enabled(codersdk.ExperimentForkTaskTool) {
		return tools
	}
	forkTaskIndex := -1
	var forkTask forkTaskTool
	for i, tool := range tools {
		if task, ok := tool.(forkTaskTool); ok {
			forkTaskIndex, forkTask = i, task
			break
		}
	}
	if forkTaskIndex < 0 {
		return tools
	}
	for i, tool := range tools {
		if i == forkTaskIndex || tool.Info().Name != taskToolName {
			continue
		}
		// A tool after the fork hook that carries the MCP identifier or is a
		// dynamic placeholder owns the name by the trust order. A caller
		// tool that reached the list before the hook already gated
		// appendTaskTool, so it never appears here.
		if _, isMCP := tool.(mcpclient.MCPToolIdentifier); isMCP || dynamicToolNames[taskToolName] {
			logger.Info(ctx, "fork Task tool dropped: a later tool source owns the name",
				slog.F("chat_id", forkTask.chat.ID))
			return slices.Delete(slices.Clone(tools), forkTaskIndex, forkTaskIndex+1)
		}
	}
	return tools
}

func (forkTaskTool) Info() fantasy.ToolInfo {
	generated := schema.Generate(reflect.TypeFor[forkTaskArgs]())
	// The turn may have set provider options on its spawn_agent tool, so
	// Task advertises them too.
	info := fantasy.ToolInfo{
		Name: taskToolName,
		Description: "Assign a clearly scoped, independent task to a child agent, " +
			"including the criteria that complete it. This is the alias of " +
			spawnAgentToolName + ": it spawns with the same type resolution and " +
			"limits, and it can resume an existing child with resume. Set " +
			"run_in_background true to return the child's chat ID at once; the " +
			"default waits for the child's final reply and returns it.",
		Parameters: schema.ToParameters(generated),
		Required:   generated.Required,
	}
	return info
}

// resolveTaskType maps Cursor's subagent_type and readonly onto spawn_agent's
// type. refused is true when readonly conflicts with a writing type.
func resolveTaskType(args forkTaskArgs) (spawnType string, refused bool) {
	subagentType := strings.TrimSpace(args.SubagentType)
	if subagentType == taskGeneralPurposeType {
		subagentType = subagentTypeGeneral
	}
	if args.Readonly != nil && *args.Readonly {
		// A custom agent type passes this gate: its own definition carries
		// the read-only policy, and Run checks the definition before
		// spawning, so a writable definition refuses readonly true.
		if subagentType != "" && subagentType != subagentTypeExplore && !isCustomTaskType(subagentType) {
			return subagentType, true
		}
		if subagentType == "" {
			subagentType = subagentTypeExplore
		}
	}
	if subagentType == "" {
		subagentType = subagentTypeGeneral
	}
	return subagentType, false
}

// taskChildReadOnly reports whether the child chat id can accept a read-only
// delegation: an explore child by its stored type or mode, or a custom type
// whose own definition is read-only. A general or computer-use child can
// write, and a custom type whose definition cannot be resolved is refused,
// so the request fails closed.
func (t forkTaskTool) taskChildReadOnly(ctx context.Context, chat database.Chat, childID uuid.UUID) (bool, error) {
	child, err := t.server.db.GetChatByID(ctx, childID)
	if err != nil {
		return false, err
	}
	if child.ParentChatID.UUID != chat.ID {
		return false, nil
	}
	if child.Mode.Valid && child.Mode.ChatMode == database.ChatModeExplore {
		return true, nil
	}
	fdb, err := forkdb.From(t.server.db)
	if err != nil {
		return false, err
	}
	sub, err := fdb.GetChatSubagentByChatID(ctx, childID)
	if xerrors.Is(err, sql.ErrNoRows) {
		// A child without a stored row has no custom definition behind it,
		// so only the stored mode can vouch for it, and explore is the
		// only read-only built-in.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch sub.AgentType {
	case subagentTypeExplore:
		return true, nil
	case subagentTypeGeneral, subagentTypeComputerUse:
		return false, nil
	}
	readOnly, found, err := t.server.customAgentTypeReadOnly(ctx, chat, sub.AgentType)
	if err != nil {
		return false, err
	}
	if !found {
		// The child's type no longer resolves to a definition, so nothing
		// restricts it to reads.
		return false, nil
	}
	return readOnly, nil
}

// isCustomTaskType reports whether name is neither a built-in subagent type
// nor Cursor's generalPurpose alias, so resolveTaskType treats it as a custom
// agent type whose own definition carries its read-only policy.
func isCustomTaskType(name string) bool {
	switch name {
	case subagentTypeGeneral, subagentTypeExplore, subagentTypeComputerUse, taskGeneralPurposeType:
		return false
	}
	return true
}

func (t forkTaskTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args forkTaskArgs
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fantasy.NewTextErrorResponse("invalid parameters: " + err.Error()), nil
	}
	// Validate model before any side effect: a resume with model must not
	// send the follow-up, and a spawn with model must not spawn, when the
	// value cannot be used. A resumed child keeps its model, so model with
	// resume is always refused.
	if model := strings.TrimSpace(args.Model); model != "" {
		if !t.server.agentDefinitionsEnabled() {
			return fantasy.NewTextErrorResponse(
				"model needs the fork-agent-definitions experiment, which is off on this deployment; " +
					"omit model or pass model_config_id through spawn_agent",
			), nil
		}
		if strings.TrimSpace(args.Resume) != "" {
			return fantasy.NewTextErrorResponse(
				"model does not apply to resume: a resumed child keeps the model it spawned with",
			), nil
		}
	}
	prompt := args.Prompt
	if strings.TrimSpace(prompt) == "" {
		return fantasy.NewTextErrorResponse("prompt is required"), nil
	}
	runInBackground := args.RunInBackground != nil && *args.RunInBackground

	if resume := strings.TrimSpace(args.Resume); resume != "" {
		childID, parseErr := parseSubagentToolChatID(resume)
		if parseErr != nil {
			return fantasy.NewTextErrorResponse(
				"resume must be a chat ID from an earlier Task or " + spawnAgentToolName + " result",
			), nil
		}
		// Validate readonly before any side effect: a resume with readonly
		// true sends the prompt through message_agent, so the target child
		// must be able to honor the read-only request before it gets it.
		if args.Readonly != nil && *args.Readonly {
			readable, checkErr := t.taskChildReadOnly(ctx, t.chat, childID)
			if checkErr != nil {
				return fantasy.NewTextErrorResponse(
					"readonly cannot be checked for resume \"" + resume + "\": " + checkErr.Error(),
				), nil
			}
			if !readable {
				return fantasy.NewTextErrorResponse(
					"readonly true conflicts with resume \"" + childID.String() +
						"\": the child is not a read-only agent",
				), nil
			}
		}
		return t.resume(ctx, resume, prompt, runInBackground)
	}

	spawnType, refused := resolveTaskType(args)
	if refused {
		return fantasy.NewTextErrorResponse(
			"readonly true conflicts with subagent_type \"" + spawnType +
				"\": readonly maps to type \"" + subagentTypeExplore + "\"",
		), nil
	}
	// A custom agent type may carry readonly true only when its own
	// definition is read-only: the definition's policy is what restricts
	// the child, so honoring the Cursor field on a writable definition
	// would promise a read-only child the turn does not build.
	if args.Readonly != nil && *args.Readonly && isCustomTaskType(spawnType) {
		readOnly, found, err := t.server.customAgentTypeReadOnly(ctx, t.chat, spawnType)
		if err != nil {
			return fantasy.NewTextErrorResponse(
				"readonly cannot be checked for subagent_type \"" + spawnType + "\": " + err.Error(),
			), nil
		}
		if found && !readOnly {
			return fantasy.NewTextErrorResponse(
				"readonly true conflicts with subagent_type \"" + spawnType +
					"\": its agent definition is not read-only",
			), nil
		}
	}

	spawnInput := map[string]any{
		"type":   spawnType,
		"prompt": prompt,
	}
	if title := strings.TrimSpace(args.Description); title != "" {
		spawnInput["title"] = title
	}
	if model := strings.TrimSpace(args.Model); model != "" {
		spawnInput["model"] = model
	}
	input, err := json.Marshal(spawnInput)
	if err != nil {
		return fantasy.NewTextErrorResponse("marshal Task arguments: " + err.Error()), nil
	}
	resp, spawnErr := t.spawn.Run(ctx, fantasy.ToolCall{
		ID:    uuid.NewString(),
		Name:  spawnAgentToolName,
		Input: string(input),
	})
	if spawnErr != nil || resp.IsError {
		return resp, spawnErr
	}
	if runInBackground {
		// The spawn result already names the child, so Task returns it at
		// once and the model waits or checks with its own tools.
		return resp, nil
	}
	return t.waitForChild(ctx, resp)
}

// waitForChild returns the final reply of the child a spawn result names,
// through the turn's wait_agent tool with its wrappers.
func (t forkTaskTool) waitForChild(ctx context.Context, resp fantasy.ToolResponse) (fantasy.ToolResponse, error) {
	if t.wait == nil {
		// The turn has no wait_agent, which a spawn reaches only when the
		// child management tools were dropped from the turn. The child
		// exists and runs, so the spawn result is the honest answer.
		return resp, nil
	}
	childID, err := taskResultChatID(resp)
	if err != nil {
		return resp, nil
	}
	input, err := json.Marshal(map[string]any{"chat_id": childID.String()})
	if err != nil {
		return resp, nil
	}
	return t.wait.Run(ctx, fantasy.ToolCall{
		ID:    uuid.NewString(),
		Name:  waitAgentToolName,
		Input: string(input),
	})
}

// resume sends prompt to an existing child through the turn's message_agent
// tool and waits, unless run_in_background is true. Run has already checked
// that resume parses and that a readonly true request targets a child that
// can honor it.
func (t forkTaskTool) resume(ctx context.Context, resume, prompt string, runInBackground bool) (fantasy.ToolResponse, error) { //nolint:revive // runInBackground mirrors Task's run_in_background field.
	childID, err := parseSubagentToolChatID(resume)
	if err != nil {
		return fantasy.NewTextErrorResponse(
			"resume must be a chat ID from an earlier Task or " + spawnAgentToolName + " result",
		), nil
	}
	if t.message == nil {
		return fantasy.NewTextErrorResponse("message_agent is not available in this chat"), nil
	}
	input, err := json.Marshal(map[string]any{"chat_id": childID.String(), "message": prompt})
	if err != nil {
		return fantasy.NewTextErrorResponse("marshal Task resume: " + err.Error()), nil
	}
	resp, messageErr := t.message.Run(ctx, fantasy.ToolCall{
		ID:    uuid.NewString(),
		Name:  messageAgentToolName,
		Input: string(input),
	})
	if messageErr != nil || resp.IsError || runInBackground {
		return resp, messageErr
	}
	return t.waitForChild(ctx, resp)
}

// taskResultChatID parses the chat_id of a spawn_agent or message_agent
// result. A result without a parseable chat_id leaves the caller with the
// original response.
func taskResultChatID(resp fantasy.ToolResponse) (uuid.UUID, error) {
	var result struct {
		ChatID string `json:"chat_id"`
	}
	if err := json.Unmarshal([]byte(resp.Content), &result); err != nil {
		return uuid.Nil, err
	}
	return parseSubagentToolChatID(result.ChatID)
}
