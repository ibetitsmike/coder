package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
	"github.com/coder/websocket"
)

// forkCLIScriptAgent is the workspace agent of a script bash call. It runs
// processes in memory and, through forkCLIScriptBridgedAgent, serves the
// bridged stream with forkCLIBridgeAgent. It launches a process once per
// tool call ID, whichever way the start arrives.
type forkCLIScriptAgent struct {
	workspacesdk.AgentConn
	bridge *forkCLIBridgeAgent
	// dial, when set, fails the dial of an attempt with its error.
	dial func(attempt int) error
	// hold makes every dial wait for its context to end.
	hold bool
	// startErr, when set, answers a plain start, which launches nothing.
	startErr error
	// output, when set, answers ProcessOutput.
	output   func(ctx context.Context, id string, opts *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error)
	killErr  error
	canceled workspacesdk.CancelToolCallResponse

	mu sync.Mutex
	// loseFirst makes the first bridged start launch the process and
	// then answer in a way the server cannot read.
	loseFirst bool
	// legacy makes the agent act as one from before #723: its plain
	// starts report no shell, and its output reads no job.
	legacy   bool
	dials    int
	launched map[string]int
	// shells holds the shell each process started with.
	shells  map[string]string
	starts  []workspacesdk.StartProcessRequest
	outputs int
	signals []string
	cancels int
}

type forkCLIScriptCounts struct {
	dials, starts, outputs, cancels int
	launched                        map[string]int
	signals                         []string
}

func (a *forkCLIScriptAgent) counts() forkCLIScriptCounts {
	a.mu.Lock()
	defer a.mu.Unlock()
	launched := make(map[string]int, len(a.launched))
	for id, n := range a.launched {
		launched[id] = n
	}
	return forkCLIScriptCounts{
		dials:    a.dials,
		starts:   len(a.starts),
		outputs:  a.outputs,
		cancels:  a.cancels,
		launched: launched,
		signals:  append([]string(nil), a.signals...),
	}
}

// answer is the agent's answer to a bridged start. A tool call ID that
// already launched is replayed, without tool access.
func (a *forkCLIScriptAgent) answer(started forkclitool.BridgedStarted) forkclitool.BridgedStarted {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.launched[started.ProcessID] > 0 {
		return forkclitool.BridgedStarted{
			Version: forkclitool.BridgedVersion, ProcessID: started.ProcessID,
			Replayed: true, Shell: a.shells[started.ProcessID],
		}
	}
	a.launched[started.ProcessID]++
	a.shells[started.ProcessID] = started.Shell
	if a.loseFirst {
		a.loseFirst = false
		started.Version = "coder-tool-bridge/v0"
	}
	return started
}

func (a *forkCLIScriptAgent) StartProcess(ctx context.Context, req workspacesdk.StartProcessRequest) (workspacesdk.StartProcessResponse, error) {
	id, ok := workspacesdk.ToolCallIDFromContext(ctx)
	if !ok {
		return workspacesdk.StartProcessResponse{}, xerrors.New("no tool call ID")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.starts = append(a.starts, req)
	if a.startErr != nil {
		return workspacesdk.StartProcessResponse{}, a.startErr
	}
	a.launched[id.String()]++
	if !a.legacy {
		a.shells[id.String()] = req.Shell
	}
	return workspacesdk.StartProcessResponse{ID: id.String(), Started: true, Shell: a.shells[id.String()]}, nil
}

func (a *forkCLIScriptAgent) ProcessOutput(ctx context.Context, id string, opts *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
	a.mu.Lock()
	a.outputs++
	shell := a.shells[id]
	a.mu.Unlock()
	resp, err := workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(0)}, error(nil)
	if a.output != nil {
		resp, err = a.output(ctx, id, opts)
	}
	if err == nil && resp.Shell == "" && shell != "" {
		resp.ForkProcessJob = forkCLIScriptJob(id, shell)
	}
	return resp, err
}

// forkCLIScriptJob is the job a current agent reports for process id.
func forkCLIScriptJob(id, shell string) workspacesdk.ForkProcessJob {
	return workspacesdk.ForkProcessJob{
		Shell:    shell,
		PID:      42,
		Tracking: workspacesdk.ForkTrackingProcessGroup,
		Log:      &workspacesdk.ForkJobLog{Path: "/logs/" + id + ".log"},
	}
}

func (a *forkCLIScriptAgent) SignalProcess(_ context.Context, id, signal string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.signals = append(a.signals, id+":"+signal)
	return a.killErr
}

func (a *forkCLIScriptAgent) CancelToolCall(context.Context, uuid.UUID) (workspacesdk.CancelToolCallResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancels++
	return a.canceled, nil
}

// forkCLIScriptBridgedAgent is a forkCLIScriptAgent that can bridge.
type forkCLIScriptBridgedAgent struct{ *forkCLIScriptAgent }

var _ workspacesdk.ForkBridgedConn = (*forkCLIScriptBridgedAgent)(nil)

