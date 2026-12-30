package forktoolcli_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli/forktoolclitest"
	"github.com/coder/coder/v2/testutil"
)

var testClient = forkclitool.ClientInfo{Name: "coder", Version: "test"}

func fixture[T any](t *testing.T, name string) T {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "forkclitool", "testdata", "v1", name+".json"))
	require.NoError(t, err)
	var value T
	require.NoError(t, json.Unmarshal(raw, &value))
	return value
}

func connect(t *testing.T, bridge *forktoolclitest.Bridge) *forktoolcli.Conn {
	t.Helper()
	dial, err := forktoolcli.BridgeDialer(forktoolclitest.Listen(t, bridge))
	require.NoError(t, err)
	conn, err := forktoolcli.Connect(testutil.Context(t, testutil.WaitShort), dial, testClient)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestConnRoundTrip(t *testing.T) {
	t.Parallel()
	whoami := fixture[forkclitool.Whoami](t, "whoami")
	list := fixture[forkclitool.ListResult](t, "list")
	describe := fixture[forkclitool.DescribeResult](t, "describe_mcp")
	call := fixture[struct {
		Request forkclitool.CallRequest `json:"request"`
		Result  forkclitool.CallResult  `json:"result"`
	}](t, "call")

	conn := connect(t, &forktoolclitest.Bridge{
		Capabilities: []forkclitool.Capability{forkclitool.CapabilityCancel, forkclitool.CapabilityAsync},
		Whoami: func(context.Context, forkclitool.WhoamiRequest) (forkclitool.Whoami, error) {
			return whoami, nil
		},
		List: func(context.Context, forkclitool.ListRequest) (forkclitool.ListResult, error) {
			return list, nil
		},
		Describe: func(_ context.Context, req forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
			if req.Name != describe.Tool.Name {
				return forkclitool.DescribeResult{}, forkclitool.NewError(forkclitool.ErrorUnknownTool, "no tool named "+req.Name)
			}
			return describe, nil
		},
		Call: func(_ context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			require.Equal(t, call.Request.RequestID, req.RequestID)
			require.JSONEq(t, string(call.Request.Input), string(req.Input))
			return call.Result, nil
		},
	})
	ctx := testutil.Context(t, testutil.WaitShort)

	negotiated, ok := conn.Negotiated()
	require.True(t, ok)
	require.Equal(t, []forkclitool.Capability{forkclitool.CapabilityCancel}, negotiated.Capabilities)

	gotWhoami, err := conn.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
	require.NoError(t, err)
	require.Equal(t, whoami, gotWhoami)

	gotList, err := conn.List(ctx, forkclitool.ListRequest{Version: forkclitool.Version})
	require.NoError(t, err)
	require.Equal(t, list, gotList)

	gotDescribe, err := conn.Describe(ctx, forkclitool.DescribeRequest{Version: forkclitool.Version, Name: "docs__search"})
	require.NoError(t, err)
	require.JSONEq(t, string(describe.InputSchema), string(gotDescribe.InputSchema))

	_, err = conn.Describe(ctx, forkclitool.DescribeRequest{Version: forkclitool.Version, Name: "read_fil"})
	cerr := contractError(t, err)
	require.Equal(t, forkclitool.ErrorUnknownTool, cerr.Code)

	gotCall, err := conn.Call(ctx, call.Request)
	require.NoError(t, err)
	require.Equal(t, call.Result.Attachments, gotCall.Attachments)
	require.Equal(t, call.Result.Notices, gotCall.Notices)
}

func contractError(t *testing.T, err error) *forkclitool.Error {
	t.Helper()
	cerr, ok := errors.AsType[*forkclitool.Error](err)
	require.True(t, ok, "want a contract error, got %v", err)
	return cerr
}

func TestBridgeDialer(t *testing.T) {
	t.Parallel()

	_, err := forktoolcli.BridgeDialer("")
	require.ErrorIs(t, err, forktoolcli.ErrNoBridge)
	require.ErrorContains(t, err, "never uses a Coder login")

	for _, address := range []string{"tcp:127.0.0.1:1", "/tmp/b.sock", "unix:relative/b.sock"} {
		_, err := forktoolcli.BridgeDialer(address)
		require.Error(t, err, address)
		require.ErrorContains(t, err, forktoolcli.EnvBridge)
	}

	missing := filepath.Join(t.TempDir(), "gone.sock")
	dial, err := forktoolcli.BridgeDialer("unix:" + missing)
	require.NoError(t, err)
	_, err = dial(testutil.Context(t, testutil.WaitShort))
	require.ErrorContains(t, err, missing)
}

// pipe connects a Conn to a server side the test drives frame by frame.
type pipe struct {
	t      *testing.T
	ctx    context.Context
	conn   *forktoolcli.Conn
	server net.Conn
	reader *bufio.Reader
	// wrote receives after a client write returns.
	wrote chan struct{}
}

// wroteConn reports each finished write, so a test can end a context
// after the frame left instead of racing the write.
type wroteConn struct {
	net.Conn
	wrote chan struct{}
}

func (c *wroteConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	select {
	case c.wrote <- struct{}{}:
	default:
	}
	return n, err
}

func newPipe(t *testing.T) *pipe {
	t.Helper()
	client, server := net.Pipe()
	// A client that never sends or never reads fails the test instead of
	// hanging it.
	require.NoError(t, server.SetDeadline(time.Now().Add(testutil.WaitShort)))
	wrote := make(chan struct{}, 1)
	p := &pipe{
		t:      t,
		ctx:    testutil.Context(t, testutil.WaitShort),
		conn:   forktoolcli.NewConn(&wroteConn{Conn: client, wrote: wrote}),
		server: server,
		reader: bufio.NewReader(server),
		wrote:  wrote,
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = p.conn.Close()
	})
	return p
}

