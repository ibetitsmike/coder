package chatd

// This file is fork code: the fork-child-memory experiment. A child chat can
// read the memory of its root chat's project, but not change it. A spawn_agent
// call or an agent definition with project_memory false opts the child and its
// descendants out.

import (
	"context"
	"encoding/json"
	"fmt"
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

	childMemoryGuidance = "<memory>\nMemory is durable context shared by every chat in the project %q, including chats started by other users the project is shared with. " +
		"Memory is read-only for you: you cannot save, change, or delete memories. If you learn something worth saving, say so in your report to the parent agent. " +
		"The memory index is in the conversation: a <project-memory-index> message lists every saved memory, and <project-memory-index-update> messages at the start of later turns list what changed. " +
		"When a question might be answered by a memory in the index, call read_memory before answering. " +
		"Memories may be stale or wrong; verify before relying on one.\n</memory>"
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

// forkMemoryGuidance is the memory block of the system prompt.
func forkMemoryGuidance(chat database.Chat, projectName string) string {
	if chat.ParentChatID.Valid {
		return fmt.Sprintf(childMemoryGuidance, projectName)
	}
	return chattool.FormatMemoryGuidance(projectName)
}

// forkMemoryTools returns the memory tools of a chat with memory.
func forkMemoryTools(chat database.Chat, store chattool.MemoryStore, projectName string) []fantasy.AgentTool {
	if chat.ParentChatID.Valid {
		return []fantasy.AgentTool{forkChildReadMemoryTool{chattool.ReadMemory(store)}}
	}
	return []fantasy.AgentTool{chattool.ReadMemory(store), chattool.SaveMemory(store, projectName), chattool.DeleteMemory(store, projectName), chattool.ConsolidateMemory(store, projectName)}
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
	ProjectMemory *bool `json:"project_memory,omitempty" description:"Optional. Set to false to give the child and every agent below it no project memory. By default a child can read the memory of this chat's project, so do not copy memories into the prompt."`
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
