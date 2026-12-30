package chatd

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCLIScriptWorktree checks that a bash call starts in the worktree
// its chat works in, as the flat execute does, however the process starts.
func TestForkCLIScriptWorktree(t *testing.T) {
	t.Parallel()

	const dir = "/home/coder/.coder/worktrees/repo/child"
	f := newIsolationFixture(t, codersdk.Experiments{codersdk.ExperimentForkSubagentIsolation, codersdk.ExperimentForkNestedSubagents})
	root := f.rootChat(t, &fakeWorktreeConn{worktree: workspacesdk.ForkWorktree{Path: dir, Branch: "agent/child"}})
	isolated := f.spawnChild(t, root, map[string]any{"isolation": "worktree"})
	inherited := f.spawnChild(t, isolated, map[string]any{})
	shared := f.spawnChild(t, root, map[string]any{})

	harness := func(t *testing.T, chat database.Chat, experiments codersdk.Experiments) *forkCLIScriptHarness {
		h := newForkCLIScriptHarness(t, nil, nil)
		h.s.server.db = f.db
		h.s.server.experiments = experiments
		h.chat = chat
		h.prepared.Chat = chat
		h.agent.bridge.chatID = chat.ID
		return h
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	bridgedDirs := func(ctx context.Context, t *testing.T, h *forkCLIScriptHarness, n int) []string {
		t.Helper()
		dirs := make([]string, 0, n)
		for range n {
			dirs = append(dirs, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.WorkDir)
		}
		return dirs
	}
	plainDirs := func(h *forkCLIScriptHarness) []string {
		h.agent.mu.Lock()
		defer h.agent.mu.Unlock()
		var dirs []string
		for _, start := range h.agent.starts {
			dirs = append(dirs, start.WorkDir)
		}
		return dirs
	}

	for _, tc := range []struct {
		name        string
		chat        database.Chat
		experiments codersdk.Experiments
		want        string
	}{
		{name: "Isolated", chat: isolated, experiments: f.server.experiments, want: dir},
		{name: "Inherited", chat: inherited, experiments: f.server.experiments, want: dir},
		{name: "SharedWithoutWorktree", chat: shared, experiments: f.server.experiments},
		{name: "Root", chat: root, experiments: f.server.experiments},
		{name: "IsolationOff", chat: isolated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := harness(t, tc.chat, tc.experiments)

			result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))

			require.True(t, result.Success)
			require.Equal(t, []string{tc.want}, bridgedDirs(ctx, t, h, 1))
		})
	}

	t.Run("RetriedStart", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := harness(t, isolated, f.server.experiments)
		h.agent.dial = func(attempt int) error { return []error{forkCLIScriptDialStatus(500), nil}[attempt] }

		result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))

		require.True(t, result.Success)
		require.Equal(t, 2, h.agent.counts().dials)
		require.Equal(t, []string{dir}, bridgedDirs(ctx, t, h, 1))
	})

	t.Run("ReplayedCall", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := harness(t, isolated, f.server.experiments)
		id := uuid.New()

		forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call))
		again := h.attempt(ctx, chatWorkerTaskStartInput{GenerationAttempt: 2}, call)
		result := forkCLIScriptExecuteResult(t, h.run(again, id, call))

		require.True(t, result.Success)
		require.Equal(t, map[string]int{id.String(): 1}, h.agent.counts().launched)
		require.Equal(t, []string{dir}, bridgedDirs(ctx, t, h, 1))
	})

	t.Run("AgentWithoutBridge", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := harness(t, isolated, f.server.experiments)
		h.agent.dial = func(int) error { return forkCLIScriptDialStatus(404) }

		result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))

		require.True(t, result.Success)
		require.Equal(t, []string{dir}, plainDirs(h))
	})

	t.Run("PlainAgent", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := harness(t, inherited, f.server.experiments)
		h.conn = h.agent

		result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))

		require.True(t, result.Success)
		require.Zero(t, h.agent.counts().dials)
		require.Equal(t, []string{dir}, plainDirs(h))
	})
}