func (p *pipe) read() forkclitool.Frame {
	p.t.Helper()
	line, err := p.reader.ReadBytes('\n')
	require.NoError(p.t, err)
	frame, err := forkclitool.UnmarshalFrame(line)
	require.NoError(p.t, err)
	return frame
}

func (p *pipe) write(line string) {
	p.t.Helper()
	_, err := p.server.Write([]byte(line))
	require.NoError(p.t, err)
}

func (p *pipe) respond(id uint64, result any) {
	p.t.Helper()
	raw, err := json.Marshal(result)
	require.NoError(p.t, err)
	line, err := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: id, Result: raw})
	require.NoError(p.t, err)
	p.write(string(line))
}

// hello runs the hello exchange with the given limits.
func (p *pipe) hello(limits forkclitool.Limits) {
	p.t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := p.conn.Hello(p.ctx, forkclitool.Hello{Versions: []string{forkclitool.Version}})
		done <- err
	}()
	frame := p.read()
	require.Equal(p.t, forkclitool.MethodHello, frame.Method)
	p.respond(frame.ID, forkclitool.HelloResult{Version: forkclitool.Version, Capabilities: []forkclitool.Capability{}, Limits: limits})
	require.NoError(p.t, testutil.TryReceive(p.ctx, p.t, done))
}

