package chatd

// This file is fork code: the fork-child-memory experiment. A child chat uses
// the memory of its root chat's project. It can also change it, except in
// explore and plan mode. A spawn_agent call or an agent definition with
// project_memory false opts the child and its descendants out. Every chat
// that can change memory also gets edit_memory.

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"

	"charm.land/fantasy"
	"charm.land/fantasy/schema"
	"github.com/sqlc-dev/pqtype"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const (
	// childMemoryLabel set to childMemoryOff on a child chat opts it out of
	// project memory. A spawn copies the label to the new child.
	childMemoryLabel = "coder_project_memory"
	childMemoryOff   = "off"
)

// forkResolveChildMemory is resolveProjectMemory for a child chat: the
// memory of its root chat's project, if the child's owner can use it. A tool
// policy without read_memory gives no memory, so the child is never told to
// call a tool it does not have.
func (p *Server) forkResolveChildMemory(ctx context.Context, chat database.Chat) (store chattool.MemoryStore, projectName string, ok bool) {
	if !p.experiments.Enabled(codersdk.ExperimentForkChildMemory) || chat.Labels[childMemoryLabel] == childMemoryOff {
		return nil, "", false
	}
	logger := p.logger.With(slog.F("chat_id", chat.ID), slog.F("owner_id", chat.OwnerID))
	projectID := p.resolveChatProjectID(ctx, logger, chat)
	if !projectID.Valid {
		return nil, "", false
	}
	project, ok := p.usableChatProject(ctx, logger, projectID.UUID, chat)
	if !ok {
		return nil, "", false
	}
	// A policy that cannot be read fails the turn later.
	policy, err := p.customAgentToolPolicyOfChat(ctx, chat)
	if err != nil || (policy != nil && !policy.allowsNonMCPTool(chattool.ReadMemoryToolName)) {
		return nil, "", false
	}
	return chattool.NewProjectMemoryStore(p.db, project.ID, chat.OrganizationID, chat.OwnerID, p.memoryAuditor(chat)), project.Name, true
}

// forkMemoryAccess says which memory tools chat has on this turn. The mode
// filters and the tool policy remove the others from the turn again, so this
// also keeps the guidance and the tool texts right. A root chat has every
// tool, in plan mode too. A child in explore or plan mode, or with a readonly
// policy, may not change anything.
func forkMemoryAccess(chat database.Chat, policy *customAgentToolPolicy) chattool.ForkMemoryAccess {
	child := chat.ParentChatID.Valid
	explore := isExploreSubagentMode(chat.Mode)
	plan := chat.PlanMode.Valid && chat.PlanMode.ChatPlanMode == database.ChatPlanModePlan
	limited := explore || (policy != nil && policy.ReadOnly)
	writes := !limited && (!child || !plan)
	allows := func(name string) bool { return policy == nil || policy.allowsNonMCPTool(name) }
	return chattool.ForkMemoryAccess{
		Child: child,
		// The explore and readonly filters keep only the read_memory of a
		// child.
		Read:        (child || !limited) && allows(chattool.ReadMemoryToolName),
		Save:        writes && allows(chattool.SaveMemoryToolName),
		Edit:        writes && allows(chattool.EditMemoryToolName),
		Delete:      writes && allows(chattool.DeleteMemoryToolName),
		Consolidate: writes && allows(chattool.ConsolidateMemoryToolName),
	}
}

// forkMemoryGuidance is the memory block of the system prompt. upstream is
// the block without the experiment, which is empty for a chat without memory.
func (p *Server) forkMemoryGuidance(chat database.Chat, policy *customAgentToolPolicy, projectName, upstream string) string {
	if upstream == "" || !p.experiments.Enabled(codersdk.ExperimentForkChildMemory) {
		return upstream
	}
	return forkMemoryAccess(chat, policy).Guidance(projectName)
}

// forkMemoryTools returns the memory tools of a chat with memory.
func (p *Server) forkMemoryTools(chat database.Chat, policy *customAgentToolPolicy, store chattool.MemoryStore, projectName string) []fantasy.AgentTool {
	if !p.experiments.Enabled(codersdk.ExperimentForkChildMemory) {
		return []fantasy.AgentTool{chattool.ReadMemory(store), chattool.SaveMemory(store, projectName), chattool.DeleteMemory(store, projectName), chattool.ConsolidateMemory(store, projectName)}
	}
	tools := forkMemoryAccess(chat, policy).Tools(store, projectName)
	for i, tool := range tools {
		if chat.ParentChatID.Valid && tool.Info().Name == chattool.ReadMemoryToolName {
			tools[i] = forkChildReadMemoryTool{tool}
		}
	}
	return tools
}

