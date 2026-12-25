package chatd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/coder/coder/v2/coderd/database/dbmock"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
	"github.com/coder/websocket"
)

// forkCLIBridgeAgent is the agent side of a bridged process stream. It
// answers the start and hands the stream to the test.
type forkCLIBridgeAgent struct {
	t      *testing.T
	url    string
	chatID uuid.UUID
	// status, when set, fails the dial with that HTTP status.
	status int
	// answer, when set, rewrites the started message the agent sends.
	answer func(forkclitool.BridgedStarted) forkclitool.BridgedStarted
	// refuse, when set, closes the stream after the start, as an agent
	// does with a start it cannot read.
	refuse bool
	// refuseShell, when set, refuses as refuse does any start that names a
	// shell, as an agent from before #723 does.
	refuseShell bool
	starts      chan forkclitool.BridgedStart
	peers       chan *forkCLIBridgePeer
	stop        chan struct{}
}

var _ workspacesdk.ForkBridgedConn = (*forkCLIBridgeAgent)(nil)

func (a *forkCLIBridgeAgent) ForkDialBridgedProcess(ctx context.Context) (*websocket.Conn, error) {
	if a.status != 0 {
		return nil, codersdk.NewError(a.status, codersdk.Response{Message: "refused"})
	}
	//nolint:bodyclose // The websocket owns the response body.
	ws, _, err := websocket.Dial(ctx, a.url, nil)
	return ws, err
}

func (a *forkCLIBridgeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if !assert.NoError(a.t, err) {
		return
	}
	ctx := context.Background()
	_, data, err := ws.Read(ctx)
	if !assert.NoError(a.t, err) {
		_ = ws.CloseNow()
		return
	}
	start, err := forkclitool.ParseBridgedStart(data)
	if !assert.NoError(a.t, err) {
		_ = ws.CloseNow()
		return
	}
	a.starts <- start
	if a.refuse || (a.refuseShell && start.Process.Shell != "") {
		_ = ws.Close(websocket.StatusPolicyViolation, "invalid start")
		return
	}
	digest, err := forkclitool.HexLaunchDigest(forkclitool.BridgedLaunch(start, a.chatID))
	if !assert.NoError(a.t, err) {
		_ = ws.CloseNow()
		return
	}
	started := forkclitool.BridgedStarted{
		Version:      forkclitool.BridgedVersion,
		ProcessID:    start.ToolCallID.String(),
		Bridged:      true,
		LaunchDigest: digest,
		Shell:        start.Process.Shell,
	}
	if a.answer != nil {
		started = a.answer(started)
	}
	payload, err := json.Marshal(started)
	if !assert.NoError(a.t, err) {
		_ = ws.CloseNow()
		return
	}
	if !assert.NoError(a.t, ws.Write(ctx, websocket.MessageText, payload)) {
		_ = ws.CloseNow()
		return
	}
	a.peers <- newForkCLIBridgePeer(a.t, ws)
	<-a.stop
}

// forkCLIBridgePeer reads the frames the bridge sends to the agent.
type forkCLIBridgePeer struct {
	t       *testing.T
	ws      *websocket.Conn
	frames  chan forkclitool.Frame
	status  chan websocket.StatusCode
	pending map[uint64]forkclitool.Frame
}

func newForkCLIBridgePeer(t *testing.T, ws *websocket.Conn) *forkCLIBridgePeer {
	p := &forkCLIBridgePeer{
		t:       t,
		ws:      ws,
		frames:  make(chan forkclitool.Frame, 256),
		status:  make(chan websocket.StatusCode, 1),
		pending: make(map[uint64]forkclitool.Frame),
	}
	go func() {
		for {
			_, data, err := ws.Read(context.Background())
			if err != nil {
				p.status <- websocket.CloseStatus(err)
				return
			}
			frame, err := forkclitool.UnmarshalFrame(data)
			assert.NoError(t, err)
			p.frames <- frame
		}
	}()
	return p
}

func (p *forkCLIBridgePeer) send(ctx context.Context, id uint64, method forkclitool.Method, params any) {
	p.t.Helper()
	encoded, err := json.Marshal(params)
	require.NoError(p.t, err)
	line, err := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: id, Method: method, Params: encoded})
	require.NoError(p.t, err)
	require.NoError(p.t, p.ws.Write(ctx, websocket.MessageText, line))
}

// recv returns the response to frame id.
func (p *forkCLIBridgePeer) recv(ctx context.Context, id uint64) forkclitool.Frame {
	p.t.Helper()
	for {
		if frame, ok := p.pending[id]; ok {
			delete(p.pending, id)
			return frame
		}
		frame := testutil.RequireReceive(ctx, p.t, p.frames)
		p.pending[frame.ID] = frame
	}
}

