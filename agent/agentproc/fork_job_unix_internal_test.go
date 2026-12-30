//go:build !windows

package agentproc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// forkJobTest is an API with a chat whose processes the test starts.
type forkJobTest struct {
	api     *API
	handler http.Handler
	chatID  uuid.UUID
}

func newForkJobTest(t *testing.T) forkJobTest {
	t.Helper()
	api, handler := forkTestAPI(t, quartz.NewReal())
	return forkJobTest{api: api, handler: handler, chatID: uuid.New()}
}

func forkRequireBash(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
}

// start starts req and returns the process ID and the raw answer.
func (f forkJobTest) start(t *testing.T, req workspacesdk.StartProcessRequest) (string, map[string]any) {
	t.Helper()
	w := forkPost(t, f.handler, "/start", req, forkChatHeaders(f.chatID, uuid.Nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var raw map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	id, ok := raw["id"].(string)
	require.True(t, ok)
	return id, raw
}

// output reads the output of id.
func (f forkJobTest) output(ctx context.Context, t *testing.T, id string) (workspacesdk.ProcessOutputResponse, map[string]any) {
	t.Helper()
	return f.get(ctx, t, fmt.Sprintf("/%s/output", id))
}

// waitOutput reads the output of id once its shell exited.
func (f forkJobTest) waitOutput(ctx context.Context, t *testing.T, id string) (workspacesdk.ProcessOutputResponse, map[string]any) {
	t.Helper()
	return f.get(ctx, t, fmt.Sprintf("/%s/output?wait=true", id))
}

func (f forkJobTest) get(ctx context.Context, t *testing.T, path string) (workspacesdk.ProcessOutputResponse, map[string]any) {
	t.Helper()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	for k, v := range forkChatHeaders(f.chatID, uuid.Nil) {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp workspacesdk.ProcessOutputResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	var raw map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	return resp, raw
}

// waitEnded waits until id no longer runs.
func (f forkJobTest) waitEnded(ctx context.Context, t *testing.T, id string) workspacesdk.ProcessOutputResponse {
	t.Helper()
	proc, ok := f.api.manager.get(f.chatID, id)
	require.True(t, ok)
	testutil.TryReceive(ctx, t, proc.done)
	resp, _ := f.output(ctx, t, id)
	require.False(t, resp.Running)
	return resp
}

// forkGate returns a FIFO a command blocks on with `read x < "$G"` until
// forkRelease writes it.
func forkGate(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gate")
	require.NoError(t, unix.Mkfifo(path, 0o600))
	return path
}

func forkRelease(t *testing.T, gate string) {
	t.Helper()
	require.NoError(t, os.WriteFile(gate, []byte("go\n"), 0o600))
}

var forkJobFields = []string{"shell", "pid", "signal", "descendants_running", "detached", "tracking", "log"}

func TestForkJobWithoutShellIsUnchanged(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)

	id, started := f.start(t, workspacesdk.StartProcessRequest{Command: "echo hi; exit 4"})
	require.NotContains(t, started, "shell")
	resp, raw := f.waitOutput(ctx, t, id)
	require.False(t, resp.Running)
	require.NotNil(t, resp.ExitCode)
	require.Equal(t, 4, *resp.ExitCode)
	require.Equal(t, "hi\n", resp.Output)
	for _, k := range forkJobFields {
		require.NotContains(t, raw, k)
	}
	proc, ok := f.api.manager.get(f.chatID, id)
	require.True(t, ok)
	require.Nil(t, proc.fork)
	require.Equal(t, []string{"sh", "-c", "echo hi; exit 4"}, proc.cmd.Args)

	list := f.api.manager.list(f.chatID)
	require.Len(t, list, 1)
	data, err := json.Marshal(list[0])
	require.NoError(t, err)
	var listed map[string]any
	require.NoError(t, json.Unmarshal(data, &listed))
	for _, k := range forkJobFields {
		require.NotContains(t, listed, k)
	}
}

func TestForkJobRefusesUnknownShell(t *testing.T) {
	t.Parallel()
	f := newForkJobTest(t)
	w := forkPost(t, f.handler, "/start", workspacesdk.StartProcessRequest{Command: "true", Shell: "zsh"}, forkChatHeaders(f.chatID, uuid.Nil))
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "Unsupported shell.")
	require.Empty(t, f.api.manager.list(f.chatID))
}

func TestForkJobRunsBash(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)
	dir := t.TempDir()

	id, started := f.start(t, workspacesdk.StartProcessRequest{
		Command: `arr=(a b c); [[ ${arr[1]} == b ]] && echo "bash ${BASH_VERSINFO[0]:+ok}"; printf 'x\ny\n' | grep y > out.txt; cat < out.txt; echo err >&2`,
		WorkDir: dir,
		Shell:   forkclitool.ShellBash,
	})
	require.Equal(t, forkclitool.ShellBash, started["shell"])
	resp, _ := f.waitOutput(ctx, t, id)
	require.False(t, resp.Running)
	require.NotNil(t, resp.ExitCode)
	require.Equal(t, 0, *resp.ExitCode)
	require.Equal(t, "bash ok\ny\nerr\n", resp.Output)
	require.Equal(t, forkclitool.ShellBash, resp.Shell)
	require.Equal(t, workspacesdk.ForkTrackingProcessGroup, resp.Tracking)
	require.Positive(t, resp.PID)
	require.False(t, resp.DescendantsRunning)
	require.False(t, resp.Detached)
	require.Empty(t, resp.Signal)
}

