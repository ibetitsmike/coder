package agentproc

// This file is fork code: it keeps a chat whose working directory is gone,
// such as a removed git worktree, able to run bash (#895), and names the
// directory when a process cannot start in it. Upstream does not have it.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkWorkDirError is a working directory that a process cannot start in.
// Its text is for the user.
type forkWorkDirError struct {
	dir     string
	reason  string
	missing bool
}

func (e *forkWorkDirError) Error() string {
	return fmt.Sprintf("the working directory %q %s", e.dir, e.reason)
}

// forkCheckWorkDir returns why a process cannot start in dir, or nil.
func forkCheckWorkDir(dir string) *forkWorkDirError {
	if dir == "" {
		return nil
	}
	// The lookup of "." needs the search permission on dir that a chdir
	// needs. filepath.Join would drop the dot.
	info, err := os.Stat(dir + string(filepath.Separator) + ".")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &forkWorkDirError{dir: dir, reason: "does not exist", missing: true}
	case errors.Is(err, syscall.ENOTDIR), err == nil && !info.IsDir():
		return &forkWorkDirError{dir: dir, reason: "is not a directory"}
	case err != nil:
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return &forkWorkDirError{dir: dir, reason: "cannot be entered: " + err.Error()}
	}
	return nil
}

// forkWorkDir returns the directory a process starts in, given the directory
// dir that its request resolved to. A start that names a shell is a bash call
// of a chat. It takes no directory, so dir is the chat's own. When dir does
// not exist, the call starts in the chat's scratch directory, where a relative
// path or a git command cannot reach the files of another chat, and its output
// says so. Every other start keeps dir and fails with a forkWorkDirError when
// it cannot start there.
func (m *manager) forkWorkDir(dir string, chatID uuid.UUID, fork *forkLaunch) string {
	fork.dirErr = forkCheckWorkDir(dir)
	if fork.dirErr == nil || !fork.dirErr.missing || fork.job == nil || chatID == uuid.Nil {
		return dir
	}
	scratch, err := m.forkEnsureChatScratch(chatID)
	if err != nil {
		m.logger.Warn(context.Background(), "create chat scratch directory for a missing working directory",
			slog.F("chat_id", chatID.String()), slog.F("dir", dir), slog.Error(err))
		return dir
	}
	fork.dirErr = nil
	fork.notice = forkclitool.MissingDirNotice(dir, scratch)
	// The home directory can be a git repository, which git would find
	// from the scratch directory.
	fork.env = append(fork.env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(scratch))
	return scratch
}

// forkStartRefusal is what a bridged start that failed with err tells the
// user: the directory, the missing shell or the error of the system, and
// nothing about the agent.
func forkStartRefusal(err error) string {
	const failed = "failed to start process"
	var (
		dirErr  *forkWorkDirError
		execErr *exec.Error
		errno   syscall.Errno
	)
	switch {
	case errors.As(err, &dirErr):
		return dirErr.Error()
	case errors.As(err, &execErr):
		return failed + ": " + execErr.Error()
	case errors.As(err, &errno):
		return failed + ": " + errno.Error()
	}
	return failed
}