// whoami sends a whoami request and returns a receiver for its error.
func (p *pipe) whoami() func() error {
	done := make(chan error, 1)
	go func() {
		_, err := p.conn.Whoami(p.ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
		done <- err
	}()
	return func() error { return testutil.TryReceive(p.ctx, p.t, done) }
}

func TestConnFraming(t *testing.T) {
	t.Parallel()
	limits := forkclitool.Limits{MaxRequestBytes: 512, MaxResultBytes: 1024, MaxConcurrentCalls: 1, CallTimeoutMS: 1000}

	t.Run("HelloFirst", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		require.ErrorContains(t, p.whoami()(), "hello")
	})

	t.Run("InvalidHello", func(t *testing.T) {
		t.Parallel()
		zero := []func(*forkclitool.Limits){
			func(l *forkclitool.Limits) { l.MaxRequestBytes = 0 },
			func(l *forkclitool.Limits) { l.MaxResultBytes = 0 },
			func(l *forkclitool.Limits) { l.MaxConcurrentCalls = 0 },
			func(l *forkclitool.Limits) { l.CallTimeoutMS = 0 },
		}
		for _, mutate := range zero {
			p := newPipe(t)
			bad := limits
			mutate(&bad)
			done := make(chan error, 1)
			go func() {
				_, err := p.conn.Hello(p.ctx, forkclitool.Hello{Versions: []string{forkclitool.Version}})
				done <- err
			}()
			frame := p.read()
			p.respond(frame.ID, forkclitool.HelloResult{Version: forkclitool.Version, Limits: bad})
			require.ErrorContains(t, testutil.TryReceive(p.ctx, t, done), "invalid limits", "%+v", bad)
		}
		p := newPipe(t)
		done := make(chan error, 1)
		go func() {
			_, err := p.conn.Hello(p.ctx, forkclitool.Hello{Versions: []string{forkclitool.Version}})
			done <- err
		}()
		p.respond(p.read().ID, forkclitool.HelloResult{Version: "coder-tool/v9", Limits: limits})
		require.ErrorContains(t, testutil.TryReceive(p.ctx, t, done), `chose version "coder-tool/v9"`)
	})

	t.Run("RequestTooLarge", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		p.hello(limits)
		_, err := p.conn.Call(p.ctx, forkclitool.CallRequest{
			Version: forkclitool.Version, RequestID: uuid.New(), ToolID: "builtin:read_file",
			Input: json.RawMessage(`{"path":"` + strings.Repeat("a", 600) + `"}`),
		})
		cerr := contractError(t, err)
		require.Equal(t, forkclitool.ErrorTooLarge, cerr.Code)
		require.Equal(t, forkclitool.ExitUsage, cerr.ExitCode)

		// The connection stays usable, because nothing was sent.
		done := p.whoami()
		p.respond(p.read().ID, forkclitool.Whoami{Version: forkclitool.Version})
		require.NoError(t, done())
	})

	t.Run("ResultTooLarge", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		p.hello(limits)
		done := p.whoami()
		frame := p.read()
		result, err := json.Marshal(forkclitool.Whoami{Version: strings.Repeat("v", int(limits.MaxResultBytes+forkclitool.MaxHelloBytes))})
		require.NoError(t, err)
		line, err := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: frame.ID, Result: result})
		require.NoError(t, err)
		// The client stops reading mid-frame, so the write fails.
		go func() { _, _ = p.server.Write(line) }()
		require.ErrorContains(t, done(), "larger than")
	})

	t.Run("StalledWrite", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		p.hello(limits)
		// The bridge never reads the request.
		ctx, cancel := context.WithTimeout(p.ctx, testutil.IntervalFast)
		defer cancel()
		_, err := p.conn.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("LimitsBeforeNextFrame", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		wide := forkclitool.Limits{MaxRequestBytes: 512, MaxResultBytes: 4 * forkclitool.MaxHelloBytes, MaxConcurrentCalls: 1, CallTimeoutMS: 1000}
		p.hello(wide)
		done := p.whoami()
		id := p.read().ID
		// The response is larger than a hello frame but fits the
		// negotiated limit.
		p.respond(id, forkclitool.Whoami{Version: strings.Repeat("v", 2*forkclitool.MaxHelloBytes)})
		require.NoError(t, done())
	})

	t.Run("LimitsBeforeFrameAfterHello", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		wide := forkclitool.Limits{MaxRequestBytes: 512, MaxResultBytes: 4 * forkclitool.MaxHelloBytes, MaxConcurrentCalls: 1, CallTimeoutMS: 1000}
		hello := make(chan error, 1)
		go func() {
			_, err := p.conn.Hello(p.ctx, forkclitool.Hello{Versions: []string{forkclitool.Version}})
			hello <- err
		}()
		id := p.read().ID
		p.respond(id, forkclitool.HelloResult{Version: forkclitool.Version, Capabilities: []forkclitool.Capability{}, Limits: wide})
		// A large frame right behind the hello response is read with the
		// negotiated limit. This one repeats the hello ID, so it is
		// dropped.
		p.respond(id, forkclitool.Whoami{Version: strings.Repeat("v", 2*forkclitool.MaxHelloBytes)})
		require.NoError(t, testutil.TryReceive(p.ctx, t, hello))
		done := p.whoami()
		p.respond(p.read().ID, forkclitool.Whoami{Version: forkclitool.Version})
		require.NoError(t, done())
	})

	t.Run("UnsolicitedHelloResult", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		// ID 2 was never sent, whether the loop reads it before or
		// after the hello request.
		p.respond(2, forkclitool.HelloResult{Version: forkclitool.Version, Capabilities: []forkclitool.Capability{}, Limits: limits})
		_, err := p.conn.Hello(p.ctx, forkclitool.Hello{Versions: []string{forkclitool.Version}})
		require.ErrorContains(t, err, "never sent")
		_, ok := p.conn.Negotiated()
		require.False(t, ok)
	})

	t.Run("LateHelloResult", func(t *testing.T) {
		t.Parallel()
		// A cancel that lands before the hello write returns closes the
		// connection first. The cancel waits for the write, and the
		// scenario repeats in case it still wins the race.
		for range 20 {
			p := newPipe(t)
			ctx, cancel := context.WithCancel(p.ctx)
			hello := make(chan error, 1)
			go func() {
				_, err := p.conn.Hello(ctx, forkclitool.Hello{Versions: []string{forkclitool.Version}})
				hello <- err
			}()
			id := p.read().ID
			testutil.TryReceive(p.ctx, t, p.wrote)
			cancel()
			require.ErrorIs(t, testutil.TryReceive(p.ctx, t, hello), context.Canceled)
			result, err := json.Marshal(forkclitool.HelloResult{Version: forkclitool.Version, Capabilities: []forkclitool.Capability{}, Limits: limits})
			require.NoError(t, err)
			line, err := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: id, Result: result})
			require.NoError(t, err)
			if _, err := p.server.Write(line); err != nil {
				continue
			}
			var whoamiErr error
			require.Eventually(t, func() bool {
				ctx, cancel := context.WithTimeout(p.ctx, testutil.IntervalFast)
				defer cancel()
				_, whoamiErr = p.conn.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
				return whoamiErr == nil || !strings.Contains(whoamiErr.Error(), "must finish")
			}, testutil.WaitShort, testutil.IntervalFast)
			_, ok := p.conn.Negotiated()
			require.False(t, ok, "an abandoned hello set the limits")
			if strings.Contains(whoamiErr.Error(), "write the hello request") {
				continue
			}
			// The abandoned hello's answer ends the connection.
			require.ErrorContains(t, whoamiErr, "abandoned")
			return
		}
		t.Fatal("every late hello answer met a closed connection")
	})

	t.Run("RepeatedHelloResult", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		hello := make(chan error, 1)
		go func() {
			_, err := p.conn.Hello(p.ctx, forkclitool.Hello{Versions: []string{forkclitool.Version}})
			hello <- err
		}()
		id := p.read().ID
		p.respond(id, forkclitool.HelloResult{Version: forkclitool.Version, Capabilities: []forkclitool.Capability{}, Limits: limits})
		wider := limits
		wider.MaxRequestBytes *= 4
		p.respond(id, forkclitool.HelloResult{Version: forkclitool.Version, Capabilities: []forkclitool.Capability{}, Limits: wider})
		require.NoError(t, testutil.TryReceive(p.ctx, t, hello))
		done := p.whoami()
		p.respond(p.read().ID, forkclitool.Whoami{Version: forkclitool.Version})
		require.NoError(t, done())
		negotiated, ok := p.conn.Negotiated()
		require.True(t, ok)
		require.Equal(t, limits, negotiated.Limits)
	})

	t.Run("WaitForWriterHonorsContext", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		wide := forkclitool.Limits{MaxRequestBytes: 1 << 20, MaxResultBytes: 1024, MaxConcurrentCalls: 1, CallTimeoutMS: 1000}
		p.hello(wide)
		// The stalled call has no deadline, so only the waiting request's
		// own context can end its wait.
		callCtx, cancelCall := context.WithCancel(context.Background())
		defer cancelCall()
		go func() {
			_, _ = p.conn.Call(callCtx, forkclitool.CallRequest{
				Version: forkclitool.Version, RequestID: uuid.New(), ToolID: "builtin:read_file",
				Input: json.RawMessage(`{"path":"` + strings.Repeat("a", 64<<10) + `"}`),
			})
		}()
		// One byte read means the call is inside its write. The bridge
		// reads no more.
		_, err := p.server.Read(make([]byte, 1))
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(p.ctx, testutil.IntervalFast)
		defer cancel()
		whoami := make(chan error, 1)
		go func() {
			_, err := p.conn.Whoami(ctx, forkclitool.WhoamiRequest{Version: forkclitool.Version})
			whoami <- err
		}()
		require.ErrorIs(t, testutil.TryReceive(p.ctx, t, whoami), context.DeadlineExceeded)
	})

	t.Run("TruncatedFrame", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		p.hello(limits)
		done := p.whoami()
		p.read()
		p.write(`{"version":"coder-tool/v1","id":2`)
		require.NoError(t, p.server.Close())
		require.ErrorContains(t, done(), "inside a frame")
	})

	t.Run("ConnectionError", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		p.hello(limits)
		done := p.whoami()
		p.read()
		p.write(`{"version":"coder-tool/v1","id":0,"error":{"code":"usage","message":"unreadable frame","exit_code":2,"retryable":false}}` + "\n")
		cerr := contractError(t, done())
		require.Equal(t, forkclitool.ErrorUsage, cerr.Code)
	})

	t.Run("UnknownID", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		p.hello(limits)
		done := p.whoami()
		p.read()
		p.respond(9, forkclitool.Whoami{})
		require.ErrorContains(t, done(), "never sent")
	})

	t.Run("OutOfOrder", func(t *testing.T) {
		t.Parallel()
		p := newPipe(t)
		p.hello(limits)
		first := make(chan forkclitool.DescribeResult, 1)
		second := make(chan forkclitool.DescribeResult, 1)
		describe := func(name string, out chan<- forkclitool.DescribeResult) {
			result, err := p.conn.Describe(p.ctx, forkclitool.DescribeRequest{Version: forkclitool.Version, Name: name})
			assert.NoError(t, err)
			out <- result
		}
		go describe("a", first)
		a := p.read()
		go describe("b", second)
		b := p.read()
		p.respond(b.ID, forkclitool.DescribeResult{Description: "b"})
		p.respond(a.ID, forkclitool.DescribeResult{Description: "a"})
		require.Equal(t, "a", testutil.TryReceive(p.ctx, t, first).Description)
		require.Equal(t, "b", testutil.TryReceive(p.ctx, t, second).Description)
	})
}