// do sends one request and returns its response.
func (p *forkCLIBridgePeer) do(ctx context.Context, id uint64, method forkclitool.Method, params any) forkclitool.Frame {
	p.t.Helper()
	p.send(ctx, id, method, params)
	return p.recv(ctx, id)
}

// closed waits for the bridge to close the stream and returns the status.
func (p *forkCLIBridgePeer) closed(ctx context.Context) websocket.StatusCode {
	p.t.Helper()
	return testutil.RequireReceive(ctx, p.t, p.status)
}

func forkCLIBridgeResult[T any](t *testing.T, frame forkclitool.Frame) T {
	t.Helper()
	require.Nil(t, frame.Error)
	var result T
	require.NoError(t, json.Unmarshal(frame.Result, &result))
	return result
}

func requireForkCLIBridgeRefusal(t *testing.T, frame forkclitool.Frame, code forkclitool.ErrorCode) {
	t.Helper()
	require.NotNil(t, frame.Error)
	require.Equal(t, code, frame.Error.Code)
	require.Nil(t, frame.Result)
}

func forkCLIBridgeCallRequest(requestID uuid.UUID, name, input string) forkclitool.CallRequest {
	return forkclitool.CallRequest{Version: forkclitool.Version, RequestID: requestID, ToolID: "builtin:" + name, Input: json.RawMessage(input)}
}

func forkCLIBridgeCancelRequest(requestID uuid.UUID) forkclitool.CancelRequest {
	return forkclitool.CancelRequest{Version: forkclitool.Version, RequestID: requestID, Reason: forkclitool.CancelSignal}
}

type forkCLIBridgeHarness struct {
	d     *forkCLIDispatcher
	clock *quartz.Mock
	agent *forkCLIBridgeAgent
	req   forkCLIBridgeRequest
}

func newForkCLIBridgeHarness(t *testing.T, d *forkCLIDispatcher) *forkCLIBridgeHarness {
	t.Helper()
	d.Scope.ProcessID = uuid.NewString()
	clock := quartz.NewMock(t)
	d.Clock = clock
	agent := &forkCLIBridgeAgent{
		t:      t,
		chatID: d.Scope.ChatID,
		starts: make(chan forkclitool.BridgedStart, 1),
		peers:  make(chan *forkCLIBridgePeer, 1),
		stop:   make(chan struct{}),
	}
	server := httptest.NewServer(agent)
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(agent.stop) })
	agent.url = server.URL
	return &forkCLIBridgeHarness{
		d:     d,
		clock: clock,
		agent: agent,
		req: forkCLIBridgeRequest{
			Conn:       agent,
			Dispatcher: d,
			Process:    workspacesdk.StartProcessRequest{Command: "coder tool list", WorkDir: "/home/coder", TimeoutMs: 60_000},
			TTL:        10 * time.Minute,
			Limits: forkclitool.Limits{
				MaxRequestBytes:    1 << 20,
				MaxResultBytes:     1 << 20,
				MaxConcurrentCalls: 4,
				CallTimeoutMS:      time.Minute.Milliseconds(),
			},
		},
	}
}

func (h *forkCLIBridgeHarness) start(ctx context.Context, t *testing.T) (*forkCLIBridge, error) {
	t.Helper()
	b, err := startForkCLIBridge(ctx, ctx, h.req)
	if b != nil {
		t.Cleanup(func() { b.Close() })
	}
	return b, err
}

// startBridged starts a bridged process and returns the bridge and the
// agent side of its stream.
func (h *forkCLIBridgeHarness) startBridged(ctx context.Context, t *testing.T) (*forkCLIBridge, *forkCLIBridgePeer) {
	t.Helper()
	b, err := h.start(ctx, t)
	require.NoError(t, err)
	require.True(t, b.Bridged())
	peer := testutil.RequireReceive(ctx, t, h.agent.peers)
	t.Cleanup(func() { _ = peer.ws.CloseNow() })
	return b, peer
}

// requireForkCLIBridgeDone waits for the bridge to stop serving.
func requireForkCLIBridgeDone(ctx context.Context, t *testing.T, b *forkCLIBridge) {
	t.Helper()
	select {
	case <-b.Done():
	case <-ctx.Done():
		t.Fatal("the bridge is still serving")
	}
}

// forkCLIBridgeCallStatus is the status the bridge recorded for a call.
func forkCLIBridgeCallStatus(t *testing.T, b *forkCLIBridge, requestID uuid.UUID) forkclitool.CallStatus {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	call := b.calls[requestID]
	require.NotNil(t, call)
	select {
	case <-call.done:
	default:
		t.Fatal("the call has not ended")
	}
	return call.status
}

