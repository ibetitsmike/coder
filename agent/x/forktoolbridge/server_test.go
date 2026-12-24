package forktoolbridge_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/agent/x/forktoolbridge"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

var testLimits = forkclitool.Limits{
	MaxRequestBytes:    4096,
	MaxResultBytes:     4096,
	MaxConcurrentCalls: 1,
	CallTimeoutMS:      60_000,
}

// fakeUpstream records forwarded requests. Calls block on release until the
// test sends a result.
type fakeUpstream struct {
	calls   atomic.Int32
	cancels atomic.Int32
	callCtx chan context.Context
	release chan callOutcome
	// whoamiCalls counts whoami requests.
	whoamiCalls atomic.Int64
	// whoamiVersion, when set, is the version whoami answers with.
	whoamiVersion string
	// whoamiCtx, when set, receives the context of each whoami, which then
	// waits for it to end.
	whoamiCtx chan context.Context
	// cancelCtx, when set, receives the context of each cancel, which then
	// waits for it to end.
	cancelCtx chan context.Context
}

type callOutcome struct {
	result forkclitool.CallResult
	err    error
}

func newFakeUpstream() *fakeUpstream {
	return &fakeUpstream{callCtx: make(chan context.Context, 8), release: make(chan callOutcome)}
}

func (f *fakeUpstream) Whoami(ctx context.Context, _ forkclitool.WhoamiRequest) (forkclitool.Whoami, error) {
	f.whoamiCalls.Add(1)
	if f.whoamiCtx != nil {
		f.whoamiCtx <- ctx
		<-ctx.Done()
		return forkclitool.Whoami{}, ctx.Err()
	}
	if f.whoamiVersion != "" {
		return forkclitool.Whoami{Version: f.whoamiVersion}, nil
	}
	return forkclitool.Whoami{Version: forkclitool.Version}, nil
}

// fake returns the fakeUpstream of cfg, to set it up before Serve.
func fake(cfg *forktoolbridge.Config) *fakeUpstream {
	//nolint:forcetypeassert // The harness always uses a fakeUpstream.
	return cfg.Upstream.(*fakeUpstream)
}

func (*fakeUpstream) List(context.Context, forkclitool.ListRequest) (forkclitool.ListResult, error) {
	return forkclitool.ListResult{}, xerrors.New("link down")
}

func (*fakeUpstream) Describe(context.Context, forkclitool.DescribeRequest) (forkclitool.DescribeResult, error) {
	return forkclitool.DescribeResult{}, forkclitool.NewError(forkclitool.ErrorUnknownTool, "no such tool")
}

func (f *fakeUpstream) Call(ctx context.Context, req forkclitool.CallRequest) (forkclitool.CallResult, error) {
	f.calls.Add(1)
	f.callCtx <- ctx
	select {
	case out := <-f.release:
		if out.err == nil {
			out.result.RequestID = req.RequestID
		}
		return out.result, out.err
	case <-ctx.Done():
		return forkclitool.CallResult{}, ctx.Err()
	}
}

func (f *fakeUpstream) Cancel(ctx context.Context, req forkclitool.CancelRequest) (forkclitool.CancelResult, error) {
	f.cancels.Add(1)
	if f.cancelCtx != nil {
		f.cancelCtx <- ctx
		<-ctx.Done()
		return forkclitool.CancelResult{}, ctx.Err()
	}
	return forkclitool.CancelResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}, nil
}

// fakeVerifier admits every peer. Setting deny fails each later Check.
type fakeVerifier struct {
	deny   atomic.Bool
	reject bool
}

func (v *fakeVerifier) Verify(*net.UnixConn) (forktoolbridge.Peer, error) {
	if v.reject {
		return nil, xerrors.New("rejected")
	}
	return v, nil
}

func (v *fakeVerifier) Check() error {
	if v.deny.Load() {
		return xerrors.New("denied")
	}
	return nil
}

type harness struct {
	server   *forktoolbridge.Server
	path     string
	dir      string
	upstream *fakeUpstream
	verifier *fakeVerifier
	clock    *quartz.Mock
	limits   forkclitool.Limits
}

func newHarness(t *testing.T, mutate func(*forktoolbridge.Config)) *harness {
	t.Helper()
	// Unix socket paths are short, so use a short parent directory.
	parent, err := os.MkdirTemp("", "ftb")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	ln, err := forktoolbridge.Listen(parent)
	require.NoError(t, err)
	h := &harness{upstream: newFakeUpstream(), verifier: &fakeVerifier{}, clock: quartz.NewMock(t)}
	cfg := forktoolbridge.Config{
		Upstream:     h.upstream,
		Verifier:     h.verifier,
		Limits:       testLimits,
		Capabilities: []forkclitool.Capability{forkclitool.CapabilityCancel},
		ExpiresAt:    h.clock.Now().Add(time.Hour),
		Clock:        h.clock,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	h.limits = cfg.Limits
	h.path = strings.TrimPrefix(ln.Locator(), "unix:")
	h.dir = filepath.Dir(h.path)
	h.server, err = forktoolbridge.Serve(ln, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.server.Close() })
	return h
}

