//go:build linux

package chatd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/agentproc"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkMissingDirConn is a connection to a real agent that only claims to
// create a worktree, because the agent creates one in the home directory of
// the user who runs the tests.
type forkMissingDirConn struct {
	workspacesdk.AgentConn
	workspacesdk.ForkBridgedConn
	*fakeWorktreeConn
}

// TestForkCLIE2EMissingWorktree runs bash calls of a child whose worktree does
// not exist on a real agent. The calls run in the scratch directory of the
// child, `coder tool` works in them, and each result names the missing
// directory. Once the directory exists, the next call runs in it.
func TestForkCLIE2EMissingWorktree(t *testing.T) {
	t.Parallel()

	for _, bridged := range []bool{true, false} {
		t.Run(fmt.Sprintf("Bridged=%t", bridged), func(t *testing.T) {
			t.Parallel()
			note, content := forkCLIE2ENote(t)
			dir := filepath.Join(t.TempDir(), "worktree")
			f := newForkCLIE2E(t, forkCLIE2EOptions{
				production:  true,
				experiments: codersdk.Experiments{codersdk.ExperimentForkSubagentIsolation},
				conn: func(conn workspacesdk.AgentConn) workspacesdk.AgentConn {
					bridge, ok := conn.(workspacesdk.ForkBridgedConn)
					require.True(t, ok)
					if !bridged {
						bridge = &forkCLIE2EUnbridgedConn{}
					}
					return &forkMissingDirConn{
						AgentConn:        conn,
						ForkBridgedConn:  bridge,
						fakeWorktreeConn: &fakeWorktreeConn{worktree: workspacesdk.ForkWorktree{Path: dir, Branch: "agent/child"}},
					}
				},
				// Request 0 is the turn of the parent.
				step: func(i int, _ *chattest.AnthropicRequest) []chattest.AnthropicChunk {
					switch i {
					case 1:
						return forkCLIBashStep(t, "pwd; "+forkCLIE2EClient(t, "read_file", "--path", note)+"; exit 3")
					case 2:
						// More than the agent keeps and the server returns.
						return forkCLIBashStep(t, "seq 1 20000")
					case 3:
						return chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, "pwd", 0))
					case 4:
						if err := os.Mkdir(dir, 0o700); err != nil {
							t.Error(err)
						}
						return forkCLIBashStep(t, "pwd")
					}
					return nil
				},
			})
			parent := f.wait(t, database.ChatStatusWaiting)
			spawner := &isolationFixture{server: f.server, db: f.db}
			f.chat = spawner.spawnChild(t, parent, map[string]any{"isolation": "worktree", "repo_path": "/repo"})
			f.wait(t, database.ChatStatusWaiting)

			scratch := agentproc.ForkChatScratchDir(f.agent.home, f.chat.ID)
			notice := forkclitool.MissingDirNotice(dir, scratch)
			results := f.bashResults(t)
			require.Len(t, results, 4)

			require.True(t, strings.HasPrefix(results[0].Output, notice+"\n"+scratch+"\n"), "%+v", results[0])
			require.Equal(t, 3, results[0].ExitCode)
			require.Empty(t, results[0].Error)
			if bridged {
				require.Contains(t, results[0].Output, content)
				require.Len(t, f.events("read_file"), 2)
			}

			require.True(t, results[1].Success)
			require.NotNil(t, results[1].Truncated)
			require.True(t, strings.HasPrefix(results[1].Output, notice+"\n1\n2\n"))
			require.Contains(t, results[1].Output, "\n19900\n")

			require.True(t, results[2].Backgrounded, "%+v", results[2])
			require.Contains(t, strings.Split(results[2].Note, "\n"), notice)

			require.True(t, results[3].Success, "%+v", results[3])
			require.Equal(t, dir+"\n", results[3].Output)
			require.NotContains(t, results[3].Note, "does not exist")
		})
	}
}