func (a *forkCLIScriptBridgedAgent) ForkDialBridgedProcess(ctx context.Context) (*websocket.Conn, error) {
	a.mu.Lock()
	attempt := a.dials
	a.dials++
	a.mu.Unlock()
	if a.dial != nil {
		if err := a.dial(attempt); err != nil {
			return nil, err
		}
	}
	if a.hold {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return a.bridge.ForkDialBridgedProcess(ctx)
}

func forkCLIScriptExit(code int) *int { return &code }

// forkCLIScriptOtherVersion answers a bridged start as an agent of another
// bridge version does: a typed refusal, before it claims the tool call ID.
func forkCLIScriptOtherVersion(forkclitool.BridgedStarted) forkclitool.BridgedStarted {
	return forkclitool.BridgedStarted{
		Version: "coder-tool-bridge/v9",
		Error:   forkclitool.NewError(forkclitool.ErrorVersionMismatch, "this agent speaks coder-tool-bridge/v9"),
	}
}

func forkCLIScriptDialStatus(status int) error {
	return codersdk.NewError(status, codersdk.Response{Message: "refused"})
}

// forkCLIScriptHarness is one generation step of a turn that runs bash
// calls as scripts. Its catalog has a builtin execute, so the shell is
// permitted, and read_file, which the scripts call.
type forkCLIScriptHarness struct {
	t     *testing.T
	agent *forkCLIScriptAgent
	conn  workspacesdk.AgentConn
	// row is the agent row the binding reports. It names no agent run, so
	// what the calls find out stays in the step unless a test sets
	// StartedAt.
	row      database.WorkspaceAgent
	chat     database.Chat
	read     forkCLIFakeTool
	consumer *forkCLIHookConsumer
	s        *taskStarter
	prepared turnEnvironment
}

func newForkCLIScriptHarness(
	t *testing.T,
	respond func(forkCLIHookEvent) (int, string),
	readRun func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error),
) *forkCLIScriptHarness {
	t.Helper()
	hooks, consumer := newForkCLIHookTrigger(t, respond)
	read := newForkCLITestTool("read_file")
	read.run = readRun
	d := newForkCLITestDispatcher(t, nil, newForkCLITestTool(chattool.ExecuteToolName), read)
	snap, err := d.snapshot()
	require.NoError(t, err)

	chat := database.Chat{ID: uuid.New(), OwnerID: uuid.New(), OrganizationID: uuid.New()}
	bridge := &forkCLIBridgeAgent{
		t:      t,
		chatID: chat.ID,
		starts: make(chan forkclitool.BridgedStart, 8),
		peers:  make(chan *forkCLIBridgePeer, 8),
		stop:   make(chan struct{}),
	}
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(bridge.stop) })
	t.Cleanup(func() {
		for {
			select {
			case peer := <-bridge.peers:
				_ = peer.ws.CloseNow()
			default:
				return
			}
		}
	})
	bridge.url = server.URL
	agent := &forkCLIScriptAgent{bridge: bridge, launched: make(map[string]int), shells: make(map[string]string)}
	bridge.answer = agent.answer

	h := &forkCLIScriptHarness{
		t:        t,
		agent:    agent,
		conn:     &forkCLIScriptBridgedAgent{agent},
		chat:     chat,
		read:     read,
		consumer: consumer,
		s: &taskStarter{
			server: &Server{hooks: hooks, metrics: chatloop.NopMetrics()},
			opts: chatWorkerOptions{
				Logger: slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
				Clock:  quartz.NewReal(),
			},
		},
	}
	workspaceID := uuid.New()
	h.row = database.WorkspaceAgent{ID: uuid.New()}
	h.prepared = turnEnvironment{
		Chat: chat,
		// The assistant message of the step, with ID and revision zero.
		Messages: []database.ChatMessage{{}},
		Tools:    []fantasy.AgentTool{&forkCLIBashTool{}},
		forkCLI: &forkCLITurn{
			snap:   snap,
			shell:  forkCLIShellReady,
			admit:  forkCLIAllowShell,
			script: &forkCLIScriptRuntime{Dispatcher: *d},
		},
		forkBinding: func(context.Context) (workspaceBinding, error) {
			return workspaceBinding{conn: h.conn, agent: h.row, workspaceID: workspaceID}, nil
		},
	}
	return h
}

// step is the first attempt of a step.
func (h *forkCLIScriptHarness) step(ctx context.Context, calls ...fantasy.ToolCallContent) context.Context {
	return h.attempt(ctx, chatWorkerTaskStartInput{GenerationAttempt: 1}, calls...)
}

// attempt is the attempt of a step that input names.
func (h *forkCLIScriptHarness) attempt(ctx context.Context, input chatWorkerTaskStartInput, calls ...fantasy.ToolCallContent) context.Context {
	input.ChatID = h.chat.ID
	stepCtx, end := h.s.forkCLIScriptContext(ctx, nil, input, h.prepared, generationDecision{localToolCalls: calls}, generationAttempt{number: input.GenerationAttempt}, calls)
	h.t.Cleanup(end)
	return stepCtx
}

// run runs a bash call of the step as the tool loop does, with id as the
// agent's tool call ID.
func (h *forkCLIScriptHarness) run(stepCtx context.Context, id uuid.UUID, call fantasy.ToolCallContent) fantasy.ToolResponse {
	h.t.Helper()
	resp, err := (&forkCLIBashTool{}).Run(workspacesdk.WithToolCallID(stepCtx, id),
		fantasy.ToolCall{ID: call.ToolCallID, Name: forkCLIBashToolName, Input: call.Input})
	require.NoError(h.t, err)
	return resp
}

// peer returns the agent side of the next bridged stream.
func (h *forkCLIScriptHarness) peer(ctx context.Context) *forkCLIBridgePeer {
	h.t.Helper()
	peer := testutil.RequireReceive(ctx, h.t, h.agent.bridge.peers)
	h.t.Cleanup(func() { _ = peer.ws.CloseNow() })
	return peer
}

func forkCLIScriptReportOf(stepCtx context.Context, t *testing.T, callID string) forkCLIScriptReport {
	t.Helper()
	st, ok := stepCtx.Value(forkCLIScriptStepKey{}).(*forkCLIScriptStep)
	require.True(t, ok, "the step has no script state")
	st.mu.Lock()
	defer st.mu.Unlock()
	report, ok := st.reports[callID]
	require.True(t, ok, "the bash call left no report")
	return report
}