func TestForkCLIBridgeStart(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, newForkCLITestTool("todo_read")))
	startedAt := h.clock.Now()

	b, peer := h.startBridged(ctx, t)

	start := testutil.RequireReceive(ctx, t, h.agent.starts)
	require.Equal(t, forkclitool.BridgedVersion, start.Version)
	require.Equal(t, h.d.Scope.ProcessID, start.ToolCallID.String())
	require.NotEqual(t, uuid.Nil, start.BindingID)
	require.Equal(t, forkclitool.ProcessRequest(h.req.Process), start.Process)
	require.Equal(t, h.req.TTL.Milliseconds(), start.TTLMS)
	require.Equal(t, h.req.Limits, start.Limits)
	require.Equal(t, []forkclitool.Capability{forkclitool.CapabilityCancel, forkclitool.CapabilityStdin}, start.Capabilities)
	require.Equal(t, h.d.Scope.ProcessID, b.ProcessID())
	require.False(t, b.Replayed())

	whoami := forkCLIBridgeResult[forkclitool.Whoami](t, peer.do(ctx, 1, forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: forkclitool.Version}))
	// The grant lives as long as the bash call, not as long as one call.
	require.True(t, startedAt.Add(h.req.TTL).Equal(whoami.Grant.ExpiresAt))
	require.Equal(t, h.d.Scope.ProcessID, whoami.Grant.ProcessID)
	require.Equal(t, h.d.Scope.ChatID, whoami.Grant.ChatID)
	require.Equal(t, []forkclitool.Capability{forkclitool.CapabilityCancel, forkclitool.CapabilityStdin}, whoami.Capabilities)
}

