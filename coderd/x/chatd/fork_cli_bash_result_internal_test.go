package chatd

import (
	"context"
	"encoding/json"
	"sync/atomic"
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
// current agent whose output was truncated names bash and carries the job
// and its log.
func TestForkCLIScriptJobResult(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		return workspacesdk.ProcessOutputResponse{
			Output: "ok", ExitCode: forkCLIScriptExit(0),
			Truncated: &workspacesdk.ProcessTruncation{OriginalBytes: 10, RetainedBytes: 2, OmittedBytes: 8, Strategy: "tail"},
		}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	id := uuid.New()

	resp := h.run(h.step(ctx, call), id, call)

	require.False(t, resp.IsError, resp.Content)
	result := forkCLIBashResultOf(t, resp.Content)
	require.True(t, result.Success)
	require.Equal(t, "The output in this result is truncated. The log at /logs/"+id.String()+".log "+
		"holds all of it: read the part you need with tail or grep.", result.Note)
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

// TestForkCLIScriptPlainResult checks that the result of a plain bash call
// on a current agent is the result execute gives for the same command, so
// the job costs no tokens when it says nothing new.
func TestForkCLIScriptPlainResult(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	input := forkCLIShellInput{Command: "echo ok", Description: "d"}
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	call := forkCLIBashCall(string(raw))

	resp := h.run(h.step(ctx, call), uuid.New(), call)

	require.Equal(t, forkclitool.ShellBash, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
	view, err := json.Marshal(forkCLIExecuteView(input))
	require.NoError(t, err)
	execute := chattool.Execute(chattool.ExecuteOptions{
		GetWorkspaceConn:    func(context.Context) (workspacesdk.AgentConn, error) { return h.agent, nil },
		AgentBrowserSession: h.chat.ID.String(),
	})
	want, err := execute.Run(workspacesdk.WithToolCallID(ctx, uuid.New()),
		fantasy.ToolCall{ID: call.ToolCallID, Name: chattool.ExecuteToolName, Input: string(view)})
	require.NoError(t, err)

	require.Equal(t, want.Type, resp.Type)
	require.Equal(t, want.IsError, resp.IsError)
	require.Equal(t, forkCLIScriptWithoutWallTime(t, want.Content), forkCLIScriptWithoutWallTime(t, resp.Content))
	require.Nil(t, forkCLIBashResultOf(t, resp.Content).Job)
}

// TestForkCLIScriptFileDumpNote checks that a bash call that dumps a file
// does not carry the note execute gives it, which names read_file as a
// tool, while execute itself keeps the note.
func TestForkCLIScriptFileDumpNote(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	input := forkCLIShellInput{Command: "cat /etc/hosts", Description: "d"}
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	call := forkCLIBashCall(string(raw))

	resp := h.run(h.step(ctx, call), uuid.New(), call)

	require.False(t, resp.IsError, resp.Content)
	require.Empty(t, forkCLIBashResultOf(t, resp.Content).Note)
	view, err := json.Marshal(forkCLIExecuteView(input))
	require.NoError(t, err)
	execute := chattool.Execute(chattool.ExecuteOptions{
		GetWorkspaceConn:    func(context.Context) (workspacesdk.AgentConn, error) { return h.agent, nil },
		AgentBrowserSession: h.chat.ID.String(),
	})
	want, err := execute.Run(workspacesdk.WithToolCallID(ctx, uuid.New()),
		fantasy.ToolCall{ID: "native", Name: chattool.ExecuteToolName, Input: string(view)})
	require.NoError(t, err)
	require.Equal(t, forkCLIExecuteFileDumpNote, forkCLIBashResultOf(t, want.Content).Note)
}

// TestForkCLIScriptShellExitedDescendants checks that a bash call whose
// shell exited while processes it started still run returns with the
// shell's exit code and output after one wait, and that its result shows
// the job that still runs.
func TestForkCLIScriptShellExitedDescendants(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	var reads atomic.Int32
	h.agent.output = func(_ context.Context, id string, _ *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		if reads.Add(1) > 1 {
			// A second read means execute kept waiting: end the group so
			// the loop stops and the count check below fails.
			return workspacesdk.ProcessOutputResponse{Output: "ready\n", ExitCode: forkCLIScriptExit(0)}, nil
		}
		job := forkCLIScriptJob(id, forkclitool.ShellBash)
		job.DescendantsRunning = true
		return workspacesdk.ProcessOutputResponse{
			Output: "ready\n", Running: true, ExitCode: forkCLIScriptExit(0), ForkProcessJob: job,
		}, nil
	}
	call := forkCLIBashCall(forkCLIScriptAsyncJSON(t, forkCLIScriptCommand, 3_000))
	id := uuid.New()
	stepCtx := h.step(ctx, call)

	resp := h.run(stepCtx, id, call)

	require.False(t, resp.IsError, resp.Content)
	result := forkCLIBashResultOf(t, resp.Content)
	require.True(t, result.Success)
	require.Zero(t, result.ExitCode)
	require.Equal(t, "ready\n", result.Output)
	require.Empty(t, result.BackgroundProcessID)
	require.Empty(t, result.Error)
	require.Equal(t, forkCLIScriptHandoffNote+"\n"+
		"The shell exited, but processes it started still run. `coder tool process_output` with process_id "+id.String()+
		" reads their output, and `coder tool process_signal` stops them.", result.Note)
	require.Equal(t, &forkCLIBashJob{
		ProcessID:          id.String(),
		Shell:              forkclitool.ShellBash,
		PID:                42,
		Tracking:           workspacesdk.ForkTrackingProcessGroup,
		DescendantsRunning: true,
		Log:                &workspacesdk.ForkJobLog{Path: "/logs/" + id.String() + ".log"},
	}, result.Job)
	require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
	require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
	counts := h.agent.counts()
	require.Equal(t, 1, counts.outputs, "execute waited again for a shell that had exited")
	require.Empty(t, counts.signals)
}

// forkCLIScriptWithoutWallTime returns the content of an execute result
// with its wall time zeroed, the one field two runs of a command differ
// in, after it checks that the content is that result as execute encodes
// it.
func forkCLIScriptWithoutWallTime(t *testing.T, content string) string {
	t.Helper()
	var result chattool.ExecuteResult
	require.NoError(t, json.Unmarshal([]byte(content), &result))
	data, err := json.Marshal(result)
	require.NoError(t, err)
	require.Equal(t, content, string(data), "the content is not an execute result as execute encodes it")
	result.WallDurationMs = 0
	data, err = json.Marshal(result)
	require.NoError(t, err)
	return string(data)
}

// TestForkCLIScriptStartLevels checks that an agent that cannot parse a
// start with a shell gets the plain start in the same call, and that the
// step remembers it, so a later call on the connection dials once.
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

	result = forkCLIBashResultOf(t, resp.Content)
	require.True(t, result.Success, resp.Content)
	require.Empty(t, result.Note, "the step said the agent is old a second time")
	require.NotNil(t, result.Job)
	require.Equal(t, forkclitool.ShellSh, result.Job.Shell)
	require.Empty(t, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
	require.Equal(t, 3, h.agent.counts().dials, "the later call tried the refused level again")
}

// TestForkCLIScriptVersionMismatch checks that an agent that answers a
// start with a version_mismatch error gets no start of a lower level: it
// speaks another bridge version, which no level changes. The call runs
// without the bridge instead, as TestForkCLIScriptUnbridged checks.
func TestForkCLIScriptVersionMismatch(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.bridge.answer = forkCLIScriptOtherVersion
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))

	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))

	require.True(t, result.Success, "%+v", result)
	counts := h.agent.counts()
	require.Equal(t, 1, counts.dials)
	require.Equal(t, 1, counts.starts)
	require.Equal(t, forkCLIStartShell, h.prepared.forkCLI.script.levelOn(h.conn))
	u, ok := h.prepared.forkCLI.script.unbridgedOn(h.conn)
	require.True(t, ok)
	require.Equal(t, forkCLIUnbridgedVersion, u)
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
		// shell is the shell the result shows, or empty for no job.
		shell string
	}{
		{name: "Current"},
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
			if tc.shell == "" {
				require.Nil(t, result.Job)
			} else {
				require.NotNil(t, result.Job)
				require.Equal(t, tc.shell, result.Job.Shell)
			}
			counts := h.agent.counts()
			require.Equal(t, 1, counts.starts)
			require.Equal(t, 1, counts.outputs, "the result read the job a second time")
			h.agent.mu.Lock()
			require.Equal(t, forkclitool.ShellBash, h.agent.starts[0].Shell)
			h.agent.mu.Unlock()
		})
	}
}