func forkCLIScriptExecuteResult(t *testing.T, resp fantasy.ToolResponse) chattool.ExecuteResult {
	t.Helper()
	require.False(t, resp.IsError, resp.Content)
	var result chattool.ExecuteResult
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &result))
	return result
}

func forkCLIScriptAsyncJSON(t *testing.T, command string, ms int64) string {
	t.Helper()
	input, err := json.Marshal(forkCLIShellInput{Command: command, Description: "d", AsyncAfterMS: forkCLIAsync(ms)})
	require.NoError(t, err)
	return string(input)
}

// forkCLIScriptHandoff is the output of a command that is still running
// at the foreground threshold.
func forkCLIScriptHandoff() workspacesdk.ProcessOutputResponse {
	return workspacesdk.ProcessOutputResponse{Output: "partial", Running: true, TimedOut: true}
}

const forkCLIScriptCommand = "ls -la | head"

// TestForkCLIScriptForeground runs a bash call whose command calls a tool
// and exits within the foreground threshold.
func TestForkCLIScriptForeground(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	innerIDs := make(chan uuid.UUID, 1)
	h := newForkCLIScriptHarness(t, nil, func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		id, _ := workspacesdk.ToolCallIDFromContext(ctx)
		innerIDs <- id
		return fantasy.NewTextResponse("contents"), nil
	})
	var peer *forkCLIBridgePeer
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		peer = h.peer(ctx)
		called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`)))
		require.Equal(t, forkclitool.CallCompleted, called.Status)
		return workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(0)}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	id := uuid.New()
	stepCtx := h.step(ctx, call)

	result := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

	require.True(t, result.Success)
	require.Equal(t, "ok", result.Output)
	require.Empty(t, result.BackgroundProcessID)
	require.Empty(t, result.Note)
	start := testutil.RequireReceive(ctx, t, h.agent.bridge.starts)
	require.Equal(t, id, start.ToolCallID)
	require.Equal(t, forkCLIScriptCommand, start.Process.Command)
	require.False(t, start.Process.Background)
	require.Equal(t, int64(60_000), start.Process.TimeoutMs)
	require.Equal(t, int64(70_000), start.TTLMS)
	require.Equal(t, int64(70_000), start.Limits.CallTimeoutMS)
	require.Equal(t, websocket.StatusNormalClosure, peer.closed(ctx))

	report := forkCLIScriptReportOf(stepCtx, t, call.ToolCallID)
	require.NoError(t, report.err)
	require.Len(t, report.hookResults, 2)
	events := h.consumer.recorded()
	require.Len(t, events, 2)
	for _, event := range events {
		require.Equal(t, "read_file", event.ToolName)
		require.Equal(t, h.chat.OwnerID, event.OwnerID)
	}
	inner := testutil.RequireReceive(ctx, t, innerIDs)
	require.NotEqual(t, uuid.Nil, inner)
	require.NotEqual(t, id, inner)

	counts := h.agent.counts()
	require.Equal(t, 1, counts.dials)
	require.Zero(t, counts.starts)
	require.Equal(t, map[string]int{id.String(): 1}, counts.launched)
	require.Empty(t, counts.signals)
}

// TestForkCLIScriptCloseWaitsForCalls checks that a bash call does not
// return while a call of its script still runs.
func TestForkCLIScriptCloseWaitsForCalls(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	gate := newForkCLIGate(t)
	h := newForkCLIScriptHarness(t, nil, func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		// The call ignores its context, as a tool that cannot stop does.
		_ = gate.wait(ctx)
		return fantasy.NewTextResponse("contents"), nil
	})
	exited := make(chan struct{})
	h.agent.output = func(ctx context.Context, _ string, _ *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		select {
		case <-exited:
		case <-ctx.Done():
		}
		return workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(0)}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	stepCtx := h.step(ctx, call)
	returned := make(chan fantasy.ToolResponse, 1)
	go func() {
		resp, err := (&forkCLIBashTool{}).Run(workspacesdk.WithToolCallID(stepCtx, uuid.New()),
			fantasy.ToolCall{ID: call.ToolCallID, Name: forkCLIBashToolName, Input: call.Input})
		assert.NoError(t, err)
		returned <- resp
	}()

	peer := h.peer(ctx)
	peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`))
	gate.requireStarted(ctx, t)
	close(exited)
	select {
	case <-returned:
		t.Fatal("the bash call returned while a call of its script was running")
	case <-time.After(testutil.IntervalMedium):
	}
	gate.open()
	result := forkCLIScriptExecuteResult(t, testutil.RequireReceive(ctx, t, returned))

	require.True(t, result.Success)
	require.Len(t, h.read.calls(), 1)
	require.Empty(t, h.agent.counts().signals)
}

