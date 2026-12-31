package agentproc_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/agentproc"
	"github.com/coder/coder/v2/agent/usershell/usershelltest"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// forkScratchCommand writes its chat's content to a scratch file under the
// relative name pr-body.md, waits for the go file, then prints TMPDIR and
// the scratch file it reads back.
const forkScratchCommand = `printf '%s' "$CONTENT" > "$TMPDIR/pr-body.md" &&
while [ ! -e "$GO_FILE" ]; do sleep 0.05; done &&
printf '%s\n' "$TMPDIR" && cat "$TMPDIR/pr-body.md"`

func forkScratchOutput(t *testing.T, handler http.Handler, id string, headers http.Header) (tmpdir, content string) {
	t.Helper()
	resp := waitForOutput(t, handler, id, headers)
	tmpdir, content, ok := strings.Cut(resp.Output, "\n")
	require.True(t, ok, "output: %q", resp.Output)
	return tmpdir, content
}

func TestForkChatScratch(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the commands use sh")
	}

	t.Run("ConcurrentChatsKeepTheirOwnFiles", func(t *testing.T) {
		t.Parallel()

		home := t.TempDir()
		handler := newTestAPIWithEnvInfo(t, nil, usershelltest.HomeEnvInfo(home))
		goFile := filepath.Join(t.TempDir(), "go")

		// The child shares the workspace of its parent and still gets its own
		// directory.
		parentID, childID := uuid.New(), uuid.New()
		parent := http.Header{
			workspacesdk.CoderChatIDHeader:     {parentID.String()},
			workspacesdk.ForkChatScratchHeader: {"1"},
		}
		child := http.Header{
			workspacesdk.CoderChatIDHeader:          {childID.String()},
			workspacesdk.CoderAncestorChatIDsHeader: {`["` + parentID.String() + `"]`},
			workspacesdk.ForkChatScratchHeader:      {"1"},
		}

		parentProc := startAndGetID(t, handler, workspacesdk.StartProcessRequest{
			Command:    forkScratchCommand,
			Env:        map[string]string{"CONTENT": "parent body", "GO_FILE": goFile},
			Background: true,
		}, parent)
		childProc := startAndGetID(t, handler, workspacesdk.StartProcessRequest{
			Command:   forkScratchCommand,
			Env:       map[string]string{"CONTENT": "child body", "GO_FILE": goFile},
			TimeoutMs: testutil.WaitLong.Milliseconds(),
		}, child)

		parentDir := agentproc.ForkChatScratchDir(home, parentID)
		childDir := agentproc.ForkChatScratchDir(home, childID)
		// Both commands write before either reads.
		require.Eventually(t, func() bool {
			_, errParent := os.Stat(filepath.Join(parentDir, "pr-body.md"))
			_, errChild := os.Stat(filepath.Join(childDir, "pr-body.md"))
			return errParent == nil && errChild == nil
		}, testutil.WaitLong, testutil.IntervalFast)
		require.NoError(t, os.WriteFile(goFile, nil, 0o600))

		gotParentDir, parentContent := forkScratchOutput(t, handler, parentProc, parent)
		gotChildDir, childContent := forkScratchOutput(t, handler, childProc, child)
		require.Equal(t, parentDir, gotParentDir)
		require.Equal(t, childDir, gotChildDir)
		require.NotEqual(t, gotParentDir, gotChildDir)
		require.Equal(t, "parent body", parentContent)
		require.Equal(t, "child body", childContent)

		for _, dir := range []string{filepath.Join(home, ".coder", "chats"), filepath.Dir(parentDir), parentDir} {
			info, err := os.Stat(dir)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o700), info.Mode().Perm(), dir)
		}

		// A later command of the chat gets the same directory and its file.
		again := startAndGetID(t, handler, workspacesdk.StartProcessRequest{
			Command:   forkScratchCommand,
			Env:       map[string]string{"CONTENT": "parent again", "GO_FILE": goFile},
			TimeoutMs: testutil.WaitLong.Milliseconds(),
		}, parent)
		gotAgainDir, againContent := forkScratchOutput(t, handler, again, parent)
		require.Equal(t, parentDir, gotAgainDir)
		require.Equal(t, "parent again", againContent)
	})

	t.Run("TightensExistingDirectories", func(t *testing.T) {
		t.Parallel()

		home := t.TempDir()
		chatID := uuid.New()
		dir := agentproc.ForkChatScratchDir(home, chatID)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.Chmod(filepath.Join(home, ".coder", "chats"), 0o755))
		require.NoError(t, os.Chmod(dir, 0o755))

		handler := newTestAPIWithEnvInfo(t, nil, usershelltest.HomeEnvInfo(home))
		headers := http.Header{
			workspacesdk.CoderChatIDHeader:     {chatID.String()},
			workspacesdk.ForkChatScratchHeader: {"1"},
		}
		id := startAndGetID(t, handler, workspacesdk.StartProcessRequest{Command: `printf '%s' "$TMPDIR"`}, headers)
		resp := waitForOutput(t, handler, id, headers)
		require.Equal(t, dir, resp.Output)
		for _, d := range []string{filepath.Join(home, ".coder", "chats"), filepath.Dir(dir), dir} {
			info, err := os.Stat(d)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o700), info.Mode().Perm(), d)
		}
	})

	t.Run("KeepsWorkspaceTMPDIR", func(t *testing.T) {
		t.Parallel()

		chatID := uuid.New()
		explicit := t.TempDir()
		tests := []struct {
			name    string
			headers http.Header
			env     map[string]string
			want    string
		}{
			{
				// The experiment is off, so coderd sends no scratch header.
				name:    "ExperimentOff",
				headers: http.Header{workspacesdk.CoderChatIDHeader: {chatID.String()}},
				want:    os.Getenv("TMPDIR"),
			},
			{
				name:    "WithoutChat",
				headers: http.Header{workspacesdk.ForkChatScratchHeader: {"1"}},
				want:    os.Getenv("TMPDIR"),
			},
			{
				name: "ExplicitTMPDIR",
				headers: http.Header{
					workspacesdk.CoderChatIDHeader:     {chatID.String()},
					workspacesdk.ForkChatScratchHeader: {"1"},
				},
				env:  map[string]string{"TMPDIR": explicit},
				want: explicit,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				home := t.TempDir()
				handler := newTestAPIWithEnvInfo(t, nil, usershelltest.HomeEnvInfo(home))
				id := startAndGetID(t, handler, workspacesdk.StartProcessRequest{
					Command: `printf '%s' "$TMPDIR"`,
					Env:     tc.env,
				}, tc.headers)
				resp := waitForOutput(t, handler, id, tc.headers)
				require.Equal(t, tc.want, resp.Output)
				require.NoDirExists(t, filepath.Join(home, ".coder"))
			})
		}
	})
}

func waitForOutput(t *testing.T, handler http.Handler, id string, headers http.Header) workspacesdk.ProcessOutputResponse {
	t.Helper()
	w := getOutputWithWait(t, handler, id, headers)
	require.Equal(t, http.StatusOK, w.Code)
	var resp workspacesdk.ProcessOutputResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	require.False(t, resp.Running)
	require.NotNil(t, resp.ExitCode)
	require.Equal(t, 0, *resp.ExitCode, "output: %s", resp.Output)
	return resp
}
