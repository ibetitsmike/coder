package chatd

// This file is fork code: the fork-child-memory experiment. Upstream only a
// root chat in a project has project memory. With the experiment a child chat
// reads the memory of its root chat's project: it gets the memory index and
// read_memory, never the tools that change memories. The child's owner must be
// able to use the project on every turn, as for the root chat, so a revoked
// share removes the index and read_memory at the child's next turn, and its
// prompts from then on leave out the index, the read_memory calls and results
// and any compaction summary made after them. Turning the experiment off
// removes child memory the same way. A spawn_agent call can set
// project_memory to false, and so can an agent definition. Either labels the
// child, and a chat whose own label or an ancestor's label opts out gets no
// memory.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"charm.land/fantasy"
	"charm.land/fantasy/schema"
	"github.com/sqlc-dev/pqtype"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const (
	// childMemoryLabel set to childMemoryOff opts a chat and its
	// descendants out of project memory.
	childMemoryLabel = "coder_project_memory"
	childMemoryOff   = "off"
)

// childMemoryGuidance is the memory block of a child chat's system prompt. It
// leaves out the root chat's guidance on saving, since a child cannot save.
const childMemoryGuidance = "Memory is durable context shared by every chat in the project %q, including chats started by other users the project is shared with. " +
	"This chat can read memories but cannot save, change, or delete them. If you learn something worth saving, say so in your report to the parent agent. " +
	"The memory index is in the conversation: a <project-memory-index> message lists every saved memory, and <project-memory-index-update> messages at the start of later turns list what changed. " +
	"When a question might be answered by a memory in the index, call read_memory before answering. " +
	"Memories may be stale or wrong; verify before relying on one."

// ForkChildMemoryWithheld replaces a read_memory result in the prompt of a
// child chat that lost access to project memory.
const ForkChildMemoryWithheld = "Project memory is no longer available to this chat, so this read_memory result was withheld."

// ForkChildMemorySummaryWithheld replaces the compaction summary in the prompt
// of a child chat that lost access to project memory, when the chat was shown
// memory before the summary.
const ForkChildMemorySummaryWithheld = "Project memory is no longer available to this chat, so the summary of the earlier conversation was withheld because it may contain project memory."

func (p *Server) childMemoryEnabled() bool {
	return p.experiments.Enabled(codersdk.ExperimentForkChildMemory)
}

// forkResolveChildMemory is resolveProjectMemory for a child chat: the store
// of its root chat's project, checked against the child's owner. It reports
// ok=false when the chat or an ancestor opted out, the root chat has no
// project, the owner cannot use the project, or a lookup fails.
func (p *Server) forkResolveChildMemory(ctx context.Context, chat database.Chat) (store chattool.MemoryStore, projectName string, ok bool) {
	logger := p.logger.With(slog.F("chat_id", chat.ID), slog.F("owner_id", chat.OwnerID))
	root := chat
	for depth := 0; ; depth++ {
		if root.Labels[childMemoryLabel] == childMemoryOff {
			return nil, "", false
		}
		if !root.ParentChatID.Valid {
			break
		}
		if depth == maxAncestorWalk {
			return nil, "", false
		}
		parent, err := p.db.GetChatByID(ctx, root.ParentChatID.UUID)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				logger.Warn(ctx, "failed to load ancestor chat for project memory", slog.F("ancestor_chat_id", root.ParentChatID.UUID), slog.Error(err))
			}
			return nil, "", false
		}
		root = parent
	}
	if !root.ProjectID.Valid {
		return nil, "", false
	}
	project, ok := p.usableChatProject(ctx, logger, root.ProjectID.UUID, chat)
	if !ok {
		return nil, "", false
	}
	return chattool.NewProjectMemoryStore(p.db, root.ProjectID.UUID, chat.OrganizationID, chat.OwnerID, p.memoryAuditor(chat)), project.Name, true
}

// forkChildMemoryIndexStore returns the store memoryIndexMessage compares a
// child chat's index with, and due=false when no index message can be due.
// A child without memory compares with no memories at a turn start, so the
// memories it saw before it lost access are removed from its view, as for a
// root chat that left its project.
func (p *Server) forkChildMemoryIndexStore(ctx context.Context, chat database.Chat, history []database.ChatMessage) (store chattool.MemoryStore, due bool) {
	if !p.childMemoryEnabled() {
		return nil, false
	}
	store, _, ok := p.resolveProjectMemory(ctx, chat)
	if ok {
		return store, true
	}
	return nil, currentTurnStepCount(history) == 0
}

