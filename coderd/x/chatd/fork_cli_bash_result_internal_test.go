package chatd

import (
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/websocket"
)

// forkCLIBashResultOf decodes the result of a script bash call.
func forkCLIBashResultOf(t *testing.T, content string) forkCLIBashResult {
	t.Helper()
	var result forkCLIBashResult
	require.NoError(t, json.Unmarshal([]byte(content), &result))
	return result
}

// TestForkCLIScriptJobResult checks that the result of a bash call on a
// current agent names bash and carries the job and its log.
func TestForkCLIScriptJobResult(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	id := uuid.New()

	resp := h.run(h.step(ctx, call), id, call)

	require.False(t, resp.IsError, resp.Content)
	result := forkCLIBashResultOf(t, resp.Content)
	require.True(t, result.Success)
	require.Empty(t, result.Note)
	require.Equal(t, &forkCLIBashJob{
		ProcessID: id.String(),
		Shell:     forkclitool.ShellBash,
		PID:       42,
		Tracking:  workspacesdk.ForkTrackingProcessGroup,
		Log:       &workspacesdk.ForkJobLog{Path: "/logs/" + id.String() + ".log"},
	}, result.Job)
	var raw struct {
		Job map[string]any `json:"job"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &raw))
	require.Equal(t, map[string]any{
		"process_id": id.String(),
		"shell":      "bash",
		"pid":        float64(42),
		"tracking":   "process_group",
		"log":        map[string]any{"path": "/logs/" + id.String() + ".log", "bytes": float64(0), "lines": float64(0)},
	}, raw.Job)
	require.Equal(t, forkclitool.ShellBash, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
}

// TestForkCLIScriptStartLevels checks that an agent that cannot parse a
// start with a shell gets the plain start in the same call, and that the
// turn remembers it, so a later call on the connection dials once.
func TestForkCLIScriptStartLevels(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.bridge.refuseShell = true
	first := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	second := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	stepCtx := h.step(ctx, first, second)

	resp := h.run(stepCtx, uuid.New(), first)

	result := forkCLIBashResultOf(t, resp.Content)
	require.True(t, result.Success, resp.Content)
	require.Equal(t, forkCLIScriptLegacyNote, result.Note)
	require.NotNil(t, result.Job)
	require.Equal(t, forkclitool.ShellSh, result.Job.Shell)
	require.Nil(t, result.Job.Log)
	require.Equal(t, forkclitool.ShellBash, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Empty(t, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
	counts := h.agent.counts()
	require.Equal(t, 2, counts.dials)
	require.Zero(t, counts.starts)
	require.Equal(t, forkCLIStartPlain, h.prepared.forkCLI.script.levelOn(h.conn))

	resp = h.run(stepCtx, uuid.New(), second)

	require.True(t, forkCLIBashResultOf(t, resp.Content).Success, resp.Content)
	require.Empty(t, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
	require.Equal(t, 3, h.agent.counts().dials, "the later call tried the refused level again")
}

// TestForkCLIScriptVersionMismatch checks that an agent that answers a
// start with a version_mismatch error gets no start of a lower level: it
// speaks another bridge version, which no level changes.
func TestForkCLIScriptVersionMismatch(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.bridge.answer = func(forkclitool.BridgedStarted) forkclitool.BridgedStarted {
		return forkclitool.BridgedStarted{
			Version: "coder-tool-bridge/v9",
			Error:   forkclitool.NewError(forkclitool.ErrorVersionMismatch, "this agent speaks coder-tool-bridge/v9"),
		}
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))

	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))

	require.False(t, result.Success)
	require.Contains(t, result.Error, "started nothing")
	counts := h.agent.counts()
	require.Equal(t, 1, counts.dials)
	require.Zero(t, counts.starts)
	require.Equal(t, forkCLIStartShell, h.prepared.forkCLI.script.levelOn(h.conn))
}

// TestForkCLIScriptPlainStart checks that a start without the bridge also
// asks for bash, and that an agent from before #723, which ignores it, gets
// a result that says the command ran with sh and kept no log.
func TestForkCLIScriptPlainStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		legacy bool
		note   string
		shell  string
	}{
		{name: "Current", shell: forkclitool.ShellBash},
		{name: "Legacy", legacy: true, note: forkCLIScriptLegacyNote, shell: forkclitool.ShellSh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, nil, nil)
			h.conn = h.agent
			h.agent.legacy = tc.legacy
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))

			resp := h.run(h.step(ctx, call), uuid.New(), call)

			result := forkCLIBashResultOf(t, resp.Content)
			require.True(t, result.Success, resp.Content)
			require.Equal(t, tc.note, result.Note)
			require.NotNil(t, result.Job)
			require.Equal(t, tc.shell, result.Job.Shell)
			counts := h.agent.counts()
			require.Equal(t, 1, counts.starts)
			require.Equal(t, 1, counts.outputs, "the result read the job a second time")
			h.agent.mu.Lock()
			require.Equal(t, forkclitool.ShellBash, h.agent.starts[0].Shell)
			h.agent.mu.Unlock()
		})
	}
}

// TestForkCLIBashJobNotes checks the notes of a job that ran with sh or
// kept less than all of its output.
func TestForkCLIBashJobNotes(t *testing.T) {
	t.Parallel()
	const path = "/logs/p.log"
	truncated := chattool.ExecuteResult{Truncated: &workspacesdk.ProcessTruncation{}}
	for _, tc := range []struct {
		name   string
		job    forkCLIBashJob
		result chattool.ExecuteResult
		notes  []string
	}{
		{name: "Legacy", job: forkCLIBashJob{Shell: forkclitool.ShellSh, legacy: true}, notes: []string{forkCLIScriptLegacyNote}},
		{name: "Unobserved", job: forkCLIBashJob{Shell: forkclitool.ShellBash}},
		{
			name: "Sh", job: forkCLIBashJob{Shell: forkclitool.ShellSh, observed: true, Log: &workspacesdk.ForkJobLog{Path: path}},
			notes: []string{forkCLIScriptShNote},
		},
		{name: "NoLog", job: forkCLIBashJob{Shell: forkclitool.ShellBash, observed: true}, notes: []string{forkCLIScriptNoLogNote}},
		{
			name: "ShNoLog", job: forkCLIBashJob{Shell: forkclitool.ShellSh, observed: true},
			notes: []string{forkCLIScriptShNote, forkCLIScriptNoLogNote},
		},
		{name: "Evicted", job: forkCLIBashJob{
			Shell: forkclitool.ShellBash, observed: true,
			Log: &workspacesdk.ForkJobLog{Cut: workspacesdk.ForkJobLogCutEvicted},
		}, notes: []string{forkCLIScriptEvictedNote}},
		{
			name: "CutNoFile", job: forkCLIBashJob{
				Shell: forkclitool.ShellBash, observed: true,
				Log: &workspacesdk.ForkJobLog{Cut: workspacesdk.ForkJobLogCutLowDisk},
			},
			notes: []string{"No log of this command was kept because the workspace disk is low on free space, " +
				"so only the output in this result is kept."},
		},
		{
			name: "Cut", job: forkCLIBashJob{
				Shell: forkclitool.ShellBash, observed: true,
				Log: &workspacesdk.ForkJobLog{Path: path, Cut: workspacesdk.ForkJobLogCutChatQuota},
			}, result: truncated,
			notes: []string{"The log at " + path + " stopped taking output because the logs of this chat reached their quota. " +
				"It holds what the command wrote before then."},
		},
		{
			name: "Truncated", job: forkCLIBashJob{
				Shell: forkclitool.ShellBash, observed: true,
				Log: &workspacesdk.ForkJobLog{Path: path},
			}, result: truncated,
			notes: []string{"The output in this result is truncated. The log at " + path +
				" holds all of it: read the part you need with tail or grep."},
		},
		{name: "Whole", job: forkCLIBashJob{Shell: forkclitool.ShellBash, observed: true, Log: &workspacesdk.ForkJobLog{Path: path}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.notes, tc.job.notes(tc.result))
		})
	}
	for _, cut := range []string{
		workspacesdk.ForkJobLogCutJobBytes, workspacesdk.ForkJobLogCutJobLines, workspacesdk.ForkJobLogCutChatQuota,
		workspacesdk.ForkJobLogCutAgentQuota, workspacesdk.ForkJobLogCutLowDisk, workspacesdk.ForkJobLogCutWriteFailed,
	} {
		require.NotEqual(t, forkCLIJobLogCutReason("unknown"), forkCLIJobLogCutReason(cut), cut)
	}
}

// TestForkCLIScriptRespond checks that the notes of a result keep the note
// it had, and that a result with nothing to add is the response as is.
func TestForkCLIScriptRespond(t *testing.T) {
	t.Parallel()
	result := chattool.ExecuteResult{Success: true, Note: "first"}
	data, err := json.Marshal(result)
	require.NoError(t, err)
	resp := fantasy.NewTextResponse(string(data))

	require.Equal(t, resp, forkCLIScriptRespond(resp, result, nil, nil))
	got := forkCLIBashResultOf(t, forkCLIScriptRespond(resp, result, nil, []string{"second", "third"}).Content)
	require.Equal(t, "first\nsecond\nthird", got.Note)
	require.Nil(t, got.Job)
}

// TestForkCLIExecuteRequestNoShell checks that a start that names no shell
// encodes as before #723, so an execute call reaches an old agent as it did.
func TestForkCLIExecuteRequestNoShell(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(workspacesdk.StartProcessRequest{Command: "ls"})
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	require.NotContains(t, raw, "shell")
	require.Equal(t, forkclitool.ShellBash, forkCLIStartShell.apply(workspacesdk.StartProcessRequest{}).Shell)
	require.Empty(t, forkCLIStartPlain.apply(workspacesdk.StartProcessRequest{Shell: "bash"}).Shell)
}