// TestForkCLIBashJobNotes checks the notes of a job that ran with sh, kept
// less than all of its output or left work running, and that the notes a
// turn shows once are not shown again unless the result needs them.
func TestForkCLIBashJobNotes(t *testing.T) {
	t.Parallel()
	const path = "/logs/p.log"
	truncated := chattool.ExecuteResult{Truncated: &workspacesdk.ProcessTruncation{}}
	background := chattool.ExecuteResult{BackgroundProcessID: "p"}
	for _, tc := range []struct {
		name   string
		job    forkCLIBashJob
		result chattool.ExecuteResult
		// repeat makes the turn have shown every once-only note already.
		repeat bool
		notes  []string
	}{
		{name: "Legacy", job: forkCLIBashJob{Shell: forkclitool.ShellSh, legacy: true}, notes: []string{forkCLIScriptLegacyNote}},
		{name: "LegacyRepeat", job: forkCLIBashJob{Shell: forkclitool.ShellSh, legacy: true}, repeat: true},
		{
			name: "LegacyRepeatTruncated", job: forkCLIBashJob{Shell: forkclitool.ShellSh, legacy: true},
			result: truncated, repeat: true, notes: []string{forkCLIScriptNoLogNote},
		},
		{
			name: "LegacyRepeatBackground", job: forkCLIBashJob{Shell: forkclitool.ShellSh, legacy: true},
			result: background, repeat: true, notes: []string{forkCLIScriptNoLogNote},
		},
		{name: "Unobserved", job: forkCLIBashJob{Shell: forkclitool.ShellBash}},
		{
			name: "Sh", job: forkCLIBashJob{Shell: forkclitool.ShellSh, observed: true, Log: &workspacesdk.ForkJobLog{Path: path}},
			notes: []string{forkCLIScriptShNote},
		},
		{name: "NoLog", job: forkCLIBashJob{Shell: forkclitool.ShellBash, observed: true}, notes: []string{forkCLIScriptNoLogNote}},
		{
			name: "ShRepeat", job: forkCLIBashJob{Shell: forkclitool.ShellSh, observed: true, Log: &workspacesdk.ForkJobLog{Path: path}},
			repeat: true,
		},
		{name: "NoLogRepeat", job: forkCLIBashJob{Shell: forkclitool.ShellBash, observed: true}, repeat: true},
		{
			name: "NoLogRepeatBackground", job: forkCLIBashJob{Shell: forkclitool.ShellBash, observed: true},
			result: background, repeat: true, notes: []string{forkCLIScriptNoLogNote},
		},
		{
			name: "ShNoLog", job: forkCLIBashJob{Shell: forkclitool.ShellSh, observed: true},
			notes: []string{forkCLIScriptShNote, forkCLIScriptNoLogNote},
		},
		{
			name: "ShNoLogRepeatTruncated", job: forkCLIBashJob{Shell: forkclitool.ShellSh, observed: true},
			result: truncated, repeat: true, notes: []string{forkCLIScriptNoLogNote},
		},
		{
			name: "EvictedRepeat", job: forkCLIBashJob{
				Shell: forkclitool.ShellBash, observed: true,
				Log: &workspacesdk.ForkJobLog{Cut: workspacesdk.ForkJobLogCutEvicted},
			},
			repeat: true, notes: []string{forkCLIScriptEvictedNote},
		},
		{
			name: "Descendants", job: forkCLIBashJob{
				ProcessID: "p", Shell: forkclitool.ShellBash, observed: true, DescendantsRunning: true,
				Log: &workspacesdk.ForkJobLog{Path: path},
			},
			repeat: true,
			notes: []string{"The shell exited, but processes it started still run. `coder tool process_output` with " +
				"process_id p reads their output, and `coder tool process_signal` stops them."},
		},
		{
			name: "Detached", job: forkCLIBashJob{
				Shell: forkclitool.ShellBash, observed: true, Detached: true,
				Log: &workspacesdk.ForkJobLog{Path: path},
			},
			repeat: true, notes: []string{forkCLIScriptDetachedNote},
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
			first := func(forkCLIJobNote) bool { return !tc.repeat }
			ref := func(name string) string { return "`coder tool " + name + "`" }
			require.Equal(t, tc.notes, tc.job.notes(tc.result, first, ref))
		})
	}
	for _, cut := range []string{
		workspacesdk.ForkJobLogCutJobBytes, workspacesdk.ForkJobLogCutJobLines, workspacesdk.ForkJobLogCutChatQuota,
		workspacesdk.ForkJobLogCutAgentQuota, workspacesdk.ForkJobLogCutLowDisk, workspacesdk.ForkJobLogCutWriteFailed,
	} {
		require.NotEqual(t, forkCLIJobLogCutReason("unknown"), forkCLIJobLogCutReason(cut), cut)
	}
}