// forkChildMemoryPromptRows returns the prompt rows of a child chat that has
// no project memory without the memory it saw before: memory index messages
// are left out, read_memory calls lose their arguments, read_memory results
// are replaced with ForkChildMemoryWithheld, and a compaction summary of a
// chat that was shown memory before it is replaced with
// ForkChildMemorySummaryWithheld. Tool call IDs and names stay, so every call
// keeps its result. It runs with the experiment off too, since a child whose
// memory went away with the experiment has no memory either. The stored
// history is unchanged, so the index message sync still sees what the chat
// was shown. pendingStart moves back by the rows left out before it. rows is
// never modified.
func (p *Server) forkChildMemoryPromptRows(ctx context.Context, chat database.Chat, rows []database.ChatMessage, pendingStart int) ([]database.ChatMessage, int) {
	if !chat.ParentChatID.Valid {
		return rows, pendingStart
	}
	// rewritten maps the index of a row with memory to its parts without
	// the memory.
	rewritten := map[int][]codersdk.ChatMessagePart{}
	summary := -1
	for i, row := range rows {
		if row.Deleted {
			continue
		}
		if row.Compressed {
			if row.Role == database.ChatMessageRoleUser && row.Visibility == database.ChatMessageVisibilityModel {
				summary = i
			}
			continue
		}
		// Skip parsing rows that cannot hold memory, which is every row of
		// a child that never had any.
		if !bytes.Contains(row.Content.RawMessage, []byte(chattool.ReadMemoryToolName)) && !bytes.Contains(row.Content.RawMessage, []byte("project-memory-index")) {
			continue
		}
		parts, err := chatprompt.ParseContent(row)
		if err != nil {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(parts), func(part codersdk.ChatMessagePart) bool {
			// Users cannot author model-only rows, so index text cannot be
			// forged from chat input.
			return row.Role == database.ChatMessageRoleUser && row.Visibility == database.ChatMessageVisibilityModel &&
				part.Type == codersdk.ChatMessagePartTypeText && chattool.IsMemoryIndexText(part.Text)
		})
		changed := len(kept) != len(parts)
		if forkWithholdReadMemory(kept) {
			changed = true
		}
		if changed {
			rewritten[i] = kept
		}
	}
	if len(rewritten) == 0 && summary < 0 {
		return rows, pendingStart
	}
	if _, _, ok := p.resolveProjectMemory(ctx, chat); ok {
		return rows, pendingStart
	}
	if summary >= 0 && p.forkChildMemoryBeforeRow(ctx, chat, rows[summary].ID) {
		rewritten[summary] = []codersdk.ChatMessagePart{codersdk.ChatMessageText(ForkChildMemorySummaryWithheld)}
	}
	out := make([]database.ChatMessage, 0, len(rows))
	start := pendingStart
	for i, row := range rows {
		parts, ok := rewritten[i]
		if !ok {
			out = append(out, row)
			continue
		}
		if len(parts) > 0 {
			content, err := chatprompt.MarshalParts(parts)
			// A row that cannot be marshaled is left out rather than sent
			// with the memory.
			if err == nil {
				row.Content = content
				out = append(out, row)
				continue
			}
		}
		if i < pendingStart {
			start--
		}
	}
	return out, start
}

// forkChildMemoryBeforeRow reports whether chat was shown project memory
// before the message id and after the latest context clear before it, and
// true when the lookup fails, so a summary that may hold memory is not sent.
func (p *Server) forkChildMemoryBeforeRow(ctx context.Context, chat database.Chat, id int64) bool {
	fdb, err := forkdb.From(p.db)
	if err == nil {
		var had bool
		had, err = fdb.ChatHadProjectMemoryBefore(ctx, forkdb.ChatHadProjectMemoryBeforeParams{ChatID: chat.ID, BeforeID: id})
		if err == nil {
			return had
		}
	}
	p.logger.Warn(ctx, "failed to check a child chat's summary for project memory", slog.F("chat_id", chat.ID), slog.Error(err))
	return true
}

// forkWithholdReadMemory removes the arguments of the read_memory calls in
// parts and replaces their results with ForkChildMemoryWithheld, in place. It
// reports whether parts had any.
func forkWithholdReadMemory(parts []codersdk.ChatMessagePart) bool {
	changed := false
	for i, part := range parts {
		if part.ToolName != chattool.ReadMemoryToolName {
			continue
		}
		switch part.Type {
		case codersdk.ChatMessagePartTypeToolCall:
			parts[i].Args = json.RawMessage(`{}`)
			parts[i].ArgsDelta = ""
			changed = true
		case codersdk.ChatMessagePartTypeToolResult:
			parts[i].Result = forkChildMemoryWithheldResult
			parts[i].ResultDelta = ""
			parts[i].IsError = false
			changed = true
		}
	}
	return changed
}