// TestForkCLIBridgeStartContext checks that the context of the start bounds
// only the start: the bridge serves calls after it ends.
func TestForkCLIBridgeStartContext(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, newForkCLITestTool("todo_read")))
	startCtx, cancel := context.WithCancel(ctx)

	b, err := startForkCLIBridge(ctx, startCtx, h.req)
	require.NoError(t, err)
	t.Cleanup(func() { b.Close() })
	cancel()
	peer := testutil.RequireReceive(ctx, t, h.agent.peers)
	t.Cleanup(func() { _ = peer.ws.CloseNow() })

	called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`)))
	require.Equal(t, forkclitool.CallCompleted, called.Status)
	require.NoError(t, b.Close().Err)
	require.Equal(t, websocket.StatusNormalClosure, peer.closed(ctx))
}

func TestForkCLIBridgeDial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		status      int
		unsupported error
		busy        bool
	}{
		{name: "NotFound", status: http.StatusNotFound, unsupported: errForkCLIBridgeOutdated},
		{name: "NotImplemented", status: http.StatusNotImplemented, unsupported: errForkCLIBridgePlatform},
		{name: "Busy", status: http.StatusServiceUnavailable, busy: true},
		{name: "Other", status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
			h.agent.status = tc.status

			_, err := h.start(ctx, t)

			require.Error(t, err)
			require.Equal(t, tc.unsupported != nil, errors.Is(err, errForkCLIBridgeUnsupported))
			if tc.unsupported != nil {
				require.ErrorIs(t, err, tc.unsupported)
			}
			require.Equal(t, tc.busy, errors.Is(err, errForkCLIBridgeBusy))
			if tc.busy {
				// A busy agent fails the bash call with a retryable error,
				// never with a start that falls back.
				var refusal *forkclitool.Error
				require.ErrorAs(t, err, &refusal)
				require.True(t, refusal.Retryable)
			}
		})
	}
}

// TestForkCLIBridgeJournalScope checks that a journal scope that cannot
// journal the bash call starts nothing.
func TestForkCLIBridgeJournalScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		scope func(d *forkCLIDispatcher) *forkCLIJournalScope
	}{
		{name: "NoStore", scope: func(*forkCLIDispatcher) *forkCLIJournalScope {
			return &forkCLIJournalScope{Owner: uuid.New()}
		}},
		{name: "OtherCall", scope: func(d *forkCLIDispatcher) *forkCLIJournalScope {
			return &forkCLIJournalScope{
				Store:     dbmock.NewMockStore(gomock.NewController(t)),
				Owner:     uuid.New(),
				ProcessID: d.Scope.ProcessID,
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
			h.req.Journal = tc.scope(h.d)

			b, err := h.start(ctx, t)

			require.Nil(t, b)
			require.ErrorIs(t, err, errForkCLIBridgeJournal)
			require.False(t, errors.Is(err, errForkCLIBridgeUnsupported))
			require.Empty(t, h.agent.starts, "the agent got a start")
		})
	}
}

func TestForkCLIBridgeStarted(t *testing.T) {
	t.Parallel()

	t.Run("NoToolCallID", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
		h.d.Scope.ProcessID = "proc-test"

		_, err := h.start(ctx, t)

		require.ErrorContains(t, err, "no tool call ID")
		require.Empty(t, h.agent.starts)
	})

	for _, tc := range []struct {
		name   string
		answer func(forkclitool.BridgedStarted) forkclitool.BridgedStarted
		err    string
		status websocket.StatusCode
	}{
		{
			name: "OtherProcess",
			answer: func(s forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				s.ProcessID = uuid.NewString()
				return s
			},
			err:    "another process",
			status: websocket.StatusPolicyViolation,
		},
		{
			name: "OtherLaunch",
			answer: func(s forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				s.LaunchDigest = strings.Repeat("0", 64)
				return s
			},
			err:    "another launch",
			status: websocket.StatusPolicyViolation,
		},
		{
			name: "UnbridgedOtherLaunch",
			answer: func(s forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				s.Bridged = false
				s.LaunchDigest = ""
				return s
			},
			err:    "another launch",
			status: websocket.StatusPolicyViolation,
		},
		{
			name: "ReplayedBridged",
			answer: func(s forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				s.Replayed = true
				s.LaunchDigest = ""
				return s
			},
			err:    "cannot be bridged",
			status: websocket.StatusPolicyViolation,
		},
		{
			name: "ReplayedDigest",
			answer: func(s forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				s.Replayed = true
				s.Bridged = false
				return s
			},
			err:    "cannot be bridged",
			status: websocket.StatusPolicyViolation,
		},
		{
			name: "Version",
			answer: func(s forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				s.Version = "coder-tool-bridge/v0"
				return s
			},
			err:    "started version",
			status: websocket.StatusProtocolError,
		},
		{
			name: "Refused",
			answer: func(forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				return forkclitool.BridgedStarted{
					Version: forkclitool.BridgedVersion,
					Error:   forkclitool.NewError(forkclitool.ErrorInvalidInput, "no such directory"),
				}
			},
			err:    "no such directory",
			status: websocket.StatusNormalClosure,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
			h.agent.answer = tc.answer

			_, err := h.start(ctx, t)

			require.ErrorContains(t, err, tc.err)
			require.False(t, errors.Is(err, errForkCLIBridgeUnsupported))
			peer := testutil.RequireReceive(ctx, t, h.agent.peers)
			require.Equal(t, tc.status, peer.closed(ctx))
		})
	}

	for _, tc := range []struct {
		name     string
		answer   func(forkclitool.BridgedStarted) forkclitool.BridgedStarted
		replayed bool
	}{
		{
			name: "Unbridged",
			answer: func(s forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				s.Bridged = false
				return s
			},
		},
		{
			name: "Replayed",
			answer: func(s forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				s.Bridged = false
				s.Replayed = true
				s.LaunchDigest = ""
				return s
			},
			replayed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
			h.agent.answer = tc.answer

			b, err := h.start(ctx, t)

			require.NoError(t, err)
			require.False(t, b.Bridged())
			require.Equal(t, tc.replayed, b.Replayed())
			require.Equal(t, h.d.Scope.ProcessID, b.ProcessID())
			requireForkCLIBridgeDone(ctx, t, b)
			peer := testutil.RequireReceive(ctx, t, h.agent.peers)
			require.Equal(t, websocket.StatusNormalClosure, peer.closed(ctx))
			require.Equal(t, forkCLIBridgeReport{}, b.Close())
		})
	}

	// An agent that cannot read the start refuses it and starts nothing.
	// Only the typed version_mismatch lets the caller start the process
	// without the bridge. The policy violation close stays final.
	for _, tc := range []struct {
		name    string
		refuse  bool
		answer  func(forkclitool.BridgedStarted) forkclitool.BridgedStarted
		err     string
		version bool
	}{
		{
			name: "OtherVersionRefused",
			answer: func(forkclitool.BridgedStarted) forkclitool.BridgedStarted {
				return forkclitool.BridgedStarted{
					Version: "coder-tool-bridge/v9",
					Error:   forkclitool.NewError(forkclitool.ErrorVersionMismatch, "this agent speaks coder-tool-bridge/v9"),
				}
			},
			err:     `it speaks "coder-tool-bridge/v9": this agent speaks coder-tool-bridge/v9`,
			version: true,
		},
		{name: "InvalidStartClosed", refuse: true, err: "it closed the stream: invalid start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
			h.agent.answer = tc.answer
			h.agent.refuse = tc.refuse

			_, err := h.start(ctx, t)

			require.ErrorContains(t, err, "refused the start of tool bridge "+forkclitool.BridgedVersion+" and started nothing")
			require.ErrorContains(t, err, tc.err)
			var refusal *forkclitool.Error
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, forkclitool.ErrorVersionMismatch, refusal.Code)
			require.False(t, refusal.Retryable)
			require.Equal(t, tc.version, errors.Is(err, errForkCLIBridgeUnsupported))
			require.Equal(t, tc.version, errors.Is(err, errForkCLIBridgeVersion))
			if tc.version {
				require.Equal(t, forkCLIUnbridgedVersion, forkCLIUnbridgedOf(err))
			}
		})
	}
}

func TestForkCLIBridgeReads(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	readFile := newForkCLITestTool("read_file")
	readFile.description = "Read a file.\nMore detail."
	d := newForkCLITestDispatcher(t, nil, readFile, newForkCLITestTool("todo_read"))
	d.Env.ExclusiveToolNames = map[string]bool{"todo_read": true}
	h := newForkCLIBridgeHarness(t, d)
	_, peer := h.startBridged(ctx, t)

	list := forkCLIBridgeResult[forkclitool.ListResult](t, peer.do(ctx, 1, forkclitool.MethodList, forkclitool.ListRequest{Version: forkclitool.Version}))
	require.Len(t, list.Tools, 2)
	require.Equal(t, "read_file", list.Tools[0].Name)
	require.Equal(t, "Read a file.", list.Tools[0].Summary)
	require.Equal(t, "todo_read", list.Tools[1].Name)
	require.Equal(t, forkclitool.DispositionStandaloneCLI, list.Tools[1].Disposition)

	described := forkCLIBridgeResult[forkclitool.DescribeResult](t, peer.do(ctx, 2, forkclitool.MethodDescribe, forkclitool.DescribeRequest{Version: forkclitool.Version, Name: "read_file"}))
	require.Equal(t, list.Tools[0], described.Tool)
	require.Equal(t, readFile.description, described.Description)
	require.NotEmpty(t, described.InputSchema)

	requireForkCLIBridgeRefusal(t, peer.do(ctx, 3, forkclitool.MethodDescribe, forkclitool.DescribeRequest{Version: forkclitool.Version, Name: "write_file"}), forkclitool.ErrorUnknownTool)
	requireForkCLIBridgeRefusal(t, peer.do(ctx, 4, forkclitool.MethodHello, forkclitool.Hello{Versions: []string{forkclitool.Version}}), forkclitool.ErrorUsage)
	requireForkCLIBridgeRefusal(t, peer.do(ctx, 5, forkclitool.MethodList, forkclitool.ListRequest{Version: "coder-tool/v0"}), forkclitool.ErrorVersionMismatch)
	requireForkCLIBridgeRefusal(t, peer.do(ctx, 6, forkclitool.MethodList, map[string]any{"version": forkclitool.Version, "extra": true}), forkclitool.ErrorUsage)

	called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 7, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`)))
	require.NotNil(t, called.Error)
	require.Equal(t, forkclitool.ErrorStandalone, called.Error.Code)
}