// TestForkCLIBashJobShown checks which results show the job.
func TestForkCLIBashJobShown(t *testing.T) {
	t.Parallel()
	plain := forkCLIBashJob{Shell: forkclitool.ShellBash, observed: true, Log: &workspacesdk.ForkJobLog{Path: "/logs/p.log"}}
	with := func(f func(*forkCLIBashJob)) forkCLIBashJob {
		job := plain
		log := *plain.Log
		job.Log = &log
		f(&job)
		return job
	}
	for _, tc := range []struct {
		name   string
		job    forkCLIBashJob
		result chattool.ExecuteResult
		shown  bool
	}{
		{name: "Plain", job: plain},
		{name: "NoLog", job: with(func(j *forkCLIBashJob) { j.Log = nil })},
		{name: "Background", job: plain, result: chattool.ExecuteResult{BackgroundProcessID: "p"}, shown: true},
		{name: "Truncated", job: plain, result: chattool.ExecuteResult{Truncated: &workspacesdk.ProcessTruncation{}}, shown: true},
		{name: "Sh", job: with(func(j *forkCLIBashJob) { j.Shell = forkclitool.ShellSh }), shown: true},
		{name: "Legacy", job: forkCLIBashJob{Shell: forkclitool.ShellSh, legacy: true}, shown: true},
		{name: "Signal", job: with(func(j *forkCLIBashJob) { j.Signal = "SIGKILL" }), shown: true},
		{name: "Descendants", job: with(func(j *forkCLIBashJob) { j.DescendantsRunning = true }), shown: true},
		{name: "Detached", job: with(func(j *forkCLIBashJob) { j.Detached = true }), shown: true},
		{name: "Cut", job: with(func(j *forkCLIBashJob) { j.Log.Cut = workspacesdk.ForkJobLogCutJobBytes }), shown: true},
		{name: "Evicted", job: with(func(j *forkCLIBashJob) { j.Log.Cut = workspacesdk.ForkJobLogCutEvicted }), shown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.shown, tc.job.shown(tc.result))
		})
	}
}

// TestForkCLIToolRef checks that a note names a tool the turn offers as
// the model calls it, and any other tool as its `coder tool` command.
func TestForkCLIToolRef(t *testing.T) {
	t.Parallel()
	prepared := turnEnvironment{Tools: []fantasy.AgentTool{&forkCLIBashTool{}, newForkCLITestTool("process_output")}}
	require.Equal(t, "process_output", forkCLIToolRef(prepared, "process_output"))
	require.Equal(t, "`coder tool process_signal`", forkCLIToolRef(prepared, "process_signal"))
	prepared.ActiveTools = []string{forkCLIBashToolName}
	require.Equal(t, "`coder tool process_output`", forkCLIToolRef(prepared, "process_output"))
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

	dump := chattool.ExecuteResult{Success: true, Note: forkCLIExecuteFileDumpNote}
	got = forkCLIBashResultOf(t, forkCLIScriptRespond(resp, dump, nil, nil).Content)
	require.Empty(t, got.Note)
	got = forkCLIBashResultOf(t, forkCLIScriptRespond(resp, dump, nil, []string{"second"}).Content)
	require.Equal(t, "second", got.Note)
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