// dialAdmitted dials until a connection is admitted, and returns it after
// its hello.
func (h *harness) dialAdmitted(t *testing.T) *client {
	t.Helper()
	var admitted *client
	require.Eventually(t, func() bool {
		conn, err := net.Dial("unix", h.path)
		if err != nil {
			return false
		}
		c := &client{t: t, conn: conn, r: bufio.NewReader(conn), limits: h.limits}
		raw, _ := json.Marshal(forkclitool.Hello{Versions: []string{forkclitool.Version}})
		line, _ := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: 1, Method: forkclitool.MethodHello, Params: raw})
		_ = conn.SetDeadline(time.Now().Add(testutil.WaitShort))
		if _, err := conn.Write(line); err == nil {
			if line, err = c.r.ReadBytes('\n'); err == nil {
				if frame, err := forkclitool.UnmarshalFrame(line); err == nil && frame.ID == 1 && frame.Error == nil {
					_ = conn.SetDeadline(time.Time{})
					admitted = c
					return true
				}
			}
		}
		_ = conn.Close()
		return false
	}, testutil.WaitShort, testutil.IntervalFast)
	t.Cleanup(func() { _ = admitted.conn.Close() })
	admitted.next = 1
	return admitted
}

type client struct {
	t      *testing.T
	conn   net.Conn
	r      *bufio.Reader
	next   uint64
	limits forkclitool.Limits
}

func (h *harness) dial(t *testing.T) *client {
	t.Helper()
	conn, err := net.Dial("unix", h.path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return &client{t: t, conn: conn, r: bufio.NewReader(conn), limits: h.limits}
}

func (c *client) send(method forkclitool.Method, params any) uint64 {
	c.t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(c.t, err)
	c.next++
	line, err := forkclitool.MarshalFrame(forkclitool.Frame{Version: forkclitool.Version, ID: c.next, Method: method, Params: raw})
	require.NoError(c.t, err)
	_, err = c.conn.Write(line)
	require.NoError(c.t, err)
	return c.next
}

func (c *client) read() forkclitool.Frame {
	c.t.Helper()
	require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(testutil.WaitShort)))
	line, err := c.r.ReadBytes('\n')
	require.NoError(c.t, err)
	frame, err := forkclitool.UnmarshalFrame(line)
	require.NoError(c.t, err)
	return frame
}

// requireClosed checks that the relay closed the connection.
func (c *client) requireClosed() {
	c.t.Helper()
	require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(testutil.WaitShort)))
	_, err := c.r.ReadBytes('\n')
	require.Error(c.t, err)
	require.False(c.t, isTimeout(err), "the connection stayed open")
}

func isTimeout(err error) bool {
	var netErr net.Error
	return xerrors.As(err, &netErr) && netErr.Timeout()
}

func (c *client) requireError(id uint64, code forkclitool.ErrorCode) {
	c.t.Helper()
	frame := c.read()
	require.Equal(c.t, id, frame.ID)
	require.NotNil(c.t, frame.Error, "frame %d has no error", id)
	require.Equal(c.t, code, frame.Error.Code)
}

func (c *client) hello() {
	c.t.Helper()
	id := c.send(forkclitool.MethodHello, forkclitool.Hello{
		Versions:     []string{forkclitool.Version},
		Capabilities: []forkclitool.Capability{forkclitool.CapabilityCancel, forkclitool.CapabilityAsync},
	})
	frame := c.read()
	require.Equal(c.t, id, frame.ID)
	require.Nil(c.t, frame.Error)
	var result forkclitool.HelloResult
	require.NoError(c.t, json.Unmarshal(frame.Result, &result))
	require.Equal(c.t, forkclitool.Version, result.Version)
	require.Equal(c.t, []forkclitool.Capability{forkclitool.CapabilityCancel}, result.Capabilities)
	require.Equal(c.t, c.limits, result.Limits)
}

func TestHelloThenRequests(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dial(t)
	c.hello()

	id := c.send(forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: forkclitool.Version})
	frame := c.read()
	require.Equal(t, id, frame.ID)
	require.Nil(t, frame.Error)
	var result forkclitool.Whoami
	require.NoError(t, json.Unmarshal(frame.Result, &result))
	require.Equal(t, forkclitool.Version, result.Version)

	id = c.send(forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: "coder-tool/v0"})
	c.requireError(id, forkclitool.ErrorVersionMismatch)
}

