package chatd

import (
	"bytes"
	"context"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
)

// forkResolveTurnWorkspaceContext resolves the workspace context of a turn
// with the touched paths of the model's tool calls in promptRows and the
// paths that the nested calls of its bash calls recorded (fork issue #721).
// A failed read of the recorded paths fails the step, so the turn retries
// instead of building a prompt without the rules those paths attach.
func (p *Server) forkResolveTurnWorkspaceContext(
	ctx context.Context,
	chat database.Chat,
	agent database.WorkspaceAgent,
	promptRows []database.ChatMessage,
) (string, []chattool.SkillMeta, error) {
	touched := touchedFilePaths(promptRows)
	if chat.WorkspaceID.Valid {
		nested, err := p.forkCLINestedTouchedPaths(ctx, chat.ID, promptRows)
		if err != nil {
			return "", nil, err
		}
		seen := make(map[string]struct{}, len(touched)+len(nested))
		for _, path := range touched {
			seen[path] = struct{}{}
		}
		touched = appendTouchedPaths(touched, seen, nested)
	}
	return p.resolveTurnWorkspaceContext(ctx, chat, agent, touched...)
}

// forkCLINestedTouchedPaths returns the paths that the nested calls of the
// bash calls in promptRows recorded. It reads only the calls of rows in the
// prompt, so a deleted or compacted message attaches none. It runs no query
// when promptRows hold no bash call.
func (p *Server) forkCLINestedTouchedPaths(ctx context.Context, chatID uuid.UUID, promptRows []database.ChatMessage) ([]string, error) {
	messageIDs, callIDs := forkCLIBashCalls(promptRows)
	if len(messageIDs) == 0 {
		return nil, nil
	}
	fdb, err := forkdb.From(p.db)
	if err != nil {
		return nil, xerrors.Errorf("fork store for nested call touched paths: %w", err)
	}
	rows, err := fdb.ListChatNestedCallTouchedPaths(ctx, forkdb.ListChatNestedCallTouchedPathsParams{
		ChatID:              chatID,
		AssistantMessageIds: messageIDs,
		ProviderCallIds:     callIDs,
	})
	if err != nil {
		return nil, xerrors.Errorf("list nested call touched paths: %w", err)
	}
	var out []string
	seen := make(map[string]struct{})
	for _, paths := range rows {
		out = appendTouchedPaths(out, seen, paths)
	}
	return out, nil
}

// forkCLIBashCalls returns the distinct assistant message and provider call
// ID pairs of the model's bash calls in rows. A row whose raw content does
// not name the bash tool is skipped without parsing.
func forkCLIBashCalls(rows []database.ChatMessage) (messageIDs []int64, callIDs []string) {
	type pair struct {
		messageID int64
		callID    string
	}
	seen := make(map[pair]struct{})
	for _, row := range rows {
		if row.Role != database.ChatMessageRoleAssistant || !row.Content.Valid ||
			!bytes.Contains(row.Content.RawMessage, forkCLIControlBashMarker) {
			continue
		}
		parts, err := chatprompt.ParseContent(row)
		if err != nil {
			continue
		}
		for _, part := range parts {
			if part.Type != codersdk.ChatMessagePartTypeToolCall || part.ToolName != forkCLIBashToolName ||
				part.ProviderExecuted || part.ToolCallID == "" {
				continue
			}
			key := pair{messageID: row.ID, callID: part.ToolCallID}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			messageIDs = append(messageIDs, row.ID)
			callIDs = append(callIDs, part.ToolCallID)
		}
	}
	return messageIDs, callIDs
}