// TestForkCLIScriptHandoff runs a command that is still running at the
// foreground threshold. The command keeps running, its tool access ends
// and the result says so.
func TestForkCLIScriptHandoff(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	gate := newForkCLIGate(t)
	ended := make(chan error, 1)
	h := newForkCLIScriptHarness(t, nil, func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		err := gate.wait(ctx)
		ended <- err
		return fantasy.ToolResponse{}, err
	})
	var peer *forkCLIBridgePeer
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		peer = h.peer(ctx)
		peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`))
		gate.requireStarted(ctx, t)
		return forkCLIScriptHandoff(), nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	id := uuid.New()
	stepCtx := h.step(ctx, call)

	result := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

	require.False(t, result.Success)
	require.Equal(t, id.String(), result.BackgroundProcessID)
	require.Contains(t, result.Error, "timed out")
	require.Contains(t, result.Note, forkCLIScriptHandoffNote)
	require.ErrorIs(t, testutil.RequireReceive(ctx, t, ended), context.Canceled)
	require.Equal(t, websocket.StatusNormalClosure, peer.closed(ctx))
	require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
	require.Empty(t, h.agent.counts().signals)
}

// TestForkCLIScriptBackground runs a command in the background. The call
// returns at once, and tool access ends with it.
func TestForkCLIScriptBackground(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	call := forkCLIBashCall(forkCLIScriptAsyncJSON(t, forkCLIScriptCommand, 0))
	id := uuid.New()
	stepCtx := h.step(ctx, call)

	result := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

	require.True(t, result.Success)
	require.True(t, result.Backgrounded)
	require.Equal(t, id.String(), result.BackgroundProcessID)
	require.Equal(t, forkCLIScriptHandoffNote, result.Note)
	start := testutil.RequireReceive(ctx, t, h.agent.bridge.starts)
	require.True(t, start.Process.Background)
	require.Equal(t, int64(10_000), start.TTLMS)
	require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
	require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
	counts := h.agent.counts()
	require.Equal(t, 1, counts.outputs, "the result did not read the job of the background call")
	require.Empty(t, counts.signals)
}

// TestForkCLIScriptTurnFailure checks that a script call that fails the
// turn kills the process the bash call started when it still runs, and
// fails the turn either way. A killed process is not handed off: the
// result says the server killed it. A kill that failed keeps the handoff.
func TestForkCLIScriptTurnFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		exits bool
		// descendants makes the shell exit while processes it started
		// still run.
		descendants bool
		killErr     error
		killed      bool
		note        string
	}{
		{name: "Running", killed: true, note: forkCLIScriptKilledNote},
		{name: "KillFails", killErr: xerrors.New("agent gone"), killed: true, note: forkCLIScriptHandoffNote},
		{name: "Exited", exits: true},
		{name: "DescendantsRunning", descendants: true, killed: true, note: forkCLIScriptKilledNote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, func(event forkCLIHookEvent) (int, string) {
				if event.ToolName == "read_file" {
					return http.StatusInternalServerError, ""
				}
				return http.StatusOK, "{}"
			}, nil)
			h.agent.killErr = tc.killErr
			h.agent.output = func(_ context.Context, id string, _ *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
				peer := h.peer(ctx)
				frame := peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`))
				require.False(t, frame.Error == nil && forkCLIBridgeResult[forkclitool.CallResult](t, frame).Status == forkclitool.CallCompleted)
				if tc.exits {
					return workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(1)}, nil
				}
				if tc.descendants {
					job := forkCLIScriptJob(id, forkclitool.ShellBash)
					job.DescendantsRunning = true
					return workspacesdk.ProcessOutputResponse{Output: "ok", Running: true, ExitCode: forkCLIScriptExit(1), ForkProcessJob: job}, nil
				}
				return forkCLIScriptHandoff(), nil
			}
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
			id := uuid.New()
			stepCtx := h.step(ctx, call)

			result := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

			require.Error(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
			require.Empty(t, h.read.calls())
			var want []string
			if tc.killed {
				want = []string{id.String() + ":kill"}
			}
			require.Equal(t, want, h.agent.counts().signals)
			if tc.note == "" {
				require.Empty(t, result.Note)
				return
			}
			require.Contains(t, result.Note, tc.note)
			if tc.note == forkCLIScriptKilledNote {
				require.NotContains(t, result.Note, forkCLIScriptHandoffNote)
				require.NotContains(t, result.Note, "still run")
			} else if tc.descendants {
				require.Contains(t, result.Note, "still run")
			}
		})
	}
}