func TestForkCLIBridgePolicyChange(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	tool := newForkCLITestTool("todo_read")
	d := newForkCLITestDispatcher(t, nil, tool)
	var revoked atomic.Bool
	d.Classify = func(forkCLIToolIdentity) forkCLIAuthority {
		if revoked.Load() {
			return forkCLIAuthorityUnknown
		}
		return forkCLIAuthorityScript
	}
	h := newForkCLIBridgeHarness(t, d)
	_, peer := h.startBridged(ctx, t)
	forkCLIBridgeResult[forkclitool.ListResult](t, peer.do(ctx, 1, forkclitool.MethodList, forkclitool.ListRequest{Version: forkclitool.Version}))

	revoked.Store(true)

	requireForkCLIBridgeRefusal(t, peer.do(ctx, 2, forkclitool.MethodList, forkclitool.ListRequest{Version: forkclitool.Version}), forkclitool.ErrorGrantExpired)
	requireForkCLIBridgeRefusal(t, peer.do(ctx, 3, forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: forkclitool.Version}), forkclitool.ErrorGrantExpired)
	called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 4, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`)))
	require.NotNil(t, called.Error)
	require.Equal(t, forkclitool.ErrorGrantExpired, called.Error.Code)
	require.Empty(t, tool.calls())
}

func TestForkCLIBridgeCall(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	hooks, consumer := newForkCLIHookTrigger(t, nil)
	tool := newForkCLITestTool("todo_read")
	h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, hooks, tool))
	b, peer := h.startBridged(ctx, t)
	requestID := uuid.New()

	called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`)))
	require.Equal(t, forkclitool.CallCompleted, called.Status)
	require.Equal(t, requestID, called.RequestID)
	require.Len(t, called.Content, 1)
	require.Equal(t, "ran todo_read", called.Content[0].Text)

	// A request ID runs once on a stream.
	again := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 2, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`)))
	require.NotNil(t, again.Error)
	require.Equal(t, forkclitool.ErrorInvalidInput, again.Error.Code)

	// A cancel of a call that ended returns its status.
	canceled := forkCLIBridgeResult[forkclitool.CancelResult](t, peer.do(ctx, 3, forkclitool.MethodCancel, forkCLIBridgeCancelRequest(requestID)))
	require.Equal(t, forkclitool.CallCompleted, canceled.Status)

	report := b.Close()
	require.NoError(t, report.Err)
	require.Len(t, report.HookResults, 2)
	require.Len(t, report.Usage.Billed, 1)
	require.Len(t, consumer.recorded(), 2)
	require.Len(t, tool.calls(), 1)
	require.Equal(t, websocket.StatusNormalClosure, peer.closed(ctx))
}

func TestForkCLIBridgeLimits(t *testing.T) {
	t.Parallel()

	t.Run("Busy", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		gate := newForkCLIGate(t)
		tool := newForkCLITestTool("todo_read")
		tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if err := gate.wait(ctx); err != nil {
				return fantasy.ToolResponse{}, err
			}
			return fantasy.NewTextResponse("done"), nil
		}
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, tool))
		h.req.Limits.MaxConcurrentCalls = 1
		_, peer := h.startBridged(ctx, t)

		peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`))
		gate.requireStarted(ctx, t)
		requireForkCLIBridgeRefusal(t, peer.do(ctx, 2, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`)), forkclitool.ErrorBusy)
		// Reads and cancels do not count against the call limit.
		forkCLIBridgeResult[forkclitool.ListResult](t, peer.do(ctx, 3, forkclitool.MethodList, forkclitool.ListRequest{Version: forkclitool.Version}))
		gate.open()
		called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.recv(ctx, 1))
		require.Equal(t, forkclitool.CallCompleted, called.Status)
	})

	t.Run("ResultTooLarge", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		tool := newForkCLITestTool("todo_read")
		tool.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse(strings.Repeat("x", 4096)), nil
		}
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, tool))
		h.req.Limits.MaxResultBytes = 1024
		b, peer := h.startBridged(ctx, t)

		called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`)))

		// The call ran, so it is uncertain rather than an error to retry.
		require.Equal(t, forkclitool.CallUncertain, called.Status)
		require.Equal(t, forkclitool.ErrorUncertain, called.Error.Code)
		require.Len(t, b.Close().Usage.Billed, 1)
	})
}