func TestConnCancel(t *testing.T) {
	t.Parallel()
	started := make(chan uuid.UUID, 1)
	var canceled atomic.Bool
	release := make(chan struct{})
	conn := connect(t, &forktoolclitest.Bridge{
		Capabilities: []forkclitool.Capability{forkclitool.CapabilityCancel},
		Limits:       forkclitool.Limits{MaxRequestBytes: 1 << 20, MaxResultBytes: 1 << 20, MaxConcurrentCalls: 1, CallTimeoutMS: 1000},
		Call: func(ctx context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
			started <- req.RequestID
			select {
			case <-release:
			case <-ctx.Done():
			}
			return forkclitool.CallResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}, nil
		},
		Cancel: func(_ context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
			canceled.Store(true)
			close(release)
			return forkclitool.CancelResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}, nil
		},
	})
	ctx := testutil.Context(t, testutil.WaitShort)
	callCtx, cancelCall := context.WithCancel(ctx)
	requestID := uuid.New()
	done := make(chan error, 1)
	go func() {
		_, err := conn.Call(callCtx, forkclitool.CallRequest{
			Version: forkclitool.Version, RequestID: requestID, ToolID: "builtin:wait_agent", Input: json.RawMessage(`{}`),
		})
		done <- err
	}()
	require.Equal(t, requestID, testutil.TryReceive(ctx, t, started))
	cancelCall()
	require.ErrorIs(t, testutil.TryReceive(ctx, t, done), context.Canceled)

	// The call still holds the only call slot, and a cancel gets through.
	result, err := conn.Cancel(ctx, forkclitool.CancelRequest{Version: forkclitool.Version, RequestID: requestID, Reason: forkclitool.CancelSignal})
	require.NoError(t, err)
	require.Equal(t, forkclitool.CallCanceled, result.Status)
	require.True(t, canceled.Load())
}