// TestForkCLIScriptAgentRestart runs a command whose agent restarts while
// it runs: the new agent answers its output reads with 404. The server no
// longer knows the process, so the result says so, hands nothing off, and
// does not kill a process the agent cannot find.
func TestForkCLIScriptAgentRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// turnFails makes the script's call fail the turn.
		turnFails bool
	}{
		{name: "Handoff"},
		{name: "TurnFailure", turnFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, func(event forkCLIHookEvent) (int, string) {
				if tc.turnFails && event.ToolName == "read_file" {
					return http.StatusInternalServerError, ""
				}
				return http.StatusOK, "{}"
			}, nil)
			h.agent.output = func(_ context.Context, _ string, opts *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
				if opts != nil {
					peer := h.peer(ctx)
					peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`))
				}
				return workspacesdk.ProcessOutputResponse{}, codersdk.NewError(http.StatusNotFound, codersdk.Response{Message: "Process not found"})
			}
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
			id := uuid.New()
			stepCtx := h.step(ctx, call)

			result := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

			require.Equal(t, -1, result.ExitCode)
			require.Equal(t, id.String(), result.BackgroundProcessID)
			require.Equal(t, forkCLIScriptLostNote, result.Note)
			require.Empty(t, h.agent.counts().signals)
			if tc.turnFails {
				require.Error(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
			} else {
				require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
			}
		})
	}
}

// TestForkCLIScriptReplay runs the same bash call twice, as a second
// worker does after it lost the first. The agent launches the process once
// and the repeat gets no tool access.
func TestForkCLIScriptReplay(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	id := uuid.New()

	first := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call))
	stepCtx := h.attempt(ctx, chatWorkerTaskStartInput{GenerationAttempt: 2}, call)
	second := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

	require.True(t, first.Success)
	require.True(t, second.Success)
	require.Empty(t, second.Note)
	report := forkCLIScriptReportOf(stepCtx, t, call.ToolCallID)
	require.NoError(t, report.err)
	require.Empty(t, report.hookResults)
	counts := h.agent.counts()
	require.Equal(t, map[string]int{id.String(): 1}, counts.launched)
	require.Equal(t, 1, counts.dials, "the repeat sends no start")
	require.Zero(t, counts.starts)
	require.Empty(t, counts.signals)
}

// TestForkCLIScriptLostStart loses the answer to the first start. The
// server sends no second one and takes the process over by its ID.
func TestForkCLIScriptLostStart(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.loseFirst = true
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	id := uuid.New()

	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call))

	require.True(t, result.Success)
	require.Empty(t, result.Note)
	counts := h.agent.counts()
	require.Equal(t, 1, counts.dials)
	require.Equal(t, map[string]int{id.String(): 1}, counts.launched)
	require.Zero(t, counts.starts)
}

// TestForkCLIScriptStartBound checks that a start that hangs ends at the
// foreground threshold, without a retry, while the bash call's context
// lasts.
func TestForkCLIScriptStartBound(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.hold = true
	call := forkCLIBashCall(forkCLIScriptAsyncJSON(t, forkCLIScriptCommand, testutil.IntervalMedium.Milliseconds()))
	stepCtx := h.step(ctx, call)

	result := forkCLIScriptExecuteResult(t, h.run(stepCtx, uuid.New(), call))

	require.False(t, result.Success)
	require.Contains(t, result.Error, "start process")
	require.Contains(t, result.Error, context.DeadlineExceeded.Error())
	require.NoError(t, ctx.Err())
	counts := h.agent.counts()
	require.Equal(t, 1, counts.dials)
	require.Zero(t, counts.starts)
	require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
}

// TestForkCLIScriptToolAccessNotes checks the notes of a command that
// names `coder tool` and started without tool access: a start that found
// the first one, and a start the agent did not bridge.
func TestForkCLIScriptToolAccessNotes(t *testing.T) {
	t.Parallel()
	const command = "coder tool read_file --path x | head"
	for _, tc := range []struct {
		name    string
		prepare func(*forkCLIScriptAgent)
		note    string
	}{
		{name: "Replayed", prepare: func(a *forkCLIScriptAgent) { a.loseFirst = true }, note: forkCLIScriptReplayedNote},
		{name: "NotBridged", prepare: func(a *forkCLIScriptAgent) {
			a.bridge.answer = func(started forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				started = a.answer(started)
				started.Bridged = false
				return started
			}
		}, note: forkCLIScriptNoBridgeNote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, nil, nil)
			tc.prepare(h.agent)
			call := forkCLIBashCall(forkCLIShellJSON(t, command))
			id := uuid.New()

			result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call))

			require.True(t, result.Success)
			require.Equal(t, tc.note, result.Note)
			require.Equal(t, map[string]int{id.String(): 1}, h.agent.counts().launched)
		})
	}
}

// TestForkCLIScriptDial checks how the start answers a dial that fails. An
// agent that cannot bridge gets a plain start only on the first answer.
func TestForkCLIScriptDial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		dial    func(attempt int) error
		version bool
		dials   int
		started bool
	}{
		{name: "Unsupported", dial: func(int) error { return forkCLIScriptDialStatus(http.StatusNotFound) }, dials: 1, started: true},
		{name: "Busy", dial: func(int) error { return forkCLIScriptDialStatus(http.StatusServiceUnavailable) }, dials: 1},
		{name: "Failing", dial: func(int) error { return forkCLIScriptDialStatus(http.StatusInternalServerError) }, dials: forkCLIScriptStartAttempts},
		{name: "UnsupportedAfterRetry", dial: func(attempt int) error {
			if attempt == 0 {
				return forkCLIScriptDialStatus(http.StatusInternalServerError)
			}
			return forkCLIScriptDialStatus(http.StatusNotFound)
		}, dials: 2},
		{name: "VersionAfterRetry", dial: func(attempt int) error {
			if attempt == 0 {
				return forkCLIScriptDialStatus(http.StatusInternalServerError)
			}
			return nil
		}, version: true, dials: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, nil, nil)
			h.agent.dial = tc.dial
			if tc.version {
				h.agent.bridge.answer = forkCLIScriptOtherVersion
			}
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
			id := uuid.New()
			stepCtx := h.step(ctx, call)

			result := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

			counts := h.agent.counts()
			require.Equal(t, tc.dials, counts.dials)
			if tc.started {
				require.True(t, result.Success)
				require.Empty(t, result.Note)
				require.Equal(t, 1, counts.starts)
				require.Equal(t, map[string]int{id.String(): 1}, counts.launched)
			} else {
				require.False(t, result.Success)
				require.Contains(t, result.Error, "start process")
				require.Zero(t, counts.starts)
				require.Empty(t, counts.launched)
			}
			require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
		})
	}
}

// TestForkCLIScriptUnbridged runs bash calls on an agent that answers the
// bridged dial with 404 or 501, or the start with a typed version_mismatch.
// A command that names `coder tool` gets a note, an ordinary one does not,
// and later calls of the step on the same
// connection skip the dial. A new connection asks again.
func TestForkCLIScriptUnbridged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		status    int
		version   bool
		unbridged forkCLIUnbridged
		note      string
	}{
		{
			name:      "Outdated",
			status:    http.StatusNotFound,
			unbridged: forkCLIUnbridgedOutdated,
			note:      "`coder tool` does not work inside a script on this workspace agent. A restart of the workspace updates the agent." + forkCLIScriptLiteralHint,
		},
		{
			name:      "Platform",
			status:    http.StatusNotImplemented,
			unbridged: forkCLIUnbridgedPlatform,
			note:      "`coder tool` does not work inside a script on this workspace agent, because its platform does not support it." + forkCLIScriptLiteralHint,
		},
		{
			// The agent refuses a start of another bridge version before it
			// claims the tool call ID, so the plain start may use the ID.
			name:      "Version",
			version:   true,
			unbridged: forkCLIUnbridgedVersion,
			note: "`coder tool` does not work inside a script on this workspace agent, " +
				"because it speaks a different tool bridge version than this server. " +
				"A restart of the workspace gives the agent the server's version." + forkCLIScriptLiteralHint,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, nil, nil)
			if tc.version {
				h.agent.bridge.answer = forkCLIScriptOtherVersion
			} else {
				h.agent.dial = func(int) error { return forkCLIScriptDialStatus(tc.status) }
			}
			run := func(id uuid.UUID, command string) chattool.ExecuteResult {
				call := forkCLIBashCall(forkCLIShellJSON(t, command))
				return forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call))
			}

			first := uuid.New()
			result := run(first, "coder tool read_file --path x | head")
			require.True(t, result.Success)
			require.Equal(t, tc.note, result.Note)
			counts := h.agent.counts()
			require.Equal(t, 1, counts.dials)
			require.Equal(t, 1, counts.starts)
			require.Equal(t, map[string]int{first.String(): 1}, counts.launched, "the plain start did not run once")

			result = run(uuid.New(), forkCLIScriptCommand)
			require.True(t, result.Success)
			require.Empty(t, result.Note)
			result = run(uuid.New(), "for f in a b; do coder tool read_file --path $f; done")
			require.Equal(t, tc.note, result.Note)
			counts = h.agent.counts()
			require.Equal(t, 1, counts.dials, "a later call of the step dialed again")
			require.Equal(t, 3, counts.starts)
			u, ok := h.prepared.forkCLI.script.unbridgedOn(h.conn)
			require.True(t, ok)
			require.Equal(t, tc.unbridged, u)

			// A restarted agent is a new connection, so it is asked again.
			h.conn = &forkCLIScriptBridgedAgent{h.agent}
			result = run(uuid.New(), forkCLIScriptCommand)
			require.Empty(t, result.Note)
			counts = h.agent.counts()
			require.Equal(t, 2, counts.dials, "a new connection did not dial")
			require.Equal(t, 4, counts.starts)
		})
	}
}

// TestForkCLIScriptStartRefused checks that an agent that refuses every
// start level fails the bash call, with one start of each level, no
// retry and no start outside the bridge.
func TestForkCLIScriptStartRefused(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.bridge.refuse = true
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	stepCtx := h.step(ctx, call)

	result := forkCLIScriptExecuteResult(t, h.run(stepCtx, uuid.New(), call))

	require.False(t, result.Success)
	require.Contains(t, result.Error, "started nothing")
	counts := h.agent.counts()
	require.Equal(t, int(forkCLIStartLevels), counts.dials)
	require.Equal(t, forkclitool.ShellBash, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Empty(t, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Zero(t, counts.starts)
	require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
	_, ok := h.prepared.forkCLI.script.unbridgedOn(h.conn)
	require.False(t, ok)
}

// TestForkCLIScriptPlainAgent runs a bash call on an agent connection that
// cannot bridge at all.
func TestForkCLIScriptPlainAgent(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.conn = h.agent
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))

	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))

	require.True(t, result.Success)
	counts := h.agent.counts()
	require.Zero(t, counts.dials)
	require.Equal(t, 1, counts.starts)
}

// TestForkCLIScriptDenied checks that a pre tool use hook can deny a call
// of the script without failing the turn.
func TestForkCLIScriptDenied(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, func(event forkCLIHookEvent) (int, string) {
		if event.ToolName == "read_file" {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"no"}}`
		}
		return http.StatusOK, "{}"
	}, nil)
	h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		peer := h.peer(ctx)
		called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`)))
		require.Equal(t, forkclitool.CallDenied, called.Status)
		return workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(0)}, nil
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	stepCtx := h.step(ctx, call)

	result := forkCLIScriptExecuteResult(t, h.run(stepCtx, uuid.New(), call))

	require.True(t, result.Success)
	require.Empty(t, h.read.calls())
	require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
}

// TestForkCLIScriptAgentDrop loses the agent while a call of the script
// runs. The process may still run, so the result hands it off, and the
// lost stream does not fail the turn.
func TestForkCLIScriptAgentDrop(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	gate := newForkCLIGate(t)
	h := newForkCLIScriptHarness(t, nil, func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		_ = gate.wait(ctx)
		return fantasy.NewTextResponse("contents"), nil
	})
	h.agent.output = func(_ context.Context, _ string, opts *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
		if opts != nil {
			peer := h.peer(ctx)
			peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`))
			gate.requireStarted(ctx, t)
			require.NoError(t, peer.ws.CloseNow())
		} else {
			gate.open()
		}
		return workspacesdk.ProcessOutputResponse{}, xerrors.New("agent lost")
	}
	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	id := uuid.New()
	stepCtx := h.step(ctx, call)

	result := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

	require.Equal(t, -1, result.ExitCode)
	require.Equal(t, id.String(), result.BackgroundProcessID)
	require.Contains(t, result.Error, "agent lost")
	require.Contains(t, result.Note, forkCLIScriptHandoffNote)
	require.NoError(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).err)
	require.Len(t, h.read.calls(), 1)
	require.Empty(t, h.agent.counts().signals)
}

