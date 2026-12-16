package chatd

// This file is fork code: it asks the workspace agent for a scratch directory
// per chat behind the fork-chat-scratch experiment, and tells the model about
// it. turn_environment.go calls forkChatScratchHeaders where it sets the chat
// headers of the agent connection, and syncForkContext calls
// chatScratchMessage. Upstream does not have it.

import (
	"context"
	"net/http"
	"path"
	"strings"

	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// chatScratchHeader starts the model-only message that names the chat's
// scratch directory, and with the directory identifies one in the prompt.
const chatScratchHeader = "This chat has its own scratch directory in the workspace: "

// chatScratchGuidance follows the directory in the scratch message.
const chatScratchGuidance = "Commands that this chat runs get it as TMPDIR, unless a command sets TMPDIR itself. " +
	"Put temporary files, such as drafts and saved command output, in \"$TMPDIR\", not under fixed names in /tmp, so other chats on the same workspace do not overwrite them. " +
	"Write files that the user asked for, or that belong in the project, where they belong. " +
	"The directory is not private: other chats and processes of the workspace user can read it."

// chatScratchPromptDir returns the scratch directory of chat as the model
// reads it. It matches agentproc.ForkChatScratchDir in the agent user's home.
func chatScratchPromptDir(chat database.Chat) string {
	return path.Join("~", ".coder", "chats", chat.ID.String(), "tmp")
}

// chatScratchMessage returns the model-only message that tells the model about
// the chat's scratch directory, or ok=false when none is due. It is due while
// the experiment is on, the chat has a workspace, and the prompt does not show
// one, so a compaction that drops it brings it back on the next step. Like the
// todo snapshot, it is an appended message so the cached prompt prefix stays
// intact.
//
// promptRows are the rows the prompt is built from, loaded by the caller; nil
// loads them here, so a caller outside syncForkContext still works.
func (p *Server) chatScratchMessage(ctx context.Context, chat database.Chat, promptRows []database.ChatMessage) (chatstate.Message, bool, error) {
	if !p.experiments.Enabled(codersdk.ExperimentForkChatScratch) || !chat.WorkspaceID.Valid {
		return chatstate.Message{}, false, nil
	}
	if promptRows == nil {
		var err error
		promptRows, err = p.db.GetChatMessagesForPromptByChatID(ctx, chat.ID)
		if err != nil {
			return chatstate.Message{}, false, xerrors.Errorf("load prompt messages: %w", err)
		}
	}
	if deferred, err := forkContextDeferred(chat, promptRows); err != nil || deferred {
		return chatstate.Message{}, false, err
	}
	line := chatScratchHeader + chatScratchPromptDir(chat)
	for _, text := range memoryIndexTexts(promptRows) {
		if strings.HasPrefix(text, line+"\n") {
			return chatstate.Message{}, false, nil
		}
	}
	message, err := forkContextTextMessage(chat, line+"\n"+chatScratchGuidance)
	if err != nil {
		return chatstate.Message{}, false, xerrors.Errorf("marshal chat scratch message: %w", err)
	}
	return message, true, nil
}

// forkChatScratchHeaders adds ForkChatScratchHeader to h while the
// fork-chat-scratch experiment is on, so the agent points TMPDIR of the
// chat's commands at the chat's own scratch directory. It returns h.
func (p *Server) forkChatScratchHeaders(h http.Header) http.Header {
	if p.experiments.Enabled(codersdk.ExperimentForkChatScratch) {
		h.Set(workspacesdk.ForkChatScratchHeader, "1")
	}
	return h
}
