//go:build linux

package agentproc

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
	"github.com/coder/websocket"
)

func TestForkParseStat(t *testing.T) {
	t.Parallel()

	state, pgrp, ok := forkParseStat("42 (a) (b c) S 1 40 40 0 -1")
	require.True(t, ok)
	require.Equal(t, "S", state)
	require.Equal(t, 40, pgrp)

	_, _, ok = forkParseStat("42 (a")
	require.False(t, ok)
	_, _, ok = forkParseStat("42 (a) S 1")
	require.False(t, ok)
}

// A process that leaves the job's process group with setsid and keeps the
// output open ends the job as detached, and its output still reaches the
// job.
func TestForkJobDetached(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	if _, err := os.Stat("/usr/bin/setsid"); err != nil {
		t.Skip("setsid is not installed")
	}
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)
	gate := forkGate(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	id, _ := f.start(t, forkJobRequest(`/usr/bin/setsid bash -c 'echo $$ > "$P"; read x < "$G"; echo gone' & echo hi`, map[string]string{"G": gate, "P": pidFile}))
	resp := f.waitEnded(ctx, t, id)
	require.True(t, resp.Detached)
	require.False(t, resp.DescendantsRunning)
	require.Equal(t, 0, *resp.ExitCode)

	forkRelease(t, gate)
	testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		resp, _ := f.output(ctx, t, id)
		return strings.Contains(resp.Output, "gone\n")
	}, testutil.IntervalFast)
}

// forkOpenBridgedRaw is forkOpenBridged with the raw answer.
func forkOpenBridgedRaw(ctx context.Context, t *testing.T, f forkJobTest, start forkclitool.BridgedStart) (forkclitool.BridgedStarted, map[string]any) {
	t.Helper()
	ws, code := forkDialBridged(t, f.handler, forkChatHeaders(f.chatID, uuid.Nil))
	require.Equal(t, http.StatusSwitchingProtocols, code)
	data, err := json.Marshal(start)
	require.NoError(t, err)
	require.NoError(t, ws.Write(ctx, websocket.MessageText, data))
	_, data, err = ws.Read(ctx)
	require.NoError(t, err)
	var started forkclitool.BridgedStarted
	require.NoError(t, json.Unmarshal(data, &started))
	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	return started, raw
}

func TestForkBridgedShell(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	api, handler := forkBridgedTestAPI(t, quartz.NewReal())
	f := forkJobTest{api: api, handler: handler, chatID: uuid.New()}

	plain := forkBridgedStart("echo plain")
	started, raw := forkOpenBridgedRaw(ctx, t, f, plain)
	require.Nil(t, started.Error)
	require.NotContains(t, raw, "shell")
	proc, ok := api.manager.get(f.chatID, started.ProcessID)
	require.True(t, ok)
	require.Nil(t, proc.fork)

	withShell := forkBridgedStart("echo $BASH_VERSION")
	withShell.Process.Shell = forkclitool.ShellBash
	started, _ = forkOpenBridgedRaw(ctx, t, f, withShell)
	require.Nil(t, started.Error)
	require.Equal(t, forkclitool.ShellBash, started.Shell)
	digest, err := forkclitool.HexLaunchDigest(forkclitool.BridgedLaunch(withShell, f.chatID))
	require.NoError(t, err)
	require.Equal(t, digest, started.LaunchDigest)
	resp := f.waitEnded(ctx, t, started.ProcessID)
	require.Equal(t, forkclitool.ShellBash, resp.Shell)
	require.NotEqual(t, "\n", resp.Output)

	// A repeat of the start replays its process and still reports the
	// shell.
	replayed, _ := forkOpenBridgedRaw(ctx, t, f, withShell)
	require.True(t, replayed.Replayed)
	require.Equal(t, forkclitool.ShellBash, replayed.Shell)
}
