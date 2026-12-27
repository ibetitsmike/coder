//go:build linux

package agentproc

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// forkWorkDirTest starts the bash calls of one chat with the bridge or
// without it.
type forkWorkDirTest struct {
	forkJobTest
	bridged bool
	home    string
}

// bash starts command in dir and returns the process ID, or the text of the
// refusal.
func (f forkWorkDirTest) bash(t *testing.T, dir, command string) (id, refusal string) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitLong)
	if f.bridged {
		start := forkBridgedStart(command)
		start.Process.WorkDir = dir
		start.Process.Shell = forkclitool.ShellBash
		started, _ := forkOpenBridgedRaw(ctx, t, f.forkJobTest, start)
		if started.Error != nil {
			return "", started.Error.Message
		}
		return started.ProcessID, ""
	}
	w := forkPost(t, f.handler, "/start", workspacesdk.StartProcessRequest{
		Command: command, WorkDir: dir, Shell: forkclitool.ShellBash,
	}, forkChatHeaders(f.chatID, uuid.Nil))
	if w.Code != http.StatusOK {
		return "", w.Body.String()
	}
	var resp workspacesdk.StartProcessResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp.ID, ""
}

func (f forkWorkDirTest) scratch() string { return ForkChatScratchDir(f.home, f.chatID) }

// TestForkWorkDir runs bash calls of a chat whose directory is gone or
// unusable.
func TestForkWorkDir(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)

	for _, bridged := range []bool{true, false} {
		newTest := func(t *testing.T) forkWorkDirTest {
			t.Helper()
			api, handler := forkBridgedTestAPI(t, quartz.NewReal())
			home, err := api.manager.envInfo.HomeDir()
			require.NoError(t, err)
			return forkWorkDirTest{
				forkJobTest: forkJobTest{api: api, handler: handler, chatID: uuid.New()},
				bridged:     bridged, home: home,
			}
		}
		name := func(s string) string { return fmt.Sprintf("%s/Bridged=%t", s, bridged) }

		// The directory is looked up on each call, so a worktree that is
		// back is used again.
		t.Run(name("MissingThenBack"), func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newTest(t)
			dir := filepath.Join(t.TempDir(), "worktree")

			id, refusal := f.bash(t, dir, "pwd; exit 3")
			require.Empty(t, refusal)
			resp := f.waitEnded(ctx, t, id)
			want := forkclitool.MissingDirNotice(dir, f.scratch()) + "\n" + f.scratch() + "\n"
			require.Equal(t, want, resp.Output)
			require.Equal(t, 3, *resp.ExitCode)
			require.NoDirExists(t, dir)
			log, err := os.ReadFile(resp.Log.Path)
			require.NoError(t, err)
			require.Equal(t, want, string(log))

			require.NoError(t, os.Mkdir(dir, 0o700))
			id, refusal = f.bash(t, dir, "pwd")
			require.Empty(t, refusal)
			require.Equal(t, dir+"\n", f.waitEnded(ctx, t, id).Output)
		})

		// git must not take a repository in the home directory for the
		// one of the chat.
		t.Run(name("HomeIsRepository"), func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newTest(t)
			out, err := exec.Command("git", "init", f.home).CombinedOutput() //nolint:gosec // The home is a test directory.
			require.NoError(t, err, string(out))

			id, refusal := f.bash(t, filepath.Join(t.TempDir(), "worktree"), "git rev-parse --show-toplevel")
			require.Empty(t, refusal)
			resp := f.waitEnded(ctx, t, id)
			require.NotZero(t, *resp.ExitCode)
			require.Contains(t, resp.Output, "not a git repository")
		})

		t.Run(name("NoScratch"), func(t *testing.T) {
			t.Parallel()
			f := newTest(t)
			dir := filepath.Join(t.TempDir(), "worktree")
			require.NoError(t, os.WriteFile(filepath.Join(f.home, ".coder"), nil, 0o600))

			_, refusal := f.bash(t, dir, "true")
			require.Contains(t, refusal, "the working directory")
			require.Contains(t, refusal, dir)
			require.Contains(t, refusal, "does not exist")
			require.Empty(t, f.api.manager.list(f.chatID))
		})

		t.Run(name("NotADirectory"), func(t *testing.T) {
			t.Parallel()
			f := newTest(t)
			file := filepath.Join(t.TempDir(), "file")
			require.NoError(t, os.WriteFile(file, nil, 0o600))

			_, refusal := f.bash(t, file, "true")
			require.Contains(t, refusal, file)
			require.Contains(t, refusal, "is not a directory")
			require.NoDirExists(t, f.scratch())
		})

		t.Run(name("CannotBeEntered"), func(t *testing.T) {
			t.Parallel()
			if os.Getuid() == 0 {
				t.Skip("root enters every directory")
			}
			f := newTest(t)
			dir := t.TempDir()
			require.NoError(t, os.Chmod(dir, 0o600))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

			_, refusal := f.bash(t, dir, "true")
			require.Contains(t, refusal, dir)
			require.Contains(t, refusal, "cannot be entered: permission denied")
			require.NoDirExists(t, f.scratch())
		})
	}

	// A start without a shell can name a directory of its own, so a wrong
	// one stays an error.
	t.Run("ExecuteFails", func(t *testing.T) {
		t.Parallel()
		f := newForkJobTest(t)
		dir := filepath.Join(t.TempDir(), "missing")
		w := forkPost(t, f.handler, "/start", workspacesdk.StartProcessRequest{Command: "true", WorkDir: dir}, forkChatHeaders(f.chatID, uuid.Nil))
		require.Equal(t, http.StatusInternalServerError, w.Code)
		require.Contains(t, w.Body.String(), dir)
		require.Contains(t, w.Body.String(), "does not exist")
	})
}

func TestForkStartRefusal(t *testing.T) {
	t.Parallel()

	_, err := exec.LookPath("fork-no-such-shell")
	require.Equal(t, `failed to start process: exec: "fork-no-such-shell": executable file not found in $PATH`, forkStartRefusal(err))

	// The path of the shell is a detail of the agent.
	file := filepath.Join(t.TempDir(), "shell")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	cmd := &exec.Cmd{Path: file}
	err = cmd.Start()
	require.ErrorContains(t, err, file)
	require.Equal(t, "failed to start process: permission denied", forkStartRefusal(err))

	require.Equal(t, "failed to start process", forkStartRefusal(xerrors.New("manager is closed")))
}