// TestForkCLIScriptRefused checks the bash calls that cannot start.
func TestForkCLIScriptRefused(t *testing.T) {
	t.Parallel()

	t.Run("NoToolCallID", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIScriptHarness(t, nil, nil)
		call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))

		resp, err := (&forkCLIBashTool{}).Run(h.step(ctx, call),
			fantasy.ToolCall{ID: call.ToolCallID, Name: forkCLIBashToolName, Input: call.Input})

		require.NoError(t, err)
		require.True(t, resp.IsError)
		require.Equal(t, "the bash call has no tool call ID", resp.Content)
	})

	t.Run("NoWorkspace", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIScriptHarness(t, nil, nil)
		h.prepared.forkBinding = nil
		call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))

		resp := h.run(h.step(ctx, call), uuid.New(), call)

		require.True(t, resp.IsError)
		require.Equal(t, "the workspace is not available", resp.Content)
	})

	// A script admitted with a ready shell whose shell is gone by the run
	// is refused with that shell's reason, as admission would refuse it,
	// and starts nothing.
	for name, shell := range map[string]forkCLIShellState{
		"Stopped":     forkCLIShellStopped,
		"Detached":    forkCLIShellDetached,
		"Building":    forkCLIShellBuilding,
		"BuildFailed": forkCLIShellBuildFailed,
		"Unknown":     forkCLIShellUnknown,
	} {
		t.Run("Shell"+name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIScriptHarness(t, nil, nil)
			call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
			turn := h.prepared.forkCLI
			require.True(t, turn.isScriptCall(call))
			stepCtx := h.step(ctx, call)

			turn.shell = shell
			require.False(t, turn.isScriptCall(call))
			resp := h.run(stepCtx, uuid.New(), call)

			require.True(t, resp.IsError)
			require.Equal(t, forkCLINoShellError(shell).Error(), resp.Content)
			counts := h.agent.counts()
			require.Zero(t, counts.dials)
			require.Zero(t, counts.starts)
			require.Empty(t, counts.launched)
		})
	}
}

