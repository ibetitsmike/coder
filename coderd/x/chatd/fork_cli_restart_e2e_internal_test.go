//go:build linux

package chatd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCLIE2EDoubleRestart stops the server while a script runs and then
// restarts the agent, which kills the script and forgets it. The next server
// does not run the script a second time and says so in the result.
func TestForkCLIE2EDoubleRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		unbridged bool
	}{{name: "Bridged"}, {name: "Unbridged", unbridged: true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, forkCLIE2ETimeout)
			started, release := forkCLIE2EFIFO(t, "started"), forkCLIE2EFIFO(t, "release")
			count := filepath.Join(t.TempDir(), "count")
			// Only the first run waits, so a second one would end.
			command := fmt.Sprintf(`echo run >> %[1]s; if [ "$(wc -l < %[1]s)" -eq 1 ]; then echo started > %[2]s; read x < %[3]s; fi; echo finished`,
				forkCLIE2EQuote(count), forkCLIE2EQuote(started), forkCLIE2EQuote(release))
			f := newForkCLIE2E(t, forkCLIE2EOptions{
				unbridged: tc.unbridged,
				steps:     [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
			})
			require.Equal(t, "started\n", forkCLIE2ERead(ctx, t, started))
			require.NoError(t, f.server.Close())
			f.agent.restart()

			f.server = f.serve()
			f.wait(t, database.ChatStatusWaiting)

			result := f.bashResult(t)
			require.False(t, result.Success)
			require.Equal(t, -1, result.ExitCode)
			require.Equal(t, errForkCLIScriptGone.Error(), result.Error)
			runs, err := os.ReadFile(count)
			require.NoError(t, err)
			require.Equal(t, "run\n", string(runs))
			require.Len(t, f.streams(), 2, "the turn goes on")
		})
	}
}

// TestForkCLIE2EServerRestart stops only the server while a script runs, as
// a deploy does. The next server takes the process over, with its output and
// its exit code, whether it still runs or ended in between. The `coder tool`
// call after the restart fails inside the script, which lost its bridge.
func TestForkCLIE2EServerRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		ended bool
	}{{name: "Running"}, {name: "Ended", ended: true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, forkCLIE2ETimeout)
			path, content := forkCLIE2ENote(t)
			started, release, ended := forkCLIE2EFIFO(t, "started"), forkCLIE2EFIFO(t, "release"), forkCLIE2EFIFO(t, "ended")
			count := filepath.Join(t.TempDir(), "count")
			read := forkCLIE2EClient(t, "read_file", "--path", path)
			command := fmt.Sprintf("# coder tool\necho run >> %s; %s; echo started > %s; read x < %s; %s; echo second=$?; echo ended > %s; exit 3",
				forkCLIE2EQuote(count), read, forkCLIE2EQuote(started), forkCLIE2EQuote(release), read, forkCLIE2EQuote(ended))
			f := newForkCLIE2E(t, forkCLIE2EOptions{steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)}})
			require.Equal(t, "started\n", forkCLIE2ERead(ctx, t, started))
			require.NoError(t, f.server.Close())
			if !tc.ended {
				f.server = f.serve()
				testutil.Eventually(ctx, t, func(ctx context.Context) bool {
					chat, err := f.db.GetChatByID(ctx, f.chat.ID)
					return err == nil && chat.GenerationAttempt == 2
				}, testutil.IntervalFast)
			}
			forkCLIE2EWrite(ctx, t, release)
			require.Equal(t, "ended\n", forkCLIE2ERead(ctx, t, ended))
			if tc.ended {
				f.server = f.serve()
			}
			f.wait(t, database.ChatStatusWaiting)

			result := f.bashResult(t)
			require.False(t, result.Success)
			require.Equal(t, 3, result.ExitCode)
			require.Contains(t, result.Output, content)
			require.Regexp(t, `second=[1-9]`, result.Output)
			require.Contains(t, result.Note, forkCLIScriptReplayedNote)
			runs, err := os.ReadFile(count)
			require.NoError(t, err)
			require.Equal(t, "run\n", string(runs))
			require.Len(t, f.nestedCalls(t), 1)
		})
	}
}
