//go:build linux

package agentproc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/workspacesdk"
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

// Work that left the group with setsid keeps its output pipe after the
// manager forgot the process, so it is not killed with SIGPIPE, and its
// later output is discarded.
func TestForkJobDetachedOutlivesReap(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	if _, err := os.Stat("/usr/bin/setsid"); err != nil {
		t.Skip("setsid is not installed")
	}
	ctx := testutil.Context(t, testutil.WaitLong)
	clock := quartz.NewMock(t)
	api, handler := forkTestAPI(t, clock)
	f := forkJobTest{api: api, handler: handler, chatID: uuid.New()}
	ready, gate, last := forkGate(t), forkGate(t), forkGate(t)
	dir := t.TempDir()
	pidFile, doneFile := filepath.Join(dir, "pid"), filepath.Join(dir, "done")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	// The shell exits once the detached bash runs in its own session, so
	// no member of the job's group is left.
	detached := `echo $$ > "$P"; echo > "$R"; read x < "$G"; echo again; echo ok > "$D"; read x < "$L"; echo bye`
	id, _ := f.start(t, forkJobRequest(`/usr/bin/setsid bash -c '`+detached+`' & read x < "$R"; echo hi`, map[string]string{
		"R": ready, "G": gate, "L": last, "P": pidFile, "D": doneFile,
	}))
	proc, ok := f.api.manager.get(f.chatID, id)
	require.True(t, ok)
	resp := f.waitEnded(ctx, t, id)
	require.True(t, resp.Detached)
	require.Equal(t, "hi\n", resp.Output)

	f.advanceToReap(ctx, t, clock, id)

	forkRelease(t, gate)
	testutil.Eventually(ctx, t, func(context.Context) bool {
		data, err := os.ReadFile(doneFile)
		return err == nil && string(data) == "ok\n"
	}, testutil.IntervalFast)
	data, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	require.NoError(t, syscall.Kill(pid, 0), "the detached writer still lives")

	forkRelease(t, last)
	testutil.TryReceive(ctx, t, proc.fork.eof)
	require.Equal(t, "hi\n", string(proc.buf.Bytes()))
}

// A job whose shell exited while a detached process still writes its
// output counts as exited, so its log can be evicted.
func TestForkJobLogDetachedEvicted(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	if _, err := os.Stat("/usr/bin/setsid"); err != nil {
		t.Skip("setsid is not installed")
	}
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkLogTest(t, func(l *forkJobLogLimits) { l.chatBytes = 10 })
	ready, gate := forkGate(t), forkGate(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	detached := `printf 012345; echo $$ > "$P"; echo > "$R"; read x < "$G"`
	first, _ := f.start(t, forkJobRequest(`/usr/bin/setsid bash -c '`+detached+`' & read x < "$R"`, map[string]string{
		"R": ready, "G": gate, "P": pidFile,
	}))
	proc, ok := f.api.manager.get(f.chatID, first)
	require.True(t, ok)
	resp := f.waitEnded(ctx, t, first)
	require.True(t, resp.Detached)
	testutil.Eventually(ctx, t, func(context.Context) bool {
		return proc.fork.log.status().Bytes == 6
	}, testutil.IntervalFast)
	path := proc.fork.log.status().Path

	id, _ := f.start(t, forkJobRequest(`printf 6789ab`, nil))
	log, _ := f.jobLog(ctx, t, id)
	require.Equal(t, int64(6), log.Bytes)
	require.Empty(t, log.Cut)
	f.requireEvicted(ctx, t, first, path)
	forkRelease(t, gate)
}

// A job whose shell exited while a child of its process group still runs
// keeps its log, so a later log of its chat is cut for the quota instead.
func TestForkJobLogLiveGroupKept(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkLogTest(t, func(l *forkJobLogLimits) { l.chatBytes = 10 })
	gate := forkGate(t)

	first, _ := f.start(t, forkJobRequest(`(read x < "$G") & printf 012345`, map[string]string{"G": gate}))
	var path string
	testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		resp, _ := f.output(ctx, t, first)
		if resp.ExitCode == nil || !resp.DescendantsRunning || resp.Log == nil || resp.Log.Bytes != 6 {
			return false
		}
		path = resp.Log.Path
		return true
	}, testutil.IntervalFast)

	id, _ := f.start(t, forkJobRequest(`printf 6789ab`, nil))
	log, _ := f.jobLog(ctx, t, id)
	require.Equal(t, int64(4), log.Bytes)
	require.Equal(t, workspacesdk.ForkJobLogCutChatQuota, log.Cut)

	resp, _ := f.output(ctx, t, first)
	require.True(t, resp.Running)
	require.NotNil(t, resp.Log)
	require.Empty(t, resp.Log.Cut)
	require.Equal(t, path, resp.Log.Path)
	require.FileExists(t, path)

	forkRelease(t, gate)
	f.waitEnded(ctx, t, first)
}