func forkCLIScriptToolResult(id, name string) fantasy.ToolResultContent {
	return fantasy.ToolResultContent{ToolCallID: id, ToolName: name, Result: fantasy.ToolResultOutputContentText{Text: "done"}}
}

// TestForkCLIScriptPostToolUse checks the post tool use hooks of a step
// with script bash calls: the scripts' hook results come first, in call
// order, and the bash results are presented as execute results.
func TestForkCLIScriptPostToolUse(t *testing.T) {
	t.Parallel()

	newStep := func(err1, err2 error) (*forkCLIScriptStep, []*chathooks.Result) {
		r1, r2 := &chathooks.Result{ModelContext: "one"}, &chathooks.Result{ModelContext: "two"}
		return &forkCLIScriptStep{
			order: []string{"b1", "b2"},
			reports: map[string]forkCLIScriptReport{
				"b2": {hookResults: []*chathooks.Result{r2}, uncovered: 2 * time.Second, err: err2},
				"b1": {hookResults: []*chathooks.Result{r1}, uncovered: time.Second, err: err1},
			},
		}, []*chathooks.Result{r1, r2}
	}
	newOutcome := func() *chatloop.PersistedStep {
		return &chatloop.PersistedStep{
			Content: []fantasy.Content{
				forkCLIScriptToolResult("b1", forkCLIBashToolName),
				forkCLIScriptToolResult("r", "read_file"),
				forkCLIScriptToolResult("b2", forkCLIBashToolName),
			},
			BatchRuntime: time.Second,
		}
	}
	postNames := func(consumer *forkCLIHookConsumer) []string {
		var names []string
		for _, event := range consumer.recorded() {
			if event.Type == agenthooks.EventPostToolUse {
				names = append(names, event.ToolName)
			}
		}
		return names
	}

	t.Run("Step", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIScriptHarness(t, nil, nil)
		err1, err2 := xerrors.New("first"), xerrors.New("second")
		st, want := newStep(err1, err2)
		outcome := newOutcome()
		var spawnErr error

		results, err := h.s.forkPostToolUseResults(context.WithValue(ctx, forkCLIScriptStepKey{}, st),
			chatWorkerTaskStartInput{ChatID: h.chat.ID}, h.prepared, outcome, &spawnErr)

		require.NoError(t, err)
		require.GreaterOrEqual(t, len(results), 2)
		require.Same(t, want[0], results[0])
		require.Same(t, want[1], results[1])
		require.Equal(t, []string{chattool.ExecuteToolName, "read_file", chattool.ExecuteToolName}, postNames(h.consumer))
		bash, ok := fantasy.AsContentType[fantasy.ToolResultContent](outcome.Content[0])
		require.True(t, ok)
		require.Equal(t, forkCLIBashToolName, bash.ToolName)
		require.Equal(t, 4*time.Second, outcome.BatchRuntime)
		require.ErrorIs(t, spawnErr, err1)
	})

	t.Run("EarlierFailure", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIScriptHarness(t, nil, nil)
		st, _ := newStep(xerrors.New("first"), nil)
		earlier := xerrors.New("earlier")
		spawnErr := earlier

		_, err := h.s.forkPostToolUseResults(context.WithValue(ctx, forkCLIScriptStepKey{}, st),
			chatWorkerTaskStartInput{ChatID: h.chat.ID}, h.prepared, newOutcome(), &spawnErr)

		require.NoError(t, err)
		require.ErrorIs(t, spawnErr, earlier)
	})

	t.Run("NoStep", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIScriptHarness(t, nil, nil)
		outcome := &chatloop.PersistedStep{Content: []fantasy.Content{forkCLIScriptToolResult("b1", forkCLIBashToolName)}}
		var spawnErr error

		_, err := h.s.forkPostToolUseResults(ctx, chatWorkerTaskStartInput{ChatID: h.chat.ID}, h.prepared, outcome, &spawnErr)

		require.NoError(t, err)
		require.NoError(t, spawnErr)
		require.Equal(t, []string{forkCLIBashToolName}, postNames(h.consumer))
	})
}