func forkJobRequest(command string, env map[string]string) workspacesdk.StartProcessRequest {
	return workspacesdk.StartProcessRequest{Command: command, Env: env, Shell: forkclitool.ShellBash}
}

func TestForkJobExits(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)

	t.Run("NonzeroExit", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkJobTest(t)
		id, _ := f.start(t, forkJobRequest("echo out; exit 7", nil))
		resp, _ := f.waitOutput(ctx, t, id)
		require.False(t, resp.Running)
		require.Equal(t, 7, *resp.ExitCode)
		require.Equal(t, "out\n", resp.Output)
		require.Empty(t, resp.Signal)
	})

	t.Run("Signal", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkJobTest(t)
		id, _ := f.start(t, forkJobRequest("kill -TERM $$", nil))
		resp, _ := f.waitOutput(ctx, t, id)
		require.False(t, resp.Running)
		require.Equal(t, -1, *resp.ExitCode)
		require.Equal(t, "SIGTERM", resp.Signal)
	})

	t.Run("NoBashFallsBackToSh", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkJobTest(t)
		f.api.manager.fork.lookPath = func(string) (string, error) {
			return "", xerrors.New("no bash")
		}
		id, started := f.start(t, forkJobRequest("echo hi", nil))
		require.Equal(t, forkclitool.ShellSh, started["shell"])
		resp, _ := f.waitOutput(ctx, t, id)
		require.Equal(t, "hi\n", resp.Output)
		require.Equal(t, forkclitool.ShellSh, resp.Shell)
		require.Equal(t, workspacesdk.ForkTrackingProcessGroup, resp.Tracking)
		proc, ok := f.api.manager.get(f.chatID, id)
		require.True(t, ok)
		require.Equal(t, "sh", proc.cmd.Args[0])
	})
}

func TestForkJobTracksChildren(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)

	for name, command := range map[string]string{
		"Ampersand": `(read x < "$G"; echo late) & echo early`,
		"Nohup":     `nohup bash -c 'read x < "$G"; echo late' & echo early`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newForkJobTest(t)
			gate := forkGate(t)

			id, _ := f.start(t, forkJobRequest(command, map[string]string{"G": gate}))
			// The wait returns when the shell exits.
			resp, _ := f.waitOutput(ctx, t, id)
			require.True(t, resp.Running)
			require.True(t, resp.DescendantsRunning)
			require.NotNil(t, resp.ExitCode)
			require.Equal(t, 0, *resp.ExitCode)
			require.Contains(t, resp.Output, "early\n")
			require.False(t, resp.TimedOut)
			list := f.api.manager.list(f.chatID)
			require.Len(t, list, 1)
			require.True(t, list[0].Running)
			require.True(t, list[0].DescendantsRunning)

			forkRelease(t, gate)
			resp = f.waitEnded(ctx, t, id)
			require.False(t, resp.DescendantsRunning)
			require.False(t, resp.Detached)
			require.Equal(t, 0, *resp.ExitCode)
			require.Contains(t, resp.Output, "late\n")
		})
	}
}

