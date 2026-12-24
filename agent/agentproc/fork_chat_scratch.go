package agentproc

// This file is fork code: it gives each chat its own scratch directory for
// the fork-chat-scratch experiment and points TMPDIR of the chat's commands
// at it. Upstream does not have it.

import (
	"context"
	"net/http"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// forkChatScratchEnv is the variable that points a command at its chat's
// scratch directory.
const forkChatScratchEnv = "TMPDIR"

// ForkChatScratchDir returns the scratch directory of chat chatID in the home
// directory home. It is the same for every command of the chat and differs
// across chats, including child chats on the same workspace. It keeps two
// chats from replacing each other's temporary files by accident. It is not an
// access-control boundary: every process of the workspace user can read it.
func ForkChatScratchDir(home string, chatID uuid.UUID) string {
	return filepath.Join(home, ".coder", "chats", chatID.String(), "tmp")
}

// forkApplyChatScratch sets TMPDIR of req to the scratch directory of chat
// chatID when coderd asked for it with ForkChatScratchHeader. A TMPDIR that
// the request sets itself is kept. When the directory cannot be created, the
// command runs with the workspace's TMPDIR and the agent logs a warning.
func (api *API) forkApplyChatScratch(r *http.Request, chatID uuid.UUID, req *workspacesdk.StartProcessRequest) {
	if chatID == uuid.Nil || r.Header.Get(workspacesdk.ForkChatScratchHeader) != "1" {
		return
	}
	if _, ok := req.Env[forkChatScratchEnv]; ok {
		return
	}
	dir, err := api.manager.forkEnsureChatScratch(chatID)
	if err != nil {
		api.logger.Warn(context.Background(), "create chat scratch directory",
			slog.F("chat_id", chatID.String()),
			slog.Error(err),
		)
		return
	}
	if req.Env == nil {
		req.Env = make(map[string]string, 1)
	}
	req.Env[forkChatScratchEnv] = dir
}

// forkEnsureChatScratch creates the scratch directory of chat chatID if it
// does not exist and returns its path.
func (m *manager) forkEnsureChatScratch(chatID uuid.UUID) (string, error) {
	return m.forkEnsureChatDir(chatID, ForkChatScratchDir)
}

// forkEnsureChatDir creates the directory dirOf returns for the home
// directory and chat chatID, a child of the chat's directory, if it does not
// exist and returns its path. The chats directory, the chat's directory and
// the directory are private to the workspace user.
func (m *manager) forkEnsureChatDir(chatID uuid.UUID, dirOf func(home string, chatID uuid.UUID) string) (string, error) {
	home, err := m.envInfo.HomeDir()
	if err != nil {
		return "", xerrors.Errorf("get home directory: %w", err)
	}
	if home == "" {
		return "", xerrors.New("home directory is empty")
	}
	dir := dirOf(home, chatID)
	if err := m.fs.MkdirAll(dir, 0o700); err != nil {
		return "", xerrors.Errorf("create %s: %w", dir, err)
	}
	// MkdirAll keeps the mode of directories that already exist, so tighten
	// the ones this feature owns.
	chatDir := filepath.Dir(dir)
	for _, d := range []string{filepath.Dir(chatDir), chatDir, dir} {
		if err := m.fs.Chmod(d, 0o700); err != nil {
			return "", xerrors.Errorf("chmod %s: %w", d, err)
		}
	}
	return dir, nil
}