// The wait for a job's group checks every forkJobPoll for a minute, then
// backs off to forkJobPollMax. A signal makes it check at once and start
// over at forkJobPoll.
func TestForkJobPollBacksOff(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	clock := quartz.NewMock(t)
	newTimer := clock.Trap().NewTimer("agentproc", "job")
	defer newTimer.Close()
	reset := clock.Trap().TimerReset("agentproc", "job")
	defer reset.Close()
	api, handler := forkTestAPI(t, clock)
	f := forkJobTest{api: api, handler: handler, chatID: uuid.New()}
	gate := forkGate(t)

	// The child ignores SIGTERM, so it outlives a terminate.
	id, _ := f.start(t, forkJobRequest(`(trap "" TERM; read x < "$G") & echo up`, map[string]string{"G": gate}))
	proc, ok := f.api.manager.get(f.chatID, id)
	require.True(t, ok)
	call := newTimer.MustWait(ctx)
	require.Equal(t, forkJobPoll, call.Duration)
	call.MustRelease(ctx)

	fast := 0
	var slow []time.Duration
	for wait := forkJobPoll; wait < forkJobPollMax; {
		clock.Advance(wait).MustWait(ctx)
		call := reset.MustWait(ctx)
		call.MustRelease(ctx)
		wait = call.Duration
		if wait == forkJobPoll {
			fast++
		} else {
			slow = append(slow, wait)
		}
	}
	require.Equal(t, int(forkJobPollSlowAfter/forkJobPoll)-1, fast)
	require.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second}, slow)

	signal := func(sig string) {
		w := forkPost(t, f.handler, fmt.Sprintf("/%s/signal", id), workspacesdk.SignalProcessRequest{Signal: sig}, forkChatHeaders(f.chatID, uuid.Nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	// The group outlives the terminate, and the wait checks again without
	// the clock moving, and waits forkJobPoll.
	signal("terminate")
	call = reset.MustWait(ctx)
	require.Equal(t, forkJobPoll, call.Duration)
	call.MustRelease(ctx)

	signal("kill")
	// Without advancing the clock past forkJobPoll the job either ends or
	// waits forkJobPoll again.
	for {
		calls := make(chan *quartz.Call, 1)
		go func() {
			if call, err := reset.Wait(ctx); err == nil {
				calls <- call
			}
		}()
		select {
		case <-proc.done:
			return
		case call := <-calls:
			require.Equal(t, forkJobPoll, call.Duration)
			call.MustRelease(ctx)
			clock.Advance(forkJobPoll).MustWait(ctx)
		case <-ctx.Done():
			t.Fatal("the job did not end after the signal")
		}
	}
}

func TestForkNextPoll(t *testing.T) {
	t.Parallel()
	require.Equal(t, forkJobPoll, forkNextPoll(forkJobPoll, 0))
	require.Equal(t, forkJobPoll, forkNextPoll(forkJobPollMax, forkJobPollSlowAfter-time.Millisecond))
	require.Equal(t, 2*forkJobPoll, forkNextPoll(forkJobPoll, forkJobPollSlowAfter))
	require.Equal(t, forkJobPollMax, forkNextPoll(4*time.Second, time.Hour))
	require.Equal(t, forkJobPollMax, forkNextPoll(forkJobPollMax, time.Hour))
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