func TestBeforeHello(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)

	c := h.dial(t)
	id := c.send(forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: forkclitool.Version})
	c.requireError(id, forkclitool.ErrorUsage)
	id = c.send(forkclitool.MethodHello, forkclitool.Hello{Versions: []string{"coder-tool/v0"}})
	c.requireError(id, forkclitool.ErrorVersionMismatch)
	c.hello()
	id = c.send(forkclitool.MethodHello, forkclitool.Hello{Versions: []string{forkclitool.Version}})
	c.requireError(id, forkclitool.ErrorUsage)

	// A frame over MaxHelloBytes before hello closes the connection.
	big := h.dial(t)
	_, err := big.conn.Write([]byte(strings.Repeat("x", forkclitool.MaxHelloBytes+1) + "\n"))
	require.NoError(t, err)
	big.requireError(0, forkclitool.ErrorTooLarge)
	big.requireClosed()
}

func TestHelloLogged(t *testing.T) {
	t.Parallel()
	sink := testutil.NewFakeSink(t)
	h := newHarness(t, func(cfg *forktoolbridge.Config) { cfg.Logger = sink.Logger() })
	c := h.dial(t)
	c.hello()

	admitted := sink.Entries(func(e slog.SinkEntry) bool { return e.Message == "tool bridge hello admitted" })
	require.Len(t, admitted, 1)
	require.Equal(t, slog.LevelDebug, admitted[0].Level)
	fields := map[string]any{}
	for _, f := range admitted[0].Fields {
		fields[f.Name] = f.Value
	}
	require.Equal(t, map[string]any{
		"version":      forkclitool.Version,
		"capabilities": []forkclitool.Capability{forkclitool.CapabilityCancel},
	}, fields)
	for _, e := range sink.Entries() {
		require.NotContains(t, fmt.Sprint(e.Message, e.Fields), h.path)
	}
}

func TestRequestLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dial(t)
	c.hello()
	c.send(forkclitool.MethodWhoami, map[string]string{"data": strings.Repeat("x", int(testLimits.MaxRequestBytes))})
	c.requireError(0, forkclitool.ErrorTooLarge)
	c.requireClosed()

	garbage := h.dial(t)
	_, err := garbage.conn.Write([]byte("{\"version\":\"coder-tool/v1\",\"id\":1,\"method\":\"hello\",\"params\":{},\"extra\":1}\n"))
	require.NoError(t, err)
	garbage.requireError(0, forkclitool.ErrorUsage)
	garbage.requireClosed()
}

func TestUpstreamFailures(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dial(t)
	c.hello()

	id := c.send(forkclitool.MethodList, forkclitool.ListRequest{Version: forkclitool.Version})
	frame := c.read()
	require.Equal(t, id, frame.ID)
	require.Equal(t, forkclitool.ErrorUnavailable, frame.Error.Code)
	require.True(t, frame.Error.Retryable)
	require.NotContains(t, frame.Error.Message, "link down")

	id = c.send(forkclitool.MethodDescribe, forkclitool.DescribeRequest{Version: forkclitool.Version, Name: "x"})
	c.requireError(id, forkclitool.ErrorUnknownTool)
}

func TestPeerCheckedOnEveryRequest(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	c := h.dial(t)
	c.hello()
	h.verifier.deny.Store(true)
	c.send(forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: forkclitool.Version})
	c.requireError(0, forkclitool.ErrorDenied)
	c.requireClosed()

	rejected := newHarness(t, func(cfg *forktoolbridge.Config) {
		cfg.Verifier = &fakeVerifier{reject: true}
	})
	r := rejected.dial(t)
	r.requireClosed()
}

func TestDisconnectCancelsRequests(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *forktoolbridge.Config) {
		cfg.MaxConns = 1
		fake(cfg).whoamiCtx = make(chan context.Context, 1)
	})
	c := h.dial(t)
	c.hello()
	c.send(forkclitool.MethodWhoami, forkclitool.WhoamiRequest{Version: forkclitool.Version})
	ctx := testutil.RequireReceive(testutil.Context(t, testutil.WaitShort), t, h.upstream.whoamiCtx)
	require.NoError(t, c.conn.Close())
	testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, ctx.Done())

	// The closed connection no longer counts against MaxConns.
	h.dialAdmitted(t)
}