// A job whose shell exited reports that exit at once, also while a process
// that the shell started still runs, and the end of the group later (#861).
// A pattern watch keeps reading the output of that process in between. A job
// that leaves nothing behind reports one exit.
func TestForkJobReportsShellExit(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)
	client := newForkEventsClient(0)
	stop := forkReport(ctx, t, f.api, client)
	defer stop()
	gate, end := forkGate(t), forkGate(t)

	id, _ := f.start(t, forkJobRequest(`(read x < "$G"; echo late; read x < "$E") & echo early; exit 3`, map[string]string{"G": gate, "E": end}))
	shell := testutil.TryReceive(ctx, t, client.calls)
	requireExitReport(t, shell, f.chatID, id, 3)
	require.True(t, shell.GetEvents()[0].GetExit().GetDescendantsRunning())
	require.Equal(t, "early\n", shell.GetEvents()[0].GetExit().GetOutputTail())

	_, state := forkWatch(t, f.handler, f.chatID, id, workspacesdk.ForkWatchProcessRequest{WakeupID: uuid.New(), OutputPattern: "late"})
	require.True(t, state.Running)
	require.Equal(t, 3, *state.ExitCode)
	forkRelease(t, gate)
	match := testutil.TryReceive(ctx, t, client.calls)
	require.Len(t, match.GetEvents(), 1)
	require.Equal(t, []string{"late"}, match.GetEvents()[0].GetOutputMatch().GetLines())

	forkRelease(t, end)
	group := testutil.TryReceive(ctx, t, client.calls)
	requireExitReport(t, group, f.chatID, id, 3)
	require.False(t, group.GetEvents()[0].GetExit().GetDescendantsRunning())
	require.Equal(t, "early\nlate\n", group.GetEvents()[0].GetExit().GetOutputTail())

	id, _ = f.start(t, forkJobRequest(`exit 4`, nil))
	whole := testutil.TryReceive(ctx, t, client.calls)
	requireExitReport(t, whole, f.chatID, id, 4)
	require.False(t, whole.GetEvents()[0].GetExit().GetDescendantsRunning())
	f.waitEnded(ctx, t, id)
	require.Empty(t, client.calls)
}

func TestForkJobStopKillsGroup(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)
	gate := forkGate(t)

	id, _ := f.start(t, forkJobRequest(`read x < "$G" & echo up`, map[string]string{"G": gate}))
	resp, _ := f.waitOutput(ctx, t, id)
	require.True(t, resp.DescendantsRunning)
	pgid := resp.PID

	w := forkPost(t, f.handler, fmt.Sprintf("/%s/signal", id), workspacesdk.SignalProcessRequest{Signal: "kill"}, forkChatHeaders(f.chatID, uuid.Nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	resp = f.waitEnded(ctx, t, id)
	require.False(t, resp.DescendantsRunning)
	require.False(t, forkGroupAlive(pgid))
}

func TestForkJobCloseKillsGroup(t *testing.T) {
	t.Parallel()
	forkRequireBash(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkJobTest(t)
	gate := forkGate(t)

	id, _ := f.start(t, forkJobRequest(`read x < "$G" & echo up`, map[string]string{"G": gate}))
	resp, _ := f.waitOutput(ctx, t, id)
	require.True(t, resp.DescendantsRunning)

	require.NoError(t, f.api.Close())
	proc, ok := f.api.manager.get(f.chatID, id)
	require.True(t, ok)
	testutil.TryReceive(ctx, t, proc.done)
	require.False(t, forkGroupAlive(resp.PID))
}