// forkToolRunContext tells the tools of a step whether this is the first run
// of their calls. The first attempt on a history that ends with the message
// of the calls is the first run: a later message moves the history version,
// and every attempt counts up before its tools run. The fence lets a tool
// check in its own transaction that no later attempt took over. It does not
// lock the chat, so an attempt can start after the check.
func forkToolRunContext(ctx context.Context, input chatWorkerTaskStartInput, prepared turnEnvironment, decision generationDecision, attempt int64) context.Context {
	run := chattool.ForkToolRun{Fence: func(ctx context.Context, tx database.Store) error {
		chat, err := tx.GetChatByID(ctx, input.ChatID)
		if err != nil {
			return xerrors.Errorf("get chat: %w", err)
		}
		if err := verifyTaskFence(chat, input, database.ChatStatusRunning, taskFenceOptions{requireHistory: true}); err != nil {
			return err
		}
		_, err = verifyGenerationFence(chat, requireGenerationAttempt(attempt))
		return err
	}}
	for _, msg := range prepared.Messages {
		if msg.ID == decision.toolCallMessageID {
			run.First = attempt == 1 && msg.Revision == input.HistoryVersion
			run.CalledAt = msg.CreatedAt
		}
	}
	return chattool.WithForkToolRun(ctx, run)
}

// forkChildReadMemoryTool is the read_memory of a child chat. The plan and
// explore mode filters keep it by this type, not by its name.
type forkChildReadMemoryTool struct {
	fantasy.AgentTool
}

func isForkChildReadMemory(tool fantasy.AgentTool) bool {
	_, ok := tool.(forkChildReadMemoryTool)
	return ok
}

type forkChildMemoryArgs struct {
	ProjectMemory *bool `json:"project_memory,omitempty" description:"Optional. Set to false to give the child and every agent below it no project memory. By default a child has the memory of this chat's project, so do not copy memories into the prompt. It can also save and change memories, except in explore and plan mode."`
}

type forkChildMemoryOptOutKey struct{}

// forkChildMemorySpawnTool is spawn_agent with the project_memory option.
type forkChildMemorySpawnTool struct {
	fantasy.AgentTool
	server *Server
}

func (p *Server) withForkChildMemorySpawn(tools []fantasy.AgentTool) []fantasy.AgentTool {
	if !p.experiments.Enabled(codersdk.ExperimentForkChildMemory) {
		return tools
	}
	for i, tool := range tools {
		if tool.Info().Name == spawnAgentToolName {
			tools[i] = forkChildMemorySpawnTool{AgentTool: tool, server: p}
		}
	}
	return tools
}

func (t forkChildMemorySpawnTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Parameters = maps.Clone(info.Parameters)
	maps.Copy(info.Parameters, schema.ToParameters(schema.Generate(reflect.TypeFor[forkChildMemoryArgs]())))
	return info
}

func (t forkChildMemorySpawnTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args forkChildMemoryArgs
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return t.server.forkSpawnErrorResponse(ctx, forkSpawnFailure(spawnInvalidArgument, "project_memory", nil,
			xerrors.Errorf("invalid parameters: %w", err))), nil
	}
	if args.ProjectMemory != nil && !*args.ProjectMemory {
		ctx = context.WithValue(ctx, forkChildMemoryOptOutKey{}, true)
	}
	return t.AgentTool.Run(ctx, call)
}

// forkChildMemoryLabels adds the opt-out label to the labels of a new child
// of parent when the spawn, its agent definition or parent opts out.
func (p *Server) forkChildMemoryLabels(ctx context.Context, parent database.Chat, customAgent *workspacesdk.AgentDefinition, labels pqtype.NullRawMessage) (pqtype.NullRawMessage, error) {
	optOut, _ := ctx.Value(forkChildMemoryOptOutKey{}).(bool)
	optOut = optOut || parent.Labels[childMemoryLabel] == childMemoryOff || (customAgent != nil && customAgent.NoMemory)
	if !p.experiments.Enabled(codersdk.ExperimentForkChildMemory) || !optOut {
		return labels, nil
	}
	merged := database.StringMap{childMemoryLabel: childMemoryOff}
	if labels.Valid {
		if err := json.Unmarshal(labels.RawMessage, &merged); err != nil {
			return pqtype.NullRawMessage{}, xerrors.Errorf("unmarshal child labels: %w", err)
		}
	}
	// Marshaling a map of strings cannot fail.
	raw, _ := json.Marshal(merged)
	return pqtype.NullRawMessage{RawMessage: raw, Valid: true}, nil
}