// TestForkCLIScriptCancel checks the interrupt of a bash call: one cancel,
// and the execute result of the canceled process.
func TestForkCLIScriptCancel(t *testing.T) {
	t.Parallel()
	source := func(context.Context, *turnEnvironment) (*forkCLITurn, error) {
		return nil, nil //nolint:nilnil // A nil turn means the step has no CLI runtime.
	}

	t.Run("Canceled", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIScriptHarness(t, nil, nil)
		h.s.server.forkCLITurnSource = source
		id := uuid.New()
		h.agent.canceled = workspacesdk.CancelToolCallResponse{
			Received:    true,
			Status:      http.StatusOK,
			ContentType: "application/json",
			Body:        []byte(`{"id":"` + id.String() + `","started":true}`),
		}
		h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
			return workspacesdk.ProcessOutputResponse{Output: "partial", ExitCode: forkCLIScriptExit(137), Canceled: true}, nil
		}

		h.s.opts.Store, _ = dbtestutil.NewDB(t)

		resp, err := h.s.forkCLICancelToolCall(ctx, h.agent, h.chat, 1, forkCLIScriptCancelCall(t), id)

		require.NoError(t, err)
		result := forkCLIScriptExecuteResult(t, resp)
		require.True(t, result.Canceled)
		require.Equal(t, -1, result.ExitCode)
		require.Equal(t, "tool call was canceled while running", result.Error)
		counts := h.agent.counts()
		require.Equal(t, 1, counts.cancels)
		require.Equal(t, 1, counts.outputs)
	})

	t.Run("NoProcess", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIScriptHarness(t, nil, nil)
		h.s.server.forkCLITurnSource = source
		h.s.opts.Store, _ = dbtestutil.NewDB(t)

		_, err := h.s.forkCLICancelToolCall(ctx, h.agent, h.chat, 1, forkCLIScriptCancelCall(t), uuid.New())

		require.ErrorContains(t, err, "the agent has no process for the bash call")
		counts := h.agent.counts()
		require.Equal(t, 1, counts.cancels)
		require.Zero(t, counts.outputs)
	})

	t.Run("NoRuntime", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIScriptHarness(t, nil, nil)

		_, err := h.s.forkCLICancelToolCall(ctx, h.agent, h.chat, 1, forkCLIScriptCancelCall(t), uuid.New())

		require.Error(t, err)
		require.Zero(t, h.agent.counts().cancels)
	})
}

// forkCLIScriptCancelCall is an interrupted bash call that runs a script.
func forkCLIScriptCancelCall(t *testing.T) fantasy.ToolCallContent {
	t.Helper()
	return fantasy.ToolCallContent{ToolCallID: "b1", ToolName: forkCLIBashToolName, Input: forkCLIShellJSON(t, "sleep 60")}
}

func TestForkCLIScriptCancelName(t *testing.T) {
	t.Parallel()
	s := &taskStarter{server: &Server{}}
	chat := database.Chat{ID: uuid.New()}
	require.Equal(t, forkCLIBashToolName, s.forkCLICancelName(chat, forkCLIBashToolName))

	s.server.forkCLITurnSource = func(context.Context, *turnEnvironment) (*forkCLITurn, error) {
		return nil, nil //nolint:nilnil // A nil turn means the step has no CLI runtime.
	}
	require.Equal(t, chattool.ExecuteToolName, s.forkCLICancelName(chat, forkCLIBashToolName))
	require.Equal(t, "read_file", s.forkCLICancelName(chat, "read_file"))

	chat.DynamicTools = pqtype.NullRawMessage{Valid: true, RawMessage: json.RawMessage(`[{"name":"bash"}]`)}
	require.Equal(t, forkCLIBashToolName, s.forkCLICancelName(chat, forkCLIBashToolName))
}

// TestForkCLIScriptContext checks when a step gets script state, and that
// the state orders the step's bash calls.
func TestForkCLIScriptContext(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	a, b := forkCLIBashCall(forkCLIShellJSON(t, "ls")), forkCLIBashCall(forkCLIShellJSON(t, "pwd"))
	read := fantasy.ToolCallContent{ToolCallID: "r", ToolName: "read_file", Input: `{}`}
	input := chatWorkerTaskStartInput{ChatID: h.chat.ID}

	noTurn := h.prepared
	noTurn.forkCLI = nil
	noScript := h.prepared
	turn := *h.prepared.forkCLI
	turn.script = nil
	noScript.forkCLI = &turn
	noBash := h.prepared
	noBash.Tools = nil
	for _, tc := range []struct {
		name     string
		prepared turnEnvironment
		calls    []fantasy.ToolCallContent
	}{
		{name: "NoTurn", prepared: noTurn, calls: []fantasy.ToolCallContent{a}},
		{name: "NoScript", prepared: noScript, calls: []fantasy.ToolCallContent{a}},
		{name: "NoBashTool", prepared: noBash, calls: []fantasy.ToolCallContent{a}},
		{name: "NoBashCall", prepared: h.prepared, calls: []fantasy.ToolCallContent{read}},
	} {
		got, end := h.s.forkCLIScriptContext(ctx, nil, input, tc.prepared, generationDecision{localToolCalls: tc.calls}, generationAttempt{}, tc.calls)
		end()
		require.Nil(t, got.Value(forkCLIScriptStepKey{}), tc.name)
	}

	calls := []fantasy.ToolCallContent{a, read, b}
	stepCtx, end := h.s.forkCLIScriptContext(ctx, nil, input, h.prepared, generationDecision{localToolCalls: calls}, generationAttempt{}, calls)
	defer end()
	st, ok := stepCtx.Value(forkCLIScriptStepKey{}).(*forkCLIScriptStep)
	require.True(t, ok)
	require.Equal(t, []string{a.ToolCallID, b.ToolCallID}, st.order)
}