func TestSlowReaderStopsReading(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *forktoolbridge.Config) {
		// One result is larger than the socket buffers, so the first
		// response write blocks until the client reads.
		cfg.Limits.MaxResultBytes = 1 << 20
		fake(cfg).whoamiVersion = strings.Repeat("v", 1<<19)
	})
	c := h.dial(t)
	c.hello()

	// maxReplies is the server's reply slot count for whoami, which is
	// maxReadRequests.
	const maxReplies = 4
	const total uint64 = 20
	var requests []byte
	for i := range total {
		line, err := forkclitool.MarshalFrame(forkclitool.Frame{
			Version: forkclitool.Version, ID: i + 100, Method: forkclitool.MethodWhoami,
			Params: json.RawMessage(`{"version":"` + forkclitool.Version + `"}`),
		})
		require.NoError(t, err)
		requests = append(requests, line...)
	}
	written := make(chan error, 1)
	go func() {
		_, err := c.conn.Write(requests)
		written <- err
	}()

	// While nothing reads the responses, the server stops taking requests
	// once every reply slot waits to write.
	require.Eventually(t, func() bool { return h.upstream.whoamiCalls.Load() >= maxReplies }, testutil.WaitShort, testutil.IntervalFast)
	require.Never(t, func() bool { return h.upstream.whoamiCalls.Load() > maxReplies }, testutil.IntervalSlow, testutil.IntervalFast)
	for range total {
		frame := c.read()
		if frame.Error != nil {
			require.Equal(t, forkclitool.ErrorBusy, frame.Error.Code)
		}
	}
	require.NoError(t, testutil.RequireReceive(testutil.Context(t, testutil.WaitShort), t, written))
}

func TestConnectionCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(cfg *forktoolbridge.Config) { cfg.MaxConns = 1 })
	c := h.dial(t)
	c.hello()
	extra := h.dial(t)
	extra.requireError(0, forkclitool.ErrorBusy)
	extra.requireClosed()
}

func TestExpiryRevokes(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	h := newHarness(t, func(cfg *forktoolbridge.Config) {
		cfg.ExpiresAt = cfg.Clock.Now().Add(time.Second)
	})
	c := h.dial(t)
	c.hello()

	h.clock.Advance(time.Second).MustWait(ctx)
	c.requireClosed()
	_, err := net.Dial("unix", h.path)
	require.Error(t, err)
	_, err = os.Stat(h.dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestListenTemp(t *testing.T) { //nolint:paralleltest // It sets TMPDIR.
	if runtime.GOOS == "windows" {
		t.Skip("the fallback directory is /tmp")
	}
	t.Run("Short", func(t *testing.T) {
		parent, err := os.MkdirTemp("", "ftb")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(parent) })
		t.Setenv("TMPDIR", parent)
		ln, err := forktoolbridge.ListenTemp()
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		path := strings.TrimPrefix(ln.Locator(), "unix:")
		require.Equal(t, parent, filepath.Dir(filepath.Dir(path)))
	})

	t.Run("Long", func(t *testing.T) {
		base, err := os.MkdirTemp("", "ftb")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		parent := filepath.Join(base, strings.Repeat("x", 100))
		require.NoError(t, os.Mkdir(parent, 0o700))
		t.Setenv("TMPDIR", parent)
		ln, err := forktoolbridge.ListenTemp()
		require.NoError(t, err)
		path := strings.TrimPrefix(ln.Locator(), "unix:")
		dir := filepath.Dir(path)
		require.Equal(t, "/tmp", filepath.Dir(dir))
		info, err := os.Stat(dir)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		conn, err := net.Dial("unix", path)
		require.NoError(t, err)
		_ = conn.Close()
		left, err := os.ReadDir(parent)
		require.NoError(t, err)
		require.Empty(t, left, "the long directory keeps nothing")

		require.NoError(t, ln.Close())
		_, err = os.Stat(dir)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestServeValidates(t *testing.T) {
	t.Parallel()
	parent, err := os.MkdirTemp("", "ftb")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	ln, err := forktoolbridge.Listen(parent)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	info, err := os.Stat(filepath.Dir(strings.TrimPrefix(ln.Locator(), "unix:")))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	clock := quartz.NewMock(t)
	base := forktoolbridge.Config{
		Upstream: newFakeUpstream(), Verifier: &fakeVerifier{}, Limits: testLimits,
		ExpiresAt: clock.Now().Add(time.Minute), Clock: clock,
	}
	for name, mutate := range map[string]func(*forktoolbridge.Config){
		"expired":     func(c *forktoolbridge.Config) { c.ExpiresAt = clock.Now() },
		"no verifier": func(c *forktoolbridge.Config) { c.Verifier = nil },
		"no upstream": func(c *forktoolbridge.Config) { c.Upstream = nil },
		"zero limit":  func(c *forktoolbridge.Config) { c.Limits.MaxConcurrentCalls = 0 },
	} {
		cfg := base
		mutate(&cfg)
		_, err := forktoolbridge.Serve(ln, cfg)
		require.Error(t, err, name)
	}
}