func TestForkCLIBridgeCancel(t *testing.T) {
	t.Parallel()

	t.Run("Running", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		gate := newForkCLIGate(t)
		tool := newForkCLITestTool("todo_read")
		tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.ToolResponse{}, gate.wait(ctx)
		}
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, tool))
		_, peer := h.startBridged(ctx, t)
		requestID := uuid.New()

		peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`))
		gate.requireStarted(ctx, t)
		canceled := forkCLIBridgeResult[forkclitool.CancelResult](t, peer.do(ctx, 2, forkclitool.MethodCancel, forkCLIBridgeCancelRequest(requestID)))
		called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.recv(ctx, 1))

		// The call had started, so its effects may have happened.
		require.Equal(t, forkclitool.CallUncertain, called.Status)
		require.Equal(t, forkclitool.CallUncertain, canceled.Status)
	})

	t.Run("BeforeCall", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		tool := newForkCLITestTool("todo_read")
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, tool))
		_, peer := h.startBridged(ctx, t)
		requestID := uuid.New()

		canceled := forkCLIBridgeResult[forkclitool.CancelResult](t, peer.do(ctx, 1, forkclitool.MethodCancel, forkCLIBridgeCancelRequest(requestID)))
		called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 2, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`)))

		require.Equal(t, forkclitool.CallCanceled, canceled.Status)
		require.Equal(t, forkclitool.CallCanceled, called.Status)
		require.Equal(t, forkclitool.ErrorCanceled, called.Error.Code)
		require.Empty(t, tool.calls())
	})

	t.Run("DuplicateRequestID", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		gate := newForkCLIGate(t)
		ended := make(chan error, 2)
		tool := newForkCLITestTool("todo_read")
		tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			err := gate.wait(ctx)
			ended <- err
			return fantasy.ToolResponse{}, err
		}
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, tool))
		_, peer := h.startBridged(ctx, t)
		requestID := uuid.New()

		// The second frame is refused before any goroutine starts, so the
		// first one is the call that runs and the one a cancel reaches.
		peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`))
		peer.send(ctx, 2, forkclitool.MethodCall, forkCLIBridgeCallRequest(requestID, "todo_read", `{}`))
		duplicate := forkCLIBridgeResult[forkclitool.CallResult](t, peer.recv(ctx, 2))
		require.Equal(t, forkclitool.CallError, duplicate.Status)
		require.Equal(t, forkclitool.ErrorInvalidInput, duplicate.Error.Code)
		gate.requireStarted(ctx, t)

		canceled := forkCLIBridgeResult[forkclitool.CancelResult](t, peer.do(ctx, 3, forkclitool.MethodCancel, forkCLIBridgeCancelRequest(requestID)))
		require.ErrorIs(t, testutil.RequireReceive(ctx, t, ended), context.Canceled)
		called := forkCLIBridgeResult[forkclitool.CallResult](t, peer.recv(ctx, 1))
		require.Equal(t, forkclitool.CallUncertain, called.Status)
		require.Equal(t, forkclitool.CallUncertain, canceled.Status)
		require.Len(t, tool.calls(), 1)
	})

	t.Run("InvalidReason", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
		_, peer := h.startBridged(ctx, t)

		requireForkCLIBridgeRefusal(t, peer.do(ctx, 1, forkclitool.MethodCancel, forkclitool.CancelRequest{Version: forkclitool.Version, RequestID: uuid.New(), Reason: "bored"}), forkclitool.ErrorUsage)
	})
}

// TestForkCLIBridgeCallTimeout checks that coderd ends a call at
// Limits.CallTimeoutMS: a call that had not started is canceled, and one
// that had started is uncertain.
func TestForkCLIBridgeCallTimeout(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	gate := newForkCLIGate(t)
	first := newForkCLITestTool("write_file")
	first.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		// The call ignores its context, as a tool may, so it holds the
		// serial call behind it past the timeout.
		_ = gate.wait(ctx)
		return fantasy.NewTextResponse("done"), nil
	}
	serial := forkCLISerialTestTool{newForkCLITestTool("todo_write")}
	h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, first, serial))
	timeout := time.Duration(h.req.Limits.CallTimeoutMS) * time.Millisecond
	trap := h.clock.Trap().AfterFunc("forkcli", "bridge", "call")
	defer trap.Close()
	b, peer := h.startBridged(ctx, t)

	peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "write_file", `{}`))
	trap.MustWait(ctx).MustRelease(ctx)
	gate.requireStarted(ctx, t)
	h.clock.Advance(timeout / 2).MustWait(ctx)
	peer.send(ctx, 2, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_write", `{}`))
	trap.MustWait(ctx).MustRelease(ctx)
	requireForkCLIState(t, b.coord, func(c *forkCLICoordinator) bool { return c.barrier != nil })

	h.clock.Advance(timeout / 2).MustWait(ctx)
	h.clock.Advance(timeout / 2).MustWait(ctx)
	queued := forkCLIBridgeResult[forkclitool.CallResult](t, peer.recv(ctx, 2))
	require.Equal(t, forkclitool.CallCanceled, queued.Status)
	require.Equal(t, forkclitool.ErrorTimeout, queued.Error.Code)
	require.False(t, queued.Error.Retryable)
	require.Empty(t, serial.calls())

	gate.open()
	started := forkCLIBridgeResult[forkclitool.CallResult](t, peer.recv(ctx, 1))
	require.Equal(t, forkclitool.CallUncertain, started.Status)
	require.Equal(t, forkclitool.ErrorTimeout, started.Error.Code)
	require.False(t, started.Error.Retryable)
}

// TestForkCLIBridgeTTL checks that the stream closes when the bash call's
// lifetime ends.
func TestForkCLIBridgeTTL(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
	trap := h.clock.Trap().AfterFunc("forkcli", "bridge", "ttl")
	defer trap.Close()
	started := make(chan *forkCLIBridge, 1)
	go func() {
		b, err := startForkCLIBridge(ctx, ctx, h.req)
		assert.NoError(t, err)
		started <- b
	}()
	trap.MustWait(ctx).MustRelease(ctx)
	b := testutil.RequireReceive(ctx, t, started)
	require.NotNil(t, b)
	t.Cleanup(func() { b.Close() })
	peer := testutil.RequireReceive(ctx, t, h.agent.peers)

	h.clock.Advance(h.req.TTL).MustWait(ctx)

	requireForkCLIBridgeDone(ctx, t, b)
	require.Equal(t, websocket.StatusNormalClosure, peer.closed(ctx))
	require.NoError(t, b.Close().Err)
}

// TestForkCLIBridgeDrop checks what a dropped stream leaves: a call that
// finished keeps its outcome for the turn, a started call is uncertain, a
// call that had not started is canceled, and Close returns only after every
// call it served has returned.
func TestForkCLIBridgeDrop(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	hooks, _ := newForkCLIHookTrigger(t, nil)
	done := newForkCLITestTool("read_file")
	gate := newForkCLIGate(t)
	var returned atomic.Bool
	started := newForkCLITestTool("write_file")
	started.run = func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		_ = gate.wait(ctx)
		returned.Store(true)
		return fantasy.NewTextResponse("done"), nil
	}
	serial := forkCLISerialTestTool{newForkCLITestTool("todo_write")}
	h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, hooks, done, started, serial))
	b, peer := h.startBridged(ctx, t)
	doneID, startedID, queuedID := uuid.New(), uuid.New(), uuid.New()

	finished := forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(doneID, "read_file", `{}`)))
	require.Equal(t, forkclitool.CallCompleted, finished.Status)
	peer.send(ctx, 2, forkclitool.MethodCall, forkCLIBridgeCallRequest(startedID, "write_file", `{}`))
	gate.requireStarted(ctx, t)
	peer.send(ctx, 3, forkclitool.MethodCall, forkCLIBridgeCallRequest(queuedID, "todo_write", `{}`))
	requireForkCLIState(t, b.coord, func(c *forkCLICoordinator) bool { return c.barrier != nil })

	require.NoError(t, peer.ws.CloseNow())
	requireForkCLIBridgeDone(ctx, t, b)
	reported := make(chan forkCLIBridgeReport, 1)
	go func() { reported <- b.Close() }()
	select {
	case <-reported:
		t.Fatal("Close returned while a call was running")
	case <-time.After(testutil.IntervalMedium):
	}
	gate.open()
	report := testutil.RequireReceive(ctx, t, reported)

	require.True(t, returned.Load())
	require.Equal(t, forkclitool.CallCompleted, forkCLIBridgeCallStatus(t, b, doneID))
	require.Equal(t, forkclitool.CallUncertain, forkCLIBridgeCallStatus(t, b, startedID))
	require.Equal(t, forkclitool.CallCanceled, forkCLIBridgeCallStatus(t, b, queuedID))
	require.Empty(t, serial.calls())
	require.NoError(t, report.Err)
	// The finished call and the started one ran their hooks and are billed.
	require.Len(t, report.HookResults, 4)
	require.Len(t, report.Usage.Billed, 2)
}

func TestForkCLIBridgeFrames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		send func(ctx context.Context, peer *forkCLIBridgePeer) error
	}{
		{
			name: "Binary",
			send: func(ctx context.Context, peer *forkCLIBridgePeer) error {
				return peer.ws.Write(ctx, websocket.MessageBinary, []byte("{}"))
			},
		},
		{
			name: "NotJSON",
			send: func(ctx context.Context, peer *forkCLIBridgePeer) error {
				return peer.ws.Write(ctx, websocket.MessageText, []byte("not json"))
			},
		},
		{
			name: "UnknownMethod",
			send: func(ctx context.Context, peer *forkCLIBridgePeer) error {
				return peer.ws.Write(ctx, websocket.MessageText, []byte(`{"version":"coder-tool/v1","id":1,"method":"exec","params":{}}`))
			},
		},
		{
			name: "Response",
			send: func(ctx context.Context, peer *forkCLIBridgePeer) error {
				return peer.ws.Write(ctx, websocket.MessageText, []byte(`{"version":"coder-tool/v1","id":1,"result":{}}`))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil))
			b, peer := h.startBridged(ctx, t)

			require.NoError(t, tc.send(ctx, peer))

			require.Equal(t, websocket.StatusPolicyViolation, peer.closed(ctx))
			requireForkCLIBridgeDone(ctx, t, b)
		})
	}

	t.Run("DuplicateID", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		gate := newForkCLIGate(t)
		tool := newForkCLITestTool("todo_read")
		tool.run = func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.ToolResponse{}, gate.wait(ctx)
		}
		h := newForkCLIBridgeHarness(t, newForkCLITestDispatcher(t, nil, tool))
		b, peer := h.startBridged(ctx, t)

		peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`))
		gate.requireStarted(ctx, t)
		peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "todo_read", `{}`))

		require.Equal(t, websocket.StatusPolicyViolation, peer.closed(ctx))
		requireForkCLIBridgeDone(ctx, t, b)
		b.Close()
		require.Len(t, tool.calls(), 1)
	})
}