// forkChildMemoryHistoryFilter returns the filter that the history tools of
// chat, read_chat_transcript and chat_history, apply to the parts of each
// message of target they return. When both are child chats, the filter
// withholds read_memory as the prompt does unless chat has project memory and
// target is in its tree, so a child cannot read back memory it has no access
// to. It checks access once, at the first message with a read_memory part.
// The memory a root chat read is not child memory and is left as it is.
func (p *Server) forkChildMemoryHistoryFilter(ctx context.Context, chat, target database.Chat) func([]codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
	if !chat.ParentChatID.Valid || !target.ParentChatID.Valid {
		return func(parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart { return parts }
	}
	checked, withhold := false, true
	return func(parts []codersdk.ChatMessagePart) []codersdk.ChatMessagePart {
		if !slices.ContainsFunc(parts, func(part codersdk.ChatMessagePart) bool {
			return part.ToolName == chattool.ReadMemoryToolName
		}) {
			return parts
		}
		if !checked {
			checked = true
			if chat.RootChatID.Valid && target.RootChatID == chat.RootChatID {
				_, _, ok := p.resolveProjectMemory(ctx, chat)
				withhold = !ok
			}
		}
		if !withhold {
			return parts
		}
		parts = slices.Clone(parts)
		forkWithholdReadMemory(parts)
		return parts
	}
}

var forkChildMemoryWithheldResult = func() json.RawMessage {
	raw, err := json.Marshal(map[string]string{"message": ForkChildMemoryWithheld})
	if err != nil {
		panic(err)
	}
	return raw
}()

// forkMemoryGuidance is the memory block of the system prompt. A child chat
// gets the read-only guidance.
func forkMemoryGuidance(chat database.Chat, projectName string) string {
	if !chat.ParentChatID.Valid {
		return chattool.FormatMemoryGuidance(projectName)
	}
	return "<memory>\n" + fmt.Sprintf(childMemoryGuidance, projectName) + "\n</memory>"
}

// forkMemoryTools returns the memory tools of a chat with memory. A child chat
// gets only read_memory.
func forkMemoryTools(chat database.Chat, store chattool.MemoryStore, projectName string) []fantasy.AgentTool {
	if chat.ParentChatID.Valid {
		return []fantasy.AgentTool{chattool.ReadMemory(store)}
	}
	return []fantasy.AgentTool{chattool.ReadMemory(store), chattool.SaveMemory(store, projectName), chattool.DeleteMemory(store, projectName), chattool.ConsolidateMemory(store, projectName)}
}

// forkChildMemoryArgs is the optional argument forkChildMemorySpawnTool adds
// to spawn_agent.
type forkChildMemoryArgs struct {
	ProjectMemory *bool `json:"project_memory,omitempty" description:"Optional. false gives the child and every chat it spawns no project memory. By default a child can read this chat's project memory."`
}

type forkChildMemoryOptOutKey struct{}

// forkChildMemorySpawnTool is spawn_agent with the project_memory option.
type forkChildMemorySpawnTool struct {
	fantasy.AgentTool
}

// withForkChildMemorySpawn replaces the spawn_agent tool in tools, if there
// is one, with forkChildMemorySpawnTool.
func (p *Server) withForkChildMemorySpawn(tools []fantasy.AgentTool) []fantasy.AgentTool {
	if !p.childMemoryEnabled() {
		return tools
	}
	for i, tool := range tools {
		if tool.Info().Name == spawnAgentToolName {
			tools[i] = forkChildMemorySpawnTool{AgentTool: tool}
		}
	}
	return tools
}

func (t forkChildMemorySpawnTool) Info() fantasy.ToolInfo {
	info := t.AgentTool.Info()
	info.Description += " Set project_memory to false to give the child and every chat it spawns no project memory."
	info.Parameters = maps.Clone(info.Parameters)
	maps.Copy(info.Parameters, schema.ToParameters(schema.Generate(reflect.TypeFor[forkChildMemoryArgs]())))
	return info
}

func (t forkChildMemorySpawnTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args forkChildMemoryArgs
	// The wrapped tool reports malformed input.
	if err := json.Unmarshal([]byte(call.Input), &args); err == nil && args.ProjectMemory != nil && !*args.ProjectMemory {
		ctx = context.WithValue(ctx, forkChildMemoryOptOutKey{}, true)
	}
	return t.AgentTool.Run(ctx, call)
}

// forkChildMemoryLabels adds the opt-out label to a new child chat's labels
// when its spawn_agent call or its agent definition sets project_memory to
// false.
func (p *Server) forkChildMemoryLabels(ctx context.Context, customAgent *workspacesdk.AgentDefinition, labels pqtype.NullRawMessage) (pqtype.NullRawMessage, error) {
	if !p.childMemoryEnabled() {
		return labels, nil
	}
	optOut, _ := ctx.Value(forkChildMemoryOptOutKey{}).(bool)
	if !optOut && (customAgent == nil || !customAgent.NoProjectMemory) {
		return labels, nil
	}
	var merged database.StringMap
	if labels.Valid && len(labels.RawMessage) > 0 {
		if err := json.Unmarshal(labels.RawMessage, &merged); err != nil {
			return pqtype.NullRawMessage{}, xerrors.Errorf("unmarshal child labels: %w", err)
		}
	}
	if merged == nil {
		merged = database.StringMap{}
	}
	merged[childMemoryLabel] = childMemoryOff
	raw, err := json.Marshal(merged)
	if err != nil {
		return pqtype.NullRawMessage{}, xerrors.Errorf("marshal child labels: %w", err)
	}
	return pqtype.NullRawMessage{RawMessage: raw, Valid: true}, nil
}
